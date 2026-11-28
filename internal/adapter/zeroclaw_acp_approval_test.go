package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestACPApprovalNamesToolAndSessionScope(t *testing.T) {
	now := time.Now()
	var previous ApprovalRequest
	for _, tc := range []struct {
		tool, shown string
	}{
		{"shell", `"shell"`},
		{"file_write", `"file_write"`},
		{"shell\u202e\"\n\\", `"shell\u202e\"\n\\"`},
		{`shell\u202e`, `"shell\\u202e"`},
	} {
		t.Run(tc.shown, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{
				"request_id": "r1", "tool_name": tc.tool,
				"arguments_summary": "identical arguments", "timeout_secs": 30,
			})
			if err != nil {
				t.Fatal(err)
			}
			req, err := acpApprovalRequest("fixture", "session", raw, now)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(req.Summary, "tool "+tc.shown) || !strings.Contains(req.Summary, "identical arguments") {
				t.Errorf("action hides tool or arguments: %q", req.Summary)
			}
			if !strings.Contains(req.SessionScope, "tool "+tc.shown) || !strings.Contains(req.SessionScope, "rest of this session") || !strings.Contains(req.SessionScope, "any arguments") {
				t.Errorf("session grant hides its tool scope: %q", req.SessionScope)
			}
			if previous.Summary != "" && (req.Summary == previous.Summary || req.SessionScope == previous.SessionScope) {
				t.Error("different tools with identical arguments have identical action or scope text")
			}
			if strings.ContainsRune(req.Summary+req.SessionScope, '\u202e') || strings.ContainsAny(req.Summary+req.SessionScope, "\n\r") {
				t.Error("tool name contains unescaped display controls")
			}
			if string(req.Payload) != string(raw) || req.ID != "r1" || req.Target != "session/r1" || !req.Deadline.Equal(now.Add(30*time.Second)) || strings.Join(req.Options, ",") != "approve,approve_session,deny" {
				t.Error("presentation changed the runtime binding, deadline or native options")
			}
			previous = req
		})
	}
}

