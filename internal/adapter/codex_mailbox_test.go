package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestCodexMailboxTurnStartRejectionDistinguishesNonAcceptanceFromUncertainty(t *testing.T) {
	testCodexTurnStartRejection(t, true)
}

func TestCodexChatTurnStartRejectionDistinguishesNonDeliveryFromUncertainty(t *testing.T) {
	testCodexTurnStartRejection(t, false)
}

func testCodexTurnStartRejection(t *testing.T, mailbox bool) {
	t.Helper()
	for _, mode := range []string{"-32602", "-32603", "eof"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			home := filepath.Join(dir, "runtime")
			t.Setenv("CODEX_HOME", home)
			t.Setenv("EYRIE_FAKE_CODEX_TURN_REJECTION", mode)
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			a := newTestCodexAdapter(t, codexConfig{BinaryPath: self, CWD: dir, CodexHome: home})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var ch <-chan ChatEvent
			if mailbox {
				ch, err = a.StreamMailboxAttempt(ctx, "prompt", "mailbox", "rejection-"+mode)
			} else {
				ch, err = a.StreamMessage(ctx, "prompt", "chat")
			}
			if ch != nil || err == nil {
				t.Fatalf("unexpected acceptance: %v %v", ch, err)
			}
			marker := ErrChatNotDispatched
			if mailbox {
				marker = ErrMailboxNotAccepted
			}
			if got := errors.Is(err, marker); got != (mode == "-32602") {
				t.Fatalf("non-acceptance classification = %v for %s", got, mode)
			}
			var rejection *codexRPCError
			if mode != "eof" {
				code, _ := strconv.Atoi(mode)
				if !errors.As(err, &rejection) || rejection.Code != code || len(rejection.Data) == 0 {
					t.Fatal("structured rejection evidence lost")
				}
			} else if errors.As(err, &rejection) {
				t.Fatal("transport failure became a structured rejection")
			}
			want := "unknown"
			if mode == "-32602" {
				want = "failed"
			}
			if mailbox {
				fresh := &CodexAdapter{id: a.id}
				if got, err := fresh.MailboxAttemptStatus(ctx, "rejection-"+mode); err != nil || got != want {
					t.Fatalf("reconciliation evidence: %s %v, want %s", got, err, want)
				}
			}
			if busy, _, _ := a.runSnapshot(); busy {
				t.Fatal("failed dispatch retained its run slot")
			}
		})
	}
}

func TestCodexChatDispatchUncertainty(t *testing.T) {
	for _, mode := range []string{"-32602", "-32603", "eof"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			home := filepath.Join(dir, "runtime")
			t.Setenv("CODEX_HOME", home)
			t.Setenv("EYRIE_FAKE_CODEX_TURN_REJECTION", mode)
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			a := newTestCodexAdapter(t, codexConfig{BinaryPath: self, CWD: dir, CodexHome: home})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ch, err := a.StreamMessageContext(ctx, ContextMessage{Delta: "prompt", Full: "full prompt"}, "chat")
			if ch != nil || err == nil {
				t.Fatalf("unexpected acceptance: %v %v", ch, err)
			}
			if got := errors.Is(err, ErrChatDeliveryUnknown); got != (mode != "-32602") {
				t.Fatalf("uncertain delivery = %v for %s: %v", got, mode, err)
			}
		})
	}
}

func TestCodexMailboxEvidenceIsExactAndSurvivesLostTerminalEvent(t *testing.T) {
	for _, status := range []string{"completed", "failed", "eof", "wrong-turn", "missing-turn", "inProgress", ""} {
		t.Run(status, func(t *testing.T) {
			a := &CodexAdapter{id: "mailbox-evidence-" + status}
			srv, client := startInterruptServer(t, "honour")
			run := &codexRun{done: make(chan struct{}), mailboxAttempt: "attempt-1"}
			run.setTurnID("turn-1")
			if err := a.registerRun("mailbox", run); err != nil {
				t.Fatal(err)
			}
			fresh := &CodexAdapter{id: a.id}
			if got, err := fresh.MailboxAttemptStatus(context.Background(), "attempt-1"); err != nil || got != "live" {
				t.Fatalf("live evidence: %s %v", got, err)
			}
			if got, _ := fresh.MailboxAttemptStatus(context.Background(), "different-attempt"); got != "unknown" {
				t.Fatalf("wrong attempt: %s", got)
			}
			if got, _ := (&CodexAdapter{id: "different-agent"}).MailboxAttemptStatus(context.Background(), "attempt-1"); got != "unknown" {
				t.Fatalf("wrong agent: %s", got)
			}
			ch := make(chan ChatEvent) // no consumer: terminal delivery is lost
			reaping, allowReap, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
			go func() {
				defer close(finished)
				runCodexStream(context.Background(), &lockedBuffer{}, client, run, ch,
					func() { close(reaping); <-allowReap }, func() { a.unregisterRun("mailbox", run); close(run.done) }, time.Millisecond)
			}()
			if status == "eof" {
				srv.hangUp()
			} else {
				srv.mu.Lock()
				turnID := "turn-1"
				terminalStatus := status
				if status == "wrong-turn" {
					turnID, terminalStatus = "different-turn", "completed"
				}
				if status == "missing-turn" {
					turnID, terminalStatus = "", "completed"
				}
				err := srv.enc.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"turn": map[string]any{"id": turnID, "status": terminalStatus}}})
				srv.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				if status == "wrong-turn" || status == "missing-turn" {
					srv.hangUp()
				}
			}
			<-reaping
			state, _ := fresh.MailboxAttemptStatus(context.Background(), "attempt-1")
			close(allowReap)
			<-finished
			if state != "live" {
				t.Fatalf("reconciliation allowed retry before teardown: %s", state)
			}
			want := map[string]string{"completed": "handled", "failed": "failed", "eof": "unknown", "wrong-turn": "unknown", "missing-turn": "unknown", "inProgress": "unknown", "": "unknown"}[status]
			if got, err := fresh.MailboxAttemptStatus(context.Background(), "attempt-1"); err != nil || got != want {
				t.Fatalf("terminal evidence: %s %v, want %s", got, err, want)
			}
		})
	}
}

