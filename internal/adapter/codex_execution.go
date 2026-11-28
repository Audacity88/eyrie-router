package adapter

import "time"

// Guarded by codexRunsMu, like codexLastTurn. Observations are process-local:
// absent evidence after restart is never treated as a completed attempt.
var codexLastExecution = map[string]ExecutionStatus{}

func (r *codexRun) recordProgress() {
	r.mu.Lock()
	r.lastProgress = time.Now().UTC()
	r.mu.Unlock()
}

func (r *codexRun) executionStatus(session string, active bool) ExecutionStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := ExecutionStatus{SessionID: session, AttemptID: r.turnID, ApprovalState: r.approvalState}
	if r.mailboxAttempt != "" {
		s.AttemptID = r.mailboxAttempt
	}
	if !r.lastProgress.IsZero() {
		t := r.lastProgress
		s.LastProgress = &t
	}
	s.State = "unknown"
	if active {
		s.State = "running"
	} else if r.mailboxOutcome == "handled" {
		s.State = "idle"
	} else if r.mailboxOutcome == "failed" {
		s.State = "failed"
	}
	return s
}

func (a *CodexAdapter) executionSnapshot() *ExecutionStatus {
	codexRunsMu.Lock()
	defer codexRunsMu.Unlock()
	var oldest *codexRun
	var session string
	for k, r := range codexRuns {
		if k.agent != a.id {
			continue
		}
		if oldest == nil || r.startedAt.Before(oldest.startedAt) || (r.startedAt.Equal(oldest.startedAt) && k.session < session) {
			oldest, session = r, k.session
		}
	}
	if oldest != nil {
		s := oldest.executionStatus(session, true)
		return &s
	}
	if s, ok := codexLastExecution[a.id]; ok {
		return &s
	}
	return &ExecutionStatus{State: "idle"}
}
