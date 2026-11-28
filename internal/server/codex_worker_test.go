package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/harness"
	"github.com/Audacity88/eyrie-router/internal/instance"
)

func workerServerFixture(t *testing.T) (*Server, string, string) {
	t.Helper()
	requireWorkerContainment(t)
	return workerServerFixtureState(t)
}

func workerServerFixtureState(t *testing.T) (*Server, string, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	workspace := filepath.Join(dir, "workspace")
	home := filepath.Join(dir, "existing-codex-home")
	for _, path := range []string{workspace, home} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The stored path deliberately differs from its canonical path.
	link := filepath.Join(dir, "workspace-link")
	if err := os.Symlink(workspace, link); err != nil {
		t.Fatal(err)
	}
	workspace = link
	script, err := os.ReadFile("../adapter/testdata/codex-exec.sh")
	if err != nil {
		t.Fatal(err)
	}
	// Keep the local launcher simple enough for route attestation. The
	// fixture body is interpreted locally and never invokes a real provider.
	bin := filepath.Join(dir, "fake-codex")
	if err := os.WriteFile(bin, script, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(map[string]any{"binary_path": bin, "cwd": workspace, "codex_home": home, "model": "fixture-model"})
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := instance.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(instance.Instance{ID: "fixture", Name: "fixture", Framework: adapter.FrameworkCodex,
		ConfigPath: path, WorkspacePath: workspace, Status: instance.StatusStopped}); err != nil {
		t.Fatal(err)
	}
	s := &Server{instanceStore: store, mux: http.NewServeMux(), events: NewEventBus()}
	if err := s.initCodexWorkers(filepath.Join(dir, "workers.db")); err != nil {
		t.Fatal(err)
	}
	s.registerRoutes()
	s.server = &http.Server{Handler: s.mux}
	s.initHTTPContext()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		// Unknown jobs intentionally fail closed; individual tests verify
		// that they cannot release admission or close the listener.
		_ = s.stopCodexWorkers(ctx)
		_ = s.codexWorkerStore.close()
	})
	return s, dir, workspace
}

func workerPost(t *testing.T, s *Server, ctx context.Context, workspace, attempt string) *httptest.ResponseRecorder {
	t.Helper()
	data, _ := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: attempt,
		Workspace: workspace, Prompt: "read-only fixture report"})
	r := httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(data))).WithContext(ctx)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, r)
	return w
}

func waitWorkerJob(t *testing.T, s *Server, attempt string) *codexWorkerJob {
	t.Helper()
	s.codexWorkerMu.Lock()
	job := s.codexWorkers[attempt]
	s.codexWorkerMu.Unlock()
	if job == nil {
		t.Fatal("job missing")
	}
	select {
	case <-job.done:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not finish")
	}
	return job
}

func TestCodexWorkerInvalidStreamReleasesSlot(t *testing.T) {
	event := `{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"` + strings.Repeat("x", 512<<10) + `"}}` + "\n"
	for _, tc := range []struct{ name, output string }{
		{"oversized valid event", `{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"` + strings.Repeat("x", 1<<20) + `"}}` + "\n"},
		{"oversized valid stream", strings.Repeat(event, 9)},
		{"malformed JSON", "invalid\n"},
		{"missing event type", "{}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir, workspace := workerServerFixture(t)
			for name, data := range map[string]string{"output": tc.output, "hold-exit": ""} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if w := workerPost(t, s, context.Background(), workspace, "invalid"); w.Code != http.StatusAccepted {
				t.Fatalf("dispatch = %d %s", w.Code, w.Body)
			}
			job := waitWorkerJob(t, s, "invalid")
			receipts := job.recorder.Receipts()
			if !job.exitConfirmed || len(receipts) == 0 || receipts[len(receipts)-1].State != harness.StateFailed {
				t.Fatalf("invalid stream receipt = %+v, confirmed = %v", receipts, job.exitConfirmed)
			}
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/codex-workers/invalid", nil))
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"exit_confirmed":true`) {
				t.Fatalf("status = %d %s", w.Code, w.Body)
			}
			if w := workerPost(t, s, context.Background(), workspace, "invalid"); w.Code != http.StatusConflict {
				t.Fatalf("retry = %d %s", w.Code, w.Body)
			}
			for _, name := range []string{"output", "hold-exit"} {
				if err := os.Remove(filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			// S2-04 requires an explicit retry even after a confirmed stream failure.
			retry, _ := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "next", RetryOf: "invalid", Workspace: workspace, Prompt: "read-only fixture report"})
			w = httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(retry))))
			if w.Code != http.StatusAccepted {
				t.Fatalf("subsequent admission = %d %s", w.Code, w.Body)
			}
			next := waitWorkerJob(t, s, "next")
			receipts = next.recorder.Receipts()
			if !next.exitConfirmed || receipts[len(receipts)-1].State != harness.StateSucceeded {
				t.Fatalf("subsequent receipt = %+v", receipts)
			}
			attempts, err := os.ReadFile(filepath.Join(dir, "attempts"))
			if err != nil || string(attempts) != "attempt\nattempt\n" {
				t.Fatalf("attempts = %q, err = %v", attempts, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := s.Shutdown(ctx); err != nil {
				t.Fatalf("shutdown after invalid stream = %v", err)
			}
		})
	}
}

func TestCodexWorkerPromptWithinLimitAdmitted(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
		status       int
	}{
		{"code-like at limit", strings.Repeat("\"\\\nX", (64<<10)/4), http.StatusAccepted},
		{"worst escaping at limit", strings.Repeat("\x01", 64<<10), http.StatusAccepted},
		{"decoded prompt over limit", strings.Repeat("\x01", (64<<10)+1), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir, workspace := workerServerFixture(t)
			data, err := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "attempt",
				Workspace: workspace, Prompt: tc.prompt})
			if err != nil {
				t.Fatal(err)
			}
			if len(data) <= 72<<10 {
				t.Fatal("fixture must exceed the previous encoded body cap")
			}
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(data))))
			if w.Code != tc.status {
				t.Fatalf("dispatch = %d %s, want %d", w.Code, w.Body, tc.status)
			}
			if tc.status != http.StatusAccepted {
				if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
					t.Fatal("over-limit prompt dispatched")
				}
				return
			}
			job := waitWorkerJob(t, s, "attempt")
			receipts := job.recorder.Receipts()
			if !job.exitConfirmed || receipts[len(receipts)-1].State != harness.StateSucceeded {
				t.Fatalf("receipt = %+v", receipts)
			}
			prompt, err := os.ReadFile(filepath.Join(dir, "prompt"))
			if err != nil || string(prompt) != tc.prompt {
				t.Fatal("worker did not receive the complete decoded prompt")
			}
		})
	}
}

func TestCodexWorkerRejectsPathCleanedIDs(t *testing.T) {
	s, dir, workspace := workerServerFixtureState(t)
	for _, field := range []string{"request_id", "task_id", "attempt_id"} {
		for _, id := range []string{".", "..", "./attempt", "attempt/..", "attempt//child"} {
			t.Run(field+"="+id, func(t *testing.T) {
				input := map[string]string{"request_id": "request", "task_id": "task", "attempt_id": "attempt",
					"workspace": workspace, "prompt": "read-only fixture report"}
				input[field] = id
				data, _ := json.Marshal(input)
				w := httptest.NewRecorder()
				s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(data))))
				if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" {
					t.Fatalf("invalid ID admitted: %d %s, Location %q", w.Code, w.Body, w.Header().Get("Location"))
				}
			})
		}
	}
	s.codexWorkerMu.Lock()
	defer s.codexWorkerMu.Unlock()
	if len(s.codexWorkers) != 0 {
		t.Fatal("invalid ID registered a worker")
	}
	if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
		t.Fatal("invalid ID dispatched a worker")
	}
}

func TestCodexWorkerDotContainingIDsReachable(t *testing.T) {
	for _, id := range []string{".attempt", "attempt..", "..."} {
		t.Run(id, func(t *testing.T) {
			s, _, workspace := workerServerFixture(t)
			w := workerPost(t, s, context.Background(), workspace, id)
			if w.Code != http.StatusAccepted {
				t.Fatalf("dispatch = %d %s", w.Code, w.Body)
			}
			location := w.Header().Get("Location")
			waitWorkerJob(t, s, id)
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				url := location
				if method == http.MethodPost {
					url += "/cancel"
				}
				w = httptest.NewRecorder()
				s.mux.ServeHTTP(w, httptest.NewRequest(method, url, nil))
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"done":true`) {
					t.Fatalf("%s %s = %d %s", method, url, w.Code, w.Body)
				}
			}
		})
	}
}

