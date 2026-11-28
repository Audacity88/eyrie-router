package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"time"
)

// turnComplete is the daemon's terminal session/update for a turn.
type acpTurnComplete struct {
	Outcome      string `json:"outcome"` // completed | cancelled | failed
	Content      string `json:"content"`
	Model        string `json:"model"`
	MessageCount *int   `json:"message_count"`
	// Usage is the turn's totals, added by zeroclaw-labs/zeroclaw#11132
	// (same fields as the gateway done frame). Absent on daemons without
	// it (a318c5c8) and on turns that never reached a model call.
	Usage *acpTurnUsage `json:"usage"`
}

type acpTurnUsage struct {
	InputTokens  *int64   `json:"input_tokens"`
	OutputTokens *int64   `json:"output_tokens"`
	CostUSD      *float64 `json:"cost_usd"`
}

// apply copies the reported totals onto an event (done, or the error event
// of a cancelled or failed turn). Missing fields stay unset; nothing is
// filled in as 0.
func (u *acpTurnUsage) apply(ev *ChatEvent) {
	if u == nil {
		return
	}
	if u.InputTokens != nil {
		ev.InputTokens = int(*u.InputTokens)
	}
	if u.OutputTokens != nil {
		ev.OutputTokens = int(*u.OutputTokens)
	}
	if u.CostUSD != nil {
		ev.CostUSD = *u.CostUSD
	}
}

// logAttrs returns slog attributes for the fields the daemon reported.
func (u *acpTurnUsage) logAttrs() []any {
	if u == nil {
		return []any{"usage", "not reported"}
	}
	var a []any
	if u.InputTokens != nil {
		a = append(a, "input_tokens", *u.InputTokens)
	}
	if u.OutputTokens != nil {
		a = append(a, "output_tokens", *u.OutputTokens)
	}
	if u.CostUSD != nil {
		a = append(a, "cost_usd", *u.CostUSD)
	}
	return a
}

// loop reads the turn's frames until it ends. Approve and elicitation calls
// run in goroutines. If chat output stalls, the bounded connection queue
// closes the socket on overflow and unblocks the turn.
func (t *acpTurn) loop(ctx context.Context, respCh chan *acpFrame) {
	var complete *acpTurnComplete
	promptAcked := false
	var grace <-chan time.Time

	for {
		select {
		case f, ok := <-t.c.incoming:
			if !ok {
				if complete != nil {
					t.finish(complete)
					return
				}
				t.fail("connection to daemon closed mid-turn (session %s)", strconv.QuoteToASCII(t.info.SessionID))
				return
			}
			if f.isRequest() {
				t.refuseServerRequest(f)
				continue
			}
			if f.Method != "session/update" {
				slog.Debug("zeroclaw acp: ignoring notification", "method", f.Method)
				continue
			}
			if tc := t.handleUpdate(ctx, f.Params, f.receivedAt); tc != nil {
				complete = tc
				if t.execution != nil {
					t.finish(complete)
					return
				}
				if promptAcked {
					t.finish(complete)
					return
				}
				grace = time.After(acpFinishGrace)
			}

		case resp, ok := <-respCh:
			respCh = nil
			if !ok {
				if complete != nil {
					t.finish(complete)
					return
				}
				t.fail("connection to daemon closed before the turn ended (session %s)", strconv.QuoteToASCII(t.info.SessionID))
				return
			}
			if resp.Error != nil {
				t.promptError(resp.Error)
				return
			}
			promptAcked = true
			t.reportDispatch()
			if complete != nil {
				t.finish(complete)
				return
			}
			if t.execution == nil {
				grace = time.After(acpFinishGrace)
			}

		case <-grace:
			if complete == nil {
				// Response {} without turn_complete: legacy shape. Finish
				// with what streamed.
				slog.Warn("zeroclaw acp: prompt answered without turn_complete", "session_id", t.info.SessionID)
				if t.execution != nil {
					t.execution.complete(nil)
					return
				}
				complete = &acpTurnComplete{Outcome: "completed"}
			}
			t.finish(complete)
			return

		case <-ctx.Done():
			t.cancel(ctx)
			return
		}
	}
}

func (t *acpTurn) promptError(e *acpRPCError) {
	if t.execution != nil {
		if e.Code == acpErrSessionBusy || e.Code == acpErrSessionNotFound {
			t.execution.complete(&acpTurnComplete{Outcome: "failed"})
		} else {
			t.execution.complete(nil)
		}
		return
	}
	fail := t.fail
	message := strconv.QuoteToASCII(e.Message)
	sid := strconv.QuoteToASCII(t.info.SessionID)
	if !t.dispatchReported && (e.Code == acpErrSessionBusy || e.Code == acpErrSessionNotFound) {
		// These responses explicitly reject the prompt. A write succeeding
		// alone did not prove admission, and the caller may still retry.
		fail = t.failBeforeDispatch
	}
	switch e.Code {
	case acpErrSessionBusy:
		if !t.dispatchReported {
			t.promptSent = false // explicit refusal, no turn was accepted
		}
		delivery := "Message not delivered"
		if t.dispatchReported {
			delivery = "Delivery was already confirmed"
		}
		fail("session busy: ZeroCode session %s is running another turn; the daemon refused this prompt (%s). %s", sid, message, delivery)
	case acpErrSessionNotFound:
		if !t.dispatchReported {
			t.promptSent = false // no session could accept this prompt
		}
		fail("session %s not found when prompting (%s)", sid, message)
	default:
		t.fail("session/prompt %s: %s (code %d)", sid, message, e.Code)
	}
}

