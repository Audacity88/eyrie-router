package server

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/approvals"
)

var errApprovalAuthority = errors.New("approval requires local account confirmation")

// Header checks are CSRF guards, not decision authority. Only the native
// account-authentication result can authorize a UI decision. It is never
// issued by an HTTP endpoint or passed to an agent runtime.
func (s *approvalRelay) authorize(ctx context.Context, prompt approvalPrompt, decision string) error {
	return s.authorizeReason(ctx, approvalConfirmationReason(prompt, decision))
}

// Runtime and state decisions share one account-confirmation slot.
func (s *approvalRelay) authorizeReason(ctx context.Context, reason string) error {
	if s.confirm == nil {
		return errApprovalAuthority
	}
	select {
	case s.confirming <- struct{}{}:
	default:
		return errors.New("another account confirmation is in progress")
	}
	defer func() { <-s.confirming }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.confirm(ctx, reason); err != nil {
		return errApprovalAuthority
	}
	return ctx.Err()
}

func approvalConfirmationReason(p approvalPrompt, decision string) string {
	choice := "Deny"
	switch decision {
	case adapter.ApprovalApprove:
		choice = "Approve once"
		if p.Request.Kind == adapter.ApprovalKindPermissions {
			choice = "Approve for this turn"
		}
	case adapter.ApprovalApproveSession:
		choice = "Approve for this session"
	}
	// Quote the exact binding as ASCII so even default-ignorable characters
	// remain visible in the OS prompt. Replacing controls loses the distinction
	// between different runtime identities. This affects only presentation.
	quote := strconv.QuoteToASCII
	return fmt.Sprintf("Eyrie: %s. Project %s; agent %s; target %s; action %s. Request %s; payload SHA-256 %s.", choice, quote(p.binding.Project), quote(p.binding.Actor), quote(p.binding.Target), quote(p.binding.Action), p.Record.ID, p.binding.PayloadHash)
}

func stateApprovalConfirmationReason(r approvals.Request, approve bool) string {
	choice := "Deny"
	if approve {
		choice = "Approve"
	}
	quote := strconv.QuoteToASCII
	return fmt.Sprintf("Eyrie: %s state change. Project %s; agent %s; target %s; action %s. Summary %s. Request %s.", choice, quote(r.Project), quote(r.Actor), quote(r.Target), quote(r.Action), quote(r.Summary), quote(r.ID))
}
