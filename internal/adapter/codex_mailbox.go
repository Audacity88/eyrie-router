package adapter

import (
	"context"
	"encoding/json"
	"errors"
)

// ErrMailboxNotAccepted confirms that turn/start was not sent or was rejected before execution.
var ErrMailboxNotAccepted = errors.New("codex: mailbox turn was not accepted")

func codexTurnStartRejected(err error) bool {
	var rejection *codexRPCError
	if !errors.As(err, &rejection) {
		return false
	}
	// Protocol validation failures prove non-acceptance. Internal and custom
	// server errors may follow side effects, so their acceptance remains unknown.
	switch rejection.Code {
	case -32700, -32600, -32601, -32602:
		return true
	default:
		return false
	}
}

type codexMailboxKey struct{ agent, attempt string }

// Bounded process-local evidence covers ingress restarts and lost stream
// notifications. After a process restart, absent evidence stays unknown.
var codexMailboxOutcomes = map[codexMailboxKey]string{}
var codexMailboxOrder []codexMailboxKey

func (a *CodexAdapter) StreamMailboxAttempt(ctx context.Context, message, sessionKey, attemptID string) (<-chan ChatEvent, error) {
	if attemptID == "" {
		return nil, ErrMailboxNotAccepted
	}
	return a.streamMessage(ctx, message, "", sessionKey, true, attemptID)
}

// MailboxAttemptStatus consults exact-attempt runtime evidence only. It never
// starts a process or infers completion from an idle agent or a missing run.
func (a *CodexAdapter) MailboxAttemptStatus(ctx context.Context, attemptID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "unknown", err
	}
	codexRunsMu.Lock()
	defer codexRunsMu.Unlock()
	for k, run := range codexRuns {
		if k.agent == a.id && run.mailboxAttempt == attemptID && attemptID != "" {
			run.mu.Lock()
			defer run.mu.Unlock()
			if run.turnID != "" {
				return "live", nil
			}
			return "unknown", nil
		}
	}
	if state := codexMailboxOutcomes[codexMailboxKey{a.id, attemptID}]; state != "" {
		return state, nil
	}
	return "unknown", nil
}

func (r *codexRun) setMailboxOutcome(state string) {
	r.mu.Lock()
	r.mailboxOutcome = state
	r.mu.Unlock()
}

func recordCodexMailboxOutcomeLocked(agent string, run *codexRun) {
	if run.mailboxAttempt == "" {
		return
	}
	run.mu.Lock()
	state := run.mailboxOutcome
	run.mu.Unlock()
	if state == "" {
		state = "unknown"
	}
	k := codexMailboxKey{agent, run.mailboxAttempt}
	if _, exists := codexMailboxOutcomes[k]; !exists {
		codexMailboxOrder = append(codexMailboxOrder, k)
	}
	codexMailboxOutcomes[k] = state
	if len(codexMailboxOrder) > 128 {
		delete(codexMailboxOutcomes, codexMailboxOrder[0])
		codexMailboxOrder = codexMailboxOrder[1:]
	}
}

// Unexpected or malformed terminal status is not confirmed failure.
func codexMailboxFailureOutcome(params json.RawMessage) string {
	var payload struct {
		Turn struct {
			Status string `json:"status"`
		} `json:"turn"`
		Status string `json:"status"`
	}
	if json.Unmarshal(params, &payload) != nil {
		return "unknown"
	}
	status := payload.Turn.Status
	if status == "" {
		status = payload.Status
	}
	if codexTurnStatusIsFailure(status) {
		return "failed"
	}
	return "unknown"
}
