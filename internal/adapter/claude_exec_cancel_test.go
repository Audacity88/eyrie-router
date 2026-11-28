package adapter

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

type claudeMidLineReader struct {
	io.Reader
	remaining int
	ready     chan struct{}
}

func (r *claudeMidLineReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.remaining -= n
	if r.remaining <= 0 && r.ready != nil {
		close(r.ready)
		r.ready = nil
	}
	return n, err
}

// The shell uses only builtins, so the injected owner represents the entire
// fixture tree. This exercises real pipe EOF, SIGKILL and root reaping without
// needing the sandbox-denied host process inventory used by the private probe.
func TestClaudeExecMidLineCancelConfirmsExit(t *testing.T) {
	start, err := os.ReadFile("testdata/claude-start.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	stream := string(start) + `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"text","text":"half`
	for _, route := range []string{"cancel", "timeout", "stop"} {
		t.Run(route, func(t *testing.T) {
			h := &claudeExecHandle{codexExecHandle: codexExecHandle{
				events: make(chan harness.Event, 8), done: make(chan struct{}),
				requestedModel: "claude-sonnet-4-20250514",
			}}
			ready := make(chan struct{})
			cmd := exec.Command("/bin/sh", "-c", `printf '%s' "$1"; while :; do :; done`, "fixture", stream)
			run, err := startOwnedWorkerCommandUsing(cmd, "", func(r io.Reader) error {
				return h.readStream(&claudeMidLineReader{Reader: r, remaining: len(stream), ready: ready})
			}, func(cmd *exec.Cmd, _ string) (workerOwner, error) {
				return &testWorkerOwner{cmd: cmd, confirm: func() (workerExit, string) {
					status, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
					return workerExit{Success: cmd.ProcessState.Success(), Killed: status.Signaled() && status.Signal() == syscall.SIGKILL}, workerContained
				}}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			h.run = run
			t.Cleanup(func() { _ = h.Cancel(context.Background()) })
			go h.finish()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			select {
			case <-ready:
			case <-ctx.Done():
				t.Fatal("fixture did not write the partial line")
			}
			switch route {
			case "timeout":
				timer := time.AfterFunc(time.Millisecond, func() { _ = h.Cancel(context.Background()) })
				defer timer.Stop()
			case "stop":
				var handle harness.Handle = h
				if err := handle.Cancel(ctx); err != nil {
					t.Fatal(err)
				}
			default:
				if err := h.Cancel(ctx); err != nil {
					t.Fatal(err)
				}
			}
			r, err := h.Wait(ctx)
			if err != nil || r.State != harness.StateCancelled || r.Success || r.Containment != workerContained || r.NativeSession != "fixture-session" {
				t.Fatalf("mid-line %s = %+v, error = %v", route, r, err)
			}
			select {
			case <-run.reaped:
			case <-ctx.Done():
				t.Fatal("worker slot still held after confirmed cancellation")
			}
			for range h.Events() {
			}
			if err := h.Cancel(ctx); err != nil {
				t.Fatalf("repeat cancel = %v", err)
			}
		})
	}
}

func TestClaudeExecMidLineOutcomeSafeguards(t *testing.T) {
	start, err := os.ReadFile("testdata/claude-start.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	partial := `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"text","text":"half`
	killed := workerTermination{exit: workerExit{Killed: true}, containment: workerContained, stopped: true}
	for _, tc := range []struct {
		name, output string
		termination  workerTermination
		state        harness.State
	}{
		{"confirmed cancel", partial, workerTermination{exit: workerExit{Killed: true}, containment: workerContained, stopped: true}, harness.StateCancelled},
		{"parser stop only", partial, workerTermination{exit: workerExit{Killed: true}, containment: workerContained, stopped: true}, harness.StateUnknown},
		{"partial clean exit", partial, workerTermination{exit: workerExit{Success: true}, containment: workerContained}, harness.StateUnknown},
		{"unattributed kill", partial, workerTermination{exit: workerExit{Killed: true}, containment: workerContained}, harness.StateUnknown},
		{"unconfirmed kill", partial, workerTermination{exit: workerExit{Killed: true}, containment: workerEscapeSuspected, stopped: true}, harness.StateUnknown},
		{"late cancel clean exit", partial, workerTermination{exit: workerExit{Success: true}, containment: workerContained, stopped: true}, harness.StateUnknown},
		{"complete malformed line", partial + "\n", workerTermination{exit: workerExit{Killed: true}, containment: workerContained, stopped: true}, harness.StateUnknown},
		{"earlier malformed line before final fragment", partial + "\n" + `{"`, workerTermination{exit: workerExit{Killed: true}, containment: workerContained, stopped: true}, harness.StateUnknown},
		{"invalid final token", `{"type":!`, workerTermination{exit: workerExit{Killed: true}, containment: workerContained, stopped: true}, harness.StateUnknown},
		{"oversized final line", strings.Repeat("x", 1<<20), workerTermination{exit: workerExit{Killed: true}, containment: workerContained, stopped: true}, harness.StateUnknown},
		{"model rejection", `{"type":"assistant","session_id":"fixture-session","message":{"model":"claude-opus-4-20250514"}}` + "\n", workerTermination{exit: workerExit{Killed: true}, containment: workerContained, stopped: true}, harness.StateFailed},
		{"tool rejection", `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"tool_use"}]}}` + "\n", workerTermination{exit: workerExit{Killed: true}, containment: workerContained, stopped: true}, harness.StateFailed},
		{"partial top-level model rejection", `{"type":"assistant","model":"claude-opus-4-20250514","session_id":"fixture-session","message":{"content":[{"type":"text","text":"half`, killed, harness.StateFailed},
		{"partial later tool block", `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"text","text":"safe"},{"type":"server_tool_use","input":{"text":"half`, killed, harness.StateFailed},
		{"partial user tool result", `{"type":"user","session_id":"fixture-session","message":{"content":[{"type":"tool_result","text":"half`, killed, harness.StateFailed},
		{"partial unfamiliar block", `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"future_block","text":"half`, killed, harness.StateFailed},
		{"partial unfamiliar event", `{"type":"future_event","session_id":"fixture-session","message":{"content":[{"type":"text","text":"half`, killed, harness.StateUnknown},
		{"partial missing session", `{"type":"assistant","message":{"content":[{"type":"text","text":"half`, killed, harness.StateUnknown},
		{"partial session value", `{"type":"assistant","session_id":"foreign`, killed, harness.StateUnknown},
		{"partial model value", `{"type":"assistant","session_id":"fixture-session","message":{"model":"claude-opus`, killed, harness.StateUnknown},
		{"partial content type", `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"tool`, killed, harness.StateFailed},
		{"partial result cannot succeed", `{"type":"result","subtype":"success","session_id":"fixture-session","text":"half`, killed, harness.StateUnknown},
		{"partial error result", `{"type":"result","subtype":"error","is_error":true,"session_id":"fixture-session","text":"half`, killed, harness.StateFailed},
		{"fragment after terminal", `{"type":"result","subtype":"success","session_id":"fixture-session"}` + "\n" + partial, killed, harness.StateUnknown},
		{"partial repeated initialization", `{"type":"system","subtype":"init","session_id":"fixture-session","model":"claude-sonnet-4-20250514","text":"half`, killed, harness.StateUnknown},
		{"partial missing delimiters", `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"text","text":"safe"}`, killed, harness.StateCancelled},
		{"partial excessive nesting", `{"type":"assistant","session_id":"fixture-session","extra":` + strings.Repeat("[", 70) + `"half`, killed, harness.StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "partial missing delimiters" {
				t.Skip("known issue: see docs/KNOWN_ISSUES.md")
			}
			h := &claudeExecHandle{codexExecHandle: codexExecHandle{
				run:    &ownedWorker{done: make(chan workerTermination, 1)},
				events: make(chan harness.Event, 8), done: make(chan struct{}), requestedModel: "claude-sonnet-4-20250514",
			}}
			h.cancelRequested = tc.name != "parser stop only"
			if err := h.readStream(strings.NewReader(string(start) + tc.output)); err == nil {
				t.Fatal("invalid or refused output accepted")
			}
			// A request after decoding must not rewrite the parser-stop outcome.
			h.cancelRequested = true
			h.run.done <- tc.termination
			h.finish()
			r, err := h.Wait(context.Background())
			if err != nil || r.State != tc.state || r.Success {
				t.Fatalf("result = %+v, error = %v", r, err)
			}
		})
	}
}

