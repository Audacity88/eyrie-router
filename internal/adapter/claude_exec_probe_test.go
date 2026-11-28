package adapter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

// Probe H-CC @a312c215: tool evidence other than a literal "tool_use"
// content block must not produce a succeeded receipt ("unexpected tools fail
// the attempt", docs/claude-code-bounded-adapter.md).
func TestProbeClaudeExecToolEvidenceFails(t *testing.T) {
	const result = `{"type":"result","subtype":"success","is_error":false,"session_id":"fixture-session","usage":{"input_tokens":7,"output_tokens":3},"modelUsage":{"claude-sonnet-4-20250514":{}},"permission_denials":[]}` + "\n"
	for _, tc := range []struct{ name, events string }{
		{"server_tool_use content", `{"type":"assistant","session_id":"fixture-session","message":{"model":"claude-sonnet-4-20250514","content":[{"type":"server_tool_use","name":"web_search"}]}}` + "\n"},
		{"mcp_tool_use content", `{"type":"assistant","session_id":"fixture-session","message":{"model":"claude-sonnet-4-20250514","content":[{"type":"mcp_tool_use","name":"x"}]}}` + "\n"},
		{"user tool_result event", `{"type":"user","session_id":"fixture-session","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1"}]}}` + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, dir := claudeFixture(t)
			init := []byte(`{"type":"system","subtype":"init","session_id":"fixture-session","model":"claude-sonnet-4-20250514","tools":[],"mcp_servers":[]}` + "\n")
			if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), append(init, []byte(tc.events+result)...), 0o600); err != nil {
				t.Fatal(err)
			}
			req := claudeRequest(cfg)
			rec := &harness.MemoryRecorder{}
			r, err := harness.Run(context.Background(), fixtureClaude(t, cfg), rec, nil, req)
			if err != nil || r.State != harness.StateFailed {
				t.Fatalf("tool evidence recorded as %v (error %v); want failed", r.State, err)
			}
			terminals := 0
			for _, receipt := range rec.Receipts() {
				if receipt.State.Terminal() {
					terminals++
					if receipt.AttemptID != req.AttemptID || receipt.RequestID != req.RequestID || receipt.ApprovalID != req.Approval.ApprovalID {
						t.Fatalf("uncorrelated failure receipt = %+v", receipt)
					}
				}
			}
			if terminals != 1 {
				t.Fatalf("terminal receipts = %d", terminals)
			}
		})
	}
}

func TestClaudeExecRequiresExplicitEmptyToolInventories(t *testing.T) {
	for _, lists := range []string{
		`"tools":[]`, `"mcp_servers":[]`,
		`"tools":null,"mcp_servers":[]`, `"tools":[],"mcp_servers":null`,
	} {
		t.Run(lists, func(t *testing.T) {
			cfg, dir := claudeFixture(t)
			events := `{"type":"system","subtype":"init","session_id":"fixture-session","model":"` + cfg.Model + `",` + lists + "}\n" +
				`{"type":"result","subtype":"success","session_id":"fixture-session"}` + "\n"
			if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(events), 0o600); err != nil {
				t.Fatal(err)
			}
			r, err := harness.Run(context.Background(), fixtureClaude(t, cfg), &harness.MemoryRecorder{}, nil, claudeRequest(cfg))
			if err != nil || r.State != harness.StateUnknown {
				t.Fatalf("incomplete inventories = %v, error = %v", r.State, err)
			}
		})
	}
}

func TestClaudeExecUnsupportedEvidenceConfirmsExit(t *testing.T) {
	for _, tc := range []struct {
		name, event string
		state       harness.State
	}{
		{"tool", `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"tool_use"}]}}`, harness.StateFailed},
		{"new content", `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"future_tool_block"}]}}`, harness.StateFailed},
		{"tool result", `{"type":"user","session_id":"fixture-session","message":{"content":[{"type":"tool_result"}]}}`, harness.StateFailed},
		{"unknown event", `{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"server_tool_use"}}}`, harness.StateUnknown},
		{"unknown system", `{"type":"system","subtype":"future_tool_event"}`, harness.StateUnknown},
		{"missing inventories", `{"type":"system","subtype":"init","session_id":"fixture-session","model":"claude-sonnet-4-20250514"}`, harness.StateUnknown},
		{"malformed", `not JSON`, harness.StateUnknown},
		{"oversized line", strings.Repeat("x", 1<<20), harness.StateUnknown},
		{"encoded total limit", strings.Repeat(`{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"text","text":"`+strings.Repeat(`\u0061`, 150000)+`"}]}}`+"\n", 5), harness.StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, dir := claudeFixture(t)
			start, err := os.ReadFile(filepath.Join(dir, "start.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "missing inventories" {
				start = nil
			}
			if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), append(start, []byte(tc.event+"\n")...), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "hang-after-output"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			req := claudeRequest(cfg)
			req.Limits.Timeout = 10 * time.Second
			handle, err := fixtureClaude(t, cfg).Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			h := handle.(*claudeExecHandle)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			t.Cleanup(func() { _ = h.Cancel(context.Background()) })
			r, err := h.Wait(ctx)
			if err != nil || r.State != tc.state || r.Success || r.Containment != workerContained {
				t.Fatalf("refused evidence = %+v, error = %v", r, err)
			}
			if h.run.cmd.ProcessState == nil {
				t.Fatal("collector returned without a confirmed process exit")
			}
			status, ok := h.run.cmd.ProcessState.Sys().(syscall.WaitStatus)
			if !ok || !status.Exited() && !status.Signaled() {
				t.Fatal("collector did not observe termination")
			}
			for range h.Events() {
			}
			if err := h.Cancel(ctx); err != nil {
				t.Fatalf("cancel after refused output = %v", err)
			}
		})
	}
}

// Init that omits the tools/mcp_servers keys proves nothing about them.
func TestProbeClaudeExecInitWithoutToolListIsNotSuccess(t *testing.T) {
	cfg, dir := claudeFixture(t)
	events := `{"type":"system","subtype":"init","session_id":"fixture-session","model":"claude-sonnet-4-20250514"}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"session_id":"fixture-session","permission_denials":[]}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(events), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := harness.Run(context.Background(), fixtureClaude(t, cfg), &harness.MemoryRecorder{}, nil, claudeRequest(cfg))
	if err != nil || r.State == harness.StateSucceeded {
		t.Fatalf("init without tool list recorded as %v (error %v)", r.State, err)
	}
}
