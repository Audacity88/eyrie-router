package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

// Reuse the reviewed daemon scripts over net.Pipe so contract tests need
// neither localhost sockets nor an installed/authenticated ZeroClaw runtime.
func pipeACPExecution(t *testing.T) (*ZeroClawACPExecution, *fakeDaemon, harness.Request) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	z := NewZeroClawAdapter(t.Name(), "fixture", "http://127.0.0.1:1", "", "")
	a, err := NewZeroClawACPExecution(z, "/fixture/daemon.sock", "fixture-agent", "fixture-model", "/fixture/workspace", "fixture-session")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { acpForgetAdapter(z.id) })
	d := &fakeDaemon{t: t, confirmExecutionTarget: true, counts: map[string]int{}, killed: map[string]bool{}, running: map[string]bool{},
		live: map[string]bool{}, stored: map[string]bool{}, created: map[string]string{}, cancelCh: make(chan struct{}, 8)}
	a.dial = func(ctx context.Context) (*acpConn, error) {
		client, server := net.Pipe()
		c := &acpConn{conn: client, pending: map[int64]chan *acpFrame{}, incoming: make(chan *acpFrame, 256), done: make(chan struct{}), quit: make(chan struct{})}
		fc := &fakeConn{d: d, conn: server, replies: make(chan map[string]any, 8)}
		t.Cleanup(func() { c.Close(); server.Close() })
		go c.readLoop()
		go fc.serve()
		_, err := c.call(ctx, "initialize", map[string]any{"protocol_version": 1})
		return c, err
	}
	req := harness.Request{RequestID: "request", TaskID: "task", AttemptID: "attempt", OfferingID: "offering", Harness: a.Name(), Model: a.model,
		Workspace: a.workspace, Prompt: "PRIVATE fixture brief", ApprovalMode: harness.ApprovalModeUnattended,
		Approval: &harness.ApprovalBinding{ApprovalID: "approval", PayloadHash: "hash"},
		Limits:   harness.Limits{Timeout: time.Second, CancelGrace: 100 * time.Millisecond, ReceiptTimeout: time.Second}}
	return a, d, req
}

func waitACPExecution(t *testing.T, h harness.Handle) harness.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r, err := h.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestProbeHZC48f710bcInteractiveApprovalReachableWithDaemonWireShape(t *testing.T) {
	for _, resume := range []bool{false, true} {
		for _, binding := range []bool{false, true} {
			t.Run(fmt.Sprintf("resume=%t/binding=%t", resume, binding), func(t *testing.T) {
				a, d, req := pipeACPExecution(t)
				req.ApprovalMode = harness.ApprovalModeInteractive
				if !binding {
					req.Approval = nil
				}
				if resume {
					req.ResumeSession = acpSessionID(a.sessionKey, a.alias, 0)
				}
				caps, err := a.Capabilities(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if !caps.NativeApprovals {
					// Refuse through every entry point, before dialing or receipts.
					dialed := false
					a.dial = func(context.Context) (*acpConn, error) {
						dialed = true
						return nil, errors.New("unexpected dispatch")
					}
					checkErr := harness.Check(a.Name(), caps, req)
					_, startErr := a.Start(context.Background(), req)
					rec := &harness.MemoryRecorder{}
					_, runErr := harness.Run(context.Background(), a, rec, nil, req)
					for _, err := range []error{checkErr, startErr, runErr} {
						if !errors.Is(err, harness.ErrUnsupported) || !strings.Contains(err.Error(), "native approvals") {
							t.Fatalf("interactive refusal=%v", err)
						}
					}
					if dialed || len(rec.Receipts()) != 0 || a.agent.interruptACP("eyrie-execution:"+req.AttemptID) || a.agent.interruptACP(a.sessionKey) {
						t.Fatal("unsupported interactive request dispatched or reserved a slot")
					}
					return
				}
				// Daemon ApprovalRequest has neither generation nor options.
				d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
					fc.update(map[string]any{"type": "approval_request", "session_id": sid,
						"request_id": "native-prompt", "tool_name": "shell",
						"arguments_summary": "PRIVATE command", "timeout_secs": 60})
					select {
					case <-d.cancelCh:
						fc.complete(sid, id, "cancelled", "")
					case <-time.After(time.Second):
						fc.conn.Close()
					}
				}
				h, err := a.Start(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				result := waitACPExecution(t, h)
				for ev := range h.Events() {
					if ev.Kind == harness.EventApproval {
						return
					}
				}
				t.Fatalf("NativeApprovals admitted interactive execution, but daemon prompt produced no approval event; result=%s", result.State)
			})
		}
	}
}

func TestZeroClawACPExecutionOutcomesAndPrivacy(t *testing.T) {
	for _, tc := range []struct {
		name, outcome string
		want          harness.State
	}{
		{"completed", "completed", harness.StateSucceeded}, {"failed", "failed", harness.StateFailed},
		{"cancelled", "cancelled", harness.StateCancelled}, {"unrecognized", "surprise", harness.StateUnknown},
		{"disconnect", "", harness.StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
				fc.update(map[string]any{"type": "agent_message_chunk", "session_id": sid, "client_turn_generation": fc.promptGeneration(), "text": "PRIVATE answer"})
				fc.update(map[string]any{"type": "tool_result", "session_id": sid, "client_turn_generation": fc.promptGeneration(), "raw_output": "PRIVATE tool result"})
				if tc.outcome == "" {
					fc.conn.Close()
					return
				}
				fc.complete(sid, id, tc.outcome, "PRIVATE terminal content")
			}
			rec := &harness.MemoryRecorder{}
			r, err := harness.Run(context.Background(), a, rec, nil, req)
			if err != nil || r.State != tc.want {
				t.Fatalf("receipt=%+v err=%v", r, err)
			}
			if r.NativeSession != acpSessionID("eyrie-execution:"+req.AttemptID, a.alias, 0) {
				t.Fatalf("session=%q", r.NativeSession)
			}
			b, _ := json.Marshal(rec.Receipts())
			if strings.Contains(string(b), "PRIVATE") {
				t.Fatalf("private text in receipts: %s", b)
			}
			if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".eyrie")); !os.IsNotExist(err) {
				t.Fatalf("contract wrote chat transcripts: %v", err)
			}
		})
	}
}

