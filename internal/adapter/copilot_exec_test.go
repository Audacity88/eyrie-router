package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

type copilotFakeConfig struct {
	Mode, Stream, Version, Help, Token string
	GHExit, SecurityExit               int
}
type copilotSpawn struct{ Args, Env []string }
type copilotPID struct {
	PID, PGID int
	RunID     string
}

const copilotFinal = `{"type":"result","sessionId":"fixture-session","exitCode":0,"usage":{"premiumRequests":1,"totalApiDurationMs":4,"sessionDurationMs":5,"codeChanges":{"linesAdded":1,"linesRemoved":0,"filesModified":["fake"]}}}` + "\n"

func copilotWriteConfig(t *testing.T, cfg CopilotExecConfig, fake copilotFakeConfig) {
	t.Helper()
	data, err := json.Marshal(fake)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Workspace, "fake.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

var copilotFakeBuildOnce sync.Once
var copilotFakeBinary []byte
var copilotFakeBuildErr error

func copilotFixture(t *testing.T) (CopilotExecConfig, copilotFakeConfig) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	copilotFakeBuildOnce.Do(func() {
		source, err := filepath.Abs("testdata/copilot/main.go")
		if err != nil {
			copilotFakeBuildErr = err
			return
		}
		target := filepath.Join(dir, "build-fake")
		cmd := exec.Command("go", "build", "-race=false", "-o", target, source)
		if data, err := cmd.CombinedOutput(); err != nil {
			copilotFakeBuildErr = fmt.Errorf("build offline fake: %w: %s", err, data)
			return
		}
		copilotFakeBinary, copilotFakeBuildErr = os.ReadFile(target)
	})
	if copilotFakeBuildErr != nil {
		t.Fatal(copilotFakeBuildErr)
	}
	if err := os.WriteFile(filepath.Join(dir, "copilot-fake"), copilotFakeBinary, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gh-fake", "security-fake"} {
		if err := os.Link(filepath.Join(dir, "copilot-fake"), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	cfg := CopilotExecConfig{BinaryPath: filepath.Join(dir, "copilot-fake"), Workspace: dir, Model: "claude-haiku-4.5", CopilotHome: filepath.Join(dir, "home")}
	fake := copilotFakeConfig{Version: "GitHub Copilot CLI 1.0.105.\nRun 'copilot update' to check for updates.", Help: strings.Join(copilotRequiredFlags, " "), Stream: copilotFinal, GHExit: 1, SecurityExit: 1}
	copilotWriteConfig(t, cfg, fake)
	return cfg, fake
}

func copilotFixtureAdapter(t *testing.T, cfg CopilotExecConfig) *CopilotExec {
	t.Helper()
	a, err := newCopilotExec(context.Background(), cfg, func(context.Context) (CopilotAuth, error) {
		return CopilotAuth{State: CopilotSignedIn, Mechanism: "gh"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	a.prepare = copilotFixturePrepare
	return a
}

// Real Darwin owner and kernel identities, with a fixture-local PID census.
// This avoids sandbox-denied host inventory while still proving signals,
// orphan cleanup, root/descendant disappearance, and run-tag release. A separate
// production-owner test below exercises the unrestricted census when allowed.
func copilotFixturePrepare(cmd *exec.Cmd, id string) (workerOwner, error) {
	owner, err := prepareCopilotWorker(cmd, id)
	if err != nil {
		return nil, err
	}
	grace := owner.(*copilotGraceOwner)
	if tree, ok := grace.workerOwner.(*workerProcessTree); ok {
		tree.snapshot = func(runID string) ([]workerProcess, error) {
			ids := map[int]string{cmd.Process.Pid: runID}
			files, _ := filepath.Glob(filepath.Join(cmd.Dir, "*.pid"))
			for _, file := range files {
				data, _ := os.ReadFile(file)
				var p copilotPID
				if json.Unmarshal(data, &p) == nil {
					ids[p.PID] = p.RunID
				}
			}
			var processes []workerProcess
			for pid, tag := range ids {
				p, err := workerProcessInfo(pid)
				if errors.Is(err, syscall.ESRCH) || os.IsNotExist(err) {
					continue
				}
				if err != nil {
					return processes, err
				}
				p.RunID, p.Tagged = tag, tag == runID
				processes = append(processes, p)
			}
			return processes, nil
		}
	}
	return owner, nil
}

func copilotRequest(cfg CopilotExecConfig) harness.Request {
	return harness.Request{RequestID: "r", TaskID: "t", AttemptID: "a", OfferingID: "o", Harness: "copilot", Model: cfg.Model, Workspace: cfg.Workspace, Prompt: "fixture prompt", ApprovalMode: harness.ApprovalModeUnattended, Approval: &harness.ApprovalBinding{ApprovalID: "approved", PayloadHash: "hash"}, Limits: harness.Limits{Timeout: 10 * time.Second}}
}

func copilotStart(t *testing.T, a *CopilotExec, req harness.Request) *copilotExecHandle {
	t.Helper()
	h, err := a.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = h.Cancel(ctx)
	})
	return h.(*copilotExecHandle)
}

func copilotWait(t *testing.T, h harness.Handle) harness.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	r, err := h.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func copilotWaitFile(t *testing.T, path string) []byte {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && (filepath.Ext(path) != ".pid" || json.Valid(data)) {
			return data
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("fixture file unavailable: %s", filepath.Base(path))
	return nil
}

func TestCopilotHeadlessStreaming(t *testing.T) {
	cfg, fake := copilotFixture(t)
	data, err := os.ReadFile("testdata/copilot/success.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	fake.Stream = string(data)
	copilotWriteConfig(t, cfg, fake)
	a := copilotFixtureAdapter(t, cfg)
	h := copilotStart(t, a, copilotRequest(cfg))
	r := copilotWait(t, h)
	if r.State != harness.StateSucceeded || !r.Success || r.Model != cfg.Model || r.NativeSession != "fixture-session" || r.Containment != workerContained || r.Usage == nil || r.Usage.Kind != harness.UsageUnknown || r.Usage.CostUSD != nil || r.Usage.InputTokens != 0 {
		t.Fatalf("result: %+v", r)
	}
	var got []string
	for e := range h.Events() {
		if e.Kind != harness.EventProgress {
			t.Fatal(e)
		}
		got = append(got, e.Summary)
	}
	want := []string{"Copilot model.call_start"}
	for _, line := range strings.Split(strings.TrimSpace(fake.Stream), "\n") {
		var e struct {
			Type      string
			Ephemeral bool
		}
		_ = json.Unmarshal([]byte(line), &e)
		if !e.Ephemeral {
			want = append(want, "Copilot "+e.Type)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("progress = %v, want %v", got, want)
	}
}

func TestCopilotReal105Streaming(t *testing.T) {
	data, err := os.ReadFile("testdata/copilot/real-1.0.105.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, ephemeral := range []bool{true, false} {
		t.Run(fmt.Sprintf("ephemeral=%t", ephemeral), func(t *testing.T) {
			cfg, fake := copilotFixture(t)
			fake.Stream = string(data)
			if !ephemeral {
				fake.Stream = strings.ReplaceAll(fake.Stream, `"ephemeral":true`, `"ephemeral":false`)
			}
			copilotWriteConfig(t, cfg, fake)
			h := copilotStart(t, copilotFixtureAdapter(t, cfg), copilotRequest(cfg))
			r := copilotWait(t, h)
			if r.State != harness.StateSucceeded || !r.Success || r.Model != "claude-haiku-4.5" || r.NativeSession != "00000000-0000-4000-8000-000000000035" || r.Containment != workerContained {
				t.Fatalf("result: %+v", r)
			}
			// The real stream has fractional premiumRequests (0.33). Usage
			// retains provenance without treating that number as tokens or USD.
			if r.Usage == nil || r.Usage.Kind != harness.UsageUnknown || r.Usage.Provider != "github" || r.Usage.Model != cfg.Model || r.Usage.CostUSD != nil || r.Usage.InputTokens != 0 || r.Usage.OutputTokens != 0 {
				t.Fatalf("usage: %+v", r.Usage)
			}
			want := []string{"Copilot model.call_start"} // fake's initial model evidence
			for _, line := range strings.Split(strings.TrimSpace(fake.Stream), "\n") {
				var ev struct {
					Type      string
					Ephemeral bool
				}
				if err := json.Unmarshal([]byte(line), &ev); err != nil {
					t.Fatal(err)
				}
				if !ev.Ephemeral {
					want = append(want, "Copilot "+ev.Type)
				}
			}
			var got []string
			for ev := range h.Events() {
				if ev.Kind != harness.EventProgress {
					t.Fatal(ev)
				}
				got = append(got, ev.Summary)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("progress = %v, want %v", got, want)
			}
		})
	}
}

func TestCopilotCapabilitiesAndPreflight(t *testing.T) {
	cfg, _ := copilotFixture(t)
	a := copilotFixtureAdapter(t, cfg)
	c, err := a.Capabilities(context.Background())
	if err != nil || !c.Launch || !c.Cancel || !c.Resume || !c.Usage || c.NativeApprovals || !slices.Equal(c.Models, []string{cfg.Model}) {
		t.Fatalf("caps=%+v err=%v", c, err)
	}
	p := a.Preflight()
	if p.Harness != "copilot" || p.Version != "GitHub Copilot CLI 1.0.105." || p.Model != cfg.Model || p.Workspace != cfg.Workspace || p.Timeout != CopilotWorkerTimeout || !p.Cancel {
		t.Fatal(p)
	}
}

func TestCopilotStreamRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, stream string
		state        harness.State
	}{
		{"malformed", "oops\n", harness.StateUnknown},
		{"oversize", strings.Repeat("x", (1<<20)+1) + "\n", harness.StateUnknown},
		{"total", strings.Repeat(`{"type":"assistant.message","data":{"text":"`+strings.Repeat(`\u0061`, 100000)+`"}}`+"\n", 8), harness.StateUnknown},
		{"missing-result", "", harness.StateUnknown},
		{"wrong-model", `{"type":"model.call_start","data":{"model":"other"}}` + "\n" + copilotFinal, harness.StateFailed},
		{"ephemeral-wrong-model", `{"type":"session.tools_updated","ephemeral":true,"data":{"model":"other"}}` + "\n" + copilotFinal, harness.StateFailed},
		{"message-wrong-model", `{"type":"assistant.message","data":{"model":"other","toolRequests":[]}}` + "\n" + copilotFinal, harness.StateFailed},
		{"ephemeral-message-wrong-model", `{"type":"assistant.message","ephemeral":true,"data":{"model":"other"}}` + "\n" + copilotFinal, harness.StateFailed},
		{"final-call-wrong-model", `{"type":"model.call_final_result","data":{"model":"other"}}` + "\n" + copilotFinal, harness.StateFailed},
		{"ephemeral-final-call-wrong-model", `{"type":"model.call_final_result","ephemeral":true,"data":{"model":"other"}}` + "\n" + copilotFinal, harness.StateFailed},
		{"missing-exit", `{"type":"result","sessionId":"fixture-session"}` + "\n", harness.StateUnknown},
		{"missing-session", `{"type":"result","exitCode":0}` + "\n", harness.StateUnknown},
		{"failed-result", `{"type":"result","sessionId":"fixture-session","exitCode":1}` + "\n", harness.StateFailed},
		{"after-result", copilotFinal + `{"type":"assistant.idle"}` + "\n", harness.StateUnknown},
		{"unknown-event", `{"type":"future.event"}` + "\n" + copilotFinal, harness.StateUnknown},
		{"ephemeral-unknown-event", `{"type":"future.event","ephemeral":true}` + "\n" + copilotFinal, harness.StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, fake := copilotFixture(t)
			fake.Stream = tc.stream
			copilotWriteConfig(t, cfg, fake)
			r := copilotWait(t, copilotStart(t, copilotFixtureAdapter(t, cfg), copilotRequest(cfg)))
			if r.State != tc.state || r.Success {
				t.Fatalf("%+v", r)
			}
		})
	}
}

func TestCopilotMissingModelEvidence(t *testing.T) {
	h := &copilotExecHandle{codexExecHandle: codexExecHandle{requestedModel: "claude-haiku-4.5", events: make(chan harness.Event, 32)}}
	if h.readStream(strings.NewReader(copilotFinal)) == nil || !h.invalid {
		t.Fatal("success without a reported model")
	}
}

func TestCopilotBinaryUnavailable(t *testing.T) {
	cfg, _ := copilotFixture(t)
	file := filepath.Join(cfg.Workspace, "non-exec")
	_ = os.WriteFile(file, nil, 0600)
	for _, path := range []string{filepath.Join(cfg.Workspace, "missing"), "copilot", cfg.Workspace, file} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			cfg.BinaryPath = path
			if _, err := NewCopilotExec(context.Background(), cfg); !errors.Is(err, harness.ErrUnsupported) || !strings.Contains(err.Error(), "copilot: binary unavailable") {
				t.Fatalf("%v", err)
			}
		})
	}
}

