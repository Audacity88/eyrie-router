package adapter

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"
)

// Probe (EY-A3): encoding/json matches struct fields case-insensitively and
// keeps the last match, while ZeroClaw (serde) reads only the exact key. A
// frame carrying both "timeout_secs" and a case variant must not get a
// deadline other than the one the runtime will enforce.
func TestProbeACPApprovalTimeoutCaseVariant(t *testing.T) {
	now := time.Now()
	raw := json.RawMessage(`{"request_id":"r1","tool_name":"shell","timeout_secs":5,"Timeout_Secs":900}`)
	req, err := acpApprovalRequest("fixture", "session", raw, now)
	if err == nil && !req.Deadline.Equal(now.Add(5*time.Second)) {
		t.Fatalf("deadline=%v after receipt, runtime enforces 5s", req.Deadline.Sub(now))
	}
}

// Probe (EY-A3): the request the approver binds (Target / ID) must be the
// request the decision is sent for.
func TestProbeACPApprovalRequestIDCaseVariant(t *testing.T) {
	left, right := net.Pipe()
	c := &acpConn{conn: left, pending: map[int64]chan *acpFrame{}, incoming: make(chan *acpFrame), done: make(chan struct{}), quit: make(chan struct{})}
	go c.readLoop()
	defer func() { c.Close(); right.Close(); <-c.done }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	bound := make(chan string, 1)
	ctx = WithApprover(ctx, func(_ context.Context, r ApprovalRequest) (ApprovalDecision, error) {
		bound <- r.ID + " " + r.Target
		return ApprovalDecision{Decision: ApprovalApprove}, nil
	})
	turn := &acpTurn{c: c, parent: ctx, alias: "fixture", info: acpSessionInfo{SessionID: "session"}, ch: make(chan ChatEvent, 4)}
	raw := json.RawMessage(`{"type":"approval_request","session_id":"session","request_id":"r1","REQUEST_ID":"r2","tool_name":"shell","timeout_secs":30}`)
	turn.handleUpdate(ctx, raw, time.Now())
	var got string
	select {
	case got = <-bound:
	case <-ctx.Done():
		t.Fatal("approver not called")
	}
	_ = right.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 4096)
	n, _ := right.Read(buf)
	var frame struct {
		Params struct {
			RequestID string `json:"request_id"`
			Decision  string `json:"decision"`
		} `json:"params"`
	}
	_ = json.Unmarshal(buf[:n], &frame)
	if got != frame.Params.RequestID+" session/"+frame.Params.RequestID {
		t.Fatalf("approver bound %q but %s was sent for request_id %q", got, frame.Params.Decision, frame.Params.RequestID)
	}
}