func TestCodexWorkerFixtureReceiptAndOneAttempt(t *testing.T) {
	s, dir, workspace := workerServerFixture(t)
	w := workerPost(t, s, context.Background(), workspace, "attempt")
	if w.Code != http.StatusAccepted {
		t.Fatalf("dispatch = %d %s", w.Code, w.Body)
	}
	job := waitWorkerJob(t, s, "attempt")
	if job.preflight.Timeout != 2*time.Minute {
		t.Fatal("request changed the fixed timeout")
	}
	record := job.recorder.snapshot()
	if record.OfferingID != "codex-read-only" || record.ApprovalID != "eyrie-read-only" {
		t.Fatalf("direct admission lost identity: %+v", record)
	}
	receipts := job.recorder.Receipts()
	if len(receipts) != 3 || receipts[2].State != harness.StateSucceeded || receipts[2].NativeSession != "fixture-session" {
		t.Fatalf("receipts = %+v", receipts)
	}
	w = workerPost(t, s, context.Background(), workspace, "attempt")
	if w.Code != http.StatusConflict {
		t.Fatalf("duplicate = %d", w.Code)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "attempts"))
	if string(data) != "attempt\n" {
		t.Fatalf("attempts = %q", data)
	}
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/codex-workers/attempt", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"done":true`) ||
		!strings.Contains(w.Body.String(), "succeeded") || strings.Contains(w.Body.String(), "read-only fixture report") {
		t.Fatalf("status = %d %s", w.Code, w.Body)
	}
}

func TestCodexWorkerRegistryRetainsConfirmedJobs(t *testing.T) {
	// Retaining history and rejecting duplicates must not need a CLI probe.
	s, dir, workspace := workerServerFixtureState(t)
	s.codexWorkers = make(map[string]*codexWorkerJob)
	for i := 0; i < 128; i++ {
		job := &codexWorkerJob{done: make(chan struct{}), cancel: func() {}, exitConfirmed: true}
		close(job.done)
		s.codexWorkers[fmt.Sprintf("old-%d", i)] = job
	}
	original := s.codexWorkers["old-0"]
	preflights := 0
	post := func(attempt string) *httptest.ResponseRecorder {
		data, _ := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: attempt,
			Workspace: workspace, Prompt: "read-only fixture report"})
		r := httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(data)))
		r.SetPathValue("name", "fixture")
		w := httptest.NewRecorder()
		s.handleCodexWorkerUsing(w, r, func(context.Context, string, string) (*adapter.CodexExec, error) {
			preflights++
			return nil, harness.ErrUnsupported
		})
		return w
	}
	if w := post("old-0"); w.Code != http.StatusConflict {
		t.Errorf("retained historical duplicate = %d %s", w.Code, w.Body)
	}
	if w := post("fresh"); w.Code != http.StatusUnprocessableEntity || w.Header().Get("Location") != "" {
		t.Errorf("fresh admission after history = %d %s", w.Code, w.Body)
	}
	// Historical attempts must survive a fresh admission and rejected preflight.
	if w := post("old-0"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "attempt already admitted; no retry") {
		t.Errorf("duplicate after fresh admission = %d %s", w.Code, w.Body)
	}
	if preflights != 1 {
		t.Errorf("fresh attempt must reach preflight once, duplicates never: %d", preflights)
	}
	s.codexWorkerMu.Lock()
	defer s.codexWorkerMu.Unlock()
	if len(s.codexWorkers) != 128 || s.codexWorkers["old-0"] != original {
		t.Error("fresh admission evicted historical attempt IDs")
	}
	if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
		t.Fatal("rejected preflight or duplicate request launched a worker")
	}
}

func TestCodexWorkerFullRegistryKeepsUnconfirmedJobs(t *testing.T) {
	for _, done := range []bool{false, true} {
		t.Run(fmt.Sprintf("done=%t", done), func(t *testing.T) {
			s, dir, workspace := workerServerFixtureState(t)
			s.codexWorkers = make(map[string]*codexWorkerJob)
			for i := 0; i < 127; i++ {
				job := &codexWorkerJob{done: make(chan struct{}), cancel: func() {}, exitConfirmed: true}
				close(job.done)
				s.codexWorkers[fmt.Sprintf("old-%d", i)] = job
			}
			unconfirmed := &codexWorkerJob{done: make(chan struct{}), cancel: func() {}}
			if done {
				close(unconfirmed.done)
			} else {
				defer close(unconfirmed.done)
			}
			s.codexWorkers["unconfirmed"] = unconfirmed
			w := workerPost(t, s, context.Background(), workspace, "fresh")
			if w.Code != http.StatusConflict {
				t.Fatalf("unconfirmed admission = %d %s", w.Code, w.Body)
			}
			if s.codexWorkers["unconfirmed"] != unconfirmed {
				t.Fatal("unconfirmed worker was evicted")
			}
			if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
				t.Fatal("unconfirmed worker released admission")
			}
		})
	}
}

func TestCodexWorkerAcceptsStoredWorkspacePathThroughSymlink(t *testing.T) {
	s, _, workspace := workerServerFixture(t)
	canonical, err := filepath.EvalSymlinks(workspace)
	if err != nil || canonical == workspace {
		t.Fatalf("fixture must use a symlinked workspace: %q, %v", canonical, err)
	}
	w := workerPost(t, s, context.Background(), workspace, "attempt")
	if w.Code != http.StatusAccepted {
		t.Fatalf("stored workspace_path %q refused = %d %s", workspace, w.Code, w.Body)
	}
	job := waitWorkerJob(t, s, "attempt")
	if job.preflight.Workspace != canonical || !job.exitConfirmed {
		t.Fatalf("canonical worker preflight = %+v, confirmed = %v", job.preflight, job.exitConfirmed)
	}
}

func TestCodexWorkerBrowserDisconnectDoesNotCancelJob(t *testing.T) {
	s, dir, workspace := workerServerFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "hang"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, disconnect := context.WithCancel(context.Background())
	w := workerPost(t, s, ctx, workspace, "attempt")
	if w.Code != http.StatusAccepted {
		t.Fatalf("dispatch = %d %s", w.Code, w.Body)
	}
	disconnect()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "child")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not survive request cancellation")
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.codexWorkerMu.Lock()
	job := s.codexWorkers["attempt"]
	s.codexWorkerMu.Unlock()
	select {
	case <-job.done:
		t.Fatal("disconnect ended job")
	default:
	}
	w = workerPost(t, s, context.Background(), workspace, "second")
	if w.Code != http.StatusConflict {
		t.Fatalf("concurrent job = %d", w.Code)
	}
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/codex-workers/attempt/cancel", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("cancel = %d", w.Code)
	}
	job = waitWorkerJob(t, s, "attempt")
	receipts := job.recorder.Receipts()
	if receipts[len(receipts)-1].State != harness.StateCancelled {
		t.Fatalf("receipts = %+v", receipts)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "attempts"))
	if string(data) != "attempt\n" {
		t.Fatalf("attempts = %q", data)
	}
}

