package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

func TestProbeCodexWorkerDotAttemptIDReachable(t *testing.T) {
	for _, id := range []string{".", "..", "...", ".attempt", "attempt.", "attempt.a_b:c-1"} {
		t.Run(id, func(t *testing.T) {
			s, dir, workspace := workerServerFixture(t)
			if err := os.WriteFile(filepath.Join(dir, "hang"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			w := workerPost(t, s, context.Background(), workspace, id)
			if id == "." || id == ".." {
				if w.Code != http.StatusBadRequest {
					t.Fatalf("unreachable attempt admitted: %d %s", w.Code, w.Body)
				}
				if len(s.codexWorkers) != 0 {
					t.Fatal("invalid ID retained a worker")
				}
				if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
					t.Fatal("invalid ID launched a worker")
				}
				return
			}
			if w.Code != http.StatusAccepted {
				t.Fatalf("dispatch = %d %s", w.Code, w.Body)
			}
			location := w.Header().Get("Location")
			if location != "/api/codex-workers/"+id {
				t.Fatalf("location = %q", location)
			}
			deadline := time.Now().Add(time.Second)
			for {
				if _, err := os.Stat(filepath.Join(dir, "child")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("fixture worker did not launch")
				}
				time.Sleep(time.Millisecond)
			}
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				path := location
				if method == http.MethodPost {
					path += "/cancel"
				}
				w = httptest.NewRecorder()
				s.mux.ServeHTTP(w, httptest.NewRequest(method, path, nil))
				if w.Code != http.StatusOK {
					t.Fatalf("%s %s = %d %s", method, path, w.Code, w.Body)
				}
			}
			job := waitWorkerJob(t, s, id)
			receipts := job.recorder.Receipts()
			if !job.exitConfirmed || receipts[len(receipts)-1].State != harness.StateCancelled {
				t.Fatal("reachable cancel did not confirm exit")
			}
		})
	}
}

func TestCodexWorkerRejectsDotIdentityFields(t *testing.T) {
	s, _, workspace := workerServerFixtureState(t)
	for _, field := range []string{"request_id", "task_id", "attempt_id", "retry_of"} {
		for _, id := range []string{".", ".."} {
			t.Run(field+"/"+id, func(t *testing.T) {
				input := map[string]string{"request_id": "request", "task_id": "task", "attempt_id": "attempt", "workspace": workspace, "prompt": "fixture"}
				input[field] = id
				body, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				w := httptest.NewRecorder()
				s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(body))))
				if w.Code != http.StatusBadRequest || len(s.codexWorkers) != 0 {
					t.Fatalf("invalid identity = %d %s", w.Code, w.Body)
				}
			})
		}
	}
}

func TestProbeCodexWorkerRestoredUnknownDoesNotBlockShutdown(t *testing.T) {
	for _, state := range []harness.State{harness.StateStarted, harness.StateCancelRequested, harness.StateUnknown} {
		t.Run(string(state), func(t *testing.T) {
			s, dir, workspace := workerServerFixtureState(t)
			rec := codexWorkerRecorder{store: s.codexWorkerStore, record: codexWorkerRecord{
				RequestID: "request", TaskID: "task", AttemptID: "orphan", SupervisorID: s.codexWorkerStore.owner,
			}}
			if err := rec.admit(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := rec.Record(context.Background(), harness.Receipt{RequestID: "request", TaskID: "task", AttemptID: "orphan", State: state}); err != nil {
				t.Fatal(err)
			}
			restored := reopenWorkerFixture(t, s, dir)
			restored.server = &http.Server{Handler: restored.mux}
			restored.initHTTPContext()
			listener := serveWorkerShutdownFixture(t, restored)
			before := restored.codexWorkers["orphan"].recorder.snapshot()
			if before.ExitConfirmed || before.Receipts[len(before.Receipts)-1].State != harness.StateUnknown {
				t.Fatalf("recovery = %+v", before)
			}
			if w := workerPost(t, restored, context.Background(), workspace, "new"); w.Code != http.StatusConflict {
				t.Fatal("restored unknown released admission")
			}
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				path := "/api/codex-workers/orphan"
				if method == http.MethodPost {
					path += "/cancel"
				}
				w := httptest.NewRecorder()
				restored.mux.ServeHTTP(w, httptest.NewRequest(method, path, nil))
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"unknown"`) || !strings.Contains(w.Body.String(), `"exit_confirmed":false`) {
					t.Fatalf("restored status = %d %s", w.Code, w.Body)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := restored.Shutdown(ctx); err != nil {
				t.Fatalf("restored receipt blocked shutdown: %v", err)
			}
			select {
			case <-listener.closed:
			default:
				t.Fatal("shutdown left listener open")
			}
			again := reopenWorkerFixture(t, restored, dir)
			after := again.codexWorkers["orphan"].recorder.snapshot()
			if after.ExitConfirmed || len(after.Receipts) != len(before.Receipts) || after.SupervisorID != before.SupervisorID {
				t.Fatal("shutdown changed unknown outcome or retained ownership")
			}
			if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
				t.Fatal("recovery automatically resumed a worker")
			}
		})
	}
}