// A prompt ACK is shared transport evidence, but execution must never enter
// chat receipt or transcript handling, including with inherited chat context.
func TestZeroClawACPExecutionPromptAckKeepsChatIsolation(t *testing.T) {
	for _, receipt := range []bool{false, true} {
		t.Run(fmt.Sprintf("chat-receipt=%t", receipt), func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if receipt {
				ctx = WithChatDispatchReceipt(ctx)
			}
			turn := &acpTurn{z: a.agent, parent: ctx, sessionKey: "fixture-session", message: req.Prompt,
				ch: make(chan ChatEvent, 1), execution: &zeroClawACPHandle{}}
			turn.reportDispatch()
			if turn.dispatchReported || len(turn.ch) != 0 {
				t.Fatal("execution ACK reported chat dispatch")
			}
			// Exercise the ACK caller too, before a tagged terminal frame.
			d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
				fc.result(id, map[string]any{})
				fc.update(map[string]any{"type": "turn_complete", "session_id": sid,
					"client_turn_generation": fc.promptGeneration(), "outcome": "completed", "content": "PRIVATE answer"})
			}
			rec := &harness.MemoryRecorder{}
			r, err := harness.Run(ctx, a, rec, nil, req)
			if err != nil || r.State != harness.StateSucceeded {
				t.Fatalf("ACK before terminal receipt=%+v err=%v", r, err)
			}
			b, err := json.Marshal(rec.Receipts())
			if err != nil || strings.Contains(string(b), "PRIVATE") {
				t.Fatalf("private text in execution receipts: %s err=%v", b, err)
			}
			if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".eyrie")); !os.IsNotExist(err) {
				t.Fatalf("execution ACK wrote chat transcripts: %v", err)
			}
		})
	}
}

func TestZeroClawACPExecutionBusyBeforeTakeover(t *testing.T) {
	a, d, req := pipeACPExecution(t)
	req.ResumeSession = acpSessionID(a.sessionKey, a.alias, 0)
	d.live[req.ResumeSession], d.running[req.ResumeSession] = true, true
	if _, err := a.Start(context.Background(), req); err == nil || !strings.Contains(err.Error(), "session busy") {
		t.Fatalf("err=%v", err)
	}
	if d.sawMethod("session/new") || d.sawMethod("session/prompt") {
		t.Fatal("busy session ownership was taken over")
	}
}

func TestProbeHZCForeignTurnGenerationIsNotThisAttemptsTerminal(t *testing.T) {
	for _, outcome := range []string{"completed", "failed", "cancelled", "surprise"} {
		for _, afterCancel := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/after-cancel=%t", outcome, afterCancel), func(t *testing.T) {
				a, d, req := pipeACPExecution(t)
				d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
					if afterCancel {
						<-d.cancelCh
					}
					fc.update(map[string]any{"type": "turn_complete", "session_id": sid,
						"client_turn_generation": 2, "outcome": outcome})
					// Only this attempt's completion may determine the receipt.
					want := "completed"
					if afterCancel {
						want = "cancelled"
					}
					fc.complete(sid, id, want, "")
				}
				if afterCancel {
					req.Limits.Timeout = 20 * time.Millisecond
				}
				r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, req)
				want := harness.StateSucceeded
				if afterCancel {
					want = harness.StateCancelled
				}
				if err != nil || r.State != want {
					t.Fatalf("receipt=%+v err=%v, want %s", r, err, want)
				}
			})
		}
	}
	t.Run("foreign-success-then-disconnect", func(t *testing.T) {
		a, d, req := pipeACPExecution(t)
		d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
			fc.update(map[string]any{"type": "turn_complete", "session_id": sid,
				"client_turn_generation": 2, "outcome": "completed"})
			fc.conn.Close()
		}
		r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, req)
		if err != nil || r.State != harness.StateUnknown {
			t.Fatalf("receipt=%+v err=%v, want unknown", r, err)
		}
	})
}

