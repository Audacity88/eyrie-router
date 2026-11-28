package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

func claudeFixture(t *testing.T) (ClaudeExecConfig, string) {
	t.Helper()
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	for dst, src := range map[string]string{"claude": "claude-exec.sh", "events.jsonl": "claude-success.jsonl", "start.jsonl": "claude-start.jsonl"} {
		data, err := os.ReadFile(filepath.Join("testdata", src))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, dst), data, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return ClaudeExecConfig{BinaryPath: filepath.Join(dir, "claude"), Workspace: dir,
		Provider: "anthropic", AuthMode: "api-key", Model: "claude-sonnet-4-20250514"}, dir
}

func claudeRequest(cfg ClaudeExecConfig) harness.Request {
	req := execRequest(cfg.Workspace)
	req.Harness, req.Model = "claude-code", cfg.Model
	return req
}

func fixtureClaude(t *testing.T, cfg ClaudeExecConfig) *ClaudeExec {
	t.Helper()
	requireWorkerContainment(t)
	// The fake binary needs no credential. Inject only readiness, never auth material.
	a, err := newClaudeExec(context.Background(), cfg, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestClaudeExecReceipt(t *testing.T) {
	cfg, dir := claudeFixture(t)
	a := fixtureClaude(t, cfg)
	p := a.Preflight()
	if p.Version != "2.1.283 (Claude Code)" || p.Provider != cfg.Provider || p.AuthMode != cfg.AuthMode || p.Model != cfg.Model || p.Workspace != dir || !p.Cancel || p.Timeout != ClaudeWorkerTimeout {
		t.Fatalf("preflight = %+v", p)
	}
	rec := &harness.MemoryRecorder{}
	req := claudeRequest(cfg)
	r, err := harness.Run(context.Background(), a, rec, nil, req)
	if err != nil || r.State != harness.StateSucceeded || r.NativeSession != "fixture-session" || r.ActualModel != cfg.Model || r.Usage == nil || r.Usage.InputTokens != 7 || r.Usage.OutputTokens != 3 {
		t.Fatalf("receipt = %+v, error = %v", r, err)
	}
	terminals := 0
	for _, receipt := range rec.Receipts() {
		if receipt.RequestID != req.RequestID || receipt.TaskID != req.TaskID || receipt.AttemptID != req.AttemptID || receipt.OfferingID != req.OfferingID || receipt.ApprovalID != req.Approval.ApprovalID {
			t.Fatalf("uncorrelated receipt = %+v", receipt)
		}
		if receipt.State.Terminal() {
			terminals++
		}
	}
	if terminals != 1 {
		t.Fatalf("terminal receipts = %d", terminals)
	}
	if _, err := harness.Run(context.Background(), a, rec, nil, req); !errors.Is(err, harness.ErrDuplicateAttempt) {
		t.Fatalf("duplicate = %v", err)
	}
	starts, _ := os.ReadFile(filepath.Join(dir, "starts"))
	if string(starts) != "start\n" {
		t.Fatalf("starts = %q", starts)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	for _, want := range []string{"--print\n", "--output-format\nstream-json\n", "--model\n" + cfg.Model + "\n", "--tools\n\n", "--bare\n", "--safe-mode\n", "--restricted\n", "--permission-mode\ndontAsk\n", "--setting-sources\n\n", "--strict-mcp-config\n", "--mcp-config\n{\"mcpServers\":{}}\n", "--no-session-persistence\n"} {
		if !strings.Contains(string(args), want) {
			t.Fatalf("missing control %q", want)
		}
	}
	if strings.Contains(string(args), "fallback") || strings.Contains(string(args), req.Prompt) {
		t.Fatal("fallback or prompt in argv")
	}
	for file, want := range map[string]string{"cwd": cfg.Workspace, "prompt": req.Prompt} {
		got, _ := os.ReadFile(filepath.Join(dir, file))
		if strings.TrimSpace(string(got)) != want {
			t.Fatalf("%s differs", file)
		}
	}
}

func TestClaudeExecNullableUsageOnTerminalOutcomes(t *testing.T) {
	start, err := os.ReadFile("testdata/claude-start.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, outcome := range []harness.State{harness.StateSucceeded, harness.StateFailed, harness.StateCancelled} {
		for _, tc := range []struct {
			name, fields string
			kind         harness.UsageKind
			costJSON     string
			input        int64
		}{
			{"missing cost", `"usage":{"input_tokens":7,"output_tokens":3}`, harness.UsageQuota, "null", 7},
			{"null cost", `"usage":{"input_tokens":7,"output_tokens":3},"total_cost_usd":null`, harness.UsageQuota, "null", 7},
			{"reported zero", `"usage":{"input_tokens":7,"output_tokens":3},"total_cost_usd":0`, harness.UsageReported, "0", 7},
			{"reported cost", `"usage":{"input_tokens":7,"output_tokens":3},"total_cost_usd":0.12`, harness.UsageReported, "0.12", 7},
			{"cost without tokens", `"total_cost_usd":0`, harness.UsageReported, "0", 0},
			{"all zero", `"usage":{"input_tokens":0,"output_tokens":0}`, harness.UsageUnknown, "null", 0},
			{"no usage", `"permission_denials":[]`, harness.UsageUnknown, "null", 0},
		} {
			t.Run(string(outcome)+"/"+tc.name, func(t *testing.T) {
				h := &claudeExecHandle{codexExecHandle: codexExecHandle{
					run:    &ownedWorker{done: make(chan workerTermination, 1)},
					events: make(chan harness.Event, 8), done: make(chan struct{}),
					requestedModel: "claude-sonnet-4-20250514", provider: "anthropic",
				}}
				subtype := "success"
				if outcome == harness.StateFailed {
					subtype = "error_during_execution"
				}
				stream := string(start) + `{"type":"result","session_id":"fixture-session","subtype":"` + subtype + `",` + tc.fields + "}\n"
				err := h.readStream(strings.NewReader(stream))
				if (err != nil) != (outcome == harness.StateFailed) {
					t.Fatalf("read stream = %v", err)
				}
				h.run.done <- workerTermination{containment: workerContained,
					exit:    workerExit{Success: outcome == harness.StateSucceeded, Killed: outcome == harness.StateCancelled},
					stopped: outcome == harness.StateCancelled}
				h.finish()
				result, err := h.Wait(context.Background())
				usage := harness.NormalizeUsage(result.Usage)
				if err != nil || result.State != outcome || usage.Kind != tc.kind || usage.InputTokens != tc.input {
					t.Fatalf("result = %+v, usage = %+v, error = %v", result, usage, err)
				}
				if tc.input != 0 && usage.OutputTokens != 3 {
					t.Fatalf("output tokens = %d", usage.OutputTokens)
				}
				if tc.name != "no usage" && (usage.Provider != "anthropic" || usage.Model != "claude-sonnet-4-20250514") {
					t.Fatalf("observed provenance lost: %+v", usage)
				}
				data, err := json.Marshal(usage)
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(data, &fields); err != nil || string(fields["CostUSD"]) != tc.costJSON {
					t.Fatalf("serialized cost = %s, want %s; error = %v", fields["CostUSD"], tc.costJSON, err)
				}
			})
		}
	}
}

func TestClaudeExecProgressAndTimeout(t *testing.T) {
	cfg, dir := claudeFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "hang"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a := fixtureClaude(t, cfg)
	req := claudeRequest(cfg)
	req.Limits.Timeout = 300 * time.Millisecond
	h, err := a.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, want := range []string{"Claude Code started", "Claude Code progress"} {
		select {
		case event := <-h.Events():
			if event.Kind != harness.EventProgress || event.Summary != want {
				t.Fatalf("progress = %+v, want %q", event, want)
			}
		case <-ctx.Done():
			t.Fatal("no fixture progress")
		}
	}
	r, err := h.Wait(ctx)
	if err != nil || r.State != harness.StateCancelled {
		t.Fatalf("timeout result = %+v, error = %v", r, err)
	}
	if err := h.Respond(ctx, "prompt", "allow"); !errors.Is(err, harness.ErrOptionNotOffered) {
		t.Fatalf("unexpected approval response = %v", err)
	}
	req.AttemptID = "timeout"
	rec := &harness.MemoryRecorder{}
	receipt, err := harness.Run(context.Background(), a, rec, nil, req)
	if err != nil || receipt.State != harness.StateCancelled || receipt.AttemptID != "timeout" {
		t.Fatalf("timeout receipt = %+v, error = %v", receipt, err)
	}
}

func TestClaudeExecExplicitCancelAndEnvironment(t *testing.T) {
	cfg, dir := claudeFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "hang"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"CLAUDE_CODE_USE_BEDROCK": "1", "ANTHROPIC_MODEL": "sonnet",
		"ANTHROPIC_BASE_URL": "https://fixture.invalid", "NODE_OPTIONS": "--inspect",
	} {
		t.Setenv(key, value)
	}
	a := fixtureClaude(t, cfg)
	cmd := a.command(context.Background(), false, "--help")
	for _, entry := range cmd.Env {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "HOME", "PATH", "TMPDIR", "LANG", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC":
		default:
			t.Fatalf("unexpected environment key %s", key)
		}
	}
	h, err := a.Start(context.Background(), claudeRequest(cfg))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	select {
	case <-h.Events():
	case <-ctx.Done():
		t.Fatal("fixture did not start")
	}
	if err := h.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := h.Wait(ctx)
	if err != nil || r.State != harness.StateCancelled {
		t.Fatalf("cancel result = %+v, error = %v", r, err)
	}
	if err := h.Cancel(ctx); err != nil {
		t.Fatalf("cancel after exit = %v", err)
	}
}

func TestClaudeExecBlocksDispatch(t *testing.T) {
	for _, name := range []string{"missing auth", "lost auth", "provider", "auth mode", "model alias", "missing model", "unsupported CLI", "model mismatch", "workspace", "interactive", "resume", "limits"} {
		t.Run(name, func(t *testing.T) {
			cfg, dir := claudeFixture(t)
			ready := true
			switch name {
			case "missing auth":
				ready = false
			case "provider":
				cfg.Provider = "bedrock"
			case "auth mode":
				cfg.AuthMode = "oauth"
			case "model alias":
				cfg.Model = "sonnet"
			case "missing model":
				cfg.Model = ""
			case "unsupported CLI":
				if err := os.WriteFile(filepath.Join(dir, "unsupported"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			a, err := newClaudeExec(context.Background(), cfg, func() bool { return ready })
			if err == nil {
				req := claudeRequest(cfg)
				switch name {
				case "lost auth":
					ready = false
				case "model mismatch":
					req.Model = "claude-opus-4-20250514"
				case "workspace":
					req.Workspace = t.TempDir()
				case "interactive":
					req.ApprovalMode = harness.ApprovalModeInteractive
				case "resume":
					req.ResumeSession = "old"
				case "limits":
					req.Limits.Timeout = ClaudeWorkerTimeout + time.Second
				}
				_, err = a.Start(context.Background(), req)
			}
			if !errors.Is(err, harness.ErrUnsupported) {
				t.Fatalf("refusal = %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "starts")); !os.IsNotExist(err) {
				t.Fatal("refused attempt launched")
			}
		})
	}
	// Production preflight uses only API-key presence, with no login or secret-file reads.
	t.Setenv("ANTHROPIC_API_KEY", "")
	cfg, _ := claudeFixture(t)
	if _, err := NewClaudeExec(context.Background(), cfg); !errors.Is(err, harness.ErrUnsupported) {
		t.Fatalf("missing production auth = %v", err)
	}
}

func TestClaudeExecCleanExitWinsLateDeadline(t *testing.T) {
	h := &claudeExecHandle{codexExecHandle: codexExecHandle{
		run:    &ownedWorker{done: make(chan workerTermination, 1)},
		events: make(chan harness.Event, 8), done: make(chan struct{}),
		requestedModel: "claude-sonnet-4-20250514",
	}}
	stream, err := os.Open("testdata/claude-success.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := h.readStream(stream); err != nil {
		t.Fatal(err)
	}
	// The owner reports observed exit independently of a late stop request.
	h.run.done <- workerTermination{exit: workerExit{Success: true}, containment: workerContained, stopped: true}
	h.finish()
	r, err := h.Wait(context.Background())
	if err != nil || r.State != harness.StateSucceeded || r.Containment != workerContained {
		t.Fatalf("clean exit = %+v, error = %v", r, err)
	}
}

func TestClaudeExecWaitRequiresContainmentConfirmation(t *testing.T) {
	for _, containment := range []string{workerContained, workerEscapeSuspected} {
		t.Run(containment, func(t *testing.T) {
			h := &claudeExecHandle{codexExecHandle: codexExecHandle{
				run:    &ownedWorker{done: make(chan workerTermination, 1)},
				events: make(chan harness.Event, 8), done: make(chan struct{}), completed: true,
			}}
			go h.finish()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			if _, err := h.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("wait before exit confirmation = %v", err)
			}
			h.run.done <- workerTermination{exit: workerExit{Success: true}, containment: containment}
			r, err := h.Wait(context.Background())
			want := harness.StateSucceeded
			if containment != workerContained {
				want = harness.StateUnknown
			}
			if err != nil || r.State != want || r.Containment != containment {
				t.Fatalf("confirmed result = %+v, error = %v", r, err)
			}
			for range h.Events() {
			}
		})
	}
}

// The injected owner avoids the sandbox's process-inventory restriction.
// Real containment and Start remain covered by the guarded CLI fixtures.
func TestClaudeExecOwnedCommandConfirmsExit(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		state        harness.State
	}{
		{"success", "", harness.StateSucceeded},
		{"timeout", "", harness.StateCancelled},
		{"malformed", "not JSON\n", harness.StateUnknown},
		{"tool", `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"tool_use"}]}}` + "\n", harness.StateFailed},
		{"oversized line", strings.Repeat("x", 1<<20) + "\n", harness.StateUnknown},
		{"encoded total limit", strings.Repeat(`{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"text","text":"`+strings.Repeat(`\u0061`, 150000)+`"}]}}`+"\n", 5), harness.StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, dir := claudeFixture(t)
			a, err := newClaudeExec(context.Background(), cfg, func() bool { return true })
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "timeout" {
				if err := os.WriteFile(filepath.Join(dir, "hang"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.output != "" {
				start, err := os.ReadFile(filepath.Join(dir, "start.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), append(start, []byte(tc.output)...), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "hang-after-output"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			h := &claudeExecHandle{codexExecHandle: codexExecHandle{
				events: make(chan harness.Event, 8), done: make(chan struct{}), requestedModel: cfg.Model,
			}}
			confirmed := false
			run, err := startOwnedWorkerCommandUsing(a.command(context.Background(), false, "--print"), "fixture prompt", h.readStream,
				func(cmd *exec.Cmd, runID string) (workerOwner, error) {
					if runID == "" || cmd.Dir != cfg.Workspace {
						t.Fatal("worker identity or workspace missing")
					}
					return &testWorkerOwner{cmd: cmd, confirm: func() (workerExit, string) {
						if cmd.ProcessState == nil {
							t.Error("confirmation without root reaping")
						}
						_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
						confirmed = true
						status, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
						return workerExit{Success: cmd.ProcessState.Success(), Killed: status.Signaled() && status.Signal() == syscall.SIGKILL}, workerContained
					}}, nil
				})
			if err != nil {
				t.Fatal(err)
			}
			h.run = run
			if tc.name == "timeout" {
				timer := time.AfterFunc(100*time.Millisecond, func() { _ = h.Cancel(context.Background()) })
				defer timer.Stop()
			}
			t.Cleanup(func() { _ = h.Cancel(context.Background()) })
			go h.finish()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			r, err := h.Wait(ctx)
			if err != nil || r.State != tc.state || r.Containment != workerContained || !confirmed {
				t.Fatalf("owned result = %+v, confirmed = %t, error = %v", r, confirmed, err)
			}
			progress := 0
			for event := range h.Events() {
				if event.Kind == harness.EventProgress {
					progress++
				}
			}
			if progress == 0 || r.NativeSession != "fixture-session" {
				t.Fatalf("missing progress or session: progress=%d result=%+v", progress, r)
			}
			if err := h.Cancel(ctx); err != nil {
				t.Fatalf("cancel after exit = %v", err)
			}
		})
	}
}

func TestClaudeExecTerminalFixtures(t *testing.T) {
	for _, tc := range []struct {
		name, events string
		state        harness.State
	}{
		{"missing terminal", "", harness.StateUnknown},
		{"malformed", "not JSON\n", harness.StateUnknown},
		{"failure", `{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"fixture-session"}` + "\n", harness.StateFailed},
		{"wrong model", `{"type":"assistant","session_id":"fixture-session","message":{"model":"claude-opus-4-20250514"}}` + "\n", harness.StateFailed},
		{"tools enabled", `{"type":"system","subtype":"init","session_id":"fixture-session","model":"claude-sonnet-4-20250514","tools":["Bash"]}` + "\n", harness.StateFailed},
		{"MCP enabled", `{"type":"system","subtype":"init","session_id":"fixture-session","model":"claude-sonnet-4-20250514","mcp_servers":[{"name":"fixture"}]}` + "\n", harness.StateFailed},
		{"result fallback", `{"type":"result","subtype":"success","session_id":"fixture-session","modelUsage":{"claude-opus-4-20250514":{}}}` + "\n", harness.StateFailed},
		{"wrong session", `{"type":"result","subtype":"success","session_id":"other"}` + "\n", harness.StateUnknown},
		{"sessionless progress", `{"type":"assistant","message":{"model":"claude-sonnet-4-20250514"}}` + "\n", harness.StateUnknown},
		{"progress before init", `{"type":"assistant","session_id":"fixture-session","message":{"model":"claude-sonnet-4-20250514"}}` + "\n", harness.StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, dir := claudeFixture(t)
			start, _ := os.ReadFile(filepath.Join(dir, "start.jsonl"))
			if tc.name == "tools enabled" || tc.name == "MCP enabled" || tc.name == "progress before init" {
				start = nil
			}
			if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), append(start, []byte(tc.events)...), 0o600); err != nil {
				t.Fatal(err)
			}
			r, err := harness.Run(context.Background(), fixtureClaude(t, cfg), &harness.MemoryRecorder{}, nil, claudeRequest(cfg))
			if err != nil || r.State != tc.state {
				t.Fatalf("receipt = %+v, error = %v", r, err)
			}
		})
	}
}