func TestCopilotExplicitModel(t *testing.T) {
	cfg, _ := copilotFixture(t)
	for _, model := range []string{"", "auto", "AUTO", "bad\nmodel"} {
		cfg.Model = model
		if _, err := NewCopilotExec(context.Background(), cfg); !errors.Is(err, harness.ErrUnsupported) {
			t.Fatalf("model %q: %v", model, err)
		}
	}
}

func TestCopilotUnrecognizedVersion(t *testing.T) {
	cfg, fake := copilotFixture(t)
	fake.Version = "other CLI 1.0.105"
	copilotWriteConfig(t, cfg, fake)
	if _, err := NewCopilotExec(context.Background(), cfg); !errors.Is(err, harness.ErrUnsupported) || !strings.Contains(err.Error(), "unrecognized CLI") {
		t.Fatal(err)
	}
}

func TestCopilotEveryRequiredFlag(t *testing.T) {
	for _, flag := range copilotRequiredFlags {
		t.Run(flag, func(t *testing.T) {
			cfg, fake := copilotFixture(t)
			flags := slices.DeleteFunc(slices.Clone(copilotRequiredFlags), func(s string) bool { return s == flag })
			fake.Help = strings.Join(flags, " ") + " " + flag + "-wrong"
			copilotWriteConfig(t, cfg, fake)
			if _, err := NewCopilotExec(context.Background(), cfg); !errors.Is(err, harness.ErrUnsupported) {
				t.Fatalf("missing %s: %v", flag, err)
			}
		})
	}
}