func TestProbeHZCee010439ForeignGenerationOneIsNotThisAttemptsTerminal(t *testing.T) {
	for _, outcome := range []string{"completed", "failed", "cancelled"} {
		t.Run(outcome, func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			req.ResumeSession = acpSessionID(a.sessionKey, a.alias, 0)
			d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
				// Another client's first turn wins after the idle check.
				fc.update(map[string]any{"type": "turn_complete", "session_id": sid,
					"client_turn_generation": 1, "outcome": outcome})
				// Give the notification reader time to process the foreign
				// terminal before this prompt's rejection arrives.
				time.Sleep(30 * time.Millisecond)
				fc.fail(id, acpErrSessionBusy, "Session busy")
			}
			rec := &harness.MemoryRecorder{}
			r, err := harness.Run(context.Background(), a, rec, nil, req)
			if err != nil || r.State != harness.StateFailed {
				t.Fatalf("foreign %s decided receipt=%+v err=%v; want failed for refused prompt", outcome, r, err)
			}
			if a.agent.interruptACP(a.sessionKey) {
				t.Fatal("refused prompt left the resumed slot reserved")
			}
		})
	}
}

func TestZeroClawACPExecutionDispatchIdentitySurvivesResumeAndAdapterRecreation(t *testing.T) {
	for _, afterCancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("after-cancel=%t", afterCancel), func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			req.ResumeSession = acpSessionID(a.sessionKey, a.alias, 0)
			generations := make(chan uint64, 2)
			d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
				generations <- fc.promptGeneration()
				fc.complete(sid, id, "completed", "")
			}
			h, err := a.Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if r := waitACPExecution(t, h); r.State != harness.StateSucceeded {
				t.Fatalf("first turn=%+v", r)
			}
			previous := <-generations
			// Recreating the adapter or reusing AttemptID must not restart
			// a local counter and accept the previous dispatch's evidence.
			next, err := NewZeroClawACPExecution(a.agent, "/fixture/daemon.sock", a.alias, a.model, a.workspace, a.sessionKey)
			if err != nil {
				t.Fatal(err)
			}
			next.dial = a.dial
			d.mu.Lock()
			d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
				generations <- fc.promptGeneration()
				if afterCancel {
					<-d.cancelCh
				}
				for _, generation := range []uint64{1, previous} {
					fc.update(map[string]any{"type": "tool_call", "session_id": sid, "client_turn_generation": generation})
					fc.update(map[string]any{"type": "approval_request", "session_id": sid, "client_turn_generation": generation,
						"request_id": "foreign", "options": []map[string]any{{"id": "allow"}}})
					fc.update(map[string]any{"type": "turn_complete", "session_id": sid, "client_turn_generation": generation,
						"outcome": "failed"})
				}
				outcome := "completed"
				if afterCancel {
					outcome = "cancelled"
				}
				fc.complete(sid, id, outcome, "")
			}
			d.mu.Unlock()
			h, err = next.Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			current := <-generations
			if current == previous || current < 1<<52 || current > (1<<53)-1 {
				t.Fatalf("dispatch identities previous=%d current=%d must differ and remain exact JSON integers", previous, current)
			}
			want := harness.StateSucceeded
			if afterCancel {
				if err := h.Cancel(context.Background()); err != nil {
					t.Fatal(err)
				}
				want = harness.StateCancelled
			}
			if r := waitACPExecution(t, h); r.State != want {
				t.Fatalf("second turn=%+v want %s", r, want)
			}
			for ev := range h.Events() {
				t.Errorf("foreign dispatch published event: %+v", ev)
			}
			if d.sawMethod("session/approve") || (!afterCancel && d.sawMethod("session/cancel")) || a.agent.interruptACP(a.sessionKey) {
				t.Fatal("foreign dispatch changed this turn or left its slot reserved")
			}
		})
	}
}

func TestProbeHZCUntaggedForeignTerminalIsNotThisAttemptsTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, untagged, tagged string
		afterCancel            bool
		want                   harness.State
	}{
		{"completed-before-failed", "completed", "failed", false, harness.StateFailed},
		{"failed-before-completed", "failed", "completed", false, harness.StateSucceeded},
		{"cancelled-before-completed", "cancelled", "completed", false, harness.StateSucceeded},
		{"completed-then-disconnect", "completed", "", false, harness.StateUnknown},
		{"completed-during-cancel", "completed", "cancelled", true, harness.StateCancelled},
		{"failed-during-cancel", "failed", "cancelled", true, harness.StateCancelled},
		{"completed-during-cancel-then-disconnect", "completed", "", true, harness.StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
				if tc.afterCancel {
					<-d.cancelCh
				}
				fc.update(map[string]any{"type": "turn_complete", "session_id": sid, "outcome": tc.untagged})
				if tc.tagged == "" {
					fc.conn.Close()
					return
				}
				fc.complete(sid, id, tc.tagged, "")
			}
			if tc.afterCancel {
				req.Limits.Timeout = 20 * time.Millisecond
			}
			r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, req)
			if err != nil || r.State != tc.want {
				t.Fatalf("receipt=%+v err=%v, want %s", r, err, tc.want)
			}
			if a.agent.interruptACP("eyrie-execution:" + req.AttemptID) {
				t.Fatal("finished attempt left its slot reserved")
			}
		})
	}
}