func TestCodexMailboxConfirmedPreLaunchFailure(t *testing.T) {
	a := &CodexAdapter{id: "mailbox-missing-binary", cfg: codexConfig{BinaryPath: filepath.Join(t.TempDir(), "absent")}}
	ch, err := a.StreamMailboxAttempt(context.Background(), "prompt", "mailbox", "attempt")
	if ch != nil || !errors.Is(err, ErrMailboxNotAccepted) {
		t.Fatalf("unclassified failure: %v %v", ch, err)
	}
	// A registered run without turn/start acceptance proves neither delivery nor failure.
	run := &codexRun{done: make(chan struct{}), mailboxAttempt: "starting"}
	if err := a.registerRun("mailbox", run); err != nil {
		t.Fatal(err)
	}
	defer a.unregisterRun("mailbox", run)
	if got, _ := a.MailboxAttemptStatus(context.Background(), "starting"); got != "unknown" {
		t.Fatalf("startup evidence: %s", got)
	}
}

func TestCodexMailboxStopAdmissionAcrossAdapters(t *testing.T) {
	for _, action := range []string{"start", "restart"} {
		t.Run(action, func(t *testing.T) {
			binary := filepath.Join(t.TempDir(), "codex-fixture")
			// Availability suffices for Start; an admission regression must not
			// launch this test executable recursively.
			if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			a := &CodexAdapter{id: "mailbox-stop-admission-" + action, cfg: codexConfig{BinaryPath: binary}}
			if err := a.Stop(t.Context()); err != nil {
				t.Fatal(err)
			}
			// Fresh adapters and every turn entry point share the stop barrier.
			for range 2 {
				fresh := &CodexAdapter{id: a.id, cfg: a.cfg}
				for _, stream := range []func() (<-chan ChatEvent, error){
					func() (<-chan ChatEvent, error) { return fresh.StreamMessage(t.Context(), "prompt", "chat") },
					func() (<-chan ChatEvent, error) {
						return fresh.StreamMessageContext(t.Context(), ContextMessage{Delta: "prompt", Full: "context"}, "project")
					},
					func() (<-chan ChatEvent, error) { return fresh.StreamMailboxMessage(t.Context(), "prompt", "mailbox") },
					func() (<-chan ChatEvent, error) {
						return fresh.StreamMailboxAttempt(t.Context(), "prompt", "mailbox", "attempt")
					},
				} {
					if ch, err := stream(); ch != nil || !errors.Is(err, ErrMailboxStopped) {
						t.Fatalf("stopped adapter accepted a turn: %v %v", ch, err)
					}
				}
				if reply, err := fresh.SendMessage(t.Context(), "prompt", "sync-chat"); reply != nil || !errors.Is(err, ErrMailboxStopped) {
					t.Fatalf("stopped adapter accepted synchronous chat: %v %v", reply, err)
				}
			}
			run := &codexRun{done: make(chan struct{})}
			other := &CodexAdapter{id: a.id + "-other"}
			if err := other.registerRunMode("mailbox", run, true); err != nil {
				t.Fatalf("Stop held another agent: %v", err)
			}
			other.unregisterRun("mailbox", run)
			missing := &CodexAdapter{id: a.id, cfg: codexConfig{BinaryPath: filepath.Join(t.TempDir(), "missing")}}
			if err := missing.Start(t.Context()); err == nil {
				t.Fatal("start with missing binary succeeded")
			}
			for _, idleOnly := range []bool{false, true} {
				if err := a.registerRunMode("session", run, idleOnly); !errors.Is(err, ErrMailboxStopped) {
					t.Fatalf("failed start reopened admission (idleOnly=%v): %v", idleOnly, err)
				}
			}
			fresh := &CodexAdapter{id: a.id, cfg: a.cfg}
			var err error
			if action == "restart" {
				err = fresh.Restart(t.Context())
			} else {
				err = fresh.Start(t.Context())
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, idleOnly := range []bool{false, true} {
				if err := a.registerRunMode("session", run, idleOnly); err != nil {
					t.Fatalf("explicit %s did not reopen admission (idleOnly=%v): %v", action, idleOnly, err)
				}
				a.unregisterRun("session", run)
			}
		})
	}
}

func TestCodexMailboxOutcomeCacheIsBounded(t *testing.T) {
	a := &CodexAdapter{id: "mailbox-cache-budget"}
	for i := 0; i < 130; i++ {
		data, _ := json.Marshal(i)
		run := &codexRun{mailboxAttempt: string(data)}
		run.setMailboxOutcome("handled")
		if err := a.registerRun("mailbox", run); err != nil {
			t.Fatal(err)
		}
		a.unregisterRun("mailbox", run)
	}
	if got, _ := a.MailboxAttemptStatus(context.Background(), "0"); got != "unknown" {
		t.Fatalf("old evidence retained: %s", got)
	}
	if got, _ := a.MailboxAttemptStatus(context.Background(), "129"); got != "handled" {
		t.Fatalf("latest evidence lost: %s", got)
	}
}
