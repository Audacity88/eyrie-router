package adapter

import (
	"context"
	"encoding/json"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The daemon's timeout starts while output is backed up, before readLoop
// reaches the approval frame. Receipt time must not revive that request.
func TestProbeACPApprovalDeadlineAnchoredAfterBackpressure(t *testing.T) {
	left, right := net.Pipe()
	c := &acpConn{conn: left, pending: map[int64]chan *acpFrame{}, incoming: make(chan *acpFrame, 1), done: make(chan struct{}), quit: make(chan struct{})}
	go c.readLoop()
	defer func() { c.Close(); right.Close(); <-c.done }()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var grants atomic.Int32
	ctx = WithApprover(ctx, func(_ context.Context, r ApprovalRequest) (ApprovalDecision, error) {
		grants.Add(1)
		return ApprovalDecision{Decision: ApprovalApprove, ExpiresAt: r.Deadline.Add(-2 * time.Second)}, nil
	})
	turn := &acpTurn{c: c, parent: ctx, alias: "fixture", info: acpSessionInfo{SessionID: "session"}, ch: make(chan ChatEvent, 1)}
	// Fill the connection queue while its consumer is stalled, then send
	// another delta. A real socket can buffer the later approval in the meantime.
	c.incoming <- &acpFrame{Method: "session/update", Params: json.RawMessage(`{"type":"agent_message_chunk","text":"stalled"}`)}
	frames := []byte("{\"method\":\"session/update\",\"params\":{\"type\":\"agent_message_chunk\",\"text\":\"queued\"}}\n" +
		"{\"method\":\"session/update\",\"params\":{\"type\":\"approval_request\",\"session_id\":\"session\",\"request_id\":\"late\",\"tool_name\":\"shell\",\"timeout_secs\":3}}\n")
	sent := make(chan error, 1)
	runtimeSent := time.Now()
	go func() { _, err := right.Write(frames); sent <- err }()
	select {
	case <-sent:
	case <-ctx.Done():
		t.Fatal("frames were not read")
	}
	// ReadBytes has buffered the approval, but cannot timestamp it until the
	// earlier delta is delivered. Wait past the runtime's three-second deadline.
	time.Sleep(time.Until(runtimeSent.Add(3200 * time.Millisecond)))
	// Do not run the full loop: a closed connection must not let queued work
	// open an approval, even if the chat consumer resumes after teardown.
	<-c.incoming
	select {
	case f, ok := <-c.incoming:
		if ok {
			var update map[string]any
			_ = json.Unmarshal(f.Params, &update)
			if update["type"] == "approval_request" {
				turn.handleUpdate(ctx, f.Params, f.receivedAt)
			}
		}
	case <-ctx.Done():
		t.Fatal("connection reader stayed blocked")
	}
	select {
	case f, ok := <-c.incoming:
		if ok {
			var update map[string]any
			_ = json.Unmarshal(f.Params, &update)
			if update["type"] == "approval_request" {
				turn.handleUpdate(ctx, f.Params, f.receivedAt)
			}
		}
	case <-ctx.Done():
		t.Fatal("approval frame stayed blocked")
	}
	_ = right.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	var response struct {
		Params struct {
			Decision string `json:"decision"`
		} `json:"params"`
	}
	err := json.NewDecoder(right).Decode(&response)
	if err == nil && response.Params.Decision != "reject" {
		t.Fatalf("late %s reached runtime %s after its deadline", response.Params.Decision, time.Since(runtimeSent)-3*time.Second)
	}
	if grants.Load() != 0 {
		t.Fatalf("abandoned approval reached approver %d times", grants.Load())
	}
}

func TestACPApprovalBacklogCancelsWaitAndReleasesPending(t *testing.T) {
	left, right := net.Pipe()
	c := &acpConn{conn: left, pending: map[int64]chan *acpFrame{1: make(chan *acpFrame, 1)}, incoming: make(chan *acpFrame, 1), done: make(chan struct{}), quit: make(chan struct{})}
	pending := c.pending[1]
	go c.readLoop()
	defer func() { c.Close(); right.Close(); <-c.done }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started, cancelled := make(chan struct{}), make(chan struct{})
	ctx = WithApprover(ctx, func(ctx context.Context, r ApprovalRequest) (ApprovalDecision, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		// Even a stale approve returned by an approver must not be dispatched.
		return ApprovalDecision{Decision: ApprovalApprove, ExpiresAt: r.Deadline}, nil
	})
	turn := &acpTurn{c: c, parent: ctx, alias: "fixture", info: acpSessionInfo{SessionID: "session"}, ch: make(chan ChatEvent, 1)}
	raw := json.RawMessage(`{"type":"approval_request","session_id":"session","request_id":"r1","tool_name":"shell","timeout_secs":30}`)
	turn.handleUpdate(ctx, raw, time.Now())
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("approver did not start")
	}
	c.incoming <- &acpFrame{Method: "session/update"}
	if _, err := right.Write([]byte("{\"method\":\"session/update\",\"params\":{}}\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.done:
	case <-ctx.Done():
		t.Fatal("overflow did not close reader")
	}
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("connection teardown did not cancel approval wait")
	}
	select {
	case _, ok := <-pending:
		if ok {
			t.Fatal("pending request did not fail")
		}
	default:
		t.Fatal("overflow left pending request waiting")
	}
	if n, err := right.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Fatal("stale grant reached runtime")
	}
}

func TestACPBacklogEndsTurnWithStalledChatConsumer(t *testing.T) {
	left, right := net.Pipe()
	c := &acpConn{conn: left, pending: map[int64]chan *acpFrame{}, incoming: make(chan *acpFrame, 1), done: make(chan struct{}), quit: make(chan struct{})}
	go c.readLoop()
	defer func() { c.Close(); right.Close(); <-c.done }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	turn := &acpTurn{c: c, parent: ctx, info: acpSessionInfo{SessionID: "session"}, ch: make(chan ChatEvent)}
	finished := make(chan struct{})
	go func() { turn.loop(ctx, nil); close(finished) }()
	// No one reads turn.ch. Either the turn is blocked emitting the first
	// delta, or it has not started draining incoming yet. Both must tear down.
	frames := []byte("{\"method\":\"session/update\",\"params\":{\"type\":\"agent_message_chunk\",\"text\":\"delta\"}}\n")
	for i := 0; i < 3; i++ {
		if _, err := right.Write(frames); err != nil {
			break
		}
	}
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("stalled chat consumer retained turn after overflow")
	}
	if ctx.Err() != nil {
		t.Fatal("turn waited for generic timeout")
	}
}

func TestACPQueuedApprovalCannotReviveClosedConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		left, right := net.Pipe()
		defer right.Close()
		c := &acpConn{conn: left, pending: map[int64]chan *acpFrame{}, incoming: make(chan *acpFrame, 1), done: make(chan struct{}), quit: make(chan struct{})}
		c.Close()
		var calls atomic.Int32
		ctx := WithApprover(context.Background(), func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
			calls.Add(1)
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		})
		turn := &acpTurn{c: c, parent: ctx, alias: "fixture", info: acpSessionInfo{SessionID: "session"}, ch: make(chan ChatEvent, 1)}
		raw := json.RawMessage(`{"type":"approval_request","session_id":"session","request_id":"r1","tool_name":"shell","timeout_secs":30}`)
		turn.handleUpdate(ctx, raw, time.Now())
		synctest.Wait()
		if calls.Load() != 0 {
			t.Fatal("queued approval reached approver after teardown")
		}
		if n, err := right.Read(make([]byte, 1)); n != 0 || err == nil {
			t.Fatal("closed request dispatched a grant")
		}
	})
}