func TestCodexWorkerUnsupportedAndUnallowedWorkspaceDoNotDispatch(t *testing.T) {
	s, dir, workspace := workerServerFixture(t)
	w := workerPost(t, s, context.Background(), dir, "attempt")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("workspace = %d", w.Code)
	}
	if err := os.WriteFile(filepath.Join(dir, "unsupported"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w = workerPost(t, s, context.Background(), workspace, "attempt")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unsupported = %d", w.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
		t.Fatal("refused request dispatched")
	}
}

func TestCodexWorkerShutdownCancelsAndBlocksAdmission(t *testing.T) {
	s, dir, workspace := workerServerFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "hang"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w := workerPost(t, s, context.Background(), workspace, "attempt")
	if w.Code != http.StatusAccepted {
		t.Fatalf("dispatch = %d", w.Code)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "child")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture worker did not launch")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	job := s.codexWorkers["attempt"]
	select {
	case <-job.done:
	default:
		t.Fatal("Shutdown returned before the worker exited")
	}
	if !job.exitConfirmed {
		t.Fatal("Shutdown returned without confirmed termination")
	}
	receipts := job.recorder.Receipts()
	if len(receipts) == 0 || !receipts[len(receipts)-1].State.Terminal() {
		t.Fatal("shutdown has no terminal receipt")
	}
	w = workerPost(t, s, context.Background(), workspace, "second")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("shutdown admission = %d", w.Code)
	}
}

// This listener never opens a socket. It records HTTP Serve/Shutdown ordering.
type workerShutdownListener struct {
	accepted, closed      chan struct{}
	acceptOnce, closeOnce sync.Once
}

func (l *workerShutdownListener) Accept() (net.Conn, error) {
	l.acceptOnce.Do(func() { close(l.accepted) })
	<-l.closed
	return nil, net.ErrClosed
}
func (l *workerShutdownListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}
func (l *workerShutdownListener) Addr() net.Addr { return &net.TCPAddr{} }

func serveWorkerShutdownFixture(t *testing.T, s *Server) *workerShutdownListener {
	t.Helper()
	l := &workerShutdownListener{accepted: make(chan struct{}), closed: make(chan struct{})}
	serveDone := make(chan error, 1)
	go func() { serveDone <- s.server.Serve(l) }()
	select {
	case <-l.accepted:
	case <-time.After(time.Second):
		t.Fatal("HTTP fixture did not start")
	}
	t.Cleanup(func() {
		_ = s.server.Close()
		select {
		case err := <-serveDone:
			if !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("Serve = %v", err)
			}
		case <-time.After(time.Second):
			t.Error("HTTP fixture did not stop")
		}
	})
	return l
}

func TestCodexWorkerShutdownWaitsBeforeClosingListener(t *testing.T) {
	s, _, _ := workerServerFixture(t)
	l := serveWorkerShutdownFixture(t, s)
	cancelRequested := make(chan struct{})
	var cancelOnce sync.Once
	job := &codexWorkerJob{done: make(chan struct{}), cancel: func() { cancelOnce.Do(func() { close(cancelRequested) }) }}
	s.codexWorkers = map[string]*codexWorkerJob{"attempt": job}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- s.Shutdown(ctx) }()
	select {
	case <-cancelRequested:
	case <-ctx.Done():
		t.Fatal("shutdown did not request cancellation")
	}
	select {
	case <-l.closed:
		t.Fatal("listener closed before worker termination")
	case err := <-shutdownDone:
		t.Fatalf("Shutdown returned early: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	job.exitConfirmed = true
	close(job.done)
	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("shutdown did not finish after worker termination")
	}
	select {
	case <-l.closed:
	default:
		t.Fatal("shutdown did not close the listener")
	}
}

func TestCodexWorkerUnknownOutcomeHoldsAdmissionAndListener(t *testing.T) {
	s, dir, workspace := workerServerFixtureState(t)
	l := serveWorkerShutdownFixture(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	job := &codexWorkerJob{done: make(chan struct{}), cancel: cancel}
	s.codexWorkers = map[string]*codexWorkerJob{"old": job}
	fake := &harness.Fake{NameValue: "codex-exec", Caps: harness.Capabilities{Launch: true, Cancel: true},
		Script: harness.FakeScript{Hang: true, IgnoreCancel: true}}
	defer fake.Finish()
	req := harness.Request{RequestID: "request", TaskID: "task", AttemptID: "old", OfferingID: "fixture",
		Harness: fake.Name(), Model: "fixture-model", Workspace: workspace, Prompt: "read the fixture",
		ApprovalMode: harness.ApprovalModeUnattended,
		Approval:     &harness.ApprovalBinding{ApprovalID: "fixture", PayloadHash: "fixture"},
		Limits:       harness.Limits{Timeout: 20 * time.Millisecond, CancelGrace: 20 * time.Millisecond}}
	go job.run(ctx, fake, req)
	waitWorkerJob(t, s, "old")
	receipts := job.recorder.Receipts()
	if fake.Starts() != 1 || !fake.Cancelled() || job.exitConfirmed || receipts[len(receipts)-1].State != harness.StateUnknown {
		t.Fatalf("unconfirmed cancellation = %+v, confirmed = %v", receipts, job.exitConfirmed)
	}
	w := workerPost(t, s, context.Background(), workspace, "second")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "reconciliation") {
		t.Fatalf("unresolved admission = %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
		t.Fatal("unresolved worker released the slot")
	}
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/codex-workers/old", nil))
	if !strings.Contains(w.Body.String(), `"exit_confirmed":false`) {
		t.Fatalf("status = %s", w.Body)
	}
	if err := s.Shutdown(context.Background()); err == nil {
		t.Fatal("unknown exit counted as shutdown completion")
	}
	select {
	case <-l.closed:
		t.Fatal("unknown exit closed the listener")
	default:
	}
}

func TestCodexWorkerShutdownDeadlineKeepsListenerOpen(t *testing.T) {
	s, _, _ := workerServerFixtureState(t)
	l := serveWorkerShutdownFixture(t, s)
	job := &codexWorkerJob{done: make(chan struct{}), cancel: func() {}}
	s.codexWorkers = map[string]*codexWorkerJob{"attempt": job}
	defer func() { job.exitConfirmed = true; close(job.done) }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown deadline = %v", err)
	}
	select {
	case <-l.closed:
		t.Fatal("shutdown deadline closed the listener")
	default:
	}
}

func reopenWorkerFixture(t *testing.T, s *Server, dir string) *Server {
	t.Helper()
	// Simulate the old backend exiting only after its fake processes finish.
	for _, job := range s.codexWorkers {
		select {
		case <-job.done:
		default:
			t.Fatal("restart fixture still supervising a worker")
		}
	}
	if err := s.codexWorkerStore.close(); err != nil {
		t.Fatal(err)
	}
	restored := &Server{instanceStore: s.instanceStore, mux: http.NewServeMux()}
	if err := restored.initCodexWorkers(filepath.Join(dir, "workers.db")); err != nil {
		t.Fatal(err)
	}
	restored.registerRoutes()
	t.Cleanup(func() { _ = restored.stopCodexWorkers(context.Background()); _ = restored.codexWorkerStore.close() })
	return restored
}