func TestProbeA3ACPGrantAckAfterLocalExpiryKeepsTurn(t *testing.T) {
	for _, choice := range []string{ApprovalApprove, ApprovalApproveSession} {
		t.Run(choice, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				left, right := net.Pipe()
				c := &acpConn{conn: left, pending: map[int64]chan *acpFrame{}, incoming: make(chan *acpFrame, 1), done: make(chan struct{}), quit: make(chan struct{})}
				go c.readLoop()
				defer func() { c.Close(); right.Close(); <-c.done }()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx = WithApprover(ctx, func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					return ApprovalDecision{Decision: choice, ExpiresAt: req.Deadline.Add(-2 * time.Second)}, nil
				})
				turn := &acpTurn{z: &ZeroClawAdapter{id: t.Name()}, c: c, parent: ctx, alias: "fixture", info: acpSessionInfo{SessionID: "session"}, ch: make(chan ChatEvent, 2)}
				promptResponse := make(chan *acpFrame, 1)
				finished := make(chan struct{})
				go func() { turn.loop(ctx, promptResponse); close(finished) }()
				raw := json.RawMessage(`{"type":"approval_request","session_id":"session","request_id":"r1","tool_name":"shell","timeout_secs":3}`)
				c.incoming <- &acpFrame{Method: "session/update", Params: raw, receivedAt: time.Now()}
				var response struct {
					ID     json.RawMessage   `json:"id"`
					Method string            `json:"method"`
					Params map[string]string `json:"params"`
				}
				if err := json.NewDecoder(right).Decode(&response); err != nil {
					t.Fatal(err)
				}
				want := "allow_once"
				if choice == ApprovalApproveSession {
					want = "allow_always"
				}
				if response.Method != "session/approve" || response.Params["decision"] != want || response.Params["session_id"] != "session" || response.Params["request_id"] != "r1" {
					t.Fatalf("runtime response=%+v", response)
				}
				// The daemon accepts the grant now, inside its three-second
				// window, but acknowledges it after the one-second local expiry.
				synctest.Wait()
				time.Sleep(2 * time.Second)
				synctest.Wait()
				select {
				case <-c.quit:
					t.Fatal("timely grant closed the owning turn while waiting for its acknowledgement")
				default:
				}
				if _, err := fmt.Fprintf(right, `{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", response.ID); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				c.mu.Lock()
				pending := len(c.pending)
				c.mu.Unlock()
				if pending != 0 {
					t.Fatal("acknowledged approval retained its pending RPC")
				}
				promptResponse <- &acpFrame{Result: json.RawMessage(`{}`)}
				c.incoming <- &acpFrame{Method: "session/update", Params: json.RawMessage(`{"type":"turn_complete","session_id":"session","outcome":"completed","content":"approved work finished"}`)}
				<-finished
				if event := <-turn.ch; event.Type != "done" || event.Content != "approved work finished" {
					t.Fatalf("terminal=%+v", event)
				}
			})
		})
	}
}

func TestACPApprovalWriteDeadline(t *testing.T) {
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	c := &acpConn{conn: left, pending: map[int64]chan *acpFrame{}}
	c.writeMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.callWithWriteContext(context.Background(), ctx, "session/approve", map[string]string{"decision": "allow_once"})
		done <- err
	}()
	<-ctx.Done()
	c.writeMu.Unlock()
	if err := <-done; err != context.DeadlineExceeded {
		t.Fatalf("late dispatch=%v", err)
	}
	_ = right.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	if n, _ := right.Read(make([]byte, 1)); n != 0 {
		t.Fatal("late grant reached runtime")
	}
}

func TestACPApprovalAckFailureClosesAndReleasesPending(t *testing.T) {
	for _, failure := range []string{"timeout", "RPC error", "disconnect"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				left, right := net.Pipe()
				c := &acpConn{conn: left, pending: map[int64]chan *acpFrame{}, incoming: make(chan *acpFrame, 1), done: make(chan struct{}), quit: make(chan struct{})}
				go c.readLoop()
				defer func() { c.Close(); right.Close(); <-c.done }()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx = WithApprover(ctx, func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					return ApprovalDecision{Decision: ApprovalApprove, ExpiresAt: req.Deadline.Add(-2 * time.Second)}, nil
				})
				turn := &acpTurn{c: c, parent: ctx, alias: "fixture", info: acpSessionInfo{SessionID: "session"}, ch: make(chan ChatEvent, 1)}
				turn.handleUpdate(ctx, json.RawMessage(`{"type":"approval_request","session_id":"session","request_id":"r1","tool_name":"shell","timeout_secs":3}`), time.Now())
				var response struct {
					ID json.RawMessage `json:"id"`
				}
				if err := json.NewDecoder(right).Decode(&response); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				switch failure {
				case "timeout":
					time.Sleep(acpCallTimeout - time.Millisecond)
					synctest.Wait()
					select {
					case <-c.quit:
						t.Fatal("acknowledgement wait ended before the RPC timeout")
					default:
					}
					time.Sleep(time.Millisecond)
				case "RPC error":
					if _, err := fmt.Fprintf(right, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"fixture rejection"}}`+"\n", response.ID); err != nil {
						t.Fatal(err)
					}
				case "disconnect":
					right.Close()
				}
				synctest.Wait()
				select {
				case <-c.done:
				default:
					t.Fatal("failed acknowledgement left the owning connection open")
				}
				c.mu.Lock()
				pending, requests := len(c.pending), c.nextID
				c.mu.Unlock()
				if pending != 0 || requests != 1 {
					t.Fatalf("failed acknowledgement retained or replayed approval: pending=%d requests=%d", pending, requests)
				}
			})
		})
	}
}