func TestProbeHZC402751fbUntaggedOwnSessionApprovalNotSilentlyDropped(t *testing.T) {
	for _, withOptions := range []bool{false, true} {
		t.Run(fmt.Sprintf("with-options=%t", withOptions), func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
				approval := map[string]any{"type": "approval_request", "session_id": sid,
					"request_id": "native-prompt", "arguments_summary": "PRIVATE command"}
				if withOptions {
					approval["options"] = []map[string]any{{"id": "allow"}}
				}
				// Native ApprovalRequest does not echo client_turn_generation.
				fc.update(approval)
				fc.complete(sid, id, "completed", "PRIVATE terminal text")
			}
			rec := &harness.MemoryRecorder{}
			r, err := harness.Run(context.Background(), a, rec, nil, req)
			if err != nil || r.State != harness.StateFailed || d.sawMethod("session/approve") {
				t.Fatalf("receipt=%+v err=%v, want failed without an approval decision", r, err)
			}
			b, _ := json.Marshal(rec.Receipts())
			if strings.Contains(string(b), "PRIVATE") {
				t.Fatal("private text in receipts")
			}
			if a.agent.interruptACP("eyrie-execution:" + req.AttemptID) {
				t.Fatal("rejected approval left the attempt's slot reserved")
			}
		})
	}
}

func TestZeroClawACPExecutionUntaggedApprovalsStopSafely(t *testing.T) {
	for _, payload := range []string{"native-options", "no-options", "malformed-options"} {
		for _, tc := range []struct {
			name, outcome string
			afterCancel   bool
			want          harness.State
		}{
			{"success-after-cancel", "completed", false, harness.StateFailed},
			{"confirmed-cancel", "cancelled", false, harness.StateCancelled},
			{"disconnect-after-cancel", "", false, harness.StateUnknown},
			{"approval-during-cancel", "completed", true, harness.StateFailed},
		} {
			t.Run(payload+"/"+tc.name, func(t *testing.T) {
				a, d, req := pipeACPExecution(t)
				d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
					waitCancel := func() bool {
						select {
						case <-d.cancelCh:
							return true
						case <-time.After(time.Second):
							fc.conn.Close()
							return false
						}
					}
					if tc.afterCancel && !waitCancel() {
						return
					}
					approval := map[string]any{"type": "approval_request", "session_id": sid,
						"request_id": "native-prompt", "arguments_summary": "PRIVATE command"}
					switch payload {
					case "native-options":
						approval["options"] = []map[string]any{{"id": "allow"}}
					case "malformed-options":
						approval["options"] = "PRIVATE malformed options"
					}
					fc.update(approval)
					if !tc.afterCancel && !waitCancel() {
						return
					}
					if tc.outcome == "" {
						fc.conn.Close()
						return
					}
					fc.complete(sid, id, tc.outcome, "PRIVATE terminal text")
				}
				h, err := a.Start(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				if tc.afterCancel {
					if err := h.Cancel(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
				if r := waitACPExecution(t, h); r.State != tc.want {
					t.Fatalf("result=%+v, want %s", r, tc.want)
				}
				for ev := range h.Events() {
					t.Errorf("unattributed approval published event: %+v", ev)
				}
				if !d.sawMethod("session/cancel") || d.sawMethod("session/approve") {
					t.Fatal("unattributed approval must cancel without a decision")
				}
				if err := h.Respond(context.Background(), "native-prompt", "allow"); err == nil {
					t.Fatal("unattributed approval offered an option")
				}
				if a.agent.interruptACP("eyrie-execution:" + req.AttemptID) {
					t.Fatal("rejected approval left the attempt's slot reserved")
				}
			})
		}
	}
}

func TestZeroClawACPExecutionUpdatesStayGenerationScoped(t *testing.T) {
	for _, kind := range []any{"agent_message_chunk", "agent_thought_chunk", "tool_call", "tool_result",
		"plan", "context_usage", "history_trimmed", "approval_request", "turn_complete", nil, "", 42, map[string]any{}, []any{}} {
		t.Run(fmt.Sprint(kind), func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
				for _, generation := range []any{nil, uint64(0), uint64(1), uint64(2), ^uint64(0)} {
					// Untagged native approvals must stop the attempt; the
					// dedicated probe covers them separately from foreign events.
					if generation == nil && kind == "approval_request" {
						continue
					}
					if kind == "approval_request" {
						approval := map[string]any{"type": kind, "session_id": sid, "client_turn_generation": generation,
							"request_id": "foreign-prompt", "options": []map[string]any{{"id": "allow"}}}
						if generation == nil {
							delete(approval, "client_turn_generation")
						}
						fc.update(approval)
					}
					update := map[string]any{"type": kind, "session_id": sid, "client_turn_generation": generation,
						"request_id": 42, "options": map[string]any{}, "usage": "PRIVATE invalid usage"}
					if generation == nil {
						delete(update, "client_turn_generation")
					}
					fc.update(update)
				}
				fc.complete(sid, id, "completed", "")
			}
			h, err := a.Start(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if r := waitACPExecution(t, h); r.State != harness.StateSucceeded {
				t.Fatalf("result=%+v", r)
			}
			for ev := range h.Events() {
				t.Errorf("foreign generation published event: %+v", ev)
			}
			if d.sawMethod("session/cancel") || d.sawMethod("session/approve") {
				t.Fatal("foreign generation changed this attempt")
			}
		})
	}
	for _, generation := range []any{nil, "1", -1, 1.5, map[string]any{}, []any{}, json.RawMessage(`18446744073709551616`)} {
		t.Run(fmt.Sprintf("invalid/%v", generation), func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
				fc.update(map[string]any{"type": "turn_complete", "session_id": sid,
					"client_turn_generation": generation, "outcome": "completed"})
				fc.complete(sid, id, "completed", "")
			}
			r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, req)
			if err != nil || r.State != harness.StateFailed {
				t.Fatalf("receipt=%+v err=%v", r, err)
			}
			if a.agent.interruptACP("eyrie-execution:" + req.AttemptID) {
				t.Fatal("invalid generation left the attempt's slot reserved")
			}
		})
	}
}