func TestCodexWorkerRestartAndExplicitRetryPreserveOutcome(t *testing.T) {
	s, dir, workspace := workerServerFixture(t)
	if w := workerPost(t, s, context.Background(), workspace, "first"); w.Code != http.StatusAccepted {
		t.Fatal(w.Body)
	}
	first := waitWorkerJob(t, s, "first").recorder.snapshot()
	restored := reopenWorkerFixture(t, s, dir)
	prior := restored.codexWorkers["first"].recorder.snapshot()
	if !prior.ExitConfirmed || prior.SupervisorID != first.SupervisorID || len(prior.Receipts) != 3 || prior.Receipts[2].State != harness.StateSucceeded {
		t.Fatalf("restored = %+v", prior)
	}
	if w := workerPost(t, restored, context.Background(), workspace, "first"); w.Code != http.StatusConflict {
		t.Fatal("duplicate accepted")
	}
	if w := workerPost(t, restored, context.Background(), workspace, "second"); w.Code != http.StatusConflict {
		t.Fatal("implicit retry accepted")
	}
	for _, task := range []string{"other-task", "task"} {
		body, _ := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: task, AttemptID: "second", RetryOf: "first", Workspace: workspace, Prompt: "fixture retry"})
		w := httptest.NewRecorder()
		restored.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(body))))
		if task != "task" {
			if w.Code != http.StatusConflict {
				t.Fatal("retry identity mismatch accepted")
			}
			continue
		}
		if w.Code != http.StatusAccepted {
			t.Fatalf("retry = %d %s", w.Code, w.Body)
		}
	}
	second := waitWorkerJob(t, restored, "second").recorder.snapshot()
	if second.SupervisorID == first.SupervisorID || second.RetryOf != "first" || len(second.Receipts) != 3 {
		t.Fatalf("retry = %+v", second)
	}
	if len(restored.codexWorkers["first"].recorder.Receipts()) != 3 {
		t.Fatal("prior outcome changed")
	}
	data, _ := os.ReadFile(filepath.Join(dir, "attempts"))
	if string(data) != "attempt\nattempt\n" {
		t.Fatalf("launches = %q", data)
	}
}

func TestCodexWorkerRestartUnreconciledAttemptsBlockAndFence(t *testing.T) {
	for _, state := range []harness.State{"", harness.StateDispatching, harness.StateStarted, harness.StateCancelRequested} {
		t.Run(string(state), func(t *testing.T) {
			s, dir, workspace := workerServerFixtureState(t)
			record := codexWorkerRecord{RequestID: "request", TaskID: "task", AttemptID: "old", Instance: "fixture", SupervisorID: s.codexWorkerStore.owner,
				OfferingID: "fixture-offering", ApprovalID: "fixture-approval",
				Deadline: time.Now().Add(time.Minute), Preflight: adapter.CodexExecPreflight{Harness: "codex-exec", Model: "fixture-model", Workspace: workspace}}
			rec := &codexWorkerRecorder{store: s.codexWorkerStore, record: record}
			if err := rec.admit(context.Background()); err != nil {
				t.Fatal(err)
			}
			receipt := harness.Receipt{RequestID: "request", TaskID: "task", AttemptID: "old", State: state, At: time.Now().UTC()}
			if state != "" {
				if err := rec.Record(context.Background(), receipt); err != nil {
					t.Fatal(err)
				}
			}
			restored := reopenWorkerFixture(t, s, dir)
			job := restored.codexWorkers["old"]
			receipts := job.recorder.Receipts()
			last := receipts[len(receipts)-1]
			if job.exitConfirmed || last.State != harness.StateUnknown || last.OfferingID != record.OfferingID || last.ApprovalID != record.ApprovalID {
				t.Fatalf("recovery = %+v", receipts)
			}
			receipt.State = harness.StateSucceeded
			if err := rec.Record(context.Background(), receipt); err == nil {
				t.Fatal("old supervisor overwrote recovery")
			}
			if w := workerPost(t, restored, context.Background(), workspace, "new"); w.Code != http.StatusConflict {
				t.Fatal("unknown released admission")
			}
			if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
				t.Fatal("recovery launched worker")
			}
			again := reopenWorkerFixture(t, restored, dir)
			againReceipts := again.codexWorkers["old"].recorder.Receipts()
			if len(againReceipts) != len(receipts) {
				t.Fatal("restart duplicated terminal receipt")
			}
			if last := againReceipts[len(againReceipts)-1]; last.OfferingID != record.OfferingID || last.ApprovalID != record.ApprovalID {
				t.Fatal("repeated recovery lost approval identity")
			}
		})
	}
}

func TestCodexWorkerCancelRequestedPersistsUntilVerifiedExit(t *testing.T) {
	s, dir, workspace := workerServerFixtureState(t)
	ctx, cancel := context.WithCancel(context.Background())
	job := &codexWorkerJob{done: make(chan struct{}), cancel: cancel}
	job.recorder.store = s.codexWorkerStore
	job.recorder.record = codexWorkerRecord{RequestID: "request", TaskID: "task", AttemptID: "delayed", SupervisorID: s.codexWorkerStore.owner}
	if err := job.recorder.admit(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.codexWorkers["delayed"] = job
	fake := &harness.Fake{NameValue: "codex-exec", Caps: harness.Capabilities{Launch: true, Cancel: true}, Script: harness.FakeScript{Hang: true, CancelDelay: 200 * time.Millisecond}}
	defer fake.Finish()
	req := harness.Request{RequestID: "request", TaskID: "task", AttemptID: "delayed", OfferingID: "fixture", Harness: fake.Name(), Model: "fixture-model", Workspace: workspace,
		ApprovalMode: harness.ApprovalModeUnattended, Approval: &harness.ApprovalBinding{ApprovalID: "fixture", PayloadHash: "fixture"}, Limits: harness.Limits{Timeout: time.Second}}
	go job.run(ctx, fake, req)
	deadline := time.Now().Add(time.Second)
	for len(job.recorder.Receipts()) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("not started")
		}
		time.Sleep(time.Millisecond)
	}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/codex-workers/delayed/cancel", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"cancel_requested"`) || !strings.Contains(w.Body.String(), `"exit_confirmed":false`) {
		t.Fatalf("cancel status = %d %s", w.Code, w.Body)
	}
	for {
		var data []byte
		if err := s.codexWorkerStore.db.QueryRow(`SELECT record FROM codex_workers WHERE attempt_id = 'delayed'`).Scan(&data); err != nil {
			t.Fatal(err)
		}
		var persisted codexWorkerRecord
		if err := json.Unmarshal(data, &persisted); err != nil {
			t.Fatal(err)
		}
		if persisted.Receipts[len(persisted.Receipts)-1].State == harness.StateCancelRequested {
			if persisted.ExitConfirmed {
				t.Fatal("cancel request confirmed exit")
			}
			select {
			case <-job.done:
				t.Fatal("cancel completed before exit")
			default:
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no persisted cancel request")
		}
		time.Sleep(time.Millisecond)
	}
	waitWorkerJob(t, s, "delayed")
	receipts := job.recorder.Receipts()
	terminals := 0
	for _, receipt := range receipts {
		if receipt.State.Terminal() {
			terminals++
		}
	}
	if terminals != 1 || !job.exitConfirmed || receipts[len(receipts)-1].State != harness.StateCancelled || fake.Starts() != 1 {
		t.Fatalf("final receipts = %+v", receipts)
	}
	restored := reopenWorkerFixture(t, s, dir)
	if !restored.codexWorkers["delayed"].exitConfirmed {
		t.Fatal("confirmed cancellation lost on restart")
	}
}