func TestACPApprovalExpiryClosesOwningTurn(t *testing.T) {
	left, right := net.Pipe()
	c := &acpConn{conn: left, pending: map[int64]chan *acpFrame{}, incoming: make(chan *acpFrame), done: make(chan struct{}), quit: make(chan struct{})}
	go c.readLoop()
	defer func() { c.Close(); right.Close(); <-c.done }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ctx = WithApprover(ctx, func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		return ApprovalDecision{Decision: ApprovalApprove, ExpiresAt: time.Now().Add(-time.Second)}, nil
	})
	turn := &acpTurn{c: c, parent: ctx, alias: "fixture", info: acpSessionInfo{SessionID: "session"}, ch: make(chan ChatEvent, 1)}
	finished := make(chan struct{})
	go func() { turn.loop(ctx, nil); close(finished) }()
	raw := json.RawMessage(`{"type":"approval_request","session_id":"session","request_id":"r1","tool_name":"shell","timeout_secs":30}`)
	c.incoming <- &acpFrame{Method: "session/update", Params: raw, receivedAt: time.Now()}
	select {
	case <-finished:
		if ctx.Err() != nil {
			t.Fatal("turn waited for its generic timeout")
		}
	case <-ctx.Done():
		t.Fatal("expired ACP response left turn waiting")
	}
	if event := <-turn.ch; event.Type != "error" || event.Error != `zeroclaw acp: connection to daemon closed mid-turn (session "session")` {
		t.Fatalf("terminal=%+v", event)
	}
	if n, _ := right.Read(make([]byte, 1)); n != 0 {
		t.Fatal("expired grant reached runtime")
	}
}

func TestACPApprovalDeadlineMapping(t *testing.T) {
	now := time.Now()
	for _, timeout := range []string{"30", "0", "-1", "null", `"30"`, "1.5", "9223372037", "9223372036854775808"} {
		t.Run(timeout, func(t *testing.T) {
			raw := json.RawMessage(fmt.Sprintf(`{"request_id":"r1","tool_name":"shell","arguments_summary":"fixture","timeout_secs":%s}`, timeout))
			req, err := acpApprovalRequest("fixture", "session", raw, now)
			if timeout != "30" {
				if err == nil {
					t.Fatal("unknown deadline accepted")
				}
				return
			}
			if err != nil || !req.Deadline.Equal(now.Add(30*time.Second)) || req.WaitsForDecision || req.Target != "session/r1" || string(req.Payload) != string(raw) {
				t.Fatalf("mapped request=%+v err=%v", req, err)
			}
		})
	}
	if _, err := acpApprovalRequest("fixture", "session", json.RawMessage(`{"request_id":"r1","tool_name":"shell"}`), now); err == nil {
		t.Fatal("missing timeout accepted")
	}
	codex := codexApprovalRequest("fixture", codexMethodCommandApproval, json.RawMessage(`{"itemId":"item","command":"fixture"}`), nil)
	if !codex.WaitsForDecision || !codex.Deadline.IsZero() {
		t.Fatal("Codex wait contract missing")
	}
}

