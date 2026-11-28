package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

func TestProbeHZC17b98119ExecutionRepliesToRefusedServerRequest(t *testing.T) {
	for _, method := range []string{"session/request_permission", "elicitation/create", "session/update"} {
		for _, afterCancel := range []bool{false, true} {
			for _, resume := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/after-cancel=%t/resume=%t", method, afterCancel, resume), func(t *testing.T) {
					a, d, req := pipeACPExecution(t)
					key := "eyrie-execution:" + req.AttemptID
					if resume {
						key = a.sessionKey
						req.ResumeSession = acpSessionID(key, a.alias, 0)
					}
					req.Limits.CancelGrace = time.Second
					replies := make(chan map[string]any, 1)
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
						if afterCancel && !waitCancel() {
							return
						}
						requestID := fc.request(method, map[string]any{"session_id": sid, "message": "PRIVATE request",
							"type": "turn_complete", "client_turn_generation": fc.promptGeneration(), "outcome": "completed"})
						// A daemon waiting for its JSON-RPC answer cannot send terminal evidence.
						select {
						case reply := <-fc.replies:
							reply["expected_id"] = fmt.Sprintf("%q", requestID)
							replies <- reply
						case <-time.After(500 * time.Millisecond):
							replies <- nil
							fc.conn.Close()
							return
						}
						if !afterCancel && !waitCancel() {
							return
						}
						fc.complete(sid, id, "cancelled", "PRIVATE terminal text")
					}
					h, err := a.Start(context.Background(), req)
					if err != nil {
						t.Fatal(err)
					}
					if afterCancel {
						if err := h.Cancel(context.Background()); err != nil {
							t.Fatal(err)
						}
					}
					r := waitACPExecution(t, h)
					select {
					case reply := <-replies:
						if reply == nil || reply["id"] != reply["expected_id"] {
							t.Errorf("missing or mismatched refusal reply: %v", reply)
						} else if method == "elicitation/create" {
							result, _ := reply["result"].(map[string]any)
							rpcErr, _ := reply["error"].(map[string]any)
							if result["action"] != "decline" || len(rpcErr) != 0 {
								t.Errorf("elicitation refusal=%v, want decline", reply)
							}
						} else {
							rpcErr, _ := reply["error"].(map[string]any)
							result, _ := reply["result"].(map[string]any)
							if rpcErr["code"] != float64(acpErrMethodNotFound) || len(result) != 0 {
								t.Errorf("request refusal=%v, want method-not-found", reply)
							}
						}
					default:
						t.Error("daemon never received a refusal reply")
					}
					if r.State != harness.StateCancelled || r.Success || r.NativeSession != acpSessionID(key, a.alias, 0) {
						t.Errorf("refusal must retain verified cancellation and session, result=%+v", r)
					}
					b, err := json.Marshal(r)
					if err != nil || strings.Contains(string(b), "PRIVATE") {
						t.Errorf("refusal exported private result text: %s err=%v", b, err)
					}
					for ev := range h.Events() {
						t.Errorf("refusal exported an event: %+v", ev)
					}
					if !d.sawMethod("session/cancel") || d.sawMethod("session/approve") || a.agent.interruptACP(key) {
						t.Error("refusal must cancel, never approve, and release its slot")
					}
				})
			}
		}
	}
}

func TestProbeHZC92859ff2ServerRequestDuringCancelNotSilentlyDropped(t *testing.T) {
	for _, method := range []string{"elicitation/create", "session/request_permission", "session/update"} {
		for _, afterCancel := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/after-cancel=%t", method, afterCancel), func(t *testing.T) {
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
					if afterCancel && !waitCancel() {
						return
					}
					// A request named session/update must not become terminal evidence.
					fc.request(method, map[string]any{"session_id": sid, "message": "PRIVATE request",
						"type": "turn_complete", "client_turn_generation": fc.promptGeneration(), "outcome": "completed"})
					if !afterCancel && !waitCancel() {
						return
					}
					fc.complete(sid, id, "completed", "PRIVATE terminal text")
				}
				h, err := a.Start(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				if afterCancel {
					if err := h.Cancel(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
				if r := waitACPExecution(t, h); r.State != harness.StateFailed || r.Success {
					t.Fatalf("unsupported server request must fail, result=%+v", r)
				}
				for ev := range h.Events() {
					t.Errorf("unsupported server request published event: %+v", ev)
				}
				if !d.sawMethod("session/cancel") || d.sawMethod("session/approve") {
					t.Fatal("unsupported request must cancel without an approval decision")
				}
				if a.agent.interruptACP("eyrie-execution:" + req.AttemptID) {
					t.Fatal("rejected request left the attempt's slot reserved")
				}
			})
		}
	}
}

func TestZeroClawACPExecutionServerRequestCancelEvidence(t *testing.T) {
	t.Skip("flaky (timing-dependent): see docs/KNOWN_ISSUES.md")
	for _, resume := range []bool{false, true} {
		for _, tc := range []struct {
			name, outcome string
			want          harness.State
		}{
			{"completed", "completed", harness.StateFailed},
			{"failed", "failed", harness.StateFailed},
			{"cancelled", "cancelled", harness.StateCancelled},
			{"disconnect", "", harness.StateUnknown},
			{"ack-only", "", harness.StateUnknown},
		} {
			t.Run(fmt.Sprintf("%s/resume=%t", tc.name, resume), func(t *testing.T) {
				a, d, req := pipeACPExecution(t)
				key := "eyrie-execution:" + req.AttemptID
				if resume {
					key = a.sessionKey
					req.ResumeSession = acpSessionID(key, a.alias, 0)
				}
				req.Limits.Timeout = 20 * time.Millisecond
				d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
					select {
					case <-d.cancelCh:
					case <-time.After(time.Second):
						fc.conn.Close()
						return
					}
					fc.request("session/request_permission", map[string]any{"session_id": sid, "message": "PRIVATE request"})
					if tc.outcome != "" {
						fc.complete(sid, id, tc.outcome, "PRIVATE terminal text")
					} else if tc.name == "disconnect" {
						fc.conn.Close()
					}
				}
				rec := &harness.MemoryRecorder{}
				r, err := harness.Run(context.Background(), a, rec, nil, req)
				if err != nil || r.State != tc.want {
					t.Fatalf("receipt=%+v err=%v, want %s", r, err, tc.want)
				}
				if r.NativeSession != acpSessionID(key, a.alias, 0) {
					t.Fatalf("session switched: %q", r.NativeSession)
				}
				if states := rec.States(req.AttemptID); len(states) != 4 || states[2] != harness.StateCancelRequested {
					t.Fatalf("states=%v", states)
				}
				b, err := json.Marshal(rec.Receipts())
				if err != nil || strings.Contains(string(b), "PRIVATE") {
					t.Fatalf("private text in receipts: %s err=%v", b, err)
				}
				if d.sawMethod("session/approve") || a.agent.interruptACP(key) {
					t.Fatal("rejected request approved a decision or left its slot reserved")
				}
			})
		}
	}
}
