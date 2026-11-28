package mailbox

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

// AttemptReceipt identifies one runtime call independently of the stable request ID.
type AttemptReceipt struct {
	AttemptID   string    `json:"attempt_id"`
	State       string    `json:"state"`
	StartedAt   time.Time `json:"started_at"`
	DeliveredAt time.Time `json:"delivered_at"`
	HandledAt   time.Time `json:"handled_at"`
}

// Receipt omits private message content and runtime errors.
type Receipt struct {
	RequestID     string           `json:"request_id"`
	Agent         string           `json:"agent"`
	AttemptID     string           `json:"attempt_id"`
	DeliveredAt   time.Time        `json:"delivered_at"`
	HandledAt     time.Time        `json:"handled_at"`
	Truncated     bool             `json:"truncated"`
	State         State            `json:"state"`
	QueuedAt      time.Time        `json:"queued_at"`
	NextAttemptAt time.Time        `json:"next_attempt_at"`
	LastError     string           `json:"last_error"`
	Attempts      []AttemptReceipt `json:"attempts"`
}

// LatestReceipt reads only receipt metadata. Unresolved work takes precedence
// over history, so a newer queued message cannot hide an uncertain attempt.
func (s *Store) LatestReceipt(ctx context.Context, agent string) (*Receipt, error) {
	var r Receipt
	var queued, delivered, handled int64
	err := s.db.QueryRowContext(ctx, `SELECT m.id, m.agent, m.lease_token, m.state,
		m.created_at, m.delivered_at, COALESCE(a.handled_at, 0)
		FROM messages m LEFT JOIN delivery_attempts a ON a.attempt_id = m.lease_token
		WHERE m.agent = ? ORDER BY CASE WHEN m.state IN (?, ?, ?, ?) THEN 0 ELSE 1 END,
		m.created_at DESC, m.id DESC LIMIT 1`, agent, Leased, Dispatching, Unknown, Delivered).
		Scan(&r.RequestID, &r.Agent, &r.AttemptID, &r.State, &queued, &delivered, &handled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.QueuedAt, r.DeliveredAt, r.HandledAt = fromNanos(queued), fromNanos(delivered), fromNanos(handled)
	return &r, nil
}

// ClaimDelivery claims only queued work. Any unresolved attempt for this target
// blocks dispatch, even after its lease expires. The attempt is saved before launch.
func (s *Store) ClaimDelivery(ctx context.Context, agent, owner string, lease time.Duration) (Message, error) {
	if agent == "" || owner == "" || lease <= 0 {
		return Message{}, errors.New("mailbox: agent, owner and a positive lease are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.opts.Now().UTC()
	var id string
	err = tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE agent = ? AND state = ? AND next_attempt_at <= ?
		AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.agent = ? AND (m.state IN (?, ?, ?)
		OR (m.state = ? AND EXISTS (SELECT 1 FROM delivery_attempts a WHERE a.attempt_id = m.lease_token AND a.state = ?))))
		ORDER BY created_at, id LIMIT 1`, agent, Queued, now.UnixNano(), agent, Leased, Dispatching, Unknown, Delivered, Delivered).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, ErrNotFound
	}
	if err != nil {
		return Message{}, err
	}
	token := uuid.NewString()
	if _, err = tx.ExecContext(ctx, `UPDATE messages SET state = ?, attempts = attempts + 1,
		lease_owner = ?, lease_token = ?, lease_until = ?, delivered_at = 0, delivered_token = '', last_error = '' WHERE id = ?`,
		Dispatching, owner, token, now.Add(lease).UnixNano(), id); err != nil {
		return Message{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO delivery_attempts (attempt_id, message_id, state, started_at) VALUES (?, ?, ?, ?)`,
		token, id, Dispatching, now.UnixNano()); err != nil {
		return Message{}, err
	}
	m, err := s.get(ctx, tx, id)
	if err != nil {
		return Message{}, err
	}
	return m, tx.Commit()
}

// RecordDelivery applies attempt-specific evidence. Only confirmed failure may
// requeue; missing evidence is Unknown. "deferred" means refusal before launch.
func (s *Store) RecordDelivery(ctx context.Context, id, token, outcome string) (Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m, err := s.get(ctx, tx, id)
	if err != nil {
		return Message{}, err
	}
	if token == "" || m.LeaseToken != token {
		return Message{}, ErrNotLeaseHolder
	}
	var previous string
	err = tx.QueryRowContext(ctx, `SELECT state FROM delivery_attempts WHERE attempt_id = ? AND message_id = ?`, token, id).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Message{}, err
	}
	if err == nil && previous == outcome {
		// Rotate bounded reconciliation passes even when evidence is unchanged.
		if _, err := tx.ExecContext(ctx, `UPDATE delivery_attempts SET checked_at = ? WHERE attempt_id = ?`, s.opts.Now().UTC().UnixNano(), token); err != nil {
			return Message{}, err
		}
		return m, tx.Commit()
	}
	if m.State != Dispatching && m.State != Leased && m.State != Delivered && m.State != Unknown {
		return Message{}, ErrNotLeaseHolder
	}
	// A legacy lease also needs reconciliation, but carries no acceptance proof.
	if errors.Is(err, sql.ErrNoRows) {
		if m.State != Leased {
			return Message{}, ErrNotLeaseHolder
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO delivery_attempts (attempt_id, message_id, state, started_at) VALUES (?, ?, ?, ?)`,
			token, id, Dispatching, m.CreatedAt.UnixNano()); err != nil {
			return Message{}, err
		}
	}
	now := s.opts.Now().UTC()
	state, next, reason, attempts := State(outcome), m.NextAttemptAt, "", m.Attempts
	var delivered, handled int64
	switch outcome {
	case string(Delivered):
		delivered = now.UnixNano()
	case string(Handled):
		delivered, handled = now.UnixNano(), now.UnixNano()
	case string(Unknown):
		reason = "runtime outcome unknown"
	case "failed":
		state, reason = Queued, "dispatch failed"
		if attempts >= s.opts.MaxAttempts {
			state = Dead
		} else {
			delay := s.opts.Backoff(attempts)
			if delay < 0 {
				delay = 0
			}
			if delay > 30*time.Minute {
				delay = 30 * time.Minute
			}
			next = now.Add(delay)
		}
	case "deferred":
		state, attempts = Queued, attempts-1
	default:
		return Message{}, errors.New("mailbox: invalid delivery outcome")
	}
	if _, err = tx.ExecContext(ctx, `UPDATE delivery_attempts SET state = ?,
		delivered_at = CASE WHEN delivered_at = 0 THEN ? ELSE delivered_at END,
		handled_at = CASE WHEN handled_at = 0 THEN ? ELSE handled_at END, checked_at = ? WHERE attempt_id = ?`, outcome, delivered, handled, now.UnixNano(), token); err != nil {
		return Message{}, err
	}
	if delivered == 0 {
		delivered = m.DeliveredAt.UnixNano()
		if m.DeliveredAt.IsZero() {
			delivered = 0
		}
	} else if !m.DeliveredAt.IsZero() {
		delivered = m.DeliveredAt.UnixNano()
	}
	if _, err = tx.ExecContext(ctx, `UPDATE messages SET state = ?, attempts = ?, next_attempt_at = ?,
		delivered_at = ?, last_error = ? WHERE id = ? AND lease_token = ?`,
		state, attempts, next.UnixNano(), delivered, reason, id, token); err != nil {
		return Message{}, err
	}
	m, err = s.get(ctx, tx, id)
	if err != nil {
		return Message{}, err
	}
	return m, tx.Commit()
}

// ReconciliationCandidates is bounded and restricted to one exact target.
func (s *Store) ReconciliationCandidates(ctx context.Context, agent string, limit int) ([]Message, error) {
	if limit < 1 || limit > 16 {
		limit = 16
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+cols+` FROM messages WHERE agent = ? AND (state IN (?, ?, ?)
		OR (state = ? AND EXISTS (SELECT 1 FROM delivery_attempts a WHERE a.attempt_id = messages.lease_token AND a.state = ?)))
		ORDER BY COALESCE((SELECT checked_at FROM delivery_attempts a WHERE a.attempt_id = messages.lease_token), 0), created_at, id LIMIT ?`, agent, Leased, Dispatching, Unknown, Delivered, Delivered, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) DeliveryReceipt(ctx context.Context, id string) (Receipt, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Receipt{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m, err := s.get(ctx, tx, id)
	if err != nil {
		return Receipt{}, err
	}
	r := Receipt{RequestID: m.ID, Agent: m.Agent, AttemptID: m.LeaseToken, State: m.State, QueuedAt: m.CreatedAt, DeliveredAt: m.DeliveredAt,
		NextAttemptAt: m.NextAttemptAt, Attempts: []AttemptReceipt{}}
	if m.State == Unknown {
		r.LastError = "runtime outcome unknown"
	}
	if m.State == Dead || (m.State == Queued && m.Attempts > 0) {
		r.LastError = "dispatch failed"
	}
	rows, err := tx.QueryContext(ctx, `SELECT attempt_id, state, started_at, delivered_at, handled_at
		FROM delivery_attempts WHERE message_id = ? ORDER BY started_at DESC, rowid DESC LIMIT 129`, id)
	if err != nil {
		return Receipt{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var a AttemptReceipt
		var started, delivered, handled int64
		if err := rows.Scan(&a.AttemptID, &a.State, &started, &delivered, &handled); err != nil {
			return Receipt{}, err
		}
		a.StartedAt, a.DeliveredAt, a.HandledAt = fromNanos(started), fromNanos(delivered), fromNanos(handled)
		r.Attempts = append(r.Attempts, a)
		if a.AttemptID == m.LeaseToken {
			r.HandledAt = a.HandledAt
		}
	}
	if len(r.Attempts) > 128 {
		r.Attempts, r.Truncated = r.Attempts[:128], true
	}
	if err := rows.Err(); err != nil {
		return Receipt{}, err
	}
	if err := rows.Close(); err != nil {
		return Receipt{}, err
	}
	return r, tx.Commit()
}