func TestACPApprovalCanonicalFields(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name, raw string
		valid     bool
	}{
		{"variants before exact keys", `{"REQUEST_ID":"r2","TOOL_NAME":"other","ARGUMENTS_SUMMARY":"other","TIMEOUT_SECS":900,"request_id":"r1","tool_name":"shell","arguments_summary":"fixture","timeout_secs":5}`, true},
		{"invalid variants ignored", `{"request_id":"r1","tool_name":"shell","arguments_summary":"fixture","timeout_secs":5,"Request_ID":42,"Tool_Name":false,"Arguments_Summary":{},"Timeout_Secs":"900"}`, true},
		{"variant-only id", `{"REQUEST_ID":"r2","tool_name":"shell","timeout_secs":5}`, false},
		{"variant-only tool", `{"request_id":"r1","TOOL_NAME":"shell","timeout_secs":5}`, false},
		{"variant-only timeout", `{"request_id":"r1","tool_name":"shell","TIMEOUT_SECS":900}`, false},
		{"invalid exact id", `{"request_id":42,"REQUEST_ID":"r2","tool_name":"shell","timeout_secs":5}`, false},
		{"invalid exact tool", `{"request_id":"r1","tool_name":false,"TOOL_NAME":"shell","timeout_secs":5}`, false},
		{"invalid exact summary", `{"request_id":"r1","tool_name":"shell","arguments_summary":{},"ARGUMENTS_SUMMARY":"fixture","timeout_secs":5}`, false},
		{"invalid exact timeout", `{"request_id":"r1","tool_name":"shell","timeout_secs":0,"TIMEOUT_SECS":900}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := acpApprovalRequest("fixture", "session", json.RawMessage(tc.raw), now)
			if !tc.valid {
				if err == nil {
					t.Fatal("case variant rescued an unavailable approval")
				}
				return
			}
			if err != nil || req.ID != "r1" || req.Target != "session/r1" || req.Summary != `Run tool "shell": fixture` || !req.Deadline.Equal(now.Add(5*time.Second)) || string(req.Payload) != tc.raw {
				t.Fatalf("mapped request=%+v err=%v", req, err)
			}
		})
	}
}

func TestACPApprovalRuntimeResponse(t *testing.T) {
	for _, tc := range []struct {
		choice, timeout, want string
	}{
		{ApprovalApprove, "3", "allow_once"},
		{ApprovalApproveSession, "3", "allow_always"},
		{ApprovalDeny, "3", "reject"},
		{ApprovalApprove, "null", "reject"},
	} {
		t.Run(tc.choice+tc.timeout, func(t *testing.T) {
			left, right := net.Pipe()
			c := &acpConn{conn: left, pending: map[int64]chan *acpFrame{}, incoming: make(chan *acpFrame), done: make(chan struct{}), quit: make(chan struct{})}
			go c.readLoop()
			defer func() { c.Close(); right.Close(); <-c.done }()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var called atomic.Int32
			ctx = WithApprover(ctx, func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
				called.Add(1)
				if req.ID != "r1" || req.Target != "session/r1" || req.Summary != `Run tool "shell": fixture` {
					t.Errorf("case variants changed approval binding or display: %+v", req)
				}
				if remaining := time.Until(req.Deadline); remaining <= 0 || remaining > 3*time.Second {
					t.Errorf("deadline not anchored: %s", remaining)
				}
				return ApprovalDecision{Decision: tc.choice, ExpiresAt: req.Deadline}, nil
			})
			turn := &acpTurn{c: c, parent: ctx, alias: "fixture", info: acpSessionInfo{SessionID: "session"}, ch: make(chan ChatEvent, 1)}
			raw := json.RawMessage(fmt.Sprintf(`{"type":"approval_request","session_id":"session","request_id":"r1","tool_name":"shell","arguments_summary":"fixture","timeout_secs":%s,"REQUEST_ID":"r2","Tool_Name":"other","Arguments_Summary":"other","Timeout_Secs":900}`, tc.timeout))
			turn.handleUpdate(ctx, raw, time.Now())
			_ = right.SetReadDeadline(time.Now().Add(time.Second))
			var response struct {
				ID     json.RawMessage   `json:"id"`
				Method string            `json:"method"`
				Params map[string]string `json:"params"`
			}
			if err := json.NewDecoder(right).Decode(&response); err != nil {
				t.Fatal(err)
			}
			if response.Method != "session/approve" || response.Params["decision"] != tc.want || response.Params["request_id"] != "r1" {
				t.Fatalf("runtime response=%+v", response)
			}
			if tc.timeout == "null" && called.Load() != 0 {
				t.Fatal("unknown deadline reached approver")
			}
			_, _ = fmt.Fprintf(right, `{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", response.ID)
		})
	}
}