func TestCopilotBinaryChanged(t *testing.T) {
	cfg, _ := copilotFixture(t)
	a := copilotFixtureAdapter(t, cfg)
	now := time.Now().Add(time.Hour)
	if err := os.Chtimes(cfg.BinaryPath, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Start(context.Background(), copilotRequest(cfg)); !errors.Is(err, harness.ErrUnsupported) {
		t.Fatal(err)
	}
}

func TestCopilotDetect(t *testing.T) {
	cfg, _ := copilotFixture(t)
	if p, ok := DetectCopilot("relative", cfg.Workspace, "/missing/copilot"); ok || p != "" {
		t.Fatal(p, ok)
	}
	if p, ok := DetectCopilot(cfg.BinaryPath); !ok || p != cfg.BinaryPath {
		t.Fatal(p, ok)
	}
	if p, ok := copilotLookPath("absent-copilot", []string{"PATH=" + cfg.Workspace}); p != "" || ok {
		t.Fatal(p, ok)
	}
}

func TestCopilotRequestChecks(t *testing.T) {
	cfg, _ := copilotFixture(t)
	a := copilotFixtureAdapter(t, cfg)
	for _, tc := range []struct {
		name   string
		change func(*harness.Request)
	}{
		{"harness", func(r *harness.Request) { r.Harness = "codex" }}, {"model", func(r *harness.Request) { r.Model = "other" }},
		{"workspace", func(r *harness.Request) { r.Workspace = t.TempDir() }}, {"timeout", func(r *harness.Request) { r.Limits.Timeout = CopilotWorkerTimeout + 1 }},
		{"zero-timeout", func(r *harness.Request) { r.Limits.Timeout = 0 }}, {"empty-prompt", func(r *harness.Request) { r.Prompt = "" }},
		{"large-prompt", func(r *harness.Request) { r.Prompt = strings.Repeat("p", (64<<10)+1) }}, {"interactive", func(r *harness.Request) { r.ApprovalMode = harness.ApprovalModeInteractive }},
		{"approval", func(r *harness.Request) { r.Approval = nil }}, {"resume", func(r *harness.Request) { r.ResumeSession = "bad\nsession" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := copilotRequest(cfg)
			tc.change(&req)
			if h, err := a.Start(context.Background(), req); err == nil || h != nil {
				t.Fatal("accepted unsupported request")
			}
		})
	}
}

func TestCopilotAuthRefusal(t *testing.T) {
	cfg, _ := copilotFixture(t)
	a := copilotFixtureAdapter(t, cfg)
	for _, state := range []string{CopilotSignedOut, CopilotAuthUnknown} {
		a.authReady = func(context.Context) (CopilotAuth, error) { return CopilotAuth{State: state}, nil }
		if _, err := a.Capabilities(context.Background()); !errors.Is(err, harness.ErrUnsupported) {
			t.Fatal(err)
		}
		if _, err := a.Start(context.Background(), copilotRequest(cfg)); !errors.Is(err, harness.ErrUnsupported) {
			t.Fatal(err)
		}
	}
}

func copilotAuthLookup(cfg CopilotExecConfig) func(string, []string) (string, bool) {
	return func(name string, _ []string) (string, bool) {
		p := filepath.Join(cfg.Workspace, name+"-fake")
		return p, copilotExecutable(p)
	}
}

func TestCopilotAuthLayers(t *testing.T) {
	for _, tc := range []struct {
		name, platform   string
		gh, security     int
		state, mechanism string
	}{
		{"gh", "darwin", 0, 0, CopilotSignedIn, "gh"}, {"keychain", "darwin", 1, 0, CopilotSignedIn, "keychain"}, {"out", "darwin", 1, 1, CopilotSignedOut, ""}, {"linux-no-keychain", "linux", 1, 0, CopilotSignedOut, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, fake := copilotFixture(t)
			fake.GHExit, fake.SecurityExit = tc.gh, tc.security
			copilotWriteConfig(t, cfg, fake)
			auth, err := copilotAuthStatus(context.Background(), cfg, tc.platform, copilotAuthLookup(cfg))
			if err != nil || auth.State != tc.state || auth.Mechanism != tc.mechanism {
				t.Fatal(auth, err)
			}
			for _, s := range copilotReadSpawns(t, cfg) {
				if slices.Contains(s.Args, "-w") || slices.Contains(s.Args, "-g") {
					t.Fatal("credential-reading option")
				}
			}
		})
	}
}