// handleUpdate maps one session/update to ChatEvents. It returns the
// terminal payload for turn_complete, nil otherwise.
func (t *acpTurn) handleUpdate(ctx context.Context, raw json.RawMessage, receivedAt time.Time) *acpTurnComplete {
	if t.execution != nil {
		return t.execution.update(raw)
	}
	var u map[string]any
	if json.Unmarshal(raw, &u) != nil {
		return nil
	}
	if sid, _ := u["session_id"].(string); sid != "" && sid != t.info.SessionID {
		return nil
	}
	str := func(k string) string { s, _ := u[k].(string); return s }
	switch str("type") {
	case "agent_message_chunk", "agent_thought_chunk", "tool_call", "tool_result", "approval_request", "context_usage", "plan", "turn_complete":
		t.reportDispatch()
	}

	switch str("type") {
	case "agent_message_chunk":
		text := str("text")
		t.text.WriteString(text)
		t.emit(ChatEvent{Type: "delta", Content: text})

	case "agent_thought_chunk":
		// ChatEvent has no thinking type; the ws path does not forward
		// thinking either.

	case "tool_call":
		id, name := str("tool_call_id"), str("name")
		args, ok := u["raw_input"].(map[string]any)
		if !ok && u["raw_input"] != nil {
			args = map[string]any{"input": u["raw_input"]}
		}
		t.toolCalls = append(t.toolCalls, ChatPart{Type: "tool_call", ID: id, Name: name, Args: args})
		t.emit(ChatEvent{Type: "tool_start", Tool: name, ToolID: id, Args: args})

	case "tool_result":
		id, name, out := str("tool_call_id"), str("name"), str("raw_output")
		for i := range t.toolCalls {
			if t.toolCalls[i].ID == id {
				t.toolCalls[i].Output = out
				break
			}
		}
		// The daemon's wire form carries no success flag; Success stays nil.
		t.emit(ChatEvent{Type: "tool_result", Tool: name, ToolID: id, Output: out})

	case "approval_request":
		t.requestApproval(ctx, raw, receivedAt, str("request_id"), str("tool_name"), str("arguments_summary"))

	case "context_usage":
		// input_tokens here is the turn's cumulative context size, not
		// billed usage; cost is not on the wire. Kept out of done.
		slog.Debug("zeroclaw acp context usage", "session_id", t.info.SessionID, "input_tokens", u["input_tokens"], "max_context_tokens", u["max_context_tokens"])

	case "plan":
		slog.Debug("zeroclaw acp plan update", "session_id", t.info.SessionID)

	case "history_trimmed":
		slog.Info("zeroclaw acp history trimmed", "session_id", t.info.SessionID,
			"dropped_messages", u["dropped_messages"], "kept_turns", u["kept_turns"], "reason", u["reason"])

	case "turn_complete":
		var tc acpTurnComplete
		_ = json.Unmarshal(raw, &tc)
		return &tc

	default:
		slog.Debug("zeroclaw acp: unknown session/update type", "type", str("type"))
	}
	return nil
}

// refuseApproval rejects requests without a live approver or a known deadline.
func (t *acpTurn) refuseApproval(turnCtx context.Context, requestID, tool, summary string) {
	if turnCtx.Err() != nil {
		return
	}
	sid := t.info.SessionID
	go func() {
		ctx, cancel := context.WithTimeout(turnCtx, acpCallTimeout)
		defer cancel()
		_, err := t.c.call(ctx, "session/approve", map[string]any{
			"session_id": sid, "request_id": requestID, "decision": "reject",
		})
		slog.Warn("zeroclaw acp: refused approval_request", "session_id", sid, "tool", tool, "request_id", requestID, "approve_call_error", err)
		if err != nil && turnCtx.Err() == nil {
			// Stop owns the connection while collecting cancellation receipts.
			_ = t.c.Close()
		}
	}()
	t.fail("refused approval_request for tool %s (%s): approval unavailable, sent reject", strconv.QuoteToASCII(tool), acpApprovalSummaryText(summary))
}

