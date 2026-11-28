package approvals

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

// ActionRecord keeps the draft and dispatch outcome beside its approval.
// Receipt identity is the approval ID. An unresolved consumed record must
// never be retried, including after a process restart.
type ActionRecord struct {
	Request Request
	Key     string
	Payload string
	Outcome string
}

const actionSchema = `CREATE TABLE IF NOT EXISTS approval_actions (
	request_key TEXT PRIMARY KEY,
	approval_id TEXT UNIQUE NOT NULL REFERENCES approvals(id),
	payload TEXT NOT NULL,
	outcome TEXT NOT NULL DEFAULT 'not_dispatched'
);`

// One SELECT gives approval state and outcome the same SQLite read snapshot.
const actionSelect = `SELECT ` + cols + `, request_key, payload, outcome
	FROM approvals JOIN approval_actions ON id = approval_id`

// CreateAction deduplicates retries by key, refusing reuse for a changed draft.
func (s *Store) CreateAction(ctx context.Context, key string, b Binding, payload, summary string, ttl time.Duration) (ActionRecord, error) {
	if err := b.validate(); err != nil {
		return ActionRecord{}, err
	}
	if key == "" || len(key) > 128 || ttl <= 0 || HashPayload([]byte(payload)) != b.PayloadHash {
		return ActionRecord{}, ErrMismatch
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ActionRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	err = tx.QueryRowContext(ctx, `SELECT approval_id FROM approval_actions WHERE request_key = ?`, key).Scan(&id)
	if err == nil {
		r, err := s.actionTx(ctx, tx, id)
		if err != nil {
			return ActionRecord{}, err
		}
		if r.Request.Binding != b || r.Payload != payload {
			return ActionRecord{}, ErrMismatch
		}
		return r, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ActionRecord{}, err
	}
	now := s.now().UTC()
	id = uuid.NewString()
	_, err = tx.ExecContext(ctx, `INSERT INTO approvals
		(id, actor, project, target, action, payload_hash, summary, state, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, b.Actor, b.Project, b.Target, b.Action,
		b.PayloadHash, summary, Requested, now.UnixNano(), now.Add(ttl).UnixNano())
	if err != nil {
		return ActionRecord{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO approval_actions (request_key, approval_id, payload) VALUES (?, ?, ?)`, key, id, payload); err != nil {
		return ActionRecord{}, err
	}
	r, err := s.actionTx(ctx, tx, id)
	if err != nil {
		return ActionRecord{}, err
	}
	return r, tx.Commit()
}

func (s *Store) actionTx(ctx context.Context, q execQuerier, id string) (ActionRecord, error) {
	return scanAction(q.QueryRowContext(ctx, actionSelect+` WHERE id = ?`, id), s.now().UTC())
}

type actionScanner struct {
	row scanner
	a   *ActionRecord
}

func (s actionScanner) Scan(dest ...any) error {
	return s.row.Scan(append(dest, &s.a.Key, &s.a.Payload, &s.a.Outcome)...)
}

func scanAction(row scanner, now time.Time) (ActionRecord, error) {
	var a ActionRecord
	r, err := scan(actionScanner{row: row, a: &a})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ActionRecord{}, ErrNotFound
		}
		return ActionRecord{}, err
	}
	if HashPayload([]byte(a.Payload)) != r.PayloadHash {
		return ActionRecord{}, ErrMalformed
	}
	switch a.Outcome {
	case "not_dispatched":
	case "delivered", "unknown", "failed_before_dispatch":
		if r.State != Consumed {
			return ActionRecord{}, ErrMalformed
		}
	default:
		return ActionRecord{}, ErrMalformed
	}
	if r.State == Consumed && a.Outcome == "not_dispatched" {
		a.Outcome = "unknown"
	}
	// Snapshot reads do not persist expiry. Decide, Consume and Get still
	// materialize it under their write guards before authorizing anything.
	if (r.State == Requested || r.State == Approved) && !r.ExpiresAt.After(now) {
		r.State = Expired
	}
	a.Request = r
	return a, nil
}

func (s *Store) Action(ctx context.Context, id string) (ActionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.actionTx(ctx, s.db, id)
}

func (s *Store) ProjectActions(ctx context.Context, project string) ([]ActionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, actionSelect+` WHERE project = ? ORDER BY created_at, id`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.now().UTC()
	out := make([]ActionRecord, 0)
	for rows.Next() {
		a, err := scanAction(rows, now)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// FinishAction records one terminal outcome. Errors from the captain are
// ambiguous: delivery may already have happened, so they are never retried.
func (s *Store) FinishAction(ctx context.Context, id, outcome string) error {
	if outcome != "delivered" && outcome != "unknown" && outcome != "failed_before_dispatch" {
		return ErrMalformed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx, `UPDATE approval_actions SET outcome = ? WHERE approval_id = ? AND outcome = 'not_dispatched' AND EXISTS (SELECT 1 FROM approvals WHERE id = ? AND state = ?)`, outcome, id, id, Consumed)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrNotPending
	}
	return nil
}