func TestCodexWorkerExchangeBudgetDoesNotOverrideOwnedDeadline(t *testing.T) {
	s, dir, workspace := workerServerFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "hang"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := adapter.NewCodexExec(context.Background(), filepath.Join(dir, "config.json"), workspace)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &codexWorkerJob{preflight: a.Preflight(), done: make(chan struct{}), cancel: cancel}
	job.recorder.store = s.codexWorkerStore
	job.recorder.record = codexWorkerRecord{RequestID: "request", TaskID: "task", AttemptID: "long", SupervisorID: s.codexWorkerStore.owner, Preflight: a.Preflight(), Deadline: time.Now().Add(250 * time.Millisecond)}
	if err := job.recorder.admit(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.codexWorkers["long"] = job
	req := harness.Request{RequestID: "request", TaskID: "task", AttemptID: "long", OfferingID: "fixture", Harness: a.Name(), Model: "fixture-model", Workspace: workspace, Prompt: "long fake turn",
		ApprovalMode: harness.ApprovalModeUnattended, Approval: &harness.ApprovalBinding{ApprovalID: "fixture", PayloadHash: "fixture"}, Limits: harness.Limits{Timeout: 3 * time.Second}}
	go job.run(ctx, a, req)
	exchangeCtx, stop := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer stop()
	<-exchangeCtx.Done()
	select {
	case <-job.done:
		t.Fatal("exchange timeout ended owned worker")
	default:
	}
	waitWorkerJob(t, s, "long")
	receipts := job.recorder.Receipts()
	terminals := 0
	for _, receipt := range receipts {
		if receipt.State.Terminal() {
			terminals++
		}
	}
	if terminals != 1 || !job.exitConfirmed || receipts[len(receipts)-1].State != harness.StateCancelled {
		t.Fatalf("deadline receipts = %+v", receipts)
	}
	restored := reopenWorkerFixture(t, s, dir)
	if len(restored.codexWorkers["long"].recorder.Receipts()) != len(receipts) {
		t.Fatal("recovery duplicated receipt")
	}
	data, _ := os.ReadFile(filepath.Join(dir, "attempts"))
	if string(data) != "attempt\n" {
		t.Fatalf("blind resume = %q", data)
	}
}

func TestCodexWorkerPersistenceFailurePreventsLaunch(t *testing.T) {
	s, dir, workspace := workerServerFixtureState(t)
	if err := s.codexWorkerStore.db.Close(); err != nil {
		t.Fatal(err)
	}
	w := workerPost(t, s, context.Background(), workspace, "attempt")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("admission = %d %s", w.Code, w.Body)
	}
	if len(s.codexWorkers) != 0 {
		t.Fatal("failed admission retained a worker")
	}
	if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
		t.Fatal("failed persistence launched worker")
	}
}

// This subprocess touches only a temporary fixture store, never a runtime.
func TestCodexWorkerStoreOwnershipHelper(t *testing.T) {
	path := os.Getenv("EYRIE_TEST_WORKER_STORE")
	if path == "" {
		t.Skip("subprocess fixture")
	}
	s := &Server{}
	err := s.initCodexWorkers(path)
	if os.Getenv("EYRIE_TEST_WORKER_SEED") == "1" {
		if err != nil {
			t.Fatal(err)
		}
		rec := codexWorkerRecorder{store: s.codexWorkerStore, record: codexWorkerRecord{RequestID: "request", TaskID: "task", AttemptID: "orphan", SupervisorID: s.codexWorkerStore.owner}}
		if err := rec.admit(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := rec.Record(context.Background(), harness.Receipt{RequestID: "request", TaskID: "task", AttemptID: "orphan", State: harness.StateStarted}); err != nil {
			t.Fatal(err)
		}
		// Exit without closing the store, as a backend crash would.
		os.Exit(0)
	}
	if !errors.Is(err, errCodexWorkerStoreOwned) {
		if err == nil {
			s.codexWorkerStore.close()
		}
		t.Fatalf("competing backend = %v", err)
	}
}

func workerStoreSubprocess(t *testing.T, path string, seed bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestCodexWorkerStoreOwnershipHelper$")
	seedFlag := "0"
	if seed {
		seedFlag = "1"
	}
	cmd.Env = append(os.Environ(), "EYRIE_TEST_WORKER_STORE="+path, "EYRIE_TEST_WORKER_SEED="+seedFlag)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("store subprocess = %v: %s", err, out)
	}
}

func TestCodexWorkerStoreExclusiveOwnershipPreservesLiveWorker(t *testing.T) {
	s, dir, workspace := workerServerFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "hang"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if w := workerPost(t, s, context.Background(), workspace, "live"); w.Code != http.StatusAccepted {
		t.Fatal(w.Body)
	}
	job := s.codexWorkers["live"]
	deadline := time.Now().Add(time.Second)
	for len(job.recorder.Receipts()) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("worker did not start")
		}
		time.Sleep(time.Millisecond)
	}
	before := job.recorder.snapshot()
	competing := &Server{}
	if err := competing.initCodexWorkers(filepath.Join(dir, "workers.db")); !errors.Is(err, errCodexWorkerStoreOwned) {
		t.Fatalf("same-process competitor = %v", err)
	}
	alias := filepath.Join(dir, "worker-alias.db")
	if err := os.Symlink(filepath.Join(dir, "workers.db"), alias); err != nil {
		t.Fatal(err)
	}
	if err := competing.initCodexWorkers(alias); !errors.Is(err, errCodexWorkerStoreOwned) {
		t.Fatalf("database alias bypassed ownership: %v", err)
	}
	workerStoreSubprocess(t, filepath.Join(dir, "workers.db"), false)
	var data []byte
	if err := s.codexWorkerStore.db.QueryRow(`SELECT record FROM codex_workers WHERE attempt_id = 'live'`).Scan(&data); err != nil {
		t.Fatal(err)
	}
	var after codexWorkerRecord
	if err := json.Unmarshal(data, &after); err != nil {
		t.Fatal(err)
	}
	if after.SupervisorID != before.SupervisorID || len(after.Receipts) != len(before.Receipts) {
		t.Fatal("competitor changed live worker receipts")
	}
	job.requestCancellation()
	waitWorkerJob(t, s, "live")
	if !job.exitConfirmed {
		t.Fatal("competitor prevented terminal persistence")
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	restored := reopenWorkerFixture(t, s, dir)
	if !restored.codexWorkers["live"].exitConfirmed {
		t.Fatal("confirmed outcome lost")
	}
}

func TestCodexWorkerStoreCrashReleasesOwnershipBeforeRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workers.db")
	workerStoreSubprocess(t, path, true)
	s := &Server{}
	if err := s.initCodexWorkers(path); err != nil {
		t.Fatal(err)
	}
	defer s.codexWorkerStore.close()
	job := s.codexWorkers["orphan"]
	receipts := job.recorder.Receipts()
	if job.exitConfirmed || len(receipts) != 2 || receipts[1].State != harness.StateUnknown {
		t.Fatalf("recovery = %+v", receipts)
	}
}

