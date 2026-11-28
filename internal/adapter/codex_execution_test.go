package adapter

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCodexExecutionSnapshotUsesExplicitProgress(t *testing.T) {
	a := &CodexAdapter{id: "execution-status"}
	r := &codexRun{done: make(chan struct{}), startedAt: time.Now().Add(-time.Hour), task: "excluded-private-prompt", mailboxAttempt: "attempt-1"}
	r.setTurnID("turn-1")
	if err := a.registerRun("task-1", r); err != nil {
		t.Fatal(err)
	}
	fresh := &CodexAdapter{id: a.id}
	s := fresh.executionSnapshot()
	if s.State != "running" || s.LastProgress != nil || s.SessionID != "task-1" || s.TaskID != "" || s.AttemptID != "attempt-1" {
		t.Fatalf("start inferred progress: %+v", s)
	}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); r.recordProgress(); _ = fresh.executionSnapshot() }()
	}
	wg.Wait()
	s = fresh.executionSnapshot()
	if s.LastProgress == nil || !s.LastProgress.After(r.startedAt) {
		t.Fatalf("missing progress: %+v", s)
	}
	r.setMailboxOutcome("failed")
	a.unregisterRun("task-1", r)
	s = fresh.executionSnapshot()
	if s.State != "failed" || s.LastProgress == nil {
		t.Fatalf("lost terminal evidence: %+v", s)
	}
	data, _ := json.Marshal(s)
	if strings.Contains(string(data), "excluded-") {
		t.Fatal("execution snapshot exposed prompt")
	}
	if s := (&CodexAdapter{id: "another-execution-agent"}).executionSnapshot(); s.AttemptID != "" {
		t.Fatal("cross-agent evidence")
	}
}

func TestCodexExecutionEventLoopRecordsProgressAndDeniedApproval(t *testing.T) {
	a := &CodexAdapter{id: "execution-events"}
	r := &codexRun{done: make(chan struct{}), startedAt: time.Now(), mailboxAttempt: "attempt-1"}
	r.setTurnID("turn-1")
	if err := a.registerRun("task-1", r); err != nil {
		t.Fatal(err)
	}
	_, client := startInterruptServer(t, "ignore")
	// Inject protocol messages into the in-memory client. No process or service.
	client.incoming <- codexRPCMessage{ID: json.RawMessage(`1`), Method: "item/commandExecution/requestApproval", Params: json.RawMessage(`{"command":"excluded-command"}`)}
	client.incoming <- codexRPCMessage{Method: "item/agentMessage/delta", Params: json.RawMessage(`{"delta":"excluded-trace"}`)}
	ch := make(chan ChatEvent, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); _ = runCodexEventLoop(ctx, &lockedBuffer{}, client, r, ch) }()
	for i := 0; i < 2; i++ {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("missing runtime event")
		}
	}
	s := a.executionSnapshot()
	if s.LastProgress == nil || s.ApprovalState != "denied" {
		t.Fatalf("runtime evidence: %+v", s)
	}
	cancel()
	<-done
	client.shutdown()
	a.unregisterRun("task-1", r)
	if s := a.executionSnapshot(); s.State != "unknown" {
		t.Fatalf("EOF inferred completion: %+v", s)
	}
}
