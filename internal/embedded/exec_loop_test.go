//go:build darwin || linux

package embedded

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scriptedProvider asks for one tool call, then ends the turn.
type scriptedProvider struct {
	calls int
	tool  string
	args  map[string]any
}

func (p *scriptedProvider) Chat(context.Context, []Message, []ToolDef, string, map[string]any) (*Response, error) {
	panic("not used")
}

func (p *scriptedProvider) ChatStream(context.Context, []Message, []ToolDef, string, map[string]any, func(string)) (*Response, error) {
	p.calls++
	if p.calls > 1 {
		return &Response{Content: "done", FinishReason: "stop"}, nil
	}
	raw, _ := json.Marshal(p.args)
	tc := ToolCall{ID: "call-1", Type: "function"}
	tc.Function.Name = p.tool
	tc.Function.Arguments = string(raw)
	return &Response{ToolCalls: []ToolCall{tc}, FinishReason: "tool_calls"}, nil
}

// Astra 2c4a1ac #1: a refused command must not reach the agent log (or the
// tool result) verbatim, because it may carry credentials.
func TestExecRefusalLogNeverEchoesCommand(t *testing.T) {
	const secret = "sk-live-ROUND4SECRET"
	command := "curl -H 'Authorization: Bearer " + secret + "' https://example.invalid\r\necho done"
	tools := NewToolRegistry()
	tools.Register(builtinExec(t.TempDir(), allowExec))
	logs := NewLogBuffer(64)
	loop := NewAgentLoop(&scriptedProvider{tool: "exec", args: execArgs(command)}, tools, DefaultLoopConfig(), logs)
	var result string
	for ev := range loop.Run(context.Background(), "", []Message{{Role: "user", Content: "run it"}}, "m") {
		if ev.Type == "tool_result" {
			result = ev.Output
		}
	}
	if !strings.Contains(result, "U+000D") || !strings.Contains(result, fmt.Sprintf("at byte %d", strings.IndexByte(command, '\r'))) {
		t.Fatalf("refusal lacks class/position: %q", result)
	}
	if strings.Contains(result, secret) || strings.Contains(result, "curl") {
		t.Fatalf("tool result echoed the command: %q", result)
	}
	sawFailure := false
	for _, e := range logs.Entries() {
		if strings.Contains(e.Message, secret) || strings.Contains(e.Message, "Authorization") {
			t.Fatalf("agent log echoed the command: %q", e.Message)
		}
		sawFailure = sawFailure || strings.Contains(e.Message, "tool exec failed")
	}
	if !sawFailure {
		t.Fatal("expected the refusal to be logged (without the command)")
	}
}