func TestZeroClawACPExecutionMatchingGenerationUpdates(t *testing.T) {
	a, d, req := pipeACPExecution(t)
	d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
		fc.update(map[string]any{"type": "tool_call", "session_id": sid, "client_turn_generation": fc.promptGeneration()})
		fc.update(map[string]any{"type": "approval_request", "session_id": sid, "client_turn_generation": fc.promptGeneration(),
			"request_id": "native-prompt", "options": []map[string]any{{"id": "allow"}}})
		fc.complete(sid, id, "completed", "")
	}
	h, err := a.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if r := waitACPExecution(t, h); r.State != harness.StateSucceeded {
		t.Fatalf("result=%+v", r)
	}
	var kinds []harness.EventKind
	for ev := range h.Events() {
		kinds = append(kinds, ev.Kind)
	}
	if len(kinds) != 2 || kinds[0] != harness.EventProgress || kinds[1] != harness.EventApproval {
		t.Fatalf("events=%v", kinds)
	}
}

func TestZeroClawACPExecutionOverlapKeepsInterrupt(t *testing.T) {
	a, d, req := pipeACPExecution(t)
	req.ResumeSession = acpSessionID(a.sessionKey, a.alias, 0)
	started := make(chan struct{})
	block := blockingPrompt(d) // exact reviewed cancellation fixture
	d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
		close(started)
		block(fc, sid, id)
	}
	h, err := a.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("turn did not start")
	}
	d.mu.Lock()
	before := len(d.methods)
	d.mu.Unlock()
	second := req
	second.AttemptID = "overlap"
	if _, err := a.Start(context.Background(), second); err == nil || !strings.Contains(err.Error(), "session busy") {
		t.Fatalf("overlap=%v", err)
	}
	d.mu.Lock()
	after := len(d.methods)
	d.mu.Unlock()
	if before != after {
		t.Fatal("overlap touched daemon")
	}
	if err := a.agent.Interrupt(context.Background(), a.sessionKey); err != nil {
		t.Fatal(err)
	}
	if r := waitACPExecution(t, h); r.State != harness.StateCancelled {
		t.Fatalf("result=%+v", r)
	}
	if a.agent.interruptACP(a.sessionKey) {
		t.Fatal("finished slot was not released")
	}
	d.mu.Lock()
	d.prompt = nil
	d.mu.Unlock()
	h, err = a.Start(context.Background(), second)
	if err != nil {
		t.Fatal(err)
	}
	if r := waitACPExecution(t, h); r.State != harness.StateSucceeded {
		t.Fatalf("next=%+v", r)
	}
}

func TestZeroClawACPExecutionDeadlineNeedsTerminalConfirmation(t *testing.T) {
	for _, confirmed := range []bool{true, false} {
		t.Run(map[bool]string{true: "confirmed", false: "ack-only"}[confirmed], func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			req.Limits.Timeout = 40 * time.Millisecond
			if confirmed {
				d.prompt = blockingPrompt(d)
			} else {
				d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
					fc.update(map[string]any{"type": "agent_message_chunk", "session_id": sid, "client_turn_generation": fc.promptGeneration(), "text": "PRIVATE"})
					<-d.cancelCh // cancel RPC ack, without terminal evidence
				}
			}
			rec := &harness.MemoryRecorder{}
			r, err := harness.Run(context.Background(), a, rec, nil, req)
			want := harness.StateUnknown
			if confirmed {
				want = harness.StateCancelled
			}
			if err != nil || r.State != want {
				t.Fatalf("receipt=%+v err=%v", r, err)
			}
			if states := rec.States(req.AttemptID); len(states) != 4 || states[2] != harness.StateCancelRequested {
				t.Fatalf("states=%v", states)
			}
		})
	}
}

