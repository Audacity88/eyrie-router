package adapter

import (
	"context"
	"fmt"
	"time"
	"unicode/utf8"
)

// Approval relay. An agent runtime (Codex app-server, ZeroClaw ACP) can ask
// before it runs a command, writes files, or widens its sandbox. Adapters
// pass each such request to the Approver carried in the turn's context and
// answer the runtime with its decision, in the runtime's own vocabulary.
// No Approver in the context means the request is declined, as before, so
// callers that never install one (agent chat panel, command room, briefing)
// see no change.

// Approval kinds.
const (
	ApprovalKindCommand     = "command"
	ApprovalKindFileChange  = "file_change"
	ApprovalKindPermissions = "permissions"
	ApprovalKindTool        = "tool"
)

// Approval decisions. ApprovalApproveSession is offered only when the
// runtime has its own session-scoped acceptance (Codex acceptForSession,
// ZeroClaw allow_always); Eyrie keeps no "always" rules of its own.
const (
	ApprovalApprove        = "approve"
	ApprovalApproveSession = "approve_session"
	ApprovalDeny           = "deny"
)

// ApprovalRequest is one agent request for Dan's decision.
type ApprovalRequest struct {
	Method  string `json:"-"`
	Target  string `json:"-"`
	Payload []byte `json:"-"` // exact, untruncated wire request and item context for binding

	// ID is the runtime's id for the request (Codex itemId/approvalId or
	// callId, ZeroClaw request_id). Eyrie's own approval id is separate.
	ID      string `json:"id"`
	Agent   string `json:"agent"`
	Project string `json:"project,omitempty"` // filled by the approver
	Kind    string `json:"kind"`              // ApprovalKind*
	Summary string `json:"summary"`
	Command string `json:"command,omitempty"`
	CWD     string `json:"cwd,omitempty"`
	// Reason is the agent's own stated reason, when the runtime sends one.
	Reason string `json:"reason,omitempty"`
	// Diff is the proposed change, cut to ApprovalDiffLimit bytes with a
	// "[truncated: N more bytes]" line. Files lists the paths touched (at
	// most ApprovalFileLimit, then "… N more").
	Diff  string   `json:"diff,omitempty"`
	Files []string `json:"files,omitempty"`
	// Options are the decisions this request accepts (ApprovalApprove,
	// ApprovalApproveSession, ApprovalDeny), from what the runtime offers.
	Options []string `json:"options"`
	// SessionScope says what ApprovalApproveSession covers, in the
	// runtime's terms, for the card. Empty when it is not offered.
	SessionScope string `json:"session_scope,omitempty"`
	// Deadline is anchored when the adapter receives the runtime request,
	// never when the relay starts waiting. Zero means unknown unless the
	// adapter has verified that the runtime waits for a decision.
	Deadline         time.Time `json:"-"`
	WaitsForDecision bool      `json:"-"`
	// Raw is the request's params as sent, cut to ApprovalRawLimit bytes.
	Raw string `json:"raw,omitempty"`
}

// ApprovalDecision is the answer. Decision is one of the request's Options.
type ApprovalDecision struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
	// ExpiresAt carries the consumed grant's local deadline to the writer.
	ExpiresAt time.Time `json:"-"`
}

// Approver asks for a decision and blocks until there is one. An error
// (context ended, no decision possible) is treated as deny.
type Approver func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)

// Limits for what an ApprovalRequest carries.
const (
	ApprovalDiffLimit = 16 * 1024
	ApprovalRawLimit  = 4 * 1024
	ApprovalFileLimit = 50
)

type approverKey struct{}

// WithApprover returns ctx carrying a.
func WithApprover(ctx context.Context, a Approver) context.Context {
	return context.WithValue(ctx, approverKey{}, a)
}

// ApproverFrom returns the Approver in ctx, or nil.
func ApproverFrom(ctx context.Context) Approver {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(approverKey{}).(Approver)
	return a
}

// truncateApproval cuts s to limit bytes (on a rune boundary) and says how
// much was cut.
func truncateApproval(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n[truncated: %d more bytes]", len(s)-cut)
}

// capFiles keeps at most ApprovalFileLimit paths and notes the rest.
func capFiles(files []string) []string {
	if len(files) <= ApprovalFileLimit {
		return files
	}
	out := append([]string{}, files[:ApprovalFileLimit]...)
	return append(out, fmt.Sprintf("… %d more", len(files)-ApprovalFileLimit))
}
