package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/embedded"
)

func (a *EmbeddedAdapter) approveEmbeddedExec(ctx context.Context, req embedded.ExecApprovalRequest) (*embedded.ExecApproval, error) {
	approver := ApproverFrom(ctx)
	if approver == nil {
		return nil, errors.New("explicit exec approval required; no turn approver configured")
	}
	// This exact payload, including invocation identity, is hashed and consumed
	// by the existing server relay. Do not truncate or normalize the command.
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	// The card shows an ASCII rendering: any other character appears as
	// ⟨U+XXXX⟩, so look-alike, reordering or invisible text is visible.
	command, escaped := embedded.ApprovalDisplay(req.Command)
	cwd, escapedCWD := embedded.ApprovalDisplay(req.Workspace)
	summary := "Run sandboxed embedded command once"
	if lines := strings.Count(req.Command, "\n") + 1; lines > 1 {
		summary += fmt.Sprintf(" (%d lines)", lines)
	}
	if escaped+escapedCWD > 0 {
		summary += fmt.Sprintf("; WARNING: %d non-ASCII character(s) shown as ⟨U+XXXX⟩", escaped+escapedCWD)
	}
	decision, err := approver(ctx, ApprovalRequest{
		ID: req.ID, Target: req.ID, Agent: a.id, Method: "embedded/exec",
		Kind: ApprovalKindCommand, Summary: summary,
		Command: command, CWD: cwd, Payload: payload,
		Options: []string{ApprovalApprove, ApprovalDeny}, WaitsForDecision: true,
	})
	if err != nil {
		return nil, err
	}
	if decision.Decision != ApprovalApprove || ctx.Err() != nil || decision.ExpiresAt.IsZero() || !time.Now().Before(decision.ExpiresAt) {
		return nil, errors.New("exec approval denied, cancelled or expired")
	}
	return embedded.ApproveExec(req), nil
}