func TestCopilotAuthMissingHelpers(t *testing.T) {
	cfg, _ := copilotFixture(t)
	auth, err := copilotAuthStatus(context.Background(), cfg, "darwin", func(string, []string) (string, bool) { return "", false })
	if err != nil || auth.State != CopilotSignedOut {
		t.Fatal(auth, err)
	}
}

func TestCopilotAuthMissingGHUsesKeychain(t *testing.T) {
	cfg, fake := copilotFixture(t)
	fake.SecurityExit = 0
	copilotWriteConfig(t, cfg, fake)
	lookup := copilotAuthLookup(cfg)
	auth, err := copilotAuthStatus(context.Background(), cfg, "darwin", func(name string, env []string) (string, bool) {
		if name == "gh" {
			return "", false
		}
		return lookup(name, env)
	})
	if err != nil || auth.State != CopilotSignedIn || auth.Mechanism != "keychain" {
		t.Fatal(auth, err)
	}
}

func TestCopilotAuthTimeout(t *testing.T) {
	cfg, fake := copilotFixture(t)
	fake.Mode = "auth-hang"
	copilotWriteConfig(t, cfg, fake)
	old := copilotProbeTimeout
	copilotProbeTimeout = 80 * time.Millisecond
	defer func() { copilotProbeTimeout = old }()
	start := time.Now()
	auth, err := copilotAuthStatus(context.Background(), cfg, "darwin", copilotAuthLookup(cfg))
	if auth.State != CopilotAuthUnknown || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatal(auth, err)
	}
}

func copilotReadSpawns(t *testing.T, cfg CopilotExecConfig) []copilotSpawn {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cfg.Workspace, "spawns.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var spawns []copilotSpawn
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var s copilotSpawn
		if err := json.Unmarshal(line, &s); err != nil {
			t.Fatal(err)
		}
		spawns = append(spawns, s)
	}
	return spawns
}