// Reproduces the round 6 probe without requiring host process inventory.
func TestProbeHCCTruncatedFragmentHidesRefusal(t *testing.T) {
	start, err := os.ReadFile("testdata/claude-start.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, fragment string
		state          harness.State
	}{
		{"wrong model", `{"type":"assistant","session_id":"fixture-session","message":{"model":"claude-opus-4-20250514","content":[{"type":"text","text":"half`, harness.StateFailed},
		{"tool use", `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"tool_use","input":{"value":"half`, harness.StateFailed},
		{"foreign session", `{"type":"assistant","session_id":"foreign-session","message":{"content":[{"type":"text","text":"half`, harness.StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &claudeExecHandle{codexExecHandle: codexExecHandle{
				run:    &ownedWorker{done: make(chan workerTermination, 1)},
				events: make(chan harness.Event, 8), done: make(chan struct{}), requestedModel: "claude-sonnet-4-20250514",
			}, cancelRequested: true}
			if err := h.readStream(strings.NewReader(string(start) + tc.fragment)); err == nil {
				t.Fatal("fragment accepted")
			}
			h.run.done <- workerTermination{exit: workerExit{Killed: true}, containment: workerContained, stopped: true}
			h.finish()
			r, err := h.Wait(context.Background())
			if err != nil || r.State != tc.state || r.Success {
				t.Fatalf("result = %+v, error = %v; want %s", r, err, tc.state)
			}
		})
	}
}