func TestZeroClawACPExecutionResetUsesCompleteBriefAndPinsResume(t *testing.T) {
	a, d, req := pipeACPExecution(t)
	req.ResumeSession = acpSessionID(a.sessionKey, a.alias, 0)
	d.stored[req.ResumeSession], d.live[req.ResumeSession], d.counts[req.ResumeSession] = true, true, 4
	d.created[req.ResumeSession] = "old-incarnation"
	for turn := 0; turn < 2; turn++ {
		h, err := a.Start(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		if r := waitACPExecution(t, h); r.State != harness.StateSucceeded {
			t.Fatalf("turn=%+v", r)
		}
		if turn == 0 {
			c, err := a.dial(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.call(context.Background(), "session/delete", map[string]any{"session_id": req.ResumeSession})
			c.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	d.mu.Lock()
	prompts := append([]string(nil), d.prompts...)
	d.killed[req.ResumeSession] = true
	d.mu.Unlock()
	if len(prompts) != 2 || prompts[0] != req.Prompt || prompts[1] != req.Prompt || !a.agent.SessionFresh(a.sessionKey) {
		t.Fatalf("reset did not retain complete context: %v", prompts)
	}
	if _, err := a.Start(context.Background(), req); err == nil {
		t.Fatal("killed resume silently switched sessions")
	}
	if got := d.callsTo("session/new"); len(got) != 3 || got[2] != req.ResumeSession {
		t.Fatalf("unexpected generation switch: %v", got)
	}
}

func TestZeroClawACPExecutionNativeOptionsOnly(t *testing.T) {
	a, d, req := pipeACPExecution(t)
	finish := make(chan struct{})
	d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
		fc.update(map[string]any{"type": "approval_request", "session_id": sid, "client_turn_generation": fc.promptGeneration(), "request_id": "native-prompt", "tool_name": "PRIVATE tool", "arguments_summary": "PRIVATE command",
			"options": []map[string]any{{"id": "native-allow", "label": "PRIVATE label"}, {"id": "native-deny"}}})
		<-finish
		fc.complete(sid, id, "completed", "PRIVATE")
	}
	h, err := a.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var ev harness.Event
	select {
	case ev = <-h.Events():
	case <-time.After(time.Second):
		t.Fatal("no native approval")
	}
	b, _ := json.Marshal(ev)
	if ev.Kind != harness.EventApproval || strings.Contains(string(b), "PRIVATE") {
		t.Fatalf("event=%s", b)
	}
	if err := h.Respond(context.Background(), "native-prompt", "approve"); !errors.Is(err, harness.ErrOptionNotOffered) {
		t.Fatalf("invented option=%v", err)
	}
	if err := h.Respond(context.Background(), "native-prompt", "native-allow"); err != nil {
		t.Fatal(err)
	}
	if err := h.Respond(context.Background(), "native-prompt", "native-allow"); !errors.Is(err, harness.ErrOptionNotOffered) {
		t.Fatalf("repeat answer=%v", err)
	}
	d.mu.Lock()
	decision := d.approvals[0]["decision"]
	d.mu.Unlock()
	if decision != "native-allow" {
		t.Fatalf("decision=%v", decision)
	}
	close(finish)
	if r := waitACPExecution(t, h); r.State != harness.StateSucceeded || r.Summary != "" || r.Err != "" {
		t.Fatalf("result=%+v", r)
	}
}

func TestZeroClawACPExecutionNoOptionsNeverInventsDecision(t *testing.T) {
	a, d, req := pipeACPExecution(t)
	d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
		fc.update(map[string]any{"type": "approval_request", "session_id": sid, "client_turn_generation": fc.promptGeneration(), "request_id": "native-prompt"})
		<-d.cancelCh
		fc.complete(sid, id, "cancelled", "")
	}
	r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, req)
	if err != nil || r.State != harness.StateCancelled || d.sawMethod("session/approve") {
		t.Fatalf("receipt=%+v err=%v", r, err)
	}
}

func TestProbeHZCMalformedApprovalIsNotSilentlyDropped(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request any
		options any
	}{
		{"numeric-request", 42, []map[string]any{{"id": "allow"}}},
		{"object-options", "native-prompt", map[string]any{"id": "allow"}},
		{"numeric-option", "native-prompt", []map[string]any{{"id": 42}}},
		{"missing-request", nil, []map[string]any{{"id": "allow"}}},
		{"null-options", "native-prompt", nil},
		{"null-option", "native-prompt", []any{nil}},
		{"duplicate-option", "native-prompt", []map[string]any{{"id": "allow"}, {"id": "allow"}}},
	} {
		for _, afterCancel := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/after-cancel=%t", tc.name, afterCancel), func(t *testing.T) {
				a, d, req := pipeACPExecution(t)
				d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
					fc.update(map[string]any{"type": "approval_request", "session_id": sid, "client_turn_generation": fc.promptGeneration(), "request_id": tc.request,
						"options": tc.options, "arguments_summary": "PRIVATE command"})
					if afterCancel {
						select {
						case <-d.cancelCh:
						case <-time.After(time.Second):
							fc.conn.Close()
							return
						}
					}
					// A racing or noncompliant daemon completion must not erase
					// the approval that Eyrie could not process.
					fc.complete(sid, id, "completed", "PRIVATE terminal text")
				}
				rec := &harness.MemoryRecorder{}
				r, err := harness.Run(context.Background(), a, rec, nil, req)
				if err != nil || r.State != harness.StateFailed || d.sawMethod("session/approve") {
					t.Fatalf("receipt=%+v err=%v", r, err)
				}
				if afterCancel && !d.sawMethod("session/cancel") {
					t.Fatal("malformed approval did not cancel the turn")
				}
				b, _ := json.Marshal(rec.Receipts())
				if strings.Contains(string(b), "PRIVATE") {
					t.Fatal("private text in receipts")
				}
			})
		}
	}
}

