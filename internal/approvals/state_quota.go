package approvals

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// StateApprovalProjectLimit bounds the accepted inbox backlog across all
// requesters in a project to the dashboard's 50-record state inbox capacity.
const StateApprovalProjectLimit = 50

var ErrStateQuota = errors.New("approvals: pending state approval quota exceeded")

// CreateState records a state request with at most five pending requests per
// requester and StateApprovalProjectLimit per project, across both actions.
// The immediate transaction locks quota checks and insertion together, even
// when other Store handles or processes write to the same approvals database.
// Create remains unbounded for other trusted callers.
func (s *Store) CreateState(ctx context.Context, b Binding, summary string, ttl time.Duration) (Request, error) {
	if b.Project == "" || !strings.HasPrefix(b.Target, "projectstate:") ||
		(b.Action != "projectstate.set_owners" && b.Action != "projectstate.mark_decided") {
		return Request{}, ErrMalformed
	}
	return s.create(ctx, b, summary, ttl, nil, time.Time{}, true)
}

func checkStateQuota(ctx context.Context, tx *sql.Tx, b Binding, now time.Time) error {
	var project, requester int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(CASE WHEN actor = ? THEN 1 ELSE 0 END), 0)
		FROM approvals a WHERE project = ? AND state = ? AND expires_at > ?
		AND substr(target, 1, 13) = 'projectstate:'
		AND action IN ('projectstate.set_owners', 'projectstate.mark_decided')
		AND NOT EXISTS (SELECT 1 FROM approval_native n WHERE n.id = a.id)`,
		b.Actor, b.Project, Requested, now.UnixNano()).Scan(&project, &requester)
	if err != nil {
		return err
	}
	if requester >= 5 || project >= StateApprovalProjectLimit {
		return ErrStateQuota
	}
	return nil
}
