package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/embedded"
)

func TestEmbeddedExecApprovalRelayBinding(t *testing.T) {
	a := &EmbeddedAdapter{id: "embedded-agent"}
	req := embedded.ExecApprovalRequest{ID: "host-invocation", Command: "printf 'exact command'\n" + strings.Repeat("#pad", 2048), Workspace: "/canonical/workspace"}
	called := 0
	ctx := WithApprover(context.Background(), func(ctx context.Context, got ApprovalRequest) (ApprovalDecision, error) {
		called++
		var payload embedded.ExecApprovalRequest
		if err := json.Unmarshal(got.Payload, &payload); err != nil || payload != req {
			t.Fatalf("binding lost exact command/workspace/ID: %v", err)
		}
		if got.ID != req.ID || got.Target != req.ID || got.Agent != a.id || got.Method != "embedded/exec" || got.Kind != ApprovalKindCommand || got.Command != req.Command || got.CWD != req.Workspace || !got.WaitsForDecision || !slices.Equal(got.Options, []string{ApprovalApprove, ApprovalDeny}) {
			t.Fatalf("incorrect request identity or authority: %+v", got)
		}
		return ApprovalDecision{Decision: ApprovalApprove, ExpiresAt: time.Now().Add(time.Minute)}, nil
	})
	if grant, err := a.approveEmbeddedExec(ctx, req); err != nil || grant == nil || called != 1 {
		t.Fatalf("approval bridge failed: grant=%v err=%v calls=%d", grant != nil, err, called)
	}
	// The bridge retrieves authority from each invocation, never from startup
	// or an earlier approved turn.
	if grant, err := a.approveEmbeddedExec(context.Background(), req); err == nil || grant != nil {
		t.Fatal("earlier turn approval leaked into an unwired turn")
	}
}

func TestEmbeddedExecApprovalRelayRefuses(t *testing.T) {
	a := &EmbeddedAdapter{id: "embedded-agent"}
	req := embedded.ExecApprovalRequest{ID: "host-invocation", Command: "true", Workspace: "/canonical/workspace"}
	for _, mode := range []string{"unwired", "deny", "session", "error", "zero expiry", "expired", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode != "unwired" {
				ctx = WithApprover(ctx, func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
					decision := ApprovalDecision{Decision: ApprovalApprove, ExpiresAt: time.Now().Add(time.Minute)}
					switch mode {
					case "deny":
						decision.Decision = ApprovalDeny
					case "session":
						decision.Decision = ApprovalApproveSession
					case "error":
						return decision, errors.New("approval failed")
					case "zero expiry":
						decision.ExpiresAt = time.Time{}
					case "expired":
						decision.ExpiresAt = time.Now().Add(-time.Second)
					case "cancelled":
						cancel()
					}
					return decision, nil
				})
			}
			if grant, err := a.approveEmbeddedExec(ctx, req); err == nil || grant != nil {
				t.Fatalf("%s issued a grant", mode)
			}
		})
	}
}

type embeddedExecTestProvider struct {
	testTool string
}

func (p embeddedExecTestProvider) Chat(context.Context, []embedded.Message, []embedded.ToolDef, string, map[string]any) (*embedded.Response, error) {
	panic("not used")
}

func (p embeddedExecTestProvider) ChatStream(context.Context, []embedded.Message, []embedded.ToolDef, string, map[string]any, func(string)) (*embedded.Response, error) {
	tc := embedded.ToolCall{ID: "fixture-call"}
	tc.Function.Name, tc.Function.Arguments = p.testTool, `{"command":"true"}`
	return &embedded.Response{ToolCalls: []embedded.ToolCall{tc}}, nil
}

func TestEmbeddedStopCancelsExecApproval(t *testing.T) {
	lifecycle, stop := context.WithCancel(context.Background())
	defer stop()
	entered := make(chan struct{})
	cancelled := make(chan struct{})
	a := &EmbeddedAdapter{
		id: "embedded-agent", running: true, cancelCtx: lifecycle, cancelFn: stop,
		workspacePath: t.TempDir(), logBuf: embedded.NewLogBuffer(8),
	}
	tools := embedded.NewToolRegistryWithExecApprover(a.approveEmbeddedExec)
	tools.RegisterBuiltins([]string{"exec"}, a.workspacePath)
	a.loop = embedded.NewAgentLoop(embeddedExecTestProvider{testTool: "exec"}, tools, embedded.DefaultLoopConfig(), a.logBuf)
	ctx := WithApprover(context.Background(), func(ctx context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
		close(entered)
		<-ctx.Done()
		close(cancelled)
		return ApprovalDecision{Decision: ApprovalDeny}, ctx.Err()
	})
	out, err := a.StreamMessage(ctx, "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("turn approval context did not reach exec")
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop failed to cancel an exec awaiting approval")
	}
	for range out {
	}
}

func TestEmbeddedStopCancelsRunningTool(t *testing.T) {
	lifecycle, stop := context.WithCancel(context.Background())
	defer stop()
	started := make(chan struct{})
	cancelled := make(chan struct{})
	tools := embedded.NewToolRegistry()
	tools.Register(&embedded.Tool{Name: "fixture", Execute: func(ctx context.Context, _ map[string]any) (string, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return "", ctx.Err()
	}})
	logs := embedded.NewLogBuffer(8)
	a := &EmbeddedAdapter{
		running: true, cancelCtx: lifecycle, cancelFn: stop, workspacePath: t.TempDir(), logBuf: logs,
		loop: embedded.NewAgentLoop(embeddedExecTestProvider{testTool: "fixture"}, tools, embedded.DefaultLoopConfig(), logs),
	}
	out, err := a.StreamMessage(context.Background(), "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("fixture tool never started")
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop failed to cancel a running tool")
	}
	for range out {
	}
}

// The card shows non-ASCII text escaped and says so; the bound payload stays
// the exact command and workspace.
func TestEmbeddedExecApprovalCardEscapesNonASCII(t *testing.T) {
	a := &EmbeddedAdapter{id: "embedded-agent"}
	req := embedded.ExecApprovalRequest{ID: "id", Command: "echo \u05d0 ; touch x ; echo \u05d1\nls", Workspace: "/w/caf\u00e9"}
	ctx := WithApprover(context.Background(), func(ctx context.Context, got ApprovalRequest) (ApprovalDecision, error) {
		var payload embedded.ExecApprovalRequest
		if err := json.Unmarshal(got.Payload, &payload); err != nil || payload != req {
			t.Fatalf("payload not exact: %v", err)
		}
		if got.Command != "echo ⟨U+05D0⟩ ; touch x ; echo ⟨U+05D1⟩\nls" || got.CWD != "/w/caf⟨U+00E9⟩" {
			t.Fatalf("card text %q cwd %q", got.Command, got.CWD)
		}
		if !strings.Contains(got.Summary, "2 lines") || !strings.Contains(got.Summary, "3 non-ASCII") {
			t.Fatalf("summary %q", got.Summary)
		}
		return ApprovalDecision{Decision: ApprovalApprove, ExpiresAt: time.Now().Add(time.Minute)}, nil
	})
	if grant, err := a.approveEmbeddedExec(ctx, req); err != nil || grant == nil {
		t.Fatalf("grant=%v err=%v", grant != nil, err)
	}
}