func TestCopilotEnvironmentEverySpawn(t *testing.T) {
	cfg, fake := copilotFixture(t)
	canary := "gho_" + strings.Repeat("Q", 36)
	keys := []string{"GH_TOKEN", "GITHUB_TOKEN", "COPILOT_GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}
	for _, key := range keys {
		t.Setenv(key, canary)
	}
	t.Setenv("PATH", cfg.Workspace+":/usr/bin:/bin")
	t.Setenv("COPILOT_AUTO_UPDATE", "true")
	t.Setenv("UNTRUSTED_SELECTOR", canary)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	fake.Token = canary
	fake.GHExit = 0
	copilotWriteConfig(t, cfg, fake)
	a := copilotFixtureAdapter(t, cfg)
	var output strings.Builder
	for _, resume := range []string{"", "fixture-session", ""} {
		req := copilotRequest(cfg)
		req.ResumeSession = resume
		h := copilotStart(t, a, req)
		r := copilotWait(t, h)
		if r.State != harness.StateSucceeded {
			t.Fatalf("%+v", r)
		}
		fmt.Fprintf(&output, "%+v", r)
		for e := range h.Events() {
			fmt.Fprintf(&output, "%+v", e)
		}
	}
	auth, err := copilotAuthStatus(context.Background(), cfg, "darwin", copilotAuthLookup(cfg))
	fmt.Fprintf(&output, "%+v %v", auth, err)
	fake.GHExit = 1
	fake.SecurityExit = 0
	copilotWriteConfig(t, cfg, fake)
	auth, err = copilotAuthStatus(context.Background(), cfg, "darwin", copilotAuthLookup(cfg))
	fmt.Fprintf(&output, "%+v %v", auth, err)
	encoded, _ := json.Marshal(a.Preflight())
	output.Write(encoded)
	output.Write(logs.Bytes())
	if strings.Contains(output.String(), canary) {
		t.Fatal("credential leaked in observable output")
	}
	spawns := copilotReadSpawns(t, cfg)
	if len(spawns) != 8 {
		t.Fatalf("spawn count %d, want version/help, start/resume/retry and 3 auth layers", len(spawns))
	}
	for _, s := range spawns {
		data, _ := json.Marshal(s)
		if bytes.Contains(data, []byte(canary)) {
			t.Fatal("canary reached a child")
		}
		for _, key := range keys {
			for _, arg := range s.Args {
				if strings.Contains(arg, key) {
					t.Fatal("token variable name reached child argv")
				}
			}
		}
		for _, entry := range s.Env {
			key, _, _ := strings.Cut(entry, "=")
			if slices.Contains(keys, key) {
				t.Fatal("token variable reached child")
			}
		}
		pathOK, homeOK, pinned := false, false, false
		for _, entry := range s.Env {
			if strings.HasPrefix(entry, "PATH=") {
				pathOK = slices.Contains(filepath.SplitList(strings.TrimPrefix(entry, "PATH=")), "/opt/homebrew/bin")
			}
			homeOK = homeOK || entry == "COPILOT_HOME="+cfg.CopilotHome
			pinned = pinned || entry == "COPILOT_AUTO_UPDATE=false"
		}
		if !pathOK || !homeOK || !pinned {
			t.Fatal("missing env control")
		}
	}
	if !slices.Contains(spawns[3].Args, "--resume=fixture-session") {
		t.Fatal("resume argv missing")
	}
}

func TestCopilotToolControls(t *testing.T) {
	cfg, _ := copilotFixture(t)
	cfg.AvailableTools = []string{"read", "shell"}
	cfg.AllowTools = []string{"read"}
	cfg.DenyTools = []string{"shell(rm:*)"}
	a := copilotFixtureAdapter(t, cfg)
	cfg.AllowTools[0] = "changed"
	copilotWait(t, copilotStart(t, a, copilotRequest(cfg)))
	spawns := copilotReadSpawns(t, cfg)
	args := spawns[len(spawns)-1].Args
	for _, arg := range []string{"--available-tools=read,shell", "--allow-tool=read", "--deny-tool=shell(rm:*)", "--deny-tool=shell(git push)", "--deny-tool=shell(gh:*)"} {
		if !slices.Contains(args, arg) {
			t.Fatalf("missing %s", arg)
		}
	}
}

func TestCopilotEmptyToolsAndPromptPrivacy(t *testing.T) {
	cfg, _ := copilotFixture(t)
	h := copilotStart(t, copilotFixtureAdapter(t, cfg), copilotRequest(cfg))
	copilotWait(t, h)
	if !slices.Contains(h.argv, "--available-tools=") || slices.Contains(h.argv, "fixture prompt") {
		t.Fatal("tool default or prompt privacy")
	}
	if err := h.Respond(context.Background(), "p", "o"); !errors.Is(err, harness.ErrOptionNotOffered) {
		t.Fatal(err)
	}
}

func TestCopilotReceipt(t *testing.T) {
	cfg, _ := copilotFixture(t)
	rec := &harness.MemoryRecorder{}
	req := copilotRequest(cfg)
	r, err := harness.Run(context.Background(), copilotFixtureAdapter(t, cfg), rec, nil, req)
	if err != nil || r.State != harness.StateSucceeded || r.ActualModel != cfg.Model {
		t.Fatal(r, err)
	}
	terminals := 0
	for _, r := range rec.Receipts() {
		if r.State.Terminal() {
			terminals++
		}
		if r.RequestID != req.RequestID || r.TaskID != req.TaskID || r.AttemptID != req.AttemptID || r.ApprovalID != req.Approval.ApprovalID {
			t.Fatal(r)
		}
	}
	if terminals != 1 {
		t.Fatal(terminals)
	}
}

func TestCopilotDefaultTermGrace(t *testing.T) {
	if copilotDefaultTermGrace != 5*time.Second || copilotTermGrace != 5*time.Second {
		t.Fatal("default TERM grace changed")
	}
}

func copilotShortGrace(t *testing.T) time.Duration {
	t.Helper()
	old := copilotTermGrace
	copilotTermGrace = 250 * time.Millisecond
	t.Cleanup(func() { copilotTermGrace = old })
	return copilotTermGrace
}

func TestCopilotCancelTermExitZero(t *testing.T) {
	grace := copilotShortGrace(t)
	cfg, fake := copilotFixture(t)
	fake.Mode = "term"
	copilotWriteConfig(t, cfg, fake)
	a := copilotFixtureAdapter(t, cfg)
	var signals []syscall.Signal
	a.prepare = func(cmd *exec.Cmd, id string) (workerOwner, error) {
		o, err := copilotFixturePrepare(cmd, id)
		if err != nil {
			return nil, err
		}
		g := o.(*copilotGraceOwner)
		originalSignal := g.signal
		g.signal = func(pid int, s syscall.Signal) error {
			if pid >= 0 {
				t.Error("signal did not target group")
			}
			signals = append(signals, s)
			return originalSignal(pid, s)
		}
		return o, nil
	}
	h := copilotStart(t, a, copilotRequest(cfg))
	copilotWaitFile(t, filepath.Join(cfg.Workspace, "root.ready"))
	start := time.Now()
	if err := h.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := copilotWait(t, h)
	if r.State != harness.StateCancelled || r.Success || time.Since(start) >= grace || !slices.Equal(signals, []syscall.Signal{syscall.SIGTERM}) {
		t.Fatalf("result=%+v signals=%v elapsed=%s", r, signals, time.Since(start))
	}
}

func TestCopilotKillAfterTermGrace(t *testing.T) {
	grace := copilotShortGrace(t)
	cfg, fake := copilotFixture(t)
	fake.Mode = "ignore"
	copilotWriteConfig(t, cfg, fake)
	a := copilotFixtureAdapter(t, cfg)
	var signals []syscall.Signal
	var times []time.Time
	a.prepare = func(cmd *exec.Cmd, id string) (workerOwner, error) {
		o, err := copilotFixturePrepare(cmd, id)
		if err != nil {
			return nil, err
		}
		g := o.(*copilotGraceOwner)
		originalSignal := g.signal
		g.signal = func(pid int, s syscall.Signal) error {
			if pid >= 0 {
				t.Error("signal did not target group")
			}
			signals = append(signals, s)
			times = append(times, time.Now())
			return originalSignal(pid, s)
		}
		return o, nil
	}
	h := copilotStart(t, a, copilotRequest(cfg))
	copilotWaitFile(t, filepath.Join(cfg.Workspace, "root.ready"))
	start := time.Now()
	if err := h.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := copilotWait(t, h)
	if r.State != harness.StateCancelled || time.Since(start) < grace || !slices.Equal(signals, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}) || times[1].Sub(times[0]) < grace {
		t.Fatalf("result=%+v signals=%v elapsed=%s", r, signals, time.Since(start))
	}
}

func TestCopilotCancelGraceBeyondCleanupTimeout(t *testing.T) {
	old := copilotTermGrace
	copilotTermGrace = workerCleanupTimeout + 100*time.Millisecond
	t.Cleanup(func() { copilotTermGrace = old })
	cfg, fake := copilotFixture(t)
	fake.Mode = "ignore"
	copilotWriteConfig(t, cfg, fake)
	h := copilotStart(t, copilotFixtureAdapter(t, cfg), copilotRequest(cfg))
	copilotWaitFile(t, filepath.Join(cfg.Workspace, "root.ready"))
	start := time.Now()
	if err := h.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := copilotWait(t, h)
	if time.Since(start) < copilotTermGrace || r.State != harness.StateCancelled || r.Containment != workerContained {
		t.Fatalf("grace longer than shared cleanup: %+v", r)
	}
}

func TestCopilotGroupGrandchildNoSurvivor(t *testing.T) { copilotGroupLifecycle(t, false) }

func TestCopilotProductionGroupGrandchildNoSurvivor(t *testing.T) {
	requireWorkerContainment(t)
	copilotGroupLifecycle(t, true)
}

