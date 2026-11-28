package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// acpApprovalRequest anchors timeout_secs before starting a relay goroutine.
// Missing, fractional, nonpositive or overflowing timeouts are unknown.
func acpApprovalRequest(agent, sid string, raw json.RawMessage, now time.Time) (ApprovalRequest, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ApprovalRequest{}, fmt.Errorf("ACP approval deadline unavailable")
	}
	var p struct {
		ID, Tool, Summary string
		Timeout           int64
	}
	// Struct decoding accepts case variants that ZeroClaw and handleUpdate
	// ignore. Read only the exact wire keys, keeping the timeout an integer.
	for _, field := range []struct {
		key string
		dst any
	}{
		{"request_id", &p.ID},
		{"tool_name", &p.Tool},
		{"arguments_summary", &p.Summary},
		{"timeout_secs", &p.Timeout},
	} {
		if value, ok := fields[field.key]; ok {
			if err := json.Unmarshal(value, field.dst); err != nil {
				return ApprovalRequest{}, fmt.Errorf("ACP approval deadline unavailable")
			}
		}
	}
	if now.IsZero() || p.ID == "" || p.Tool == "" || p.Timeout <= 0 || p.Timeout > int64((1<<63-1)/time.Second) {
		return ApprovalRequest{}, fmt.Errorf("ACP approval deadline unavailable")
	}
	tool := strconv.QuoteToASCII(p.Tool)
	return ApprovalRequest{
		ID: p.ID, Agent: agent, Kind: ApprovalKindTool, Summary: "Run tool " + tool + ": " + acpApprovalSummaryText(p.Summary),
		Method: "session/approve", Target: sid + "/" + p.ID,
		Payload: append([]byte(nil), raw...), Raw: truncateApproval(codexApprovalDisplayText(string(raw)), ApprovalRawLimit),
		Deadline:     now.Add(time.Duration(p.Timeout) * time.Second),
		Options:      []string{ApprovalApprove, ApprovalApproveSession, ApprovalDeny},
		SessionScope: "Allow tool " + tool + " for the rest of this session (any arguments; allow_always).",
	}, nil
}

// ACP arguments are opaque runtime text. Make hidden characters and literal
// escapes distinguishable, and keep the action on one line so arguments cannot
// impersonate another approval. Only presentation changes, never the payload.
func acpApprovalSummaryText(s string) string {
	s = codexApprovalDisplayText(s)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return strings.ReplaceAll(s, "\t", `\t`)
}

func (t *acpTurn) requestApproval(ctx context.Context, raw json.RawMessage, receivedAt time.Time, id, tool, summary string) {
	// Queued notifications can still be drained after connection teardown.
	// They must never open a new approval for an abandoned runtime request.
	select {
	case <-t.c.quit:
		return
	case <-ctx.Done():
		return
	default:
	}
	approver := ApproverFrom(ctx)
	req, err := acpApprovalRequest(t.alias, t.info.SessionID, raw, receivedAt)
	if approver == nil || err != nil || !time.Now().Before(req.Deadline) {
		t.refuseApproval(ctx, id, tool, summary)
		return
	}
	sid := t.info.SessionID
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-t.c.quit:
			cancel()
		case <-ctx.Done():
		}
	}()
	go func() {
		defer cancel()
		decision := "reject"
		d, err := approver(ctx, req)
		// Stop owns session/cancel and the terminal usage drain. A cancelled
		// approval must not send a rejection or close that shared connection.
		if ctx.Err() != nil {
			return
		}
		if err == nil && time.Now().Before(req.Deadline) {
			switch d.Decision {
			case ApprovalApprove:
				decision = "allow_once"
			case ApprovalApproveSession:
				decision = "allow_always"
			}
		}
		callCtx, cancel := context.WithTimeout(ctx, acpCallTimeout)
		defer cancel()
		writeCtx := callCtx
		if decision != "reject" {
			until := req.Deadline
			if !d.ExpiresAt.IsZero() && d.ExpiresAt.Before(until) {
				until = d.ExpiresAt
			}
			var end context.CancelFunc
			writeCtx, end = context.WithDeadline(callCtx, until)
			defer end()
		}
		if _, err := t.c.callWithWriteContext(callCtx, writeCtx, "session/approve", map[string]any{
			"session_id": sid, "request_id": req.ID, "decision": decision,
		}); err != nil && ctx.Err() == nil {
			// A failed live-turn call may have sent some or all of the decision.
			// Close without replay. During Stop, the turn owns connection cleanup
			// after session/cancel and the daemon's terminal usage arrive.
			_ = t.c.Close()
		}
	}()
}
