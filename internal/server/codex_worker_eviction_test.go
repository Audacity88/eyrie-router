package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/harness"
)

func TestProbeCodexWorkerEvictionReadmitsCompletedAttempt(t *testing.T) {
	s, dir, workspace := workerServerFixtureState(t)
	canonical, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}
	history := make(map[string]codexWorkerRecord)
	for i := 0; i < 128; i++ {
		id := fmt.Sprintf("completed-%d", i)
		job := &codexWorkerJob{done: make(chan struct{}), cancel: func() {}, exitConfirmed: true}
		job.recorder.store = s.codexWorkerStore
		job.recorder.record = codexWorkerRecord{RequestID: "request", TaskID: id, AttemptID: id,
			Instance: "fixture", SupervisorID: s.codexWorkerStore.owner,
			Preflight: adapter.CodexExecPreflight{Workspace: canonical, Harness: "codex-exec"}}
		if err := job.recorder.admit(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := job.recorder.Record(context.Background(), harness.Receipt{RequestID: "request", TaskID: id,
			AttemptID: id, State: harness.StateSucceeded, At: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		close(job.done)
		s.codexWorkers[id] = job
		history[id] = job.recorder.snapshot()
	}
	checkHistory := func() {
		t.Helper()
		if len(s.codexWorkers) != len(history) {
			t.Fatalf("registry lost history: got %d records, want %d", len(s.codexWorkers), len(history))
		}
		var count int
		if err := s.codexWorkerStore.db.QueryRow(`SELECT COUNT(*) FROM codex_workers`).Scan(&count); err != nil || count != len(history) {
			t.Fatalf("durable history count = %d, err = %v", count, err)
		}
		for id, before := range history {
			job := s.codexWorkers[id]
			if job == nil || !reflect.DeepEqual(before, job.recorder.snapshot()) {
				t.Fatalf("historical record %s was removed or changed", id)
			}
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/codex-workers/"+id, nil))
			var status struct {
				ExitConfirmed bool              `json:"exit_confirmed"`
				Receipts      []harness.Receipt `json:"receipts"`
			}
			if w.Code != http.StatusOK {
				t.Fatalf("historical GET %s = %d %s", id, w.Code, w.Body)
			}
			if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil || !status.ExitConfirmed || !reflect.DeepEqual(before.Receipts, status.Receipts) {
				t.Fatalf("historical GET %s changed receipt: %s, err = %v", id, w.Body, err)
			}
		}
	}
	for _, restart := range []bool{false, true} {
		if restart {
			s = reopenWorkerFixture(t, s, dir)
		}
		checkHistory()
		calls := 0
		send := func(id string) *httptest.ResponseRecorder {
			body, err := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "fresh-task",
				AttemptID: id, Workspace: workspace, Prompt: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
			r.SetPathValue("name", "fixture")
			w := httptest.NewRecorder()
			s.handleCodexWorkerUsing(w, r, func(context.Context, string, string) (*adapter.CodexExec, error) {
				calls++
				return nil, harness.ErrUnsupported
			})
			return w
		}
		// Enter fresh admission at the old eviction threshold without starting
		// a process. Rejected preflight must discard only its own reservation.
		if w := send(fmt.Sprintf("fresh-%t", restart)); w.Code != http.StatusUnprocessableEntity || calls != 1 {
			t.Fatalf("restart=%t: fresh admission = %d %s, calls = %d", restart, w.Code, w.Body, calls)
		}
		checkHistory()
		if w := send("completed-127"); w.Code != http.StatusConflict || calls != 1 {
			t.Fatalf("restart=%t: completed attempt readmitted = %d %s, calls = %d", restart, w.Code, w.Body, calls)
		}
		checkHistory()
	}
	s = reopenWorkerFixture(t, s, dir)
	checkHistory()
}
