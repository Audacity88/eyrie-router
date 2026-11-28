package adapter

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Stop must keep the owning connection until session/cancel and the daemon's
// terminal usage arrive, even when an approval relay wakes at the same time.
func TestProbeA3ACPStopWithPendingApprovalKeepsCancelConfirmed(t *testing.T) {
	for _, state := range []string{"control", "pending", "grant awaiting ack", "refusal awaiting ack", "queued during cancel"} {
		for _, via := range []string{"context", "Interrupt", "deadline"} {
			t.Run(state+"/"+via, func(t *testing.T) {
				t.Setenv("EYRIE_ZEROCLAW_AGENT", "fixture")
				t.Setenv("HOME", t.TempDir())
				synctest.Test(t, func(t *testing.T) {
					left, right := net.Pipe()
					c := &acpConn{conn: left, pending: map[int64]chan *acpFrame{}, incoming: make(chan *acpFrame, 16), done: make(chan struct{}), quit: make(chan struct{})}
					go c.readLoop()
					defer func() { c.Close(); right.Close(); <-c.done }()
					z := &ZeroClawAdapter{id: t.Name()}
					infos := observe(t)
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					defer cancel()
					started := make(chan struct{})
					if state != "control" && state != "refusal awaiting ack" {
						ctx = WithApprover(ctx, func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
							if state == "queued during cancel" {
								t.Error("approval opened during cancellation drain")
							}
							close(started)
							if state == "pending" {
								<-ctx.Done()
							}
							// A stale grant returned after cancellation must never
							// reach the daemon, even with an otherwise live expiry.
							return ApprovalDecision{Decision: ApprovalApprove, ExpiresAt: req.Deadline}, nil
						})
					}
					prompted := make(chan struct{})
					grantSent := make(chan struct{})
					var approvals, cancels int
					var sid string
					daemonDone := make(chan struct{})
					go func() {
						defer close(daemonDone)
						dec, enc := json.NewDecoder(right), json.NewEncoder(right)
						var promptID, refusalID json.RawMessage
						for {
							var f acpFrame
							if dec.Decode(&f) != nil {
								return
							}
							var p map[string]string
							_ = json.Unmarshal(f.Params, &p)
							result := any(map[string]any{})
							switch f.Method {
							case "session/state":
								result = map[string]any{"state": "idle"}
							case "session/new":
								sid = p["session_id"]
								result = map[string]any{"session_id": sid, "message_count": 0}
							case "session/list-acp":
								result = map[string]any{"sessions": []any{}}
							case "session/prompt":
								promptID = f.ID
								if state == "pending" || state == "grant awaiting ack" || state == "refusal awaiting ack" {
									_ = enc.Encode(map[string]any{"method": "session/update", "params": map[string]any{
										"type": "approval_request", "session_id": sid, "request_id": "r1", "tool_name": "shell", "timeout_secs": 120}})
								}
								close(prompted)
								continue
							case "session/approve":
								approvals++
								want := "allow_once"
								if state == "refusal awaiting ack" {
									want = "reject"
								}
								if p["session_id"] != sid || p["request_id"] != "r1" || p["decision"] != want || (state != "grant awaiting ack" && state != "refusal awaiting ack") {
									t.Errorf("unexpected approval during cancellation: %s", f.Params)
								}
								if state == "refusal awaiting ack" {
									refusalID = f.ID
								}
								close(grantSent)
								// Leave this accepted grant's acknowledgement pending
								// while the same connection carries session/cancel.
								continue
							case "session/cancel":
								cancels++
								if p["session_id"] != sid {
									t.Error("cancel targeted a different session")
								}
								if state == "refusal awaiting ack" {
									_ = enc.Encode(map[string]any{"id": refusalID, "error": map[string]any{"code": -32603, "message": "fixture refusal error"}})
								}
								// Give the cancelled approval waiter time to wake.
								time.Sleep(100 * time.Millisecond)
								if enc.Encode(map[string]any{"id": f.ID, "result": map[string]any{"cancelled": true}}) != nil {
									return
								}
								if state == "queued during cancel" {
									_ = enc.Encode(map[string]any{"method": "session/update", "params": map[string]any{
										"type": "approval_request", "session_id": sid, "request_id": "r2", "tool_name": "shell", "timeout_secs": 120}})
								}
								_ = enc.Encode(map[string]any{"method": "session/update", "params": map[string]any{
									"type": "turn_complete", "session_id": sid, "outcome": "cancelled", "message_count": 2,
									"usage": map[string]any{"input_tokens": 11, "output_tokens": 7, "cost_usd": 0.25}}})
								_ = enc.Encode(map[string]any{"id": promptID, "result": map[string]any{}})
								continue
							default:
								t.Errorf("unexpected ACP method %s", f.Method)
							}
							if enc.Encode(map[string]any{"id": f.ID, "result": result}) != nil {
								return
							}
						}
					}()
					ch, err := z.streamMessageACP(ctx, c, "fixture task", "", "project")
					if err != nil {
						t.Fatal(err)
					}
					<-prompted
					if state == "pending" || state == "grant awaiting ack" {
						<-started
					}
					if state == "grant awaiting ack" || state == "refusal awaiting ack" {
						<-grantSent
					}
					synctest.Wait()
					switch via {
					case "context":
						cancel()
					case "Interrupt":
						if err := z.Interrupt(context.Background(), "project"); err != nil {
							t.Fatal(err)
						}
					case "deadline":
						time.Sleep(time.Second)
					}
					var events []ChatEvent
					for e := range ch {
						events = append(events, e)
					}
					<-daemonDone
					synctest.Wait()
					got := infos()
					if len(got) != 1 || got[0].CancelConfirmed == nil || !*got[0].CancelConfirmed || got[0].SessionID != sid || got[0].MessageCountDone != 2 {
						t.Errorf("cancel info = %+v, want confirmed cancellation and daemon terminal", got)
					}
					if state == "refusal awaiting ack" && len(events) > 0 && strings.Contains(events[0].Error, "refused approval_request") {
						events = events[1:]
					}
					if len(events) != 1 || events[0].Type != "error" || !strings.Contains(events[0].Error, "confirmed=true") || events[0].InputTokens != 11 || events[0].OutputTokens != 7 || events[0].CostUSD != 0.25 {
						t.Errorf("cancel events lost daemon confirmation or usage: %+v", events)
					}
					wantApprovals := 0
					if state == "grant awaiting ack" || state == "refusal awaiting ack" {
						wantApprovals = 1
					}
					if approvals != wantApprovals || cancels != 1 {
						t.Errorf("approval/cancel calls = %d/%d", approvals, cancels)
					}
					if z.interruptACP("project") {
						t.Error("cancelled turn retained its in-flight slot")
					}
					c.mu.Lock()
					pending := len(c.pending)
					c.mu.Unlock()
					if pending != 0 {
						t.Errorf("cancelled turn retained %d pending RPCs", pending)
					}
				})
			})
		}
	}
}
