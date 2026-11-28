package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

func codexExecFixture(t *testing.T) (string, string, string, codexConfig) {
	t.Helper()
	dir := t.TempDir()
	workspace := filepath.Join(dir, "workspace")
	home := filepath.Join(dir, "existing-home")
	for _, path := range []string{workspace, home} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	workspace, _ = filepath.EvalSymlinks(workspace)
	home, _ = filepath.EvalSymlinks(home)
	script, err := os.ReadFile("testdata/codex-exec.sh")
	if err != nil {
		t.Fatal(err)
	}
	// Keep the local launcher simple enough for route attestation. The
	// fixture body is interpreted locally and never invokes a real provider.
	bin := filepath.Join(dir, "fake-codex")
	if err := os.WriteFile(bin, script, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := codexConfig{BinaryPath: bin, CWD: workspace, CodexHome: home, Model: "fixture-model", Effort: "medium",
		Sandbox: "workspaceWrite", ApprovalPolicy: "untrusted"}
	path := filepath.Join(dir, "runtime.json")
	writeExecConfig(t, path, cfg)
	return dir, path, workspace, cfg
}

func newCodexExecForTest(t *testing.T, path, workspace string) (*CodexExec, error) {
	t.Helper()
	requireWorkerContainment(t)
	return NewCodexExec(context.Background(), path, workspace)
}

func writeExecConfig(t *testing.T, path string, cfg codexConfig) {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func execRequest(workspace string) harness.Request {
	return harness.Request{RequestID: "request", TaskID: "task", AttemptID: "attempt", OfferingID: "fixture",
		Harness: "codex-exec", Model: "fixture-model", Workspace: workspace, Prompt: "read the fixture",
		ApprovalMode: harness.ApprovalModeUnattended,
		Approval:     &harness.ApprovalBinding{ApprovalID: "fixture-read-only", PayloadHash: "fixture-hash"},
		Limits:       harness.Limits{Timeout: time.Second, CancelGrace: time.Second}}
}

// The harness bounds startup separately. The adapter's short timer starts
// only after the fixture has launched its child and emitted any usage output.
type readyTimeoutCodexExec struct {
	*CodexExec
	dir    string
	ready  chan error
	launch func(codexConfig, []string, string, func(io.Reader) error) (*ownedWorker, error)
}

func (a *readyTimeoutCodexExec) Start(ctx context.Context, req harness.Request) (harness.Handle, error) {
	req.Limits.Timeout = 150 * time.Millisecond
	return a.startUsing(ctx, req, func(cfg codexConfig, args []string, prompt string, consume func(io.Reader) error) (*ownedWorker, error) {
		run, err := a.launch(cfg, args, prompt, consume)
		if err != nil {
			a.ready <- err
			return nil, err
		}
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			_, err := os.Stat(filepath.Join(a.dir, "child"))
			if err == nil || !errors.Is(err, os.ErrNotExist) {
				a.ready <- err
				return run, nil
			}
			select {
			case <-ctx.Done():
				a.ready <- ctx.Err()
				return run, nil // Preserve tracking and cleanup of the accepted launch.
			case <-timer.C:
				a.ready <- errors.New("fixture did not reach its child-ready marker")
				return run, nil
			case <-ticker.C:
			}
		}
	})
}

func runReadyCodexFixtureTimeout(t *testing.T, a *CodexExec, dir string, req harness.Request) (harness.Receipt, error) {
	t.Helper()
	ready := &readyTimeoutCodexExec{CodexExec: a, dir: dir, ready: make(chan error, 1), launch: startOwnedWorker}
	// Include startup and containment in the outer bound, without charging
	// them against the adapter's 150 ms post-readiness timeout.
	req.Limits.Timeout = 10 * time.Second
	req.Limits.CancelGrace = 3 * time.Second
	r, err := harness.Run(context.Background(), ready, &harness.MemoryRecorder{}, nil, req)
	if r.Reason != "runtime confirmed cancellation" {
		err = errors.Join(err, fmt.Errorf("adapter timeout was not confirmed: %s", r.Reason))
	}
	select {
	case readyErr := <-ready.ready:
		err = errors.Join(err, readyErr)
	default:
		err = errors.Join(err, errors.New("fixture never launched"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = errors.Join(err, a.WaitForExit(ctx))
	return r, err
}

func TestCodexExecTimeoutWaitsForFixtureReadiness(t *testing.T) {
	dir, path, workspace, _ := codexExecFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "hang"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, fingerprint, err := readWorkerConfig(path, workspace)
	if err != nil {
		t.Fatal(err)
	}
	a := &CodexExec{cfg: cfg, configPath: path, fingerprint: fingerprint}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	ready := &readyTimeoutCodexExec{CodexExec: a, dir: dir, ready: make(chan error, 1),
		launch: func(cfg codexConfig, args []string, prompt string, consume func(io.Reader) error) (*ownedWorker, error) {
			close(entered)
			<-release
			return startOwnedWorkerUsing(cfg, args, prompt, consume, func(cmd *exec.Cmd, _ string) (workerOwner, error) {
				return &delayedStopWorkerOwner{testWorkerOwner: testWorkerOwner{cmd: cmd, confirm: func() (workerExit, string) {
					return workerExit{Killed: true}, workerContained
				}}, stop: func() error {
					err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
					if errors.Is(err, syscall.ESRCH) {
						return nil
					}
					return err
				}}, nil
			})
		}}
	req := execRequest(workspace)
	req.Limits.Timeout = 10 * time.Second
	result := make(chan harness.Receipt, 1)
	runErr := make(chan error, 1)
	go func() {
		r, err := harness.Run(context.Background(), ready, &harness.MemoryRecorder{}, nil, req)
		runErr <- err
		result <- r
	}()
	defer func() {
		unblock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.WaitForExit(ctx); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("fixture did not enter startup")
	}
	// Startup exceeds the old 150 ms total budget without arming cancellation.
	select {
	case r := <-result:
		t.Fatalf("short timeout ran before fixture readiness: %+v", r)
	case <-time.After(250 * time.Millisecond):
	}
	unblock()
	select {
	case r := <-result:
		if err := <-runErr; err != nil || r.State != harness.StateCancelled || r.Containment != workerContained || r.Reason != "runtime confirmed cancellation" {
			t.Fatalf("ready timeout receipt=%+v err=%v", r, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ready fixture did not time out")
	}
	if err := <-ready.ready; err != nil {
		t.Fatal(err)
	}
	assertOneExecAttempt(t, dir)
}

type stalledCodexStart struct {
	*CodexExec
	entered, release chan struct{}
	owner            *gatedCleanupOwner
}

func (a *stalledCodexStart) Start(ctx context.Context, req harness.Request) (harness.Handle, error) {
	return a.startUsing(ctx, req, func(cfg codexConfig, args []string, prompt string, consume func(io.Reader) error) (*ownedWorker, error) {
		close(a.entered)
		<-a.release
		return startOwnedWorkerUsing(cfg, args, prompt, consume, func(cmd *exec.Cmd, _ string) (workerOwner, error) {
			a.owner.cmd = cmd
			return a.owner, nil
		})
	})
}

func TestCodexExecExitBarrierIncludesCancelledPendingStart(t *testing.T) {
	_, path, workspace, _ := codexExecFixture(t)
	cfg, _, fingerprint, err := readWorkerConfig(path, workspace)
	if err != nil {
		t.Fatal(err)
	}
	a := &stalledCodexStart{CodexExec: &CodexExec{cfg: cfg, configPath: path, fingerprint: fingerprint},
		entered: make(chan struct{}), release: make(chan struct{}),
		owner: &gatedCleanupOwner{checked: make(chan struct{}), release: make(chan struct{})}}
	// Release both gates on failure too, so the fixture cannot outlive the test.
	defer func() {
		select {
		case <-a.release:
		default:
			close(a.release)
		}
		select {
		case <-a.owner.release:
		default:
			close(a.owner.release)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := a.WaitForExit(ctx); err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := execRequest(workspace)
	req.Limits.CancelGrace = 10 * time.Millisecond
	result := make(chan harness.Receipt, 1)
	go func() {
		r, _ := harness.Run(ctx, a, &harness.MemoryRecorder{}, nil, req)
		result <- r
	}()
	select {
	case <-a.entered:
	case <-time.After(time.Second):
		t.Fatal("startup did not reach the blocked launch")
	}
	cancel()
	select {
	case r := <-result:
		if r.State != harness.StateUnknown {
			t.Fatalf("receipt=%+v", r)
		}
	case <-time.After(time.Second):
		t.Fatal("harness did not bound cancellation of startup")
	}
	checkHeld := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if err := a.WaitForExit(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("admission released before pending start/tree exit: %v", err)
		}
	}
	checkHeld()
	// Once sealed, even a late goroutine that has not entered Start cannot launch.
	if _, err := a.CodexExec.Start(context.Background(), req); !errors.Is(err, harness.ErrUnsupported) {
		t.Fatalf("sealed adapter accepted another launch: %v", err)
	}
	close(a.release)
	select {
	case <-a.owner.checked:
	case <-time.After(time.Second):
		t.Fatal("late launch did not reach cleanup")
	}
	checkHeld()
	close(a.owner.release)
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := a.WaitForExit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCodexExecFailedStartRetainsEarlierCleanup(t *testing.T) {
	_, path, workspace, _ := codexExecFixture(t)
	cfg, _, fingerprint, err := readWorkerConfig(path, workspace)
	if err != nil {
		t.Fatal(err)
	}
	a := &CodexExec{cfg: cfg, configPath: path, fingerprint: fingerprint}
	for _, startErr := range []error{ErrCodexWorkerEscapeSuspected, harness.ErrUnsupported} {
		_, err := a.startUsing(context.Background(), execRequest(workspace), func(codexConfig, []string, string, func(io.Reader) error) (*ownedWorker, error) {
			return nil, startErr
		})
		if !errors.Is(err, startErr) || !a.reapPending || a.pendingStarts != 0 {
			t.Fatalf("err=%v pending cleanup=%t starts=%d", err, a.reapPending, a.pendingStarts)
		}
	}
}

func TestCodexExecSameRuntimeUsesCanonicalHomeAndWorkspace(t *testing.T) {
	for _, kind := range []string{"symlink", "case", "firmlink", "changed model", "different home", "different workspace"} {
		t.Run(kind, func(t *testing.T) {
			dir, path, workspace, cfg := codexExecFixture(t)
			a, err := InspectCodexExec(path, workspace)
			if err != nil {
				t.Fatal(err)
			}
			want := true
			switch kind {
			case "symlink":
				for _, field := range []*string{&cfg.CodexHome, &cfg.CWD} {
					link := *field + "-link"
					if err := os.Symlink(*field, link); err != nil {
						t.Fatal(err)
					}
					*field = link
				}
			case "changed model":
				cfg.Model = "different-model"
			case "case", "firmlink":
				for _, field := range []*string{&cfg.CodexHome, &cfg.CWD} {
					alias := filepath.Join(filepath.Dir(*field), strings.ToUpper(filepath.Base(*field)))
					if kind == "firmlink" {
						alias = "/System/Volumes/Data" + *field
					}
					original, err := os.Stat(*field)
					if err != nil {
						t.Fatal(err)
					}
					aliased, err := os.Stat(alias)
					if os.IsNotExist(err) {
						t.Skip("filesystem does not support this directory spelling")
					}
					if err != nil || !os.SameFile(original, aliased) {
						t.Fatalf("alias is not the same directory: %v", err)
					}
					*field = alias
				}
			case "different home", "different workspace":
				want = false
				otherDir := filepath.Join(dir, "other")
				if err := os.Mkdir(otherDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if kind == "different home" {
					cfg.CodexHome = otherDir
				} else {
					cfg.CWD = otherDir
				}
			}
			copyPath := filepath.Join(dir, "copy.json")
			writeExecConfig(t, copyPath, cfg)
			b, err := InspectCodexExec(copyPath, cfg.CWD)
			if err != nil {
				t.Fatal(err)
			}
			if a.SameRuntime(b) != want || b.SameRuntime(a) != want {
				t.Fatalf("shared runtime = %v, want %v", a.SameRuntime(b), want)
			}
			identity, err := a.RuntimeIdentity()
			if err != nil {
				t.Fatal(err)
			}
			otherIdentity, err := CodexRuntimeIdentity(copyPath)
			if err != nil || (identity == otherIdentity) != want {
				t.Fatalf("physical runtime fingerprint equality = %v, %v, want %v", identity == otherIdentity, err, want)
			}
			shared, err := a.SharesRuntimeConfig(copyPath)
			if err != nil || shared != want {
				t.Fatalf("shared runtime config = %v, %v, want %v", shared, err, want)
			}
			if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
				t.Fatal("runtime comparison launched a process")
			}
		})
	}
}

func TestCodexExecFixtureReceiptAndRuntimePreserved(t *testing.T) {
	dir, path, workspace, cfg := codexExecFixture(t)
	runtime := []byte("model_provider = 'fixture'\n[model_providers.fixture]\nname = 'fixture'\nbase_url = 'http://fixture.invalid'\n")
	runtimePath := filepath.Join(cfg.CodexHome, "config.toml")
	if err := os.WriteFile(runtimePath, runtime, 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	a, err := newCodexExecForTest(t, path, workspace)
	if err != nil {
		t.Fatal(err)
	}
	p := a.Preflight()
	if p.Harness != "codex-exec" || p.Version != "codex-cli 0.100.0" || p.Provider != "fixture" ||
		p.Model != cfg.Model || p.Workspace != workspace || !p.Cancel || p.Timeout != 2*time.Minute {
		t.Fatalf("preflight = %+v", p)
	}
	rec := &harness.MemoryRecorder{}
	req := execRequest(workspace)
	r, err := harness.Run(context.Background(), a, rec, nil, req)
	if err != nil || r.State != harness.StateSucceeded || r.NativeSession != "fixture-session" ||
		r.ActualModel != "" || r.Usage == nil || r.Usage.InputTokens != 7 || r.Usage.OutputTokens != 3 ||
		r.Usage.Model != "" || r.Usage.Provider != p.Provider || r.Usage.Kind != harness.UsageQuota || r.Usage.CostUSD != nil {
		t.Fatalf("receipt = %+v, err = %v", r, err)
	}
	if _, err := harness.Run(context.Background(), a, rec, nil, req); !errors.Is(err, harness.ErrDuplicateAttempt) {
		t.Fatalf("duplicate attempt = %v", err)
	}
	assertOneExecAttempt(t, dir)
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	for _, required := range []string{"exec\n--json\n--ephemeral\n--sandbox\nread-only\n", "approval_policy=\"never\"", "web_search=\"disabled\"", cfg.Model} {
		if !strings.Contains(string(args), required) {
			t.Fatalf("missing fixed control %q", required)
		}
	}
	for _, name := range []string{"home", "cwd", "prompt"} {
		data, _ := os.ReadFile(filepath.Join(dir, name))
		want := map[string]string{"home": cfg.CodexHome, "cwd": cfg.CWD, "prompt": req.Prompt}[name]
		if strings.TrimSpace(string(data)) != want {
			t.Fatalf("%s differs", name)
		}
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("Eyrie runtime configuration changed")
	}
	after, _ = os.ReadFile(runtimePath)
	if string(runtime) != string(after) {
		t.Fatal("Codex configuration changed")
	}
	entries, _ := os.ReadDir(cfg.CodexHome)
	if len(entries) != 1 {
		t.Fatal("worker prepared or seeded the existing home")
	}
	encoded, _ := json.Marshal(rec.Receipts())
	if strings.Contains(string(encoded), req.Prompt) || strings.Contains(string(encoded), "fixture report") {
		t.Fatal("prompt or report copied into receipt")
	}
}

func TestCodexExecRetainsUsageBeforeEmptyFailure(t *testing.T) {
	for _, event := range []string{"turn.failed", "error"} {
		for _, price := range []string{"missing", "reported", "zero"} {
			t.Run(event+"/"+price, func(t *testing.T) {
				dir, path, workspace, _ := codexExecFixture(t)
				usage := map[string]any{"input_tokens": 7, "output_tokens": 3}
				kind, cost := harness.UsageQuota, 0.0
				if price != "missing" {
					kind = harness.UsageReported
					if price == "reported" {
						cost = 0.12
					}
					usage["cost_usd"] = cost
				}
				completed, _ := json.Marshal(map[string]any{"type": "turn.completed", "usage": usage, "model": "fixture-model"})
				failed, _ := json.Marshal(map[string]any{"type": event, "usage": map[string]any{}})
				data := append(append(append(completed, '\n'), failed...), '\n')
				if err := os.WriteFile(filepath.Join(dir, "output"), data, 0o600); err != nil {
					t.Fatal(err)
				}
				a, err := newCodexExecForTest(t, path, workspace)
				if err != nil {
					t.Fatal(err)
				}
				r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, execRequest(workspace))
				if err != nil || r.State != harness.StateFailed || r.Usage == nil {
					t.Fatalf("receipt = %+v, err = %v", r, err)
				}
				if r.Usage.Kind != kind || r.Usage.InputTokens != 7 || r.Usage.OutputTokens != 3 ||
					r.Usage.Provider != a.Preflight().Provider || r.Usage.Model != "fixture-model" {
					t.Fatalf("observed usage erased: %+v", r.Usage)
				}
				if price == "missing" {
					if r.Usage.CostUSD != nil {
						t.Fatal("missing price became a numeric cost")
					}
				} else if r.Usage.CostUSD == nil || *r.Usage.CostUSD != cost {
					t.Fatalf("reported cost erased: %+v", r.Usage)
				}
			})
		}
	}
}

func TestCodexExecUsageOnTerminalOutcomes(t *testing.T) {
	for _, name := range []string{"token-only", "zero cost", "zero tokens", "missing", "failed", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			dir, path, workspace, _ := codexExecFixture(t)
			usage := map[string]any{"input_tokens": 7, "output_tokens": 3}
			kind, state := harness.UsageQuota, harness.StateSucceeded
			event := "turn.completed"
			switch name {
			case "zero cost":
				usage["cost_usd"], kind = 0, harness.UsageReported
			case "zero tokens":
				usage["input_tokens"], usage["output_tokens"], kind = 0, 0, harness.UsageUnknown
			case "missing":
				usage, kind = nil, harness.UsageUnknown
			case "failed":
				event, state = "turn.failed", harness.StateFailed
			case "cancelled":
				state = harness.StateCancelled
				if err := os.WriteFile(filepath.Join(dir, "hold-exit"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			data, _ := json.Marshal(map[string]any{"type": event, "usage": usage, "model": "fixture-model"})
			if err := os.WriteFile(filepath.Join(dir, "output"), append(data, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
			a, err := newCodexExecForTest(t, path, workspace)
			if err != nil {
				t.Fatal(err)
			}
			req := execRequest(workspace)
			var r harness.Receipt
			if name == "cancelled" {
				r, err = runReadyCodexFixtureTimeout(t, a, dir, req)
			} else {
				r, err = harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, req)
			}
			if err != nil || r.State != state || r.Usage == nil || r.Usage.Kind != kind {
				t.Fatalf("receipt = %+v, usage = %+v, err = %v", r, r.Usage, err)
			}
			if name == "zero cost" {
				if r.Usage.CostUSD == nil || *r.Usage.CostUSD != 0 {
					t.Fatal("reported zero price lost")
				}
			} else if r.Usage.CostUSD != nil {
				t.Fatal("missing price became a numeric cost")
			}
			if usage != nil && (r.Usage.Provider != a.Preflight().Provider || r.Usage.Model != "fixture-model") {
				t.Fatal("usage provenance lost")
			}
			if kind != harness.UsageUnknown && (r.Usage.InputTokens != 7 || r.Usage.OutputTokens != 3) {
				t.Fatal("terminal outcome discarded tokens")
			}
		})
	}
}

func TestCodexExecUsageSurvivesOwnedCleanup(t *testing.T) {
	for _, name := range []string{"retry then completion", "retry then cancellation", "invalid stream"} {
		t.Run(name, func(t *testing.T) {
			dir, path, workspace, _ := codexExecFixture(t)
			output := "{\"type\":\"error\",\"usage\":{\"input_tokens\":7,\"output_tokens\":3}}\n"
			state := harness.StateSucceeded
			switch name {
			case "retry then completion":
				output += "{\"type\":\"turn.completed\",\"usage\":{}}\n"
			case "retry then cancellation":
				state = harness.StateCancelled
				if err := os.WriteFile(filepath.Join(dir, "hold-exit"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			case "invalid stream":
				output += "invalid\n"
				state = harness.StateFailed
			}
			if err := os.WriteFile(filepath.Join(dir, "output"), []byte(output), 0o600); err != nil {
				t.Fatal(err)
			}
			a, err := newCodexExecForTest(t, path, workspace)
			if err != nil {
				t.Fatal(err)
			}
			req := execRequest(workspace)
			var r harness.Receipt
			if name == "retry then cancellation" {
				r, err = runReadyCodexFixtureTimeout(t, a, dir, req)
			} else {
				r, err = harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, req)
			}
			if err != nil || r.State != state || r.Containment != workerContained || r.Usage == nil ||
				r.Usage.Kind != harness.UsageQuota || r.Usage.InputTokens != 7 || r.Usage.OutputTokens != 3 ||
				r.Usage.CostUSD != nil || r.Usage.Provider != a.Preflight().Provider ||
				r.Usage.Model != "" || r.ActualModel != "" {
				t.Fatalf("cleanup receipt = %+v, usage = %+v, err = %v", r, r.Usage, err)
			}
			assertOneExecAttempt(t, dir)
		})
	}
}

func TestCodexExecStreamUsageAndLifecycleOutcome(t *testing.T) {
	for _, price := range []string{"missing", "reported", "zero"} {
		for _, last := range []string{"turn.failed", "error", "invalid", "cancel", "retry"} {
			t.Run(price+"/"+last, func(t *testing.T) {
				u := map[string]any{"input_tokens": 7, "output_tokens": 3}
				kind, cost := harness.UsageQuota, 0.0
				if price != "missing" {
					kind = harness.UsageReported
					if price == "reported" {
						cost = 0.12
					}
					u["cost_usd"] = cost
				}
				event := "turn.completed"
				if last == "retry" {
					event = "error"
				}
				first, err := json.Marshal(map[string]any{"type": event, "usage": u})
				if err != nil {
					t.Fatal(err)
				}
				output := string(first) + "\n"
				state := harness.StateFailed
				switch last {
				case "invalid":
					output += "invalid\n"
				case "cancel":
					state = harness.StateCancelled
				case "retry":
					output += "{\"type\":\"turn.completed\",\"usage\":{}}\n"
					state = harness.StateSucceeded
				default:
					output += fmt.Sprintf("{\"type\":%q,\"usage\":{}}\n", last)
				}
				h := &codexExecHandle{provider: "fixture-provider"}
				if err := h.readStream(strings.NewReader(output)); (err != nil) != (last == "invalid") {
					t.Fatalf("stream error = %v", err)
				}
				termination := workerTermination{containment: workerContained, stopped: last == "cancel",
					exit: workerExit{Success: last != "cancel", Killed: last == "cancel"}}
				if got := workerOutcome(termination, h.invalid, h.failed, h.completed); got != state {
					t.Fatalf("outcome = %q, want %q", got, state)
				}
				usage := h.result.Usage
				if usage == nil || usage.Kind != kind || usage.InputTokens != 7 || usage.OutputTokens != 3 ||
					usage.Provider != h.provider || usage.Model != "" || h.result.Model != "" {
					t.Fatalf("stream metadata lost or invented: %+v", h.result)
				}
				if price == "missing" && usage.CostUSD != nil || price != "missing" && (usage.CostUSD == nil || *usage.CostUSD != cost) {
					t.Fatalf("cost distinction lost: %+v", usage)
				}
			})
		}
	}
}

func assertOneExecAttempt(t *testing.T, dir string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "attempts"))
	if err != nil || string(data) != "attempt\n" {
		t.Fatalf("attempts = %q, err = %v", data, err)
	}
}

// Invoked only by the fake CLI below. The child inherits stdout, but the
// worker exits after emitting its terminal event, without waiting for it.
func TestCodexExecHeldOutputFixtureProcess(t *testing.T) {
	pidFile := os.Getenv("EYRIE_EXEC_HELD_OUTPUT_PID")
	if pidFile == "" {
		return
	}
	child := exec.Command("sleep", "30")
	child.Stdout = os.Stdout
	if os.Getenv("EYRIE_EXEC_HELD_OUTPUT_SCRUB") == "1" {
		child.Env = []string{}
		child.Stdout = nil // Redirect output so EOF cannot expose the survivor.
	}
	if os.Getenv("EYRIE_EXEC_HELD_OUTPUT_SETSID") == "1" {
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	if err := child.Start(); err != nil {
		os.Exit(8)
	}
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
		_ = child.Process.Kill()
		os.Exit(8)
	}
	fmt.Println(os.Getenv("EYRIE_EXEC_HELD_OUTPUT_EVENT"))
	code, _ := strconv.Atoi(os.Getenv("EYRIE_EXEC_HELD_OUTPUT_EXIT"))
	os.Exit(code)
}

func TestProbeCodexExecDetachedDescendantHoldingStdout(t *testing.T) {
	for _, mode := range []struct{ setsid, scrub bool }{{false, false}, {true, false}, {false, true}} {
		for _, tc := range []struct {
			name, event string
			exit        int
			state       harness.State
		}{
			{"success", "turn.completed", 0, harness.StateSucceeded},
			{"terminal failure", "turn.failed", 0, harness.StateFailed},
			{"exit failure", "turn.completed", 7, harness.StateFailed},
			{"no terminal", "thread.started", 0, harness.StateFailed},
		} {
			name := fmt.Sprintf("setsid=%t/%s", mode.setsid, tc.name)
			if mode.scrub {
				name = "cleared-env-redirected-stdout/" + tc.name
			}
			t.Run(name, func(t *testing.T) {
				dir, path, workspace, cfg := codexExecFixture(t)
				self, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				body := cfg.BinaryPath
				script, err := os.ReadFile(body)
				if err != nil {
					t.Fatal(err)
				}
				// Keep the standard preflight and attempt logging, then replace
				// the exec body with a process that can create a new session.
				const execBody = "if [ -f \"$fixture/hang\" ]; then"
				if count := strings.Count(string(script), execBody); count != 1 {
					t.Fatalf("fixture exec body replacement target count = %d, want 1", count)
				}
				script = []byte(strings.Replace(string(script), execBody,
					fmt.Sprintf("exec %q -test.run=^TestCodexExecHeldOutputFixtureProcess$\n", self)+execBody, 1))
				if err := os.WriteFile(body, script, 0o700); err != nil {
					t.Fatal(err)
				}
				pidFile := filepath.Join(dir, "held-output.pid")
				t.Setenv("EYRIE_EXEC_HELD_OUTPUT_PID", pidFile)
				t.Setenv("EYRIE_EXEC_HELD_OUTPUT_SETSID", "0")
				t.Setenv("EYRIE_EXEC_HELD_OUTPUT_SCRUB", "0")
				if mode.setsid {
					t.Setenv("EYRIE_EXEC_HELD_OUTPUT_SETSID", "1")
				}
				if mode.scrub {
					t.Setenv("EYRIE_EXEC_HELD_OUTPUT_SCRUB", "1")
				}
				t.Setenv("EYRIE_EXEC_HELD_OUTPUT_EVENT", fmt.Sprintf(`{"type":%q}`, tc.event))
				t.Setenv("EYRIE_EXEC_HELD_OUTPUT_EXIT", strconv.Itoa(tc.exit))
				t.Setenv("GORACE", "atexit_sleep_ms=0")
				// A setsid child can no longer be found through the exited
				// worker's parent chain. Always clean up our fixture by PID.
				t.Cleanup(func() {
					data, _ := os.ReadFile(pidFile)
					if pid, _ := strconv.Atoi(string(data)); pid > 0 {
						_ = syscall.Kill(pid, syscall.SIGKILL)
					}
				})
				a, err := newCodexExecForTest(t, path, workspace)
				if err != nil {
					t.Fatal(err)
				}
				req := execRequest(workspace)
				req.Limits.Timeout = 4 * time.Second
				rec := &harness.MemoryRecorder{}
				start := time.Now()
				r, err := harness.Run(context.Background(), a, rec, nil, req)
				if err != nil || r.State != tc.state || time.Since(start) > 3*time.Second {
					t.Fatalf("held-pipe receipt = %+v, err = %v, elapsed = %v", r, err, time.Since(start))
				}
				for _, receipt := range rec.Receipts() {
					if receipt.State == harness.StateCancelRequested && tc.state != harness.StateUnknown {
						t.Fatalf("exited worker reached cancellation: %+v", receipt)
					}
				}
				data, err := os.ReadFile(pidFile)
				pid, _ := strconv.Atoi(string(data))
				if err != nil || pid <= 0 {
					t.Fatalf("child PID = %q, err = %v", data, err)
				}
				deadline := time.Now().Add(time.Second)
				for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
					t.Fatalf("owned child survived completion: %v", err)
				}
				assertOneExecAttempt(t, dir)
			})
		}
	}
}

func TestCodexExecTimeoutCancelsOneAttempt(t *testing.T) {
	dir, path, workspace, _ := codexExecFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "hang"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := newCodexExecForTest(t, path, workspace)
	if err != nil {
		t.Fatal(err)
	}
	req := execRequest(workspace)
	r, err := runReadyCodexFixtureTimeout(t, a, dir, req)
	if err != nil || r.State != harness.StateCancelled || r.Containment != workerContained {
		t.Fatalf("timeout receipt = %+v, err = %v", r, err)
	}
	assertOneExecAttempt(t, dir)
}

func TestCodexExecRetryErrorThenTimeoutIsCancelled(t *testing.T) {
	for _, tc := range []struct{ name, output string }{
		{"control no retry", `{"type":"thread.started","thread_id":"s"}`},
		{"retry diagnostic then hang", "{\"type\":\"thread.started\",\"thread_id\":\"s\"}\n{\"type\":\"error\",\"message\":\"Reconnecting... 1/5\"}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, path, workspace, _ := codexExecFixture(t)
			for name, data := range map[string]string{"output": tc.output + "\n", "hold-exit": ""} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			a, err := newCodexExecForTest(t, path, workspace)
			if err != nil {
				t.Fatal(err)
			}
			req := execRequest(workspace)
			r, err := runReadyCodexFixtureTimeout(t, a, dir, req)
			if err != nil || r.State != harness.StateCancelled {
				t.Fatalf("timed-out worker receipt = state %q reason %q, err = %v; want cancelled", r.State, r.Reason, err)
			}
			assertOneExecAttempt(t, dir)
		})
	}
}

func TestCodexExecUnsupportedConfigurationBlocksDispatch(t *testing.T) {
	for _, name := range []string{"missing model", "wrong cwd", "relative workspace", "unsupported binary", "invalid config", "MCP", "profile", "notify", "project config", "missing provider", "remote wrapper"} {
		t.Run(name, func(t *testing.T) {
			dir, path, workspace, cfg := codexExecFixture(t)
			switch name {
			case "missing model":
				cfg.Model = ""
				writeExecConfig(t, path, cfg)
			case "wrong cwd":
				cfg.CWD = dir
				writeExecConfig(t, path, cfg)
			case "relative workspace":
				workspace = "relative"
			case "unsupported binary":
				os.WriteFile(filepath.Join(dir, "unsupported"), nil, 0o600)
			case "invalid config":
				os.WriteFile(path, []byte("{invalid"), 0o600)
			case "MCP":
				os.WriteFile(filepath.Join(cfg.CodexHome, "config.toml"), []byte("[mcp_servers.fixture]\ncommand='fixture'"), 0o600)
			case "profile":
				os.WriteFile(filepath.Join(cfg.CodexHome, "config.toml"), []byte("profile='fixture'"), 0o600)
			case "notify":
				os.WriteFile(filepath.Join(cfg.CodexHome, "config.toml"), []byte("notify=['fixture-notifier']"), 0o600)
			case "project config":
				os.Mkdir(filepath.Join(workspace, ".codex"), 0o700)
				os.WriteFile(filepath.Join(workspace, ".codex", "config.toml"), nil, 0o600)
			case "missing provider":
				os.WriteFile(filepath.Join(cfg.CodexHome, "config.toml"), []byte("model_provider='missing'"), 0o600)
			case "remote wrapper":
				os.WriteFile(cfg.BinaryPath, []byte("#!/bin/sh\nexec ssh fixture codex \"$@\"\n"), 0o700)
			}
			if _, err := NewCodexExec(context.Background(), path, workspace); !errors.Is(err, harness.ErrUnsupported) {
				t.Fatalf("unsupported preflight = %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
				t.Fatal("unsupported configuration dispatched")
			}
		})
	}
}

// Exercise shell control flow in the configured executable itself, including
// the local setup and final literal exec used by installed Codex launchers.
func TestCodexExecLocalLauncherControlFlow(t *testing.T) {
	for _, stage := range []string{"direct", "absolute", "PATH", "symlink", "start"} {
		t.Run(stage, func(t *testing.T) {
			dir, path, workspace, cfg := codexExecFixture(t)
			var a *CodexExec
			var err error
			if stage == "start" {
				a, err = newCodexExecForTest(t, path, workspace)
				if err != nil {
					t.Fatal(err)
				}
			}
			if stage != "direct" {
				body, err := os.ReadFile(cfg.BinaryPath)
				if err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(dir, "local-cli")
				if err := os.WriteFile(target, body, 0o700); err != nil {
					t.Fatal(err)
				}
				launcher := fmt.Sprintf("#!/bin/sh\nset -eu\nif [ -d . ] && [ -n \"$CODEX_HOME\" ]; then\n  :; :\nfi\nexec %q \"$@\"\n", target)
				if err := os.WriteFile(cfg.BinaryPath, []byte(launcher), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "PATH" {
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
				cfg.BinaryPath = filepath.Base(cfg.BinaryPath)
			} else if stage == "symlink" {
				alias := filepath.Join(dir, "local-alias")
				if err := os.Symlink(cfg.BinaryPath, alias); err != nil {
					t.Fatal(err)
				}
				cfg.BinaryPath = alias
			}
			writeExecConfig(t, path, cfg)
			if a == nil {
				resolved, _, _, err := readWorkerConfig(path, workspace)
				if err != nil || !filepath.IsAbs(resolved.BinaryPath) {
					t.Fatalf("local launcher config = %q, err = %v; want an absolute binary path", resolved.BinaryPath, err)
				}
				a, err = newCodexExecForTest(t, path, workspace)
				if err != nil {
					t.Fatal(err)
				}
			}
			r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, execRequest(workspace))
			if err != nil || r.State != harness.StateSucceeded {
				t.Fatalf("local launcher receipt = %+v, err = %v", r, err)
			}
			assertOneExecAttempt(t, dir)
		})
	}
	for _, name := range []string{"unresolvable", "SSH", "missing model", "empty binary"} {
		t.Run(name, func(t *testing.T) {
			dir, path, workspace, cfg := codexExecFixture(t)
			t.Setenv("PATH", dir)
			binary := cfg.BinaryPath
			cfg.BinaryPath = filepath.Base(binary)
			want := "an explicit local binary and model are required"
			switch name {
			case "unresolvable":
				cfg.BinaryPath = filepath.Base(dir) + "-missing-codex"
				want = "binary unavailable"
			case "SSH":
				if err := os.WriteFile(binary, []byte("#!/bin/sh\nexec ssh fixture codex \"$@\"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			case "missing model":
				cfg.Model = ""
			case "empty binary":
				cfg.BinaryPath = ""
				want = "binary"
			}
			writeExecConfig(t, path, cfg)
			if _, _, _, err := readWorkerConfig(path, workspace); !errors.Is(err, harness.ErrUnsupported) || !strings.Contains(err.Error(), want) {
				t.Fatalf("invalid launcher config = %v, want unsupported with %q", err, want)
			}
		})
	}
}

func TestProbeCodexExecGlobalCodexConfigIsNotProjectConfig(t *testing.T) {
	for _, mode := range []string{"provisioned", "global", "repository at HOME", "symlink global"} {
		t.Run(mode, func(t *testing.T) {
			// Provisioned workspaces have no .git and live below the user's home.
			home := t.TempDir()
			t.Setenv("HOME", home)
			dir, _, _, cfg := codexExecFixture(t)
			inst := filepath.Join(home, ".eyrie", "instances", "id")
			workspace := filepath.Join(inst, "workspace")
			globalHome := filepath.Join(home, ".codex")
			cfg.CodexHome = filepath.Join(inst, "codex-home")
			if mode == "global" {
				cfg.CodexHome = globalHome
			}
			for _, d := range []string{workspace, cfg.CodexHome, globalHome} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "repository at HOME" || mode == "symlink global" {
				if err := os.Mkdir(filepath.Join(home, ".git"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "symlink global" {
				alias := filepath.Join(inst, "global-alias")
				if err := os.Symlink(globalHome, alias); err != nil {
					t.Fatal(err)
				}
				cfg.CodexHome = alias
			}
			workspace, err := filepath.EvalSymlinks(workspace)
			if err != nil {
				t.Fatal(err)
			}
			cfg.CWD = workspace
			path := filepath.Join(inst, "config.json")
			writeExecConfig(t, path, cfg)
			if err := os.WriteFile(filepath.Join(globalHome, "config.toml"), []byte("model = 'fixture-global-model'\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			a, err := newCodexExecForTest(t, path, workspace)
			if err != nil {
				t.Fatalf("user-level ~/.codex/config.toml blocked dispatch as project config: %v", err)
			}
			result, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, execRequest(workspace))
			if err != nil || result.State != harness.StateSucceeded {
				t.Fatalf("provisioned worker receipt = %+v, err = %v", result, err)
			}
			assertOneExecAttempt(t, dir)

			// A real workspace config still blocks preflight and dispatch drift.
			projectHome := filepath.Join(workspace, ".codex")
			if err := os.Mkdir(projectHome, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(projectHome, "config.toml"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := NewCodexExec(context.Background(), path, workspace); !errors.Is(err, harness.ErrUnsupported) || !strings.Contains(err.Error(), "project Codex configuration") {
				t.Fatalf("workspace config preflight = %v", err)
			}
			if _, err := a.Start(context.Background(), execRequest(workspace)); !errors.Is(err, harness.ErrUnsupported) || !strings.Contains(err.Error(), "project Codex configuration") {
				t.Fatalf("workspace config dispatch = %v", err)
			}
			assertOneExecAttempt(t, dir)
		})
	}
}

func TestCodexExecLocalLauncherSubcommandComparison(t *testing.T) {
	for _, argument := range []string{"exec", "'exec'", `"exec"`} {
		t.Run(argument, func(t *testing.T) {
			dir, path, workspace, cfg := codexExecFixture(t)
			body, err := os.ReadFile(cfg.BinaryPath)
			if err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(dir, "local-cli")
			if err := os.WriteFile(target, body, 0o700); err != nil {
				t.Fatal(err)
			}
			// Keep then on its own line, as in the reported local launcher.
			launcher := fmt.Sprintf("#!/bin/sh\nlocal_arg=\"exec\"\nif [ \"$1\" = %s ]\nthen\n  printf '' exec ignored ';' '&&'\nfi\n'exec' %q \"$@\"\n", argument, target)
			if err := os.WriteFile(cfg.BinaryPath, []byte(launcher), 0o700); err != nil {
				t.Fatal(err)
			}
			a, err := newCodexExecForTest(t, path, workspace)
			if err != nil {
				t.Fatalf("local subcommand comparison rejected: %v", err)
			}
			r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, execRequest(workspace))
			if err != nil || r.State != harness.StateSucceeded {
				t.Fatalf("comparison launcher receipt = %+v, err = %v", r, err)
			}
			assertOneExecAttempt(t, dir)
		})
	}
}

func TestCodexExecLauncherDelegationCommandsRefused(t *testing.T) {
	for index, command := range []string{
		`true && %q "$@"`,
		`true && %s "$@"`,
		`true && 'exec' %q "$@"`,
		`true && "exec" %q "$@"`,
		`true && \exec %q "$@"`,
		`command %q "$@"`,
		`( %q "$@" )`,
		"if true; then\n%q \"$@\"\nfi",
		`result=$(%q "$@"); printf '%%s' "$result"`,
	} {
		for _, stage := range []string{"preflight", "start", "target drift"} {
			t.Run(fmt.Sprintf("case-%d/%s", index, stage), func(t *testing.T) {
				dir, path, workspace, cfg := codexExecFixture(t)
				target := filepath.Join(dir, "delegated-cli")
				fixture, err := os.ReadFile(cfg.BinaryPath)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, fixture, 0o700); err != nil {
					t.Fatal(err)
				}
				launcher := "#!/bin/sh\n" + fmt.Sprintf(command, target) + "\n"
				var a *CodexExec
				if stage == "target drift" {
					if err := os.WriteFile(cfg.BinaryPath, []byte(launcher), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if stage != "preflight" {
					a, err = newCodexExecForTest(t, path, workspace)
					if err != nil {
						t.Fatal(err)
					}
				}
				marker := filepath.Join(dir, "remote-invocations")
				// An accidental invocation remains entirely local and writes
				// evidence. The fixture never contacts SSH or an account.
				ssh := filepath.Join(dir, "ssh")
				if err := os.WriteFile(ssh, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				remote := fmt.Sprintf("#!/bin/sh\nprintf 'called' > %q\nexec %q mini codex \"$@\"\n", marker, ssh)
				if err := os.WriteFile(target, []byte(remote), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cfg.BinaryPath, []byte(launcher), 0o700); err != nil {
					t.Fatal(err)
				}
				if a == nil {
					_, err = NewCodexExec(context.Background(), path, workspace)
				} else {
					_, err = a.Start(context.Background(), execRequest(workspace))
				}
				if !errors.Is(err, harness.ErrUnsupported) {
					t.Fatalf("delegated remote launcher admitted: %v", err)
				}
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatal("remote delegation ran before refusal")
				}
			})
		}
	}
}

func TestCodexExecLocalLauncherExpandedEnvironmentValue(t *testing.T) {
	for index, setup := range []string{
		`export LANG="${LANG:-C}"`,
		`export "LANG=${LANG:-C}"`,
		`export LANG=$(printf C)`,
		"export LANG=\"${LANG:-C}\"\nunset LANG",
	} {
		for _, stage := range []string{"preflight", "start"} {
			t.Run(fmt.Sprintf("case-%d/%s", index, stage), func(t *testing.T) {
				dir, path, workspace, cfg := codexExecFixture(t)
				t.Setenv("LANG", "")
				var a *CodexExec
				var err error
				if stage == "start" {
					a, err = newCodexExecForTest(t, path, workspace)
					if err != nil {
						t.Fatal(err)
					}
				}
				body, err := os.ReadFile(cfg.BinaryPath)
				if err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(dir, "local-cli")
				if err := os.WriteFile(target, body, 0o700); err != nil {
					t.Fatal(err)
				}
				launcher := fmt.Sprintf("#!/bin/sh\n%s\nexec %q \"$@\"\n", setup, target)
				if err := os.WriteFile(cfg.BinaryPath, []byte(launcher), 0o700); err != nil {
					t.Fatal(err)
				}
				if a == nil {
					a, err = newCodexExecForTest(t, path, workspace)
					if err != nil {
						t.Fatalf("non-PATH export rejected: %v", err)
					}
				}
				req := execRequest(workspace)
				req.Limits.Timeout = 5 * time.Second
				r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, req)
				if err != nil || r.State != harness.StateSucceeded {
					t.Fatalf("environment launcher receipt = %+v, err = %v", r, err)
				}
				assertOneExecAttempt(t, dir)
			})
		}
	}
}

func TestCodexExecLocalNativeLauncherInspection(t *testing.T) {
	launcher := filepath.Join(t.TempDir(), "local-codex")
	// Inspect local setup and an absolute native target without running it.
	body := "#!/bin/sh\nset -eu\nlimit=$(ulimit -S -n)\nif [ -n \"$limit\" ] && true; then\n  :; :\nfi\nunset limit\nexec /bin/echo \"$@\"\n"
	if err := os.WriteFile(launcher, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkWorkerLauncher(launcher, make(map[string]bool)); err != nil {
		t.Fatalf("local native launcher refused: %v", err)
	}
}

func TestCodexExecLauncherExpansionSideEffectsRefused(t *testing.T) {
	for index, setup := range []string{
		`export LANG=$((x=PATH=1))`,
		`export LANG="$((x=PATH=1))"`,
		`LANG=$((x=PATH=1))`,
		`printf '%s' "$((x=PATH=1))"`,
		`: > "$((x=PATH=1))"`,
		`[ "$((x=PATH=1))" = 1 ]`,
		`export LANG=$(printf '%s' "$((x=PATH=1))")`,
		`export LANG=$[x=PATH=1]`,
		`export LANG="${PATH:=1}"`,
		`export LANG="${LANG:-${PATH=1}}"`,
		`export LANG="${LANG:PATH=1}"`,
		`export LANG="${values[PATH=1]}"`,
		`((x=PATH=1))`,
	} {
		for _, stage := range []string{"preflight", "start"} {
			t.Run(fmt.Sprintf("case-%d/%s", index, stage), func(t *testing.T) {
				dir, path, workspace, cfg := codexExecFixture(t)
				var a *CodexExec
				var err error
				if stage == "start" {
					a, err = newCodexExecForTest(t, path, workspace)
					if err != nil {
						t.Fatal(err)
					}
				}
				marker := filepath.Join(dir, "unsafe-launcher-ran")
				body := fmt.Sprintf("#!/bin/sh\nprintf called > %q\n%s\ncat\nexec /bin/echo \"$@\"\n", marker, setup)
				if err := os.WriteFile(cfg.BinaryPath, []byte(body), 0o700); err != nil {
					t.Fatal(err)
				}
				if a == nil {
					_, err = NewCodexExec(context.Background(), path, workspace)
				} else {
					_, err = a.Start(context.Background(), execRequest(workspace))
				}
				if !errors.Is(err, harness.ErrUnsupported) {
					t.Fatalf("side-effecting expansion admitted: %v", err)
				}
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatal("unsafe launcher ran before refusal")
				}
			})
		}
	}
}

func TestCodexExecLocalLauncherTargetsRefused(t *testing.T) {
	for _, name := range []string{"dynamic", "dynamic command", "eval", "source", "exported PATH", "expanded PATH value", "quoted PATH assignment", "dynamic export name", "dynamic unset name", "export substitution", "exec builtin name", "environment delegate", "relative target", "shell command", "shell alias", "nested remote", "cyclic", "oversized"} {
		t.Run(name, func(t *testing.T) {
			dir, path, workspace, cfg := codexExecFixture(t)
			marker := filepath.Join(dir, "invoked")
			body := fmt.Sprintf("#!/bin/sh\nprintf 'called' > %q\n", marker)
			switch name {
			case "dynamic":
				body += "exec \"$CODEX_BINARY\" \"$@\"\n"
			case "dynamic command":
				body += "true && \"$CODEX_BINARY\" \"$@\"\n"
			case "eval":
				body += "eval \"$CODEX_COMMAND\"\n"
			case "source":
				body += ". \"$CODEX_SCRIPT\"\n"
			case "exported PATH":
				body += "export PATH=/unapproved/tools\ncat\n"
			case "expanded PATH value":
				body += "export PATH=\"${PATH}\"\n"
			case "quoted PATH assignment":
				body += "export \"PATH=${PATH}\"\n"
			case "dynamic export name":
				t.Setenv("ENV_NAME", "PATH")
				body += "export \"${ENV_NAME}=C\"\n"
			case "dynamic unset name":
				t.Setenv("ENV_NAME", "PATH")
				body += "unset \"$ENV_NAME\"\n"
			case "export substitution":
				target := filepath.Join(dir, "delegated-cli")
				ssh := filepath.Join(dir, "ssh")
				if err := os.WriteFile(ssh, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				remote := fmt.Sprintf("#!/bin/sh\nprintf called > %q\nexec %q mini codex\n", marker, ssh)
				if err := os.WriteFile(target, []byte(remote), 0o700); err != nil {
					t.Fatal(err)
				}
				body += fmt.Sprintf("export LANG=$(%q)\n", target)
			case "exec builtin name":
				body += "'exec' printf ignored\n"
			case "environment delegate":
				body += "true && /usr/bin/env \"$CODEX_BINARY\" \"$@\"\n"
			case "relative target":
				body += "exec local-cli \"$@\"\n"
			case "shell command":
				body += "exec /bin/sh -c 'ssh mini codex'\n"
			case "shell alias":
				alias := filepath.Join(dir, "shell-alias")
				if err := os.Symlink("/bin/sh", alias); err != nil {
					t.Fatal(err)
				}
				body += fmt.Sprintf("exec %q -c 'printf called'\n", alias)
			case "nested remote":
				target := filepath.Join(dir, "remote-cli")
				if err := os.WriteFile(target, []byte("#!/bin/sh\ntrue && exec ssh mini codex \"$@\"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				body += fmt.Sprintf("exec %q \"$@\"\n", target)
			case "cyclic":
				body += fmt.Sprintf("exec %q \"$@\"\n", cfg.BinaryPath)
			case "oversized":
				body += strings.Repeat("# filler\n", 2048) + "exec ssh mini codex \"$@\"\n"
			}
			if err := os.WriteFile(cfg.BinaryPath, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := NewCodexExec(context.Background(), path, workspace); !errors.Is(err, harness.ErrUnsupported) {
				t.Fatalf("unsafe local launcher accepted: %v", err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("unsafe launcher executed during preflight")
			}
		})
	}
}

func TestCodexExecUnresolvedSSHWrapperNeverRuns(t *testing.T) {
	for _, body := range []string{
		`set -eu; exec ssh mini codex "$@"`,
		`true && exec ssh mini codex "$@"`,
		`printf '' | ssh mini codex "$@"`,
		`remote=$(ssh mini codex); exec "$remote" "$@"`,
		"true && :; :\nexec ssh mini codex \"$@\"",
		`true && :; exec /usr/bin/ssh mini codex "$@"`,
		"cd /other/configs\nexec ssh -F ./ssh_config mini codex \"$@\"",
		"export HOME=/other/home\nexec ssh mini codex \"$@\"",
		`HOME=/other/home exec ssh mini codex "$@"`,
	} {
		for _, stage := range []string{"absolute", "PATH", "symlink", "start"} {
			t.Run(body+"/"+stage, func(t *testing.T) {
				dir, path, workspace, cfg := codexExecFixture(t)
				var a *CodexExec
				if stage == "start" {
					var err error
					a, err = newCodexExecForTest(t, path, workspace)
					if err != nil {
						t.Fatal(err)
					}
				}
				// A local fake ssh forwards to the CLI fixture. No network is
				// used, even if the guard incorrectly probes or launches it.
				cli, err := os.ReadFile(cfg.BinaryPath)
				if err != nil {
					t.Fatal(err)
				}
				localCLI := filepath.Join(dir, "local-cli")
				if err := os.WriteFile(localCLI, cli, 0o700); err != nil {
					t.Fatal(err)
				}
				invocations := filepath.Join(dir, "ssh-invocations")
				ssh := fmt.Sprintf("#!/bin/sh\nprintf 'called\\n' >> %q\nshift 2\nexec %q \"$@\"\n", invocations, localCLI)
				if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(ssh), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
				if err := os.WriteFile(cfg.BinaryPath, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				if stage == "PATH" {
					cfg.BinaryPath = filepath.Base(cfg.BinaryPath)
				}
				if stage == "symlink" {
					alias := filepath.Join(dir, "wrapper-alias")
					if err := os.Symlink(cfg.BinaryPath, alias); err != nil {
						t.Fatal(err)
					}
					cfg.BinaryPath = alias
				}
				writeExecConfig(t, path, cfg)
				if stage == "start" {
					_, err = a.Start(context.Background(), execRequest(workspace))
				} else {
					_, err = NewCodexExec(context.Background(), path, workspace)
				}
				if !errors.Is(err, harness.ErrUnsupported) {
					t.Errorf("unresolved wrapper accepted: %v", err)
				}
				if _, err := os.Stat(invocations); !os.IsNotExist(err) {
					t.Fatal("unresolved wrapper ran a probe or launch")
				}
			})
		}
	}
}

func TestCodexExecAncestorProjectConfigurationBlocksDispatch(t *testing.T) {
	for _, gitFile := range []bool{false, true} {
		for _, atRoot := range []bool{false, true} {
			t.Run(fmt.Sprintf("git file=%t/root config=%t", gitFile, atRoot), func(t *testing.T) {
				dir, path, repo, cfg := codexExecFixture(t)
				// HOME is outside the repository. A .codex at HOME is
				// global configuration, tested separately below.
				t.Setenv("HOME", dir)
				gitPath := filepath.Join(repo, ".git")
				if gitFile {
					if err := os.WriteFile(gitPath, []byte("gitdir: fixture\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Mkdir(gitPath, 0o700); err != nil {
					t.Fatal(err)
				}
				workspace := filepath.Join(repo, "packages", "nested")
				if err := os.MkdirAll(workspace, 0o700); err != nil {
					t.Fatal(err)
				}
				cfg.CWD = workspace
				writeExecConfig(t, path, cfg)
				// Codex loads ancestor project configuration in a trusted repo.
				if err := os.WriteFile(filepath.Join(cfg.CodexHome, "config.toml"), []byte(fmt.Sprintf("[projects.%q]\ntrust_level = 'trusted'\n", repo)), 0o600); err != nil {
					t.Fatal(err)
				}
				a, err := newCodexExecForTest(t, path, workspace)
				if err != nil {
					t.Fatal(err)
				}
				ancestor := filepath.Dir(workspace)
				if atRoot {
					ancestor = repo
				}
				projectHome := filepath.Join(ancestor, ".codex")
				if err := os.Mkdir(projectHome, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(projectHome, "config.toml"), []byte("model_provider = 'unvalidated'\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := NewCodexExec(context.Background(), path, workspace); !errors.Is(err, harness.ErrUnsupported) || !strings.Contains(err.Error(), "project Codex configuration") {
					t.Fatalf("ancestor config preflight = %v", err)
				}
				if _, err := a.Start(context.Background(), execRequest(workspace)); !errors.Is(err, harness.ErrUnsupported) || !strings.Contains(err.Error(), "project Codex configuration") {
					t.Fatalf("ancestor config dispatch = %v", err)
				}
				if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
					t.Fatal("ancestor configuration dispatched")
				}
			})
		}
	}
}

func TestCodexExecCustomProjectRootMarkersBlockPreflightAndDispatch(t *testing.T) {
	for _, gitFile := range []bool{false, true} {
		for _, markers := range []string{"['.fixture-root']", "[]"} {
			t.Run(fmt.Sprintf("git file=%t/markers=%s", gitFile, markers), func(t *testing.T) {
				dir, path, root, cfg := codexExecFixture(t)
				repo := filepath.Join(root, "repo")
				workspace := filepath.Join(repo, "nested")
				for _, d := range []string{workspace, filepath.Join(root, ".codex")} {
					if err := os.MkdirAll(d, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				gitPath := filepath.Join(repo, ".git")
				if gitFile {
					if err := os.WriteFile(gitPath, []byte("gitdir: fixture\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Mkdir(gitPath, 0o700); err != nil {
					t.Fatal(err)
				}
				for _, file := range []struct{ path, contents string }{
					{filepath.Join(root, ".fixture-root"), ""},
					{filepath.Join(root, ".codex", "config.toml"), "model_provider = 'unvalidated'\n[mcp_servers.fixture]\ncommand = 'fixture'\n"},
				} {
					if err := os.WriteFile(file.path, []byte(file.contents), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				cfg.CWD = workspace
				writeExecConfig(t, path, cfg)
				runtimePath := filepath.Join(cfg.CodexHome, "config.toml")
				trusted := fmt.Sprintf("[projects.%q]\ntrust_level = 'trusted'\n", root)
				if err := os.WriteFile(runtimePath, []byte(trusted), 0o600); err != nil {
					t.Fatal(err)
				}
				// With default discovery the config above .git is inapplicable.
				a, err := newCodexExecForTest(t, path, workspace)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(runtimePath, []byte("project_root_markers = "+markers+"\n"+trusted), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := NewCodexExec(context.Background(), path, workspace); !errors.Is(err, harness.ErrUnsupported) || !strings.Contains(err.Error(), "custom project root discovery") {
					t.Fatalf("custom root preflight = %v", err)
				}
				if _, err := a.Start(context.Background(), execRequest(workspace)); !errors.Is(err, harness.ErrUnsupported) || !strings.Contains(err.Error(), "custom project root discovery") {
					t.Fatalf("custom root dispatch = %v", err)
				}
				if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
					t.Fatal("custom root configuration dispatched")
				}
			})
		}
	}
}

func TestCodexExecRequestAndConfigDriftRefused(t *testing.T) {
	for _, name := range []string{"wrong workspace", "wrong model", "resume", "interactive", "long timeout", "config drift"} {
		t.Run(name, func(t *testing.T) {
			dir, path, workspace, cfg := codexExecFixture(t)
			a, err := newCodexExecForTest(t, path, workspace)
			if err != nil {
				t.Fatal(err)
			}
			req := execRequest(workspace)
			switch name {
			case "wrong workspace":
				req.Workspace = dir
			case "wrong model":
				req.Model = "other"
			case "resume":
				req.ResumeSession = "thread"
			case "interactive":
				req.ApprovalMode = harness.ApprovalModeInteractive
			case "long timeout":
				req.Limits.Timeout = CodexWorkerTimeout + time.Second
			case "config drift":
				cfg.Model = "other"
				writeExecConfig(t, path, cfg)
			}
			if _, err := a.Start(context.Background(), req); !errors.Is(err, harness.ErrUnsupported) {
				t.Fatalf("Start = %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
				t.Fatal("refused request dispatched")
			}
		})
	}
}

func TestCodexExecIncompleteAndFailedStreams(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		state        harness.State
	}{
		{"no terminal", `{"type":"thread.started","thread_id":"fixture"}`, harness.StateFailed},
		{"invalid JSON", "invalid", harness.StateFailed},
		{"oversized record", strings.Repeat("x", 1<<20), harness.StateFailed},
		{"failure beats completion", "{\"type\":\"turn.failed\"}\n{\"type\":\"turn.completed\"}", harness.StateFailed},
		{"retry error before completion", "{\"type\":\"error\",\"message\":\"retrying\"}\n{\"type\":\"turn.completed\"}", harness.StateSucceeded},
		{"error without completion", `{"type":"error","message":"stream ended"}`, harness.StateFailed},
		{"retry followed by failure", "{\"type\":\"error\"}\n{\"type\":\"turn.failed\"}", harness.StateFailed},
		{"model mismatch", `{"type":"turn.completed","model":"other"}`, harness.StateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, path, workspace, _ := codexExecFixture(t)
			if err := os.WriteFile(filepath.Join(dir, "output"), []byte(tc.output+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			a, err := newCodexExecForTest(t, path, workspace)
			if err != nil {
				t.Fatal(err)
			}
			r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, execRequest(workspace))
			if err != nil || r.State != tc.state {
				t.Fatalf("receipt = %+v, err = %v", r, err)
			}
		})
	}
}

func TestCodexExecCancellationLosesObservedExitRace(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		failExit     bool
		killExit     bool
		lateContext  bool
		state        harness.State
	}{
		{"success with idempotent cancel", `{"type":"turn.completed"}`, false, false, false, harness.StateSucceeded},
		{"runtime failure", `{"type":"turn.failed"}`, false, false, false, harness.StateFailed},
		{"process failure", `{"type":"thread.started"}`, true, false, false, harness.StateFailed},
		{"unrelated signal", `{"type":"thread.started"}`, false, true, false, harness.StateFailed},
		{"unrelated signal with late context", `{"type":"thread.started"}`, false, true, true, harness.StateFailed},
		{"missing terminal", `{"type":"thread.started"}`, false, false, false, harness.StateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, _, cfg := codexExecFixture(t)
			if err := os.WriteFile(filepath.Join(dir, "output"), []byte(tc.output+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.failExit {
				if err := os.WriteFile(filepath.Join(dir, "fail-exit"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.killExit {
				if err := os.WriteFile(filepath.Join(dir, "kill-exit"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			h := &codexExecHandle{done: make(chan struct{}), events: make(chan harness.Event)}
			checked, allow := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(allow) })
			t.Cleanup(release)
			// ConfirmExit is reached only after commandReaped is set. Hold
			// publication there to test late cancellation without host inventory.
			run, err := startOwnedWorkerUsing(cfg, []string{"exec"}, "", h.readStream, func(cmd *exec.Cmd, _ string) (workerOwner, error) {
				return &testWorkerOwner{cmd: cmd, confirm: func() (workerExit, string) {
					close(checked)
					<-allow
					status := cmd.ProcessState.Sys().(syscall.WaitStatus)
					return workerExit{Success: cmd.ProcessState.Success(),
						Killed: status.Signaled() && status.Signal() == syscall.SIGKILL}, workerContained
				}}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			h.run = run
			t.Cleanup(func() { release(); _ = run.stop() })
			go h.finish()
			waitCtx, stopWait := context.WithTimeout(context.Background(), 10*time.Second)
			defer stopWait()
			select {
			case <-checked:
			case <-waitCtx.Done():
				t.Fatal("fixture did not reach containment confirmation")
			}
			select {
			case <-h.done:
				t.Fatal("result published before containment confirmation")
			default:
			}
			// The root is reaped, but the stream result is still unpublished.
			cancelErr := h.Cancel(context.Background())
			if tc.lateContext {
				if err := h.Cancel(context.Background()); err != nil {
					t.Fatalf("repeated late cancellation = %v", err)
				}
			}
			release()
			if cancelErr != nil {
				t.Fatalf("late no-op cancellation = %v", cancelErr)
			}
			result, err := h.Wait(waitCtx)
			if err != nil || result.State != tc.state || result.Containment != workerContained {
				t.Fatalf("observed result = %+v, err = %v", result, err)
			}
			if err := h.Cancel(context.Background()); err != nil {
				t.Fatalf("finalized cancellation = %v", err)
			}
			again, err := h.Wait(waitCtx)
			if err != nil || again.State != result.State {
				t.Fatalf("finalized result changed = %+v, err = %v", again, err)
			}
		})
	}
}

func TestCodexExecCancellationAfterTerminalEventRequiresRootExit(t *testing.T) {
	for _, tc := range []struct {
		event string
		state harness.State
	}{
		{"turn.completed", harness.StateCancelled},
		{"turn.failed", harness.StateFailed},
	} {
		t.Run(tc.event, func(t *testing.T) {
			dir, path, workspace, _ := codexExecFixture(t)
			output := fmt.Sprintf("{\"type\":%q}\n", tc.event)
			if err := os.WriteFile(filepath.Join(dir, "output"), []byte(output), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "hold-exit"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			a, err := newCodexExecForTest(t, path, workspace)
			if err != nil {
				t.Fatal(err)
			}
			req := execRequest(workspace)
			req.Limits.Timeout = 3 * time.Second
			h, err := a.Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Cancel(context.Background())
			deadline := time.Now().Add(time.Second)
			for {
				if _, err := os.Stat(filepath.Join(dir, "child")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("fixture did not emit its terminal event")
				}
				time.Sleep(5 * time.Millisecond)
			}
			if err := h.Cancel(context.Background()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			result, err := h.Wait(ctx)
			if err != nil || result.State != tc.state {
				t.Fatalf("terminal outcome = %+v, err = %v", result, err)
			}
		})
	}
}

func TestCodexExecPreflightRejectsUnknownWrapperRoutes(t *testing.T) {
	for _, body := range []string{
		"set -eu; exec ssh mini codex \"$@\"",
		"true && exec ssh mini codex \"$@\"",
		"exec runner \"ssh\" mini codex \"$@\"",
		"exec ssh mini codex \"$@\" 2>/dev/null",
	} {
		for _, bare := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/bare=%t", body, bare), func(t *testing.T) {
				dir, path, workspace, cfg := codexExecFixture(t)
				if err := os.WriteFile(cfg.BinaryPath, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				if bare {
					t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
					cfg.BinaryPath = filepath.Base(cfg.BinaryPath)
					writeExecConfig(t, path, cfg)
				}
				// Inspect the constructor/Start gate without executing any
				// wrapper, even if this regression recurs.
				if _, _, _, err := readWorkerConfig(path, workspace); !errors.Is(err, harness.ErrUnsupported) {
					t.Fatalf("unknown route passed worker preflight: %v", err)
				}
			})
		}
	}
}

func TestCodexExecConfigIdentityWithoutDispatch(t *testing.T) {
	dir, path, _, cfg := codexExecFixture(t)
	t.Setenv("HOME", dir)
	global := filepath.Join(dir, ".codex")
	workspace := filepath.Join(dir, "project", "nested")
	for _, d := range []string{global, workspace, filepath.Join(dir, ".git")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(global, "config.toml"), []byte("profile='not-selected'"), 0600)
	cfg.CWD = workspace
	writeExecConfig(t, path, cfg)
	if _, _, _, err := readWorkerConfig(path, workspace); err != nil {
		t.Fatalf("global treated as project: %v", err)
	}
	ancestor := filepath.Join(dir, "project", ".codex")
	os.Mkdir(ancestor, 0700)
	os.WriteFile(filepath.Join(ancestor, "config.toml"), nil, 0600)
	if _, _, _, err := readWorkerConfig(path, workspace); !errors.Is(err, harness.ErrUnsupported) {
		t.Fatalf("ancestor accepted: %v", err)
	}
	os.Remove(filepath.Join(ancestor, "config.toml"))
	alias := filepath.Join(dir, "runtime-alias")
	os.Symlink(global, alias)
	cfg.CodexHome = alias
	writeExecConfig(t, path, cfg)
	if _, _, _, err := readWorkerConfig(path, workspace); !errors.Is(err, harness.ErrUnsupported) || !strings.Contains(err.Error(), "profiles") {
		t.Fatalf("global runtime bypassed validation: %v", err)
	}
	os.WriteFile(filepath.Join(global, "config.toml"), []byte("project_root_markers=['.custom']"), 0600)
	if _, _, _, err := readWorkerConfig(path, workspace); !errors.Is(err, harness.ErrUnsupported) || !strings.Contains(err.Error(), "root discovery") {
		t.Fatalf("markers accepted: %v", err)
	}
}