func TestCodexWorkerStoreOwnershipSurvivesUnconfirmedShutdown(t *testing.T) {
	s, dir, _ := workerServerFixture(t)
	job := &codexWorkerJob{done: make(chan struct{}), cancel: func() {}}
	s.codexWorkers["owned"] = job
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err := s.Shutdown(ctx)
	// Always release the fake worker, even if this assertion fails.
	job.exitConfirmed = true
	close(job.done)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown = %v", err)
	}
	competing := &Server{}
	if err := competing.initCodexWorkers(filepath.Join(dir, "workers.db")); !errors.Is(err, errCodexWorkerStoreOwned) {
		t.Fatalf("unconfirmed shutdown released ownership: %v", err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCodexWorkerStoreFailedStartupReleasesOwnership(t *testing.T) {
	s, dir, _ := workerServerFixture(t)
	s.cfg.Dashboard.Host = "127.0.0.1"
	s.cfg.Dashboard.Port = -1 // Invalid address fails before opening a socket.
	if err := s.Start(); err == nil {
		t.Fatal("invalid listener started")
	}
	restored := reopenWorkerFixture(t, s, dir)
	if restored.codexWorkerStore == nil {
		t.Fatal("failed startup retained ownership")
	}
}

func TestCodexWorkerHistoricalAttemptsDoNotConsumeAdmission(t *testing.T) {
	s, dir, workspace := workerServerFixture(t)
	for i := 0; i < 128; i++ {
		id := fmt.Sprintf("history-%d", i)
		job := &codexWorkerJob{done: make(chan struct{}), cancel: func() {}, exitConfirmed: true}
		job.recorder.store = s.codexWorkerStore
		job.recorder.record = codexWorkerRecord{RequestID: "history", TaskID: id, AttemptID: id, SupervisorID: s.codexWorkerStore.owner}
		if err := job.recorder.admit(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := job.recorder.Record(context.Background(), harness.Receipt{RequestID: "history", TaskID: id, AttemptID: id, State: harness.StateSucceeded}); err != nil {
			t.Fatal(err)
		}
		close(job.done)
		s.codexWorkers[id] = job
	}
	if w := workerPost(t, s, context.Background(), workspace, "new"); w.Code != http.StatusAccepted {
		t.Fatalf("admission after history = %d %s", w.Code, w.Body)
	}
	waitWorkerJob(t, s, "new")
	restored := reopenWorkerFixture(t, s, dir)
	if len(restored.codexWorkers) != 129 {
		t.Fatal("restart lost history")
	}
	if w := workerPost(t, restored, context.Background(), workspace, "history-0"); w.Code != http.StatusConflict {
		t.Fatal("historical duplicate admitted")
	}
	body, _ := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "retry", RetryOf: "new", Workspace: workspace, Prompt: "fixture retry"})
	w := httptest.NewRecorder()
	restored.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(body))))
	if w.Code != http.StatusAccepted {
		t.Fatalf("retry after restart = %d %s", w.Code, w.Body)
	}
	waitWorkerJob(t, restored, "retry")
	if len(restored.codexWorkers["history-0"].recorder.Receipts()) != 1 {
		t.Fatal("admission changed history")
	}
}

func TestCodexWorkerStoreRecoveryFailureReleasesOwnership(t *testing.T) {
	s, dir, _ := workerServerFixture(t)
	if _, err := s.codexWorkerStore.db.Exec(`INSERT INTO codex_workers (attempt_id, record) VALUES ('invalid', 'invalid JSON')`); err != nil {
		t.Fatal(err)
	}
	if err := s.codexWorkerStore.close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		failed := &Server{}
		err := failed.initCodexWorkers(filepath.Join(dir, "workers.db"))
		if err == nil {
			failed.codexWorkerStore.close()
			t.Fatal("invalid record recovered")
		}
		if errors.Is(err, errCodexWorkerStoreOwned) {
			t.Fatal("failed recovery retained ownership")
		}
	}
}

func TestCodexWorkerStoreRefusesDanglingDatabaseSymlink(t *testing.T) {
	for _, mode := range []string{"absolute", "relative", "chain"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path, target := filepath.Join(dir, "codex.db"), filepath.Join(dir, "target.db")
			link := target
			if mode == "relative" {
				link = "target.db"
			}
			if mode == "chain" {
				link = filepath.Join(dir, "middle.db")
				if err := os.Symlink("target.db", link); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(link, path); err != nil {
				t.Fatal(err)
			}
			refused := &Server{}
			if err := refused.initCodexWorkers(path); !errors.Is(err, errCodexWorkerStoreDanglingSymlink) {
				if err == nil {
					refused.codexWorkerStore.close()
				}
				t.Fatalf("dangling symlink admitted: %v", err)
			}
			for _, name := range []string{target, path + ".lock", target + ".lock"} {
				if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("refusal created %s: %v", filepath.Base(name), err)
				}
			}
			owner := &Server{}
			if err := owner.initCodexWorkers(target); err != nil {
				t.Fatal(err)
			}
			defer owner.codexWorkerStore.close()
			// Once the target exists, the same alias uses the target's held lock.
			if err := refused.initCodexWorkers(path); !errors.Is(err, errCodexWorkerStoreOwned) {
				if err == nil {
					refused.codexWorkerStore.close()
				}
				t.Fatalf("alias changed lock identity after creation: %v", err)
			}
		})
	}
}

func TestCodexWorkerNotDispatchedRetainsApprovalIdentity(t *testing.T) {
	s, dir, workspace := workerServerFixture(t)
	fake := &harness.Fake{NameValue: "codex-exec", Caps: harness.Capabilities{Launch: true, Cancel: true, Models: []string{"other-model"}}}
	req := harness.Request{RequestID: "request", TaskID: "task", AttemptID: "refused", OfferingID: "fixture-offering",
		Harness: fake.Name(), Model: "fixture-model", Workspace: workspace, Prompt: "read the fixture",
		ApprovalMode: harness.ApprovalModeUnattended, Approval: &harness.ApprovalBinding{ApprovalID: "fixture-approval", PayloadHash: "fixture-hash"},
		Limits: harness.Limits{Timeout: time.Minute}}
	ctx, cancel := context.WithCancel(context.Background())
	job := &codexWorkerJob{done: make(chan struct{}), cancel: cancel}
	job.recorder.store = s.codexWorkerStore
	job.recorder.record = codexWorkerRecord{RequestID: req.RequestID, TaskID: req.TaskID, AttemptID: req.AttemptID,
		OfferingID: req.OfferingID, ApprovalID: req.Approval.ApprovalID, SupervisorID: s.codexWorkerStore.owner}
	if err := job.recorder.admit(ctx); err != nil {
		t.Fatal(err)
	}
	s.codexWorkers[req.AttemptID] = job
	job.run(ctx, fake, req)
	receipts := job.recorder.Receipts()
	if fake.Starts() != 0 || !job.exitConfirmed || len(receipts) != 1 || receipts[0].State != harness.StateFailed ||
		receipts[0].OfferingID != req.OfferingID || receipts[0].ApprovalID != req.Approval.ApprovalID {
		t.Fatalf("pre-dispatch failure lost identity: %+v", receipts)
	}
	restored := reopenWorkerFixture(t, s, dir)
	recovered := restored.codexWorkers[req.AttemptID].recorder.Receipts()
	if len(recovered) != 1 || recovered[0].OfferingID != req.OfferingID || recovered[0].ApprovalID != req.Approval.ApprovalID {
		t.Fatalf("failed receipt changed on restart: %+v", recovered)
	}
}

