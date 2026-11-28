package projectstate

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

// IsPendingStateApproval excludes native prompts even when their action and
// target imitate a state request. The caller separately scopes Project/Actor.
func IsPendingStateApproval(ctx context.Context, store *approvals.Store, record approvals.Request) (bool, error) {
	if record.State != approvals.Requested || !strings.HasPrefix(record.Target, "projectstate:") ||
		(record.Action != "projectstate.set_owners" && record.Action != "projectstate.mark_decided") {
		return false, nil
	}
	// The approvals API does not expose native options. An empty native choice
	// is rejected for every CreateNative request and cannot write a decision.
	// A plain request has no native row and returns sql.ErrNoRows instead.
	// DecideNative rolls its transaction back in both cases, including any
	// tentative expiry updates. Do not replace the empty choice with a valid
	// native option: that would turn this classification probe into a decision.
	_, err := callApproval(ctx, func(ctx context.Context) (approvals.Request, error) {
		return store.DecideNative(ctx, record.ID, "", OperatorDecider, approvals.ViaLocalUI)
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return true, nil
	case errors.Is(err, approvals.ErrOptionNotOffered), errors.Is(err, approvals.ErrNotPending), errors.Is(err, approvals.ErrExpired), errors.Is(err, approvals.ErrNotFound):
		return false, nil
	case err == nil:
		return false, approvals.ErrMalformed
	default:
		return false, err
	}
}
