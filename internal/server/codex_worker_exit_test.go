package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/harness"
)

func TestCodexWorkerLateReapPersistsIndependentExitConfirmation(t *testing.T) {
	for _, persistFailure := range []bool{false, true} {
		name := "confirmed"
		if persistFailure {
			name = "persistence failure"
		}
		t.Run(name, func(t *testing.T) {
			s, dir, workspace := workerServerFixtureState(t)
			canonical, err := filepath.EvalSymlinks(workspace)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			job := &codexWorkerJob{done: make(chan struct{}), finalized: make(chan struct{}), cancel: cancel}
			job.preflight = adapter.CodexExecPreflight{Workspace: canonical, Harness: "codex-exec"}
			job.recorder.store = s.codexWorkerStore
			job.recorder.record = codexWorkerRecord{RequestID: "request", TaskID: "task", AttemptID: "old",
				Instance: "fixture", SupervisorID: s.codexWorkerStore.owner, Preflight: job.preflight}
			if err := job.recorder.admit(context.Background()); err != nil {
				t.Fatal(err)
			}
			s.codexWorkers["old"] = job
			a := &reapingWorkerAdapter{Fake: &harness.Fake{NameValue: "codex-exec", Caps: harness.Capabilities{Launch: true, Cancel: true},
				Script: harness.FakeScript{Result: harness.Result{State: harness.StateUnknown, Containment: "escape suspected"}}},
				reaping: make(chan struct{}), reaped: make(chan struct{})}
			defer a.Finish()
			var once sync.Once
			release := func() { once.Do(func() { close(a.reaped) }) }
			defer release()
			req := harness.Request{RequestID: "request", TaskID: "task", AttemptID: "old", OfferingID: "fixture", Harness: "codex-exec", Model: "fixture-model",
				Workspace: canonical, Prompt: "read", ApprovalMode: harness.ApprovalModeUnattended,
				Approval: &harness.ApprovalBinding{ApprovalID: "fixture", PayloadHash: "fixture"}, Limits: harness.Limits{Timeout: time.Second}}
			go job.run(ctx, a, req)
			select {
			case <-a.reaping:
			case <-time.After(3 * time.Second):
				t.Fatal("worker did not begin late exit confirmation")
			}
			before := job.recorder.snapshot()
			if before.ExitConfirmed || len(before.Receipts) != 3 || before.Receipts[2].State != harness.StateUnknown {
				t.Fatalf("unreaped record = %+v", before)
			}
			calls := 0
			retry := func() *httptest.ResponseRecorder {
				body, _ := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "next", RetryOf: "old", Workspace: workspace, Prompt: "read"})
				r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
				r.SetPathValue("name", "fixture")
				w := httptest.NewRecorder()
				s.handleCodexWorkerUsing(w, r, func(context.Context, string, string) (*adapter.CodexExec, error) {
					calls++
					return nil, harness.ErrUnsupported
				})
				return w
			}
			if w := retry(); w.Code != http.StatusConflict || calls != 0 {
				t.Fatalf("unreaped retry = %d %s calls=%d", w.Code, w.Body, calls)
			}
			if persistFailure {
				if err := s.codexWorkerStore.db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			release()
			waitWorkerJob(t, s, "old")
			if persistFailure {
				if job.exitConfirmed || job.recorder.snapshot().ExitConfirmed {
					t.Fatal("failed persistence released admission")
				}
				if w := retry(); w.Code != http.StatusConflict || calls != 0 {
					t.Fatalf("failed persistence retry = %d %s", w.Code, w.Body)
				}
				return
			}
			confirmed := before
			confirmed.ExitConfirmed = true
			if !job.exitConfirmed || !reflect.DeepEqual(confirmed, job.recorder.snapshot()) {
				t.Fatal("late reap failed to persist only exit confirmation")
			}
			for _, restart := range []bool{false, true} {
				if restart {
					s = reopenWorkerFixture(t, s, dir)
				}
				if !s.codexWorkers["old"].exitConfirmed || !reflect.DeepEqual(confirmed, s.codexWorkers["old"].recorder.snapshot()) {
					t.Fatal("restart lost exit proof or rewrote the outcome")
				}
				priorCalls := calls
				if w := retry(); w.Code != http.StatusUnprocessableEntity || calls != priorCalls+1 {
					t.Fatalf("restart=%t: confirmed retry = %d %s calls=%d", restart, w.Code, w.Body, calls)
				}
			}
		})
	}
}

func TestCodexWorkerExitConfirmationRejectsStaleSupervisor(t *testing.T) {
	s, _, _ := workerServerFixtureState(t)
	r := &codexWorkerRecorder{store: s.codexWorkerStore, record: codexWorkerRecord{AttemptID: "old", SupervisorID: "prior-owner"}}
	if err := r.admit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := r.confirmExit(context.Background()); err == nil {
		t.Fatal("unfinalized attempt accepted exit proof")
	}
	if err := r.Record(context.Background(), harness.Receipt{AttemptID: "old", State: harness.StateUnknown, Containment: "escape suspected"}); err != nil {
		t.Fatal(err)
	}
	reconciled := r.snapshot()
	reconciled.SupervisorID = "new-owner"
	data, _ := json.Marshal(reconciled)
	if _, err := s.codexWorkerStore.db.Exec(`UPDATE codex_workers SET record = ? WHERE attempt_id = 'old'`, string(data)); err != nil {
		t.Fatal(err)
	}
	if err := r.confirmExit(context.Background()); err == nil || r.snapshot().ExitConfirmed {
		t.Fatal("stale supervisor overwrote reconciliation")
	}
	var stored []byte
	if err := s.codexWorkerStore.db.QueryRow(`SELECT record FROM codex_workers WHERE attempt_id = 'old'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	var after codexWorkerRecord
	if err := json.Unmarshal(stored, &after); err != nil || !reflect.DeepEqual(reconciled, after) {
		t.Fatalf("reconciled record changed: %+v error=%v", after, err)
	}
}