func TestCodexWorkerContainmentFailureStatusAndShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	job := &codexWorkerJob{done: make(chan struct{}), cancel: cancel}
	fake := &harness.Fake{NameValue: "codex-exec", Caps: harness.Capabilities{Launch: true, Cancel: true}, Script: harness.FakeScript{Result: harness.Result{State: harness.StateUnknown, Containment: "escape suspected"}}}
	defer fake.Finish()
	req := harness.Request{RequestID: "request", TaskID: "task", AttemptID: "attempt", OfferingID: "fixture", Harness: "codex-exec", Model: "fixture-model", Workspace: t.TempDir(), Prompt: "read", ApprovalMode: harness.ApprovalModeUnattended, Approval: &harness.ApprovalBinding{ApprovalID: "fixture", PayloadHash: "fixture"}, Limits: harness.Limits{Timeout: time.Second}}
	go job.run(ctx, fake, req)
	select {
	case <-job.done:
	case <-time.After(2 * time.Second):
		t.Fatal("containment failure did not finalize")
	}
	if job.exitConfirmed || job.containment != "escape suspected" {
		t.Fatalf("exit=%t containment=%s", job.exitConfirmed, job.containment)
	}
	s := &Server{codexWorkers: map[string]*codexWorkerJob{"attempt": job}}
	r := httptest.NewRequest(http.MethodGet, "/api/codex-workers/attempt", nil)
	r.SetPathValue("attempt", "attempt")
	w := httptest.NewRecorder()
	s.handleCodexWorkerStatus(w, r)
	if !strings.Contains(w.Body.String(), `"containment":"escape suspected"`) || !strings.Contains(w.Body.String(), `"exit_confirmed":false`) {
		t.Fatalf("status=%s", w.Body)
	}
	if err := s.stopCodexWorkers(context.Background()); err == nil {
		t.Fatal("escape allowed shutdown success")
	}
	if !s.codexWorkerClosed {
		t.Fatal("shutdown did not close admission")
	}
}

func TestCodexWorkerUncontainedPreflightBlocksFurtherProbes(t *testing.T) {
	s, _, workspace := workerServerFixtureState(t)
	calls := 0
	preflight := func(context.Context, string, string) (*adapter.CodexExec, error) {
		calls++
		return nil, errors.Join(harness.ErrUnsupported, adapter.ErrCodexWorkerEscapeSuspected)
	}
	send := func(attempt string) *httptest.ResponseRecorder {
		payload, _ := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: attempt, Workspace: workspace, Prompt: "read"})
		r := httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(payload)))
		r.SetPathValue("name", "fixture")
		w := httptest.NewRecorder()
		s.handleCodexWorkerUsing(w, r, preflight)
		return w
	}
	if w := send("preflight"); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("preflight=%d %s", w.Code, w.Body)
	}
	job := s.codexWorkers["preflight"]
	if job == nil || job.exitConfirmed || job.containment != "escape suspected" {
		t.Fatalf("quarantine=%+v", job)
	}
	if w := send("next"); w.Code != http.StatusConflict {
		t.Fatalf("next=%d %s", w.Code, w.Body)
	}
	if calls != 1 {
		t.Fatalf("probed quarantined project %d times", calls)
	}
	// Preflight is supervised before dispatch, so its unconfirmed exit must
	// survive restart with the same containment warning and admission fence.
	restored := reopenWorkerFixture(t, s, filepath.Dir(workspace))
	job = restored.codexWorkers["preflight"]
	if job == nil || job.exitConfirmed || job.containment != "escape suspected" {
		t.Fatalf("restored preflight quarantine = %+v", job)
	}
	if w := workerPost(t, restored, context.Background(), workspace, "next"); w.Code != http.StatusConflict {
		t.Fatalf("restored preflight admission = %d %s", w.Code, w.Body)
	}
}

func TestCodexWorkerShutdownDeadlineDuringPreflight(t *testing.T) {
	s, _, workspace := workerServerFixtureState(t)
	started, release, cancelled := make(chan struct{}), make(chan struct{}), make(chan struct{})
	requestDone := make(chan struct{})
	preflight := func(ctx context.Context, _, _ string) (*adapter.CodexExec, error) {
		close(started)
		go func() { <-ctx.Done(); close(cancelled) }()
		<-release // Simulate slow cleanup even after cancellation.
		return &adapter.CodexExec{}, nil
	}
	go func() {
		defer close(requestDone)
		payload, _ := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "probe", Workspace: workspace, Prompt: "read"})
		r := httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(payload)))
		r.SetPathValue("name", "fixture")
		w := httptest.NewRecorder()
		s.handleCodexWorkerUsing(w, r, preflight)
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("cancelled preflight dispatch=%d %s", w.Code, w.Body)
		}
	}()
	<-started
	shutdownDone := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	go func() { shutdownDone <- s.stopCodexWorkers(ctx) }()
	var shutdownErr error
	timely := true
	select {
	case shutdownErr = <-shutdownDone:
	case <-time.After(300 * time.Millisecond):
		timely = false
	}
	close(release)
	<-requestDone
	if !timely {
		<-shutdownDone
		t.Fatal("shutdown blocked on the preflight mutex past its deadline")
	}
	if !errors.Is(shutdownErr, context.DeadlineExceeded) {
		t.Fatalf("shutdown=%v", shutdownErr)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel preflight")
	}
	if err := s.stopCodexWorkers(context.Background()); err != nil {
		t.Fatalf("shutdown after confirmed preflight exit=%v", err)
	}
}