func TestZeroClawACPExecutionMalformedUpdatesFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params any
	}{
		{"null", nil}, {"array", []any{}}, {"string", "PRIVATE invalid update"},
		{"numeric-session", map[string]any{"type": "approval_request", "session_id": 42}},
		{"numeric-type", map[string]any{"type": 42}},
		{"missing-type", map[string]any{}},
		{"null-type", map[string]any{"type": nil}},
		{"object-type", map[string]any{"type": map[string]any{}}},
		{"array-type", map[string]any{"type": []any{}}},
		{"empty-type", map[string]any{"type": ""}},
		{"missing-session", map[string]any{"type": "approval_request"}},
		{"invalid-terminal-usage", map[string]any{"type": "turn_complete", "outcome": "completed", "usage": "PRIVATE invalid usage"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
				if p, ok := tc.params.(map[string]any); ok && (p["type"] == "turn_complete" || strings.HasSuffix(tc.name, "-type")) {
					p["session_id"] = sid
					p["client_turn_generation"] = fc.promptGeneration()
				}
				fc.write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": tc.params})
				fc.complete(sid, id, "completed", "")
			}
			r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, req)
			if err != nil || r.State != harness.StateFailed {
				t.Fatalf("receipt=%+v err=%v", r, err)
			}
		})
	}
}

func TestZeroClawACPExecutionMalformedFramesCloseTransport(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame any
	}{
		{"null", nil}, {"array", []any{}},
		{"invalid-json", json.RawMessage(`{"jsonrpc":"2.0","method":"session/update","params":`)},
		{"numeric-method", map[string]any{"jsonrpc": "2.0", "method": 42, "params": "PRIVATE"}},
		{"invalid-response-id", map[string]any{"jsonrpc": "2.0", "id": "PRIVATE invalid response ID", "result": map[string]any{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
				if raw, ok := tc.frame.(json.RawMessage); ok {
					fc.wmu.Lock()
					_, _ = fc.conn.Write(append(raw, '\n'))
					fc.wmu.Unlock()
				} else {
					fc.write(tc.frame)
				}
				fc.complete(sid, id, "completed", "")
			}
			r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, req)
			if err != nil || r.State != harness.StateUnknown {
				t.Fatalf("receipt=%+v err=%v", r, err)
			}
		})
	}
}

func TestZeroClawACPExecutionUpdatePayloadsStayScoped(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind any
	}{
		{"malformed-approval", "approval_request"},
		{"missing-type", nil}, {"null-type", nil}, {"empty-type", ""},
		{"numeric-type", 42}, {"object-type", map[string]any{}}, {"array-type", []any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
				// Another session's malformed envelope or approval cannot
				// cancel this turn or change its receipt.
				other := map[string]any{"type": tc.kind, "session_id": "other-session", "request_id": 42,
					"client_turn_generation": map[string]any{}}
				if tc.name == "missing-type" {
					delete(other, "type")
				}
				fc.update(other)
				if tc.kind == "approval_request" {
					delete(other, "client_turn_generation")
					fc.update(other)
				}
				// Approval fields on progress are unrelated to that payload.
				fc.update(map[string]any{"type": "tool_call", "session_id": sid, "client_turn_generation": fc.promptGeneration(), "request_id": 42, "options": map[string]any{}})
				fc.complete(sid, id, "completed", "")
			}
			r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, req)
			if err != nil || r.State != harness.StateSucceeded || d.sawMethod("session/cancel") || d.sawMethod("session/approve") {
				t.Fatalf("receipt=%+v err=%v", r, err)
			}
		})
	}
}

func TestZeroClawACPExecutionTransportAndRequestFailures(t *testing.T) {
	a, d, req := pipeACPExecution(t)
	for _, change := range []func(*harness.Request){func(r *harness.Request) { r.Model = "other" }, func(r *harness.Request) { r.Workspace = "/other" }, func(r *harness.Request) { r.RequireUsage = true }} {
		bad := req
		change(&bad)
		if _, err := a.Start(context.Background(), bad); !errors.Is(err, harness.ErrUnsupported) {
			t.Fatalf("preflight=%v", err)
		}
	}
	if len(d.methods) != 0 {
		t.Fatal("unsupported request dispatched")
	}
	// Even an explicit websocket environment cannot reroute this harness.
	t.Setenv(envZCTransport, zcTransportWS)
	a, err := NewZeroClawACPExecution(a.agent, filepath.Join(t.TempDir(), "missing.sock"), a.alias, a.model, a.workspace, a.sessionKey)
	if err != nil {
		t.Fatal(err)
	}
	r, err := harness.Run(context.Background(), a, &harness.MemoryRecorder{}, nil, req)
	if err != nil || r.State != harness.StateFailed {
		t.Fatalf("transport=%+v err=%v", r, err)
	}
}