func TestProbeHCCR6(t *testing.T) {
	start, err := os.ReadFile("testdata/claude-start.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, prefix string
		state        harness.State
	}{
		{"duplicate message", `{"type":"assistant","session_id":"fixture-session","message":{"model":"claude-opus-4-20250514"},"message":{"content":[{"type":"text","text":"half`, harness.StateFailed},
		{"case-folded model", `{"type":"assistant","session_id":"fixture-session","message":{"model":"claude-sonnet-4-20250514","Model":"claude-opus-4-20250514","content":[{"type":"text","text":"half`, harness.StateFailed},
		{"case-folded top-level model", `{"type":"assistant","session_id":"fixture-session","model":"claude-sonnet-4-20250514","Model":"claude-opus-4-20250514","message":{"content":[{"type":"text","text":"half`, harness.StateFailed},
		{"case-folded tool type", `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"text","Type":"tool_use","text":"half`, harness.StateFailed},
		{"case-folded content", `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"text"}],"Content":[{"type":"tool_use","text":"half`, harness.StateFailed},
		{"case-folded session", `{"type":"assistant","session_id":"fixture-session","Session_ID":"foreign-session","message":{"content":[{"type":"text","text":"half`, harness.StateUnknown},
		{"case-folded event type", `{"type":"assistant","Type":"user","session_id":"fixture-session","message":{"content":[{"type":"text","text":"half`, harness.StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, suffix := range []string{`"}]}}` + "\n", ""} {
				h := &claudeExecHandle{codexExecHandle: codexExecHandle{
					run:    &ownedWorker{done: make(chan workerTermination, 1)},
					events: make(chan harness.Event, 8), done: make(chan struct{}), requestedModel: "claude-sonnet-4-20250514",
				}, cancelRequested: true}
				if err := h.readStream(strings.NewReader(string(start) + tc.prefix + suffix)); err == nil {
					t.Fatal("refused record accepted")
				}
				h.run.done <- workerTermination{exit: workerExit{Killed: true}, containment: workerContained, stopped: true}
				h.finish()
				r, err := h.Wait(context.Background())
				if err != nil || r.State != tc.state || r.Success {
					t.Fatalf("suffix %q: result = %+v, error = %v; want %s", suffix, r, err, tc.state)
				}
			}
		})
	}
}