func copilotGroupLifecycle(t *testing.T, production bool) {
	copilotShortGrace(t)
	copilotTermGrace = 500 * time.Millisecond
	cfg, fake := copilotFixture(t)
	fake.Mode = "tree"
	copilotWriteConfig(t, cfg, fake)
	a := copilotFixtureAdapter(t, cfg)
	if production {
		a.prepare = prepareCopilotWorker
	}
	h := copilotStart(t, a, copilotRequest(cfg))
	pids := map[string]copilotPID{}
	for _, role := range []string{"root", "parent", "group-term", "detached", "ignore"} {
		data := copilotWaitFile(t, filepath.Join(cfg.Workspace, role+".pid"))
		var p copilotPID
		if err := json.Unmarshal(data, &p); err != nil {
			t.Fatal(err)
		}
		pids[role] = p
	}
	copilotWaitFile(t, filepath.Join(cfg.Workspace, "group-term.ready"))
	copilotWaitFile(t, filepath.Join(cfg.Workspace, "ignore.ready"))
	copilotWaitFile(t, filepath.Join(cfg.Workspace, "detached.ready"))
	root := pids["root"]
	if root.PGID != root.PID || root.PGID == syscall.Getpgrp() || pids["group-term"].PGID != root.PGID || pids["detached"].PGID == root.PGID || pids["ignore"].PGID != root.PGID {
		t.Fatal("group isolation is incorrect")
	}
	cancelled := make(chan error, 1)
	go func() { cancelled <- h.Cancel(context.Background()) }()
	copilotWaitFile(t, filepath.Join(cfg.Workspace, "group-term.term"))
	// The shared owner is still inside TERM grace while the same-group
	// grandchild has already disappeared. Cleanup KILL cannot explain this.
	deadline := time.Now().Add(400 * time.Millisecond)
	for syscall.Kill(pids["group-term"].PID, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err := syscall.Kill(pids["group-term"].PID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("group grandchild survived TERM: %v", err)
	}
	if err := <-cancelled; err != nil {
		t.Fatal(err)
	}
	r := copilotWait(t, h)
	if r.State != harness.StateCancelled || r.Containment != workerContained {
		t.Fatal(r)
	}
	for role, p := range pids {
		if p.RunID == "" || p.RunID != root.RunID {
			t.Fatal("missing inherited run tag")
		}
		if err := syscall.Kill(p.PID, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("survivor or zombie %s (%d): %v", role, p.PID, err)
		}
	}
	select {
	case <-h.run.reaped:
	case <-time.After(time.Second):
		t.Fatal("run slot not released")
	}
	deadline = time.Now().Add(time.Second)
	for {
		codexWorkerReaper.mu.Lock()
		active := codexWorkerReaper.active[root.RunID]
		codexWorkerReaper.mu.Unlock()
		if !active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("run registration retained")
		}
		time.Sleep(time.Millisecond)
	}
	if processes, err := workerProcessSnapshot(root.RunID); err == nil {
		for _, p := range processes {
			if p.RunID == root.RunID {
				t.Fatal("tagged survivor")
			}
		}
	}
}

func TestCopilotTimeoutCancelled(t *testing.T) {
	copilotShortGrace(t)
	cfg, fake := copilotFixture(t)
	fake.Mode = "term"
	copilotWriteConfig(t, cfg, fake)
	req := copilotRequest(cfg)
	req.Limits.Timeout = 100 * time.Millisecond
	r := copilotWait(t, copilotStart(t, copilotFixtureAdapter(t, cfg), req))
	if r.State != harness.StateCancelled {
		t.Fatal(r)
	}
}

