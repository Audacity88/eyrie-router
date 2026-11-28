package approvals

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var ErrOptionNotOffered = errors.New("approvals: decision not offered")

// CreateNative records the offered vocabulary alongside the bound request.
// The payload itself stays with the live adapter, never in the audit summary.
func (s *Store) CreateNative(ctx context.Context, b Binding, summary string, ttl time.Duration, options []string) (Request, error) {
	return s.createNative(ctx, b, summary, ttl, time.Time{}, options)
}

// CreateNativeUntil caps expiry at an absolute deadline, including time spent
// waiting for the store's lock. A stale request cannot acquire a fresh window.
func (s *Store) CreateNativeUntil(ctx context.Context, b Binding, summary string, ttl time.Duration, deadline time.Time, options []string) (Request, error) {
	if deadline.IsZero() {
		return Request{}, ErrExpired
	}
	return s.createNative(ctx, b, summary, ttl, deadline, options)
}

func (s *Store) createNative(ctx context.Context, b Binding, summary string, ttl time.Duration, deadline time.Time, options []string) (Request, error) {
	if len(options) == 0 {
		return Request{}, ErrOptionNotOffered
	}
	for _, option := range options {
		if option != "approve" && option != "approve_session" && option != "deny" {
			return Request{}, ErrOptionNotOffered
		}
	}
	return s.create(ctx, b, summary, ttl, options, deadline, false)
}

// DecideNative is the sole native choice writer. Its transaction commits the
// UI audit fields and chosen option together, including deny and session scope.
func (s *Store) DecideNative(ctx context.Context, id, option, by string, via Via) (Request, error) {
	if via != ViaLocalUI {
		return Request{}, ErrUntrustedVia
	}
	if by == "" {
		return Request{}, ErrUntrustedVia
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Request{}, err
	}
	defer tx.Rollback()
	r, err := s.getTx(ctx, tx, id)
	if err != nil {
		return Request{}, err
	}
	if r.State == Expired {
		return Request{}, ErrExpired
	}
	if r.State != Requested {
		return Request{}, ErrNotPending
	}
	var raw string
	if err = tx.QueryRowContext(ctx, `SELECT options FROM approval_native WHERE id = ?`, id).Scan(&raw); err != nil {
		return Request{}, err
	}
	var options []string
	if json.Unmarshal([]byte(raw), &options) != nil {
		return Request{}, ErrMalformed
	}
	offered := false
	for _, o := range options {
		if o == option {
			offered = true
		}
	}
	if !offered {
		return Request{}, ErrOptionNotOffered
	}
	next := Approved
	if option == "deny" {
		next = Denied
	}
	now := s.now().UTC()
	res, err := tx.ExecContext(ctx, `UPDATE approvals SET state = ?, decided_by = ?, decided_via = ?, decided_at = ? WHERE id = ? AND state = ? AND expires_at > ?`, next, by, via, now.UnixNano(), id, Requested, now.UnixNano())
	if err != nil {
		return Request{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return Request{}, ErrNotPending
	}
	if _, err = tx.ExecContext(ctx, `UPDATE approval_native SET decision = ? WHERE id = ?`, option, id); err != nil {
		return Request{}, err
	}
	if err = tx.Commit(); err != nil {
		return Request{}, err
	}
	return s.getLocked(ctx, id)
}

// Cancel withdraws an outstanding request, including an approval which has
// not yet been consumed. Cancellation can never turn a denial into approval.
func (s *Store) Cancel(ctx context.Context, id string, b Binding) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE approvals SET state = ? WHERE id = ? AND state IN (?, ?) AND actor = ? AND project = ? AND target = ? AND action = ? AND payload_hash = ?`, Expired, id, Requested, Approved, b.Actor, b.Project, b.Target, b.Action, b.PayloadHash)
	return err
}