// refuseServerRequest declines a daemon-initiated request. elicitation/create
// gets a protocol-level decline; anything else gets method-not-found.
func (t *acpTurn) refuseServerRequest(f *acpFrame) {
	id := f.ID
	// Daemon text must stay visible and on one line in both diagnostics.
	method := strconv.QuoteToASCII(f.Method)
	// Both chat and execution must answer the request. A daemon waiting on
	// this reply may otherwise never send the terminal cancellation evidence.
	go func() {
		if f.Method == "elicitation/create" {
			_ = t.c.reply(id, map[string]any{"action": "decline"}, nil)
			return
		}
		_ = t.c.reply(id, nil, &acpRPCError{Code: acpErrMethodNotFound, Message: "Eyrie does not handle " + method})
	}()
	if t.execution != nil {
		t.execution.rejectUpdate()
		return
	}
	var p struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(f.Params, &p)
	if f.Method == "elicitation/create" {
		t.fail("declined elicitation/create (%s): Eyrie has no answer inbox yet", strconv.QuoteToASCII(p.Message))
		return
	}
	t.fail("refused daemon request %s: not supported by Eyrie", method)
}

// finish emits done (or error for failed/cancelled outcomes) and records the
// assistant message in Eyrie's enriched store, as the ws path does.
func (t *acpTurn) finish(tc *acpTurnComplete) {
	if t.execution != nil {
		t.execution.complete(tc)
		return
	}
	if tc.MessageCount != nil {
		t.info.MessageCountDone = *tc.MessageCount
	}
	t.observe()
	content := tc.Content
	if content == "" {
		content = t.text.String()
	}
	if tc.Outcome != "completed" {
		// Billed even though it did not complete; keep it in the log too,
		// since most consumers read usage only from done.
		slog.Info("zeroclaw acp turn ended without completing", append([]any{
			"session_id", t.info.SessionID, "outcome", tc.Outcome}, tc.Usage.logAttrs()...)...)
	}
	switch tc.Outcome {
	case "failed":
		t.failUsage(tc.Usage, "turn failed in session %s: %s", strconv.QuoteToASCII(t.info.SessionID), strconv.QuoteToASCII(content))
		return
	case "cancelled":
		t.failUsage(tc.Usage, "turn cancelled in session %s (cancelled outside Eyrie, e.g. from ZeroCode)", strconv.QuoteToASCII(t.info.SessionID))
		return
	}
	msg := ChatMessage{Timestamp: time.Now(), Role: "assistant", Content: content}
	if len(t.toolCalls) > 0 {
		parts := append([]ChatPart{}, t.toolCalls...)
		if content != "" {
			parts = append(parts, ChatPart{Type: "text", Text: content})
		}
		msg.Parts = parts
	}
	t.z.saveEnrichedMessage(t.sessionKey, &msg)
	acpContextDelivered(t.z.id, t.key, t.info.Generation)
	// Usage only when the daemon reports turn totals (#11132); older daemons
	// send none, and context_usage is context size, not billing.
	ev := ChatEvent{Type: "done", Content: content}
	tc.Usage.apply(&ev)
	t.emit(ev)
}

// cancel sends session/cancel on this connection (which owns the session)
// and waits briefly for the daemon's cancelled turn_complete. Its usage, if
// any, goes on the error event (review N9): a turn Eyrie cancels is still
// billed for what ran.
func (t *acpTurn) cancel(turnCtx context.Context) {
	cause := turnCtx.Err()
	if t.execution != nil {
		t.execution.cancelTurn()
		return
	}
	ctx, done := context.WithTimeout(context.Background(), acpCallTimeout)
	defer done()
	res, err := t.c.call(ctx, "session/cancel", map[string]any{"session_id": t.info.SessionID})
	var r struct {
		Cancelled bool `json:"cancelled"`
	}
	if err == nil {
		_ = json.Unmarshal(res, &r)
	}
	confirmed := err == nil && r.Cancelled

	sawComplete := false
	var usage *acpTurnUsage
	wait := time.After(acpFinishGrace)
waitLoop:
	for {
		select {
		case f, ok := <-t.c.incoming:
			if !ok {
				break waitLoop
			}
			if f.isRequest() {
				t.refuseServerRequest(f)
				continue
			}
			if f.Method == "session/update" {
				// Keep the cancelled turn context while draining updates. Queued
				// approvals must not send decisions or interfere with cleanup.
				if tc := t.handleUpdate(turnCtx, f.Params, f.receivedAt); tc != nil {
					sawComplete = true
					usage = tc.Usage
					if tc.MessageCount != nil {
						t.info.MessageCountDone = *tc.MessageCount
					}
					break waitLoop
				}
			}
		case <-wait:
			break waitLoop
		}
	}
	t.info.CancelConfirmed = &confirmed
	t.observe()
	slog.Info("zeroclaw acp turn cancelled", append([]any{"session_id", t.info.SessionID, "cause", cause,
		"cancel_confirmed", confirmed, "cancel_error", err, "turn_complete_seen", sawComplete},
		usage.logAttrs()...)...)
	ev := ChatEvent{Type: "error", Error: fmt.Sprintf("zeroclaw acp: turn cancelled (%v); daemon confirmed=%t", cause, confirmed)}
	usage.apply(&ev)
	// The caller may be gone; try once without blocking.
	select {
	case t.ch <- ev:
	default:
	}
}