func TestCopilotCancelContextBound(t *testing.T) {
	copilotShortGrace(t)
	cfg, fake := copilotFixture(t)
	fake.Mode = "ignore"
	copilotWriteConfig(t, cfg, fake)
	h := copilotStart(t, copilotFixtureAdapter(t, cfg), copilotRequest(cfg))
	copilotWaitFile(t, filepath.Join(cfg.Workspace, "root.ready"))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := h.Cancel(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if r := copilotWait(t, h); r.State != harness.StateCancelled {
		t.Fatal(r)
	}
}

func TestCopilotStartContextCancelled(t *testing.T) {
	copilotShortGrace(t)
	for _, mode := range []string{"term", "success"} {
		t.Run(mode, func(t *testing.T) {
			cfg, fake := copilotFixture(t)
			fake.Mode = mode
			copilotWriteConfig(t, cfg, fake)
			a := copilotFixtureAdapter(t, cfg)
			ctx, cancel := context.WithCancel(context.Background())
			a.prepare = func(cmd *exec.Cmd, id string) (workerOwner, error) {
				o, err := copilotFixturePrepare(cmd, id)
				cancel()
				return o, err
			}
			h, err := a.Start(ctx, copilotRequest(cfg))
			if err != nil {
				t.Fatal(err)
			}
			if r := copilotWait(t, h); r.State != harness.StateCancelled {
				t.Fatal(r)
			}
		})
	}
}

func TestCopilotCancelledBeforeStart(t *testing.T) {
	cfg, _ := copilotFixture(t)
	a := copilotFixtureAdapter(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.Start(ctx, copilotRequest(cfg)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(copilotReadSpawns(t, cfg)) != 2 {
		t.Fatal("launched after cancelled context")
	}
}

func TestCopilotConcurrentCancel(t *testing.T) {
	copilotShortGrace(t)
	cfg, fake := copilotFixture(t)
	fake.Mode = "term"
	copilotWriteConfig(t, cfg, fake)
	h := copilotStart(t, copilotFixtureAdapter(t, cfg), copilotRequest(cfg))
	copilotWaitFile(t, filepath.Join(cfg.Workspace, "root.ready"))
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := h.Cancel(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if r := copilotWait(t, h); r.State != harness.StateCancelled {
		t.Fatal(r)
	}
	if err := h.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCopilotProductionOwner(t *testing.T) {
	requireWorkerContainment(t)
	cfg, _ := copilotFixture(t)
	a := copilotFixtureAdapter(t, cfg)
	a.prepare = prepareCopilotWorker
	if r := copilotWait(t, copilotStart(t, a, copilotRequest(cfg))); r.State != harness.StateSucceeded {
		t.Fatal(r)
	}
}

func TestCopilotLiveSmoke(t *testing.T) {
	if os.Getenv("EYRIE_COPILOT_LIVE") != "1" {
		t.Skip("opt-in live Copilot smoke")
	}
	if !copilotExecutable("/opt/homebrew/bin/copilot") {
		t.Skip("Copilot not installed")
	}
	cfg := CopilotExecConfig{BinaryPath: "/opt/homebrew/bin/copilot", Workspace: t.TempDir(), Model: "claude-haiku-4.5"}
	a, err := NewCopilotExec(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	req := copilotRequest(cfg)
	req.Prompt = "Reply with exactly: pong"
	req.Limits.Timeout = CopilotWorkerTimeout
	h := copilotStart(t, a, req)
	ctx, cancel := context.WithTimeout(context.Background(), CopilotWorkerTimeout+10*time.Second)
	defer cancel()
	r, err := h.Wait(ctx)
	if err != nil || r.State != harness.StateSucceeded || r.Model != cfg.Model {
		t.Fatal(r, err)
	}
	for _, arg := range []string{"--available-tools=", "--deny-tool=shell(git push)", "--deny-tool=shell(gh:*)", "--no-ask-user", "--disable-builtin-mcps", "--no-auto-update", "--no-custom-instructions"} {
		if !slices.Contains(h.argv, arg) {
			t.Fatal("missing CLI control")
		}
	}
	if runtime.GOOS != "darwin" {
		t.Log("Linux uses the shared subreaper supervisor")
	}
	if slices.Contains(h.argv, req.Prompt) {
		t.Fatal("prompt retained")
	}
	for _, entry := range copilotChildEnv(cfg) {
		name, _, _ := strings.Cut(entry, "=")
		if strings.Contains(name, "TOKEN") {
			t.Fatal("token in child environment")
		}
	}
}

func TestCopilotPreflightBounded(t *testing.T) {
	for _, mode := range []string{"probe-hang", "probe-overflow"} {
		t.Run(mode, func(t *testing.T) {
			cfg, fake := copilotFixture(t)
			fake.Mode = mode
			if mode == "probe-overflow" {
				fake.Version = strings.Repeat("x", (64<<10)+1)
			}
			copilotWriteConfig(t, cfg, fake)
			old := copilotProbeTimeout
			copilotProbeTimeout = 80 * time.Millisecond
			defer func() { copilotProbeTimeout = old }()
			start := time.Now()
			if _, err := NewCopilotExec(context.Background(), cfg); !errors.Is(err, harness.ErrUnsupported) || time.Since(start) > 2*time.Second {
				t.Fatal(err)
			}
		})
	}
}

func TestCopilotProbeTimeoutKillsProcessGroup(t *testing.T) {
	for _, probe := range []string{"--version", "--help", "gh-fake", "security-fake"} {
		t.Run(probe, func(t *testing.T) {
			cfg, fake := copilotFixture(t)
			fake.Mode = "probe-tree=" + probe
			copilotWriteConfig(t, cfg, fake)
			old := copilotProbeTimeout
			copilotProbeTimeout = time.Second
			t.Cleanup(func() { copilotProbeTimeout = old })
			roles := []string{"probe-root", "probe-child", "probe-grandchild"}
			t.Cleanup(func() {
				for _, role := range roles {
					data, _ := os.ReadFile(filepath.Join(cfg.Workspace, role+".pid"))
					var p copilotPID
					if json.Unmarshal(data, &p) == nil && p.PID > 0 {
						_ = syscall.Kill(p.PID, syscall.SIGKILL)
					}
				}
			})
			start := time.Now()
			if strings.HasPrefix(probe, "--") {
				if _, err := NewCopilotExec(context.Background(), cfg); !errors.Is(err, harness.ErrUnsupported) {
					t.Fatalf("preflight timeout: %v", err)
				}
			} else {
				auth, err := copilotAuthStatus(context.Background(), cfg, "darwin", copilotAuthLookup(cfg))
				if !errors.Is(err, context.DeadlineExceeded) || auth.State != CopilotAuthUnknown {
					t.Fatalf("auth timeout: %+v, %v", auth, err)
				}
			}
			if time.Since(start) > 3*time.Second {
				t.Fatal("probe did not return promptly after timeout")
			}
			var pgid int
			for _, role := range roles {
				var p copilotPID
				if err := json.Unmarshal(copilotWaitFile(t, filepath.Join(cfg.Workspace, role+".pid")), &p); err != nil {
					t.Fatal(err)
				}
				if role == "probe-root" {
					pgid = p.PID
				}
				if p.PGID != pgid || pgid == syscall.Getpgrp() {
					t.Fatal("probe tree did not use its own process group")
				}
				deadline := time.Now().Add(time.Second)
				for {
					info, err := workerProcessInfo(p.PID)
					if errors.Is(err, syscall.ESRCH) || os.IsNotExist(err) || err == nil && info.Zombie {
						break
					}
					if err != nil || time.Now().After(deadline) {
						t.Errorf("%s survived probe timeout: %v", role, err)
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				if role == "probe-root" && !errors.Is(syscall.Kill(p.PID, 0), syscall.ESRCH) {
					t.Error("probe leader was not reaped")
				}
			}
		})
	}
}

func TestCopilotChildPathPreserved(t *testing.T) {
	for _, path := range []string{"", "/usr/bin:/bin", "/usr/bin:/opt/homebrew/bin:/bin"} {
		t.Setenv("PATH", path)
		env := copilotChildEnv(CopilotExecConfig{})
		for _, entry := range env {
			if strings.HasPrefix(entry, "PATH=") {
				parts := filepath.SplitList(strings.TrimPrefix(entry, "PATH="))
				count := 0
				for _, p := range parts {
					if p == "/opt/homebrew/bin" {
						count++
					}
				}
				if count != 1 || path == "" && !slices.Equal(parts, []string{"/opt/homebrew/bin"}) || path != "" && (!slices.Contains(parts, "/usr/bin") || !slices.Contains(parts, "/bin")) {
					t.Fatal("child PATH changed")
				}
			}
		}
	}
}

func TestCopilotProbeErrorsNeverEchoOutput(t *testing.T) {
	cfg, fake := copilotFixture(t)
	canary := "gho_" + strings.Repeat("Q", 36)
	fake.Version = canary
	fake.Token = canary
	copilotWriteConfig(t, cfg, fake)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	_, err := NewCopilotExec(context.Background(), cfg)
	if err == nil || strings.Contains(err.Error(), canary) {
		t.Fatal("CLI probe output leaked")
	}
	auth, err := copilotAuthStatus(context.Background(), cfg, "darwin", copilotAuthLookup(cfg))
	encoded, _ := json.Marshal(auth)
	if err != nil || bytes.Contains(encoded, []byte(canary)) || strings.Contains(logs.String(), canary) {
		t.Fatal("auth probe output leaked")
	}
}

func TestCopilotBinaryChangedDuringAuth(t *testing.T) {
	cfg, _ := copilotFixture(t)
	a := copilotFixtureAdapter(t, cfg)
	a.authReady = func(context.Context) (CopilotAuth, error) {
		now := time.Now().Add(time.Hour)
		if err := os.Chtimes(cfg.BinaryPath, now, now); err != nil {
			t.Fatal(err)
		}
		return CopilotAuth{State: CopilotSignedIn}, nil
	}
	if _, err := a.Start(context.Background(), copilotRequest(cfg)); !errors.Is(err, harness.ErrUnsupported) {
		t.Fatal(err)
	}
	if len(copilotReadSpawns(t, cfg)) != 2 {
		t.Fatal("changed binary launched")
	}
}

// Reproduce a stale group identity before either TERM or KILL. No numeric PGID
// signal is allowed after ownership changes, even if a group still exists.
func TestCopilotGroupSignalsRevalidateIdentity(t *testing.T) {
	for _, phase := range []string{"TERM", "KILL", "reaped"} {
		t.Run(phase, func(t *testing.T) {
			identity := "original"
			var signals []syscall.Signal
			o := &copilotGraceOwner{identity: identity, group: func() int { return 1234567 },
				identify: func(int) (string, error) { return identity, nil },
				grace:    time.Millisecond, live: func() bool { return true },
				signal: func(_ int, s syscall.Signal) error {
					signals = append(signals, s)
					identity = "replacement"
					return nil
				},
			}
			if phase == "TERM" {
				identity = "replacement"
			}
			if phase == "reaped" {
				o.retired = true
			}
			err := o.ArmGrace()()
			if phase == "KILL" {
				if err == nil || !slices.Equal(signals, []syscall.Signal{syscall.SIGTERM}) {
					t.Fatalf("signals=%v err=%v", signals, err)
				}
			} else if len(signals) != 0 {
				t.Fatalf("stale group signalled: %v", signals)
			}
		})
	}
}

// The CLI exits on TERM but its descendants ignore TERM. Neither the Darwin
// waiter nor Linux's independent supervisor may kill them before the deadline.
func TestCopilotLeaderExitPreservesDescendantTermGrace(t *testing.T) {
	copilotLeaderExitGrace(t, false)
}

// Reproduce the interval after cancellation is armed but before TERM runs.
// Force the leader to exit in that interval; exit cleanup must wait its turn.
func TestCopilotCancelArmedBeforeLeaderExitCleanup(t *testing.T) {
	copilotLeaderExitGrace(t, true)
}

func copilotLeaderExitGrace(t *testing.T, exitBeforeSignal bool) {
	copilotShortGrace(t)
	copilotTermGrace = 600 * time.Millisecond
	cfg, fake := copilotFixture(t)
	fake.Mode = "tree"
	if exitBeforeSignal {
		fake.Mode = "tree-exit-trigger"
	}
	copilotWriteConfig(t, cfg, fake)
	a := copilotFixtureAdapter(t, cfg)
	observed := make(chan struct{})
	signalling := make(chan struct{})
	release := make(chan struct{})
	termStarted := make(chan time.Time, 1)
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	a.prepare = func(cmd *exec.Cmd, id string) (workerOwner, error) {
		owner, err := copilotFixturePrepare(cmd, id)
		if err != nil {
			return nil, err
		}
		g := owner.(*copilotGraceOwner)
		waitExit := g.waitExit
		g.waitExit = func() error { err := waitExit(); close(observed); return err }
		send := g.signal
		g.signal = func(pid int, s syscall.Signal) error {
			if s == syscall.SIGTERM {
				close(signalling)
				if exitBeforeSignal {
					<-release
				}
				termStarted <- time.Now()
			}
			return send(pid, s)
		}
		return owner, nil
	}
	h := copilotStart(t, a, copilotRequest(cfg))
	var ignored []copilotPID
	for _, role := range []string{"ignore", "detached"} {
		var pid copilotPID
		if err := json.Unmarshal(copilotWaitFile(t, filepath.Join(cfg.Workspace, role+".pid")), &pid); err != nil {
			t.Fatal(err)
		}
		copilotWaitFile(t, filepath.Join(cfg.Workspace, role+".ready"))
		ignored = append(ignored, pid)
	}
	copilotWaitFile(t, filepath.Join(cfg.Workspace, "group-term.ready"))
	cancelled := make(chan error, 1)
	go func() { cancelled <- h.Cancel(context.Background()) }()
	select {
	case <-signalling:
	case <-time.After(3 * time.Second):
		t.Fatal("TERM not reached")
	}
	if exitBeforeSignal {
		if err := os.WriteFile(filepath.Join(cfg.Workspace, "root.exit"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-observed:
	case <-time.After(3 * time.Second):
		t.Fatal("leader exit not observed")
	}
	// waitExit only observes exit. The original leader is still a waitable
	// zombie, which reserves its PID/PGID while descendant signals are pending.
	var root copilotPID
	_ = json.Unmarshal(copilotWaitFile(t, filepath.Join(cfg.Workspace, "root.pid")), &root)
	if p, err := workerProcessInfo(root.PID); err != nil || !p.Zombie {
		t.Fatalf("group anchor not reserved: %+v %v", p, err)
	}
	unblock()
	deadline := (<-termStarted).Add(copilotTermGrace)
	for time.Now().Before(deadline) {
		for _, pid := range ignored {
			p, err := workerProcessInfo(pid.PID)
			if time.Now().Before(deadline) && (err != nil || p.Zombie) {
				t.Fatalf("descendant killed before grace: %+v %v", p, err)
			}
		}
		time.Sleep(time.Millisecond)
	}
	if err := <-cancelled; err != nil {
		t.Fatal(err)
	}
	if r := copilotWait(t, h); r.State != harness.StateCancelled || r.Containment != workerContained {
		t.Fatalf("%+v", r)
	}
	for _, pid := range ignored {
		if err := syscall.Kill(pid.PID, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("survivor or zombie %d: %v", pid.PID, err)
		}
	}
}

func TestCopilotExitProofRequiresSupervisorContainment(t *testing.T) {
	for _, containment := range []string{workerContained, workerEscapeSuspected} {
		owner := &copilotGraceOwner{workerOwner: &testWorkerOwner{confirm: func() (workerExit, string) {
			return workerExit{}, containment
		}}}
		if got := owner.ExitConfirmed(); got != (containment == workerContained) {
			t.Fatalf("containment %q: exit proof = %v", containment, got)
		}
	}
}
