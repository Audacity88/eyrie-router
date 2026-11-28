package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/harness"
)

func TestProbeCodexWorkerRetryOfSupersededAttemptRefused(t *testing.T) {
	for _, state := range []harness.State{harness.StateSucceeded, harness.StateFailed, harness.StateCancelled} {
		t.Run(string(state), func(t *testing.T) {
			s, dir, workspace := workerServerFixtureState(t)
			canonical, err := filepath.EvalSymlinks(workspace)
			if err != nil {
				t.Fatal(err)
			}
			// Persist the first -> second lineage with distinct observed outcomes.
			for _, id := range []string{"first", "second"} {
				job := &codexWorkerJob{done: make(chan struct{}), cancel: func() {}, exitConfirmed: true}
				job.recorder.store = s.codexWorkerStore
				job.recorder.record = codexWorkerRecord{RequestID: "request", TaskID: "task", AttemptID: id,
					Instance: "fixture", SupervisorID: s.codexWorkerStore.owner,
					Preflight: adapter.CodexExecPreflight{Workspace: canonical}}
				outcome := harness.StateSucceeded
				if id == "second" {
					job.recorder.record.RetryOf = "first"
					outcome = state
				}
				if err := job.recorder.admit(context.Background()); err != nil {
					t.Fatal(err)
				}
				if err := job.recorder.Record(context.Background(), harness.Receipt{RequestID: "request", TaskID: "task", AttemptID: id, State: outcome}); err != nil {
					t.Fatal(err)
				}
				close(job.done)
				s.codexWorkers[id] = job
			}
			before := map[string]codexWorkerRecord{}
			for id, job := range s.codexWorkers {
				before[id] = job.recorder.snapshot()
			}
			for _, restart := range []bool{false, true} {
				if restart {
					s = reopenWorkerFixture(t, s, dir)
				}
				calls := 0
				send := func(prior string) *httptest.ResponseRecorder {
					input := codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "third", RetryOf: prior,
						Workspace: workspace, Prompt: "retry fixture"}
					body, _ := json.Marshal(input)
					r := httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(body)))
					r.SetPathValue("name", "fixture")
					w := httptest.NewRecorder()
					s.handleCodexWorkerUsing(w, r, func(context.Context, string, string) (*adapter.CodexExec, error) {
						calls++
						return nil, harness.ErrUnsupported
					})
					return w
				}
				w := send("first")
				if w.Code != http.StatusConflict || calls != 0 {
					t.Fatalf("restart=%t: superseded retry entered preflight: %d %s, calls=%d", restart, w.Code, w.Body, calls)
				}
				// The latest attempt remains eligible; a confirmed preflight
				// rejection must not consume it or leave a new attempt behind.
				for i := 0; i < 2; i++ {
					if w := send("second"); w.Code != http.StatusUnprocessableEntity {
						t.Fatalf("latest attempt refused after rejection: %d %s", w.Code, w.Body)
					}
				}
				if calls != 2 || len(s.codexWorkers) != 2 {
					t.Fatalf("rejection consumed admission: calls=%d jobs=%d", calls, len(s.codexWorkers))
				}
				var count int
				if err := s.codexWorkerStore.db.QueryRow(`SELECT COUNT(*) FROM codex_workers`).Scan(&count); err != nil || count != 2 {
					t.Fatalf("rejection persisted an attempt: count=%d err=%v", count, err)
				}
				for id, prior := range before {
					if !reflect.DeepEqual(prior, s.codexWorkers[id].recorder.snapshot()) {
						t.Fatalf("retry changed %s outcome", id)
					}
				}
			}
		})
	}
}

func TestCodexWorkerRetryLatestAttemptPreservesLineage(t *testing.T) {
	s, dir, workspace := workerServerFixture(t)
	send := func(attempt, prior string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: attempt,
			RetryOf: prior, Workspace: workspace, Prompt: "retry fixture"})
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(body))))
		return w
	}
	if w := send("first", ""); w.Code != http.StatusAccepted {
		t.Fatalf("initial dispatch = %d %s", w.Code, w.Body)
	}
	first := waitWorkerJob(t, s, "first").recorder.snapshot()
	if w := send("second", "first"); w.Code != http.StatusAccepted {
		t.Fatalf("first retry = %d %s", w.Code, w.Body)
	}
	second := waitWorkerJob(t, s, "second").recorder.snapshot()
	for _, restart := range []bool{false, true} {
		if restart {
			s = reopenWorkerFixture(t, s, dir)
		}
		if w := send("third", "first"); w.Code != http.StatusConflict {
			t.Fatalf("restart=%t: superseded retry = %d %s", restart, w.Code, w.Body)
		}
	}
	if w := send("third", "second"); w.Code != http.StatusAccepted {
		t.Fatalf("latest retry = %d %s", w.Code, w.Body)
	}
	third := waitWorkerJob(t, s, "third").recorder.snapshot()
	if third.RetryOf != "second" || !third.ExitConfirmed || third.Receipts[len(third.Receipts)-1].State != harness.StateSucceeded {
		t.Fatalf("latest outcome = %+v", third)
	}
	if !reflect.DeepEqual(first, s.codexWorkers["first"].recorder.snapshot()) || !reflect.DeepEqual(second, s.codexWorkers["second"].recorder.snapshot()) {
		t.Fatal("retry changed prior outcomes")
	}
}

func TestCodexWorkerPreflightPersistenceFailureHoldsAdmission(t *testing.T) {
	s, _, workspace := workerServerFixtureState(t)
	body, _ := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "probe", Workspace: workspace, Prompt: "read"})
	r := httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(body)))
	r.SetPathValue("name", "fixture")
	w := httptest.NewRecorder()
	s.handleCodexWorkerUsing(w, r, func(context.Context, string, string) (*adapter.CodexExec, error) {
		if err := s.codexWorkerStore.db.Close(); err != nil {
			t.Fatal(err)
		}
		return nil, harness.ErrUnsupported
	})
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("preflight rejection = %d %s", w.Code, w.Body)
	}
	job := waitWorkerJob(t, s, "probe")
	if job.exitConfirmed {
		t.Fatal("failed durable cleanup released admission")
	}
	if w := workerPost(t, s, context.Background(), workspace, "next"); w.Code != http.StatusConflict {
		t.Fatalf("failed cleanup admission = %d %s", w.Code, w.Body)
	}
}