func TestZeroClawACPExecutionDoesNotInheritChatDeadline(t *testing.T) {
	a, d, req := pipeACPExecution(t)
	req.Limits.Timeout = time.Hour
	started := make(chan struct{})
	block := blockingPrompt(d) // exact reviewed cancellation fixture
	d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
		close(started)
		block(fc, sid, id)
	}
	h, err := a.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := h.(*zeroClawACPHandle).turn.parent.Deadline(); ok {
		t.Fatal("chat transport imposed its own runtime deadline")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("not started")
	}
	if err := h.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := waitACPExecution(t, h); r.State != harness.StateCancelled {
		t.Fatalf("result=%+v", r)
	}
}

func TestZeroClawACPExecutionRequiresTargetConfirmation(t *testing.T) {
	a, d, req := pipeACPExecution(t)
	d.confirmExecutionTarget = false // reviewed legacy session/new shape
	if _, err := a.Start(context.Background(), req); err == nil {
		t.Fatal("unconfirmed target dispatched")
	}
	if d.sawMethod("session/prompt") {
		t.Fatal("prompt reached an unconfirmed model/workspace")
	}
}

func TestZeroClawACPExecutionWriteRespectsCancellation(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	c := &acpConn{conn: client, pending: map[int64]chan *acpFrame{}}
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { _, _, err := c.sendContext(ctx, "session/prompt", map[string]any{}); finished <- err }()
	cancel()
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("cancelled write succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("write ignored cancellation")
	}
}

func TestZeroClawACPExecutionReportedModelAndUsage(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		partial     bool
		want        harness.State
	}{
		{"reported", "fixture-model", false, harness.StateSucceeded},
		{"partial", "fixture-model", true, harness.StateSucceeded},
		{"wrong-model", "PRIVATE model", false, harness.StateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
				usage := map[string]any{"input_tokens": 0, "output_tokens": 3, "cost_usd": 0.01}
				if tc.partial {
					delete(usage, "input_tokens")
				}
				fc.update(map[string]any{"type": "turn_complete", "session_id": sid, "client_turn_generation": fc.promptGeneration(), "outcome": "completed", "model": tc.model, "usage": usage})
				fc.result(id, map[string]any{})
			}
			rec := &harness.MemoryRecorder{}
			r, err := harness.Run(context.Background(), a, rec, nil, req)
			if err != nil || r.State != tc.want {
				t.Fatalf("receipt=%+v err=%v", r, err)
			}
			kind := harness.UsageReported
			if tc.partial {
				kind = harness.UsageUnknown
			}
			if r.Usage == nil || r.Usage.Kind != kind {
				t.Fatalf("usage=%+v", r.Usage)
			}
			b, _ := json.Marshal(rec.Receipts())
			if strings.Contains(string(b), "PRIVATE") {
				t.Fatal("runtime model text exported")
			}
		})
	}
}

func TestZeroClawACPExecutionRequiresExplicitEmptyHistory(t *testing.T) {
	for _, tc := range []struct {
		name     string
		count    any
		missing  bool
		accepted bool
	}{
		{name: "missing", missing: true},
		{name: "null", count: nil},
		{name: "nonempty", count: 2},
		{name: "negative", count: -1},
		{name: "empty", count: 0, accepted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, d, req := pipeACPExecution(t)
			d.sessionNewResult = func(result map[string]any) {
				if tc.missing {
					delete(result, "message_count")
				} else {
					result["message_count"] = tc.count
				}
			}
			h, err := a.Start(context.Background(), req)
			if !tc.accepted {
				if err == nil || h != nil || d.sawMethod("session/prompt") {
					t.Fatalf("unconfirmed empty history dispatched: handle=%v err=%v", h, err)
				}
				if _, recorded := acpLastOpen(a.agent.id, "eyrie-execution:"+req.AttemptID); recorded {
					t.Fatal("unconfirmed empty history recorded as an open session")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r := waitACPExecution(t, h); r.State != harness.StateSucceeded {
				t.Fatalf("explicit empty history control=%+v", r)
			}
		})
	}
}

func TestZeroClawACPUnknownHistorySendsFullContext(t *testing.T) {
	for _, missing := range []bool{true, false} {
		t.Run(fmt.Sprintf("missing=%t", missing), func(t *testing.T) {
			a, d, _ := pipeACPExecution(t)
			d.sessionNewResult = func(result map[string]any) {
				if missing {
					delete(result, "message_count")
				} else {
					result["message_count"] = nil
				}
			}
			// A previously opened incarnation normally receives only a delta.
			key := "chat-fixture"
			sid := acpSessionID(key, a.alias, 0)
			d.stored[sid], d.created[sid] = true, "fixture-incarnation"
			acpRecordOpen(a.agent.id, key, 0, 2, "fixture-incarnation")
			c, err := a.dial(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			turn := &acpTurn{z: a.agent, c: c, ch: make(chan ChatEvent, 64), parent: context.Background(),
				alias: a.alias, key: key, sessionKey: key, message: "DELTA", full: "FULL"}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			go func() { defer close(turn.ch); turn.run(ctx) }()
			evs := collect(t, turn.ch)
			if len(evs) == 0 || evs[len(evs)-1].Type != "done" || turn.info.MessageCountNew != -1 {
				t.Fatalf("unknown history turn=%+v events=%+v", turn.info, evs)
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			if len(d.prompts) != 1 || d.prompts[0] != "FULL" {
				t.Fatalf("unknown history prompts=%v", d.prompts)
			}
		})
	}
}