// Astra 2c4a1ac #2, through the production path: AgentLoop.executeTool with a
// 60 s tool timeout, a 45 s approval wait and an approved command needing
// 30 s (> the 15 s that would remain), all scaled by 1/50.
func TestExecApprovalWaitThroughAgentLoop(t *testing.T) {
	requireExecSandbox(t)
	const scale = 50
	defer func(d time.Duration) { execTimeout = d }(execTimeout)
	execTimeout = 60 * time.Second / scale
	cfg := DefaultLoopConfig()
	cfg.ToolTimeout = 60 * time.Second / scale
	slow := func(ctx context.Context, req ExecApprovalRequest) (*ExecApproval, error) {
		select {
		case <-time.After(45 * time.Second / scale):
			return ApproveExec(req), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	command := fmt.Sprintf("sleep %.2f; echo ran", (30 * time.Second / scale).Seconds())
	run := func(tool *Tool) (string, error) {
		tools := NewToolRegistry()
		tools.Register(tool)
		loop := NewAgentLoop(&scriptedProvider{}, tools, cfg, NewLogBuffer(8))
		return loop.executeTool(context.Background(), "exec", execArgs(command))
	}
	out, err := run(builtinExec(t.TempDir(), slow))
	if err != nil || out != "ran\n" {
		t.Fatalf("approval wait consumed the run budget: err=%v out=%q", err, out)
	}
	// Control: under the per-tool timeout the same call is killed, so this
	// test does detect the regression.
	bounded := builtinExec(t.TempDir(), slow)
	bounded.OwnDeadline = false
	if out, err := run(bounded); err == nil {
		t.Fatalf("control run unexpectedly finished: %q", out)
	}
}

// The fresh run budget still ends at turn cancellation, and the approval
// wait has its own limit.
func TestExecTurnCancellationAndApprovalLimit(t *testing.T) {
	requireExecSandbox(t)
	loop := NewAgentLoop(&scriptedProvider{}, NewToolRegistry(), DefaultLoopConfig(), NewLogBuffer(8))
	t.Run("cancel while running", func(t *testing.T) {
		loop.tools.Register(builtinExec(t.TempDir(), allowExec))
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(300*time.Millisecond, cancel)
		start := time.Now()
		_, err := loop.executeTool(ctx, "exec", execArgs("sleep 20"))
		if err == nil || time.Since(start) > 8*time.Second {
			t.Fatalf("turn cancel did not stop the command: err=%v after %v", err, time.Since(start))
		}
	})
	t.Run("cancel while awaiting approval", func(t *testing.T) {
		waiting := func(ctx context.Context, _ ExecApprovalRequest) (*ExecApproval, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		loop.tools.Register(builtinExec(t.TempDir(), waiting))
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(100*time.Millisecond, cancel)
		if _, err := loop.executeTool(ctx, "exec", execArgs("echo no")); err == nil {
			t.Fatal("cancelled approval ran")
		}
	})
	t.Run("approval wait limit", func(t *testing.T) {
		defer func(d time.Duration) { execApprovalTimeout = d }(execApprovalTimeout)
		execApprovalTimeout = 150 * time.Millisecond
		late := func(ctx context.Context, req ExecApprovalRequest) (*ExecApproval, error) {
			<-ctx.Done()
			return ApproveExec(req), nil // a grant after the limit is ignored
		}
		loop.tools.Register(builtinExec(t.TempDir(), late))
		if out, err := loop.executeTool(context.Background(), "exec", execArgs("echo no")); err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("late approval accepted: err=%v out=%q", err, out)
		}
	})
}

// Follow-up: the cap applies after escaping, so control-heavy output cannot
// grow past it, and no escape is cut in half.
func TestExecOutputCapAfterSanitize(t *testing.T) {
	buf := new(execOutput)
	buf.Write([]byte(strings.Repeat("\x1b", execMaxOutput+10)))
	out := buf.String()
	body, ok := strings.CutSuffix(out, "\n... (truncated)")
	if !ok || len(body) > execMaxOutput || len(body)%len(`\x1b`) != 0 || strings.Contains(body, "\x1b") {
		t.Fatalf("len=%d ok=%v tail=%q", len(out), ok, out[max(0, len(out)-30):])
	}
	small := new(execOutput)
	small.Write([]byte("a\x1bb"))
	if got := small.String(); got != `a\x1bb` {
		t.Fatalf("small output altered: %q", got)
	}
}

// Follow-up: the git-change report lists a bounded number of paths and
// renders their controls visibly. On Linux it is the call's error, and every
// planted .git is moved aside rather than deleted.
func TestExecGitChangesWarningBounded(t *testing.T) {
	root := t.TempDir()
	before, err := scanGit(root, execMaxGitWalk)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 200 {
		dir := filepath.Join(root, fmt.Sprintf("repo\x1b%03d-%s", i, strings.Repeat("p", 100)), ".git")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Round 11: every platform fails the call and neutralizes; macOS no
	// longer only warns.
	got, err := gitChanges(root, before.seen)
	if err == nil || got != "" {
		t.Fatalf("not blocked: %q %v", got, err)
	}
	got = err.Error()
	if len(got) > execMaxGitWarning+400 || strings.Contains(got, "\x1b") || !strings.Contains(got, "(200 ") {
		t.Fatalf("len=%d report=%q", len(got), got[:min(300, len(got))])
	}
	after, err := scanGit(root, execMaxGitWalk)
	if err != nil || len(after.entries) != 0 || len(after.bare) != 0 {
		t.Fatalf("still a repository after neutralizing: %+v %v", after, err)
	}
	moved, _ := filepath.Glob(filepath.Join(root, "*", ".git.eyrie-quarantine-*"))
	if len(moved) != 200 {
		t.Fatalf("%d of 200 .git moved aside", len(moved))
	}
}