func TestCodexWorkerPreflightReservationCancelRoute(t *testing.T) {
	s, _, workspace := workerServerFixtureState(t)
	started, release := make(chan struct{}), make(chan struct{})
	var probeCtx context.Context
	send := func(attempt string, preflight func(context.Context, string, string) (*adapter.CodexExec, error)) *httptest.ResponseRecorder {
		payload, _ := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: attempt, Workspace: workspace, Prompt: "read"})
		r := httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(payload)))
		r.SetPathValue("name", "fixture")
		w := httptest.NewRecorder()
		s.handleCodexWorkerUsing(w, r, preflight)
		return w
	}
	requestDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		requestDone <- send("probe", func(ctx context.Context, _, _ string) (*adapter.CodexExec, error) {
			probeCtx = ctx
			close(started)
			<-release
			return &adapter.CodexExec{}, nil
		})
	}()
	<-started
	t.Cleanup(func() {
		close(release)
		w := <-requestDone
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("cancelled preflight dispatch=%d %s", w.Code, w.Body)
		}
		if w := send("next", func(context.Context, string, string) (*adapter.CodexExec, error) {
			return nil, harness.ErrUnsupported
		}); w.Code != http.StatusUnprocessableEntity {
			t.Errorf("admission after probe cleanup=%d %s", w.Code, w.Body)
		}
	})
	if w := send("next", func(context.Context, string, string) (*adapter.CodexExec, error) {
		t.Error("second preflight entered the reserved slot")
		return nil, harness.ErrUnsupported
	}); w.Code != http.StatusConflict {
		t.Fatalf("competing admission=%d %s", w.Code, w.Body)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/codex-workers/probe/cancel", nil)
	r.SetPathValue("attempt", "probe")
	w := httptest.NewRecorder()
	s.handleCodexWorkerStatus(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"finalized":false`) || probeCtx.Err() != context.Canceled {
		t.Fatalf("preflight cancel=%d %s context=%v", w.Code, w.Body, probeCtx.Err())
	}
	// Cancellation is a signal, not exit proof. Admission stays reserved
	// until the probe returns from cleanup, even though cancellation won.
	if w := send("next", func(context.Context, string, string) (*adapter.CodexExec, error) {
		t.Error("cancel released admission before probe cleanup")
		return nil, harness.ErrUnsupported
	}); w.Code != http.StatusConflict {
		t.Fatalf("admission during cancelled cleanup=%d %s", w.Code, w.Body)
	}
}

type reapingWorkerAdapter struct {
	*harness.Fake
	reaping, reaped chan struct{}
}

func (a *reapingWorkerAdapter) WaitForExit(ctx context.Context) error {
	close(a.reaping)
	select {
	case <-a.reaped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestCodexWorkerLateReapReleasesSlotWithoutChangingOutcome(t *testing.T) {
	s, _, workspace := workerServerFixtureState(t)
	ctx, cancel := context.WithCancel(context.Background())
	job := &codexWorkerJob{done: make(chan struct{}), finalized: make(chan struct{}), cancel: cancel}
	s.codexWorkers = map[string]*codexWorkerJob{"old": job}
	a := &reapingWorkerAdapter{Fake: &harness.Fake{NameValue: "codex-exec", Caps: harness.Capabilities{Launch: true, Cancel: true},
		Script: harness.FakeScript{Result: harness.Result{State: harness.StateUnknown, Containment: "escape suspected"}}},
		reaping: make(chan struct{}), reaped: make(chan struct{}),
	}
	defer a.Finish()
	req := harness.Request{RequestID: "request", TaskID: "task", AttemptID: "old", OfferingID: "fixture", Harness: "codex-exec", Model: "fixture-model", Workspace: workspace, Prompt: "read", ApprovalMode: harness.ApprovalModeUnattended, Approval: &harness.ApprovalBinding{ApprovalID: "fixture", PayloadHash: "fixture"}, Limits: harness.Limits{Timeout: time.Second}}
	go job.run(ctx, a, req)
	<-a.reaping
	status := httptest.NewRecorder()
	statusRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	statusRequest.SetPathValue("attempt", "old")
	s.handleCodexWorkerStatus(status, statusRequest)
	if !strings.Contains(status.Body.String(), `"finalized":true`) || !strings.Contains(status.Body.String(), `"exit_confirmed":false`) || !strings.Contains(status.Body.String(), `"containment":"escape suspected"`) {
		t.Fatalf("unreaped status=%s", status.Body)
	}
	select {
	case <-job.done:
		t.Fatal("freed admission before reaping")
	default:
	}
	if w := workerPost(t, s, context.Background(), workspace, "next"); w.Code != http.StatusConflict {
		t.Fatalf("unreaped admission=%d %s", w.Code, w.Body)
	}
	close(a.reaped)
	waitWorkerJob(t, s, "old")
	if !job.exitConfirmed {
		t.Fatal("late reap did not confirm exit")
	}
	receipts := job.recorder.Receipts()
	if len(receipts) != 3 || receipts[2].State != harness.StateUnknown || receipts[2].Containment != "escape suspected" {
		t.Fatalf("outcome changed: %+v", receipts)
	}
	data, _ := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "next", Workspace: workspace, Prompt: "read"})
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(data)))
	r.SetPathValue("name", "fixture")
	w := httptest.NewRecorder()
	called := false
	s.handleCodexWorkerUsing(w, r, func(context.Context, string, string) (*adapter.CodexExec, error) {
		called = true
		return nil, harness.ErrUnsupported
	})
	if !called || w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("reaped admission=%d called=%t", w.Code, called)
	}
}

func TestCodexWorkerRestoredContainmentStatus(t *testing.T) {
	for _, tc := range []struct {
		containment string
		state       harness.State
		confirmed   bool
	}{
		{"contained", harness.StateSucceeded, true},
		{"escape suspected", harness.StateUnknown, false},
	} {
		t.Run(tc.containment, func(t *testing.T) {
			s, dir, workspace := workerServerFixtureState(t)
			job := &codexWorkerJob{done: make(chan struct{}), cancel: func() {}}
			job.recorder.store = s.codexWorkerStore
			job.recorder.record = codexWorkerRecord{RequestID: "request", TaskID: "task", AttemptID: "prior", Instance: "fixture", SupervisorID: s.codexWorkerStore.owner,
				Preflight: adapter.CodexExecPreflight{Workspace: workspace, Harness: "codex-exec"}}
			if err := job.recorder.admit(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := job.recorder.Record(context.Background(), harness.Receipt{RequestID: "request", TaskID: "task", AttemptID: "prior", State: tc.state, Containment: tc.containment}); err != nil {
				t.Fatal(err)
			}
			close(job.done)
			s.codexWorkers["prior"] = job
			restored := reopenWorkerFixture(t, s, dir)
			w := httptest.NewRecorder()
			restored.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/codex-workers/prior", nil))
			var status struct {
				Containment   string `json:"containment"`
				Done          bool   `json:"done"`
				Finalized     bool   `json:"finalized"`
				ExitConfirmed bool   `json:"exit_confirmed"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusOK || status.Containment != tc.containment || !status.Finalized || status.Done != tc.confirmed || status.ExitConfirmed != tc.confirmed {
				t.Fatalf("restored status = %d %s", w.Code, w.Body)
			}
			if !tc.confirmed {
				if w := workerPost(t, restored, context.Background(), workspace, "next"); w.Code != http.StatusConflict {
					t.Fatalf("restored escape released admission: %d %s", w.Code, w.Body)
				}
			}
		})
	}
}

func TestCodexWorkerScopedPreflightRejectionNeverConsumesApproval(t *testing.T) {
	for _, reason := range []string{"unsupported", "cancelled", "escape", "persistence"} {
		t.Run(reason, func(t *testing.T) {
			s, _, workspace := workerServerFixtureState(t)
			input := codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "scoped", Workspace: workspace, Prompt: "read"}
			req := harness.Request{RequestID: input.RequestID, TaskID: input.TaskID, AttemptID: input.AttemptID,
				OfferingID: "selected-offering", Harness: "codex-exec", Model: "selected-model", Workspace: workspace,
				Approval: &harness.ApprovalBinding{ApprovalID: "selected-approval", PayloadHash: "selected-hash"},
				Limits:   harness.Limits{Timeout: adapter.CodexWorkerTimeout}}
			if reason == "persistence" {
				if err := s.codexWorkerStore.db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.SetPathValue("name", "fixture")
			w := httptest.NewRecorder()
			probed, consumed := false, false
			s.admitCodexWorkerUsing(w, r, input, nil, req, func(ctx context.Context) (*adapter.CodexExec, harness.Request, error) {
				probed = true
				if reason == "cancelled" {
					cancel := httptest.NewRequest(http.MethodPost, "/", nil)
					cancel.SetPathValue("attempt", input.AttemptID)
					s.handleCodexWorkerStatus(httptest.NewRecorder(), cancel)
					if ctx.Err() != context.Canceled {
						t.Error("cancel did not reach scoped probe")
					}
					return &adapter.CodexExec{}, req, nil
				}
				err := harness.ErrUnsupported
				if reason == "escape" {
					err = errors.Join(err, adapter.ErrCodexWorkerEscapeSuspected)
				}
				return nil, req, err
			}, func() error { consumed = true; return nil })
			want := http.StatusUnprocessableEntity
			if reason == "cancelled" || reason == "persistence" {
				want = http.StatusServiceUnavailable
			}
			if w.Code != want || consumed || probed != (reason != "persistence") {
				t.Fatalf("rejection = %d, probed = %t, consumed = %t", w.Code, probed, consumed)
			}
			if reason == "escape" {
				job := s.codexWorkers[input.AttemptID]
				if job == nil || job.exitConfirmed || job.containment != "escape suspected" {
					t.Fatal("unconfirmed probe released admission")
				}
				receipts := job.recorder.Receipts()
				if len(receipts) != 1 || receipts[0].ApprovalID != req.Approval.ApprovalID || receipts[0].OfferingID != req.OfferingID || receipts[0].Model != req.Model {
					t.Fatal("quarantine lost selected identity")
				}
			} else if len(s.codexWorkers) != 0 {
				t.Fatal("confirmed rejection retained the slot")
			}
		})
	}
}
