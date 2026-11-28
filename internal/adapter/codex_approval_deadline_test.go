package adapter

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

type approvalCountingWriter struct{ writes atomic.Int32 }

func (w *approvalCountingWriter) Write(p []byte) (int, error) { w.writes.Add(1); return len(p), nil }
func (*approvalCountingWriter) Close() error                  { return nil }

func TestCodexApprovalWriteDeadline(t *testing.T) {
	w := &approvalCountingWriter{}
	c := newCodexRPCClient(w, strings.NewReader(""))
	defer c.stopOnce.Do(func() { close(c.stop) })
	c.startWriter()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Queue directly to force the writer to observe a grant which ended while
	// it was waiting. send's select may also encounter this ordering.
	queued := codexWrite{ctx: ctx, data: []byte(`{"result":{"decision":"accept"}}`), done: make(chan error, 1)}
	c.writes <- queued
	if err := <-queued.done; err != context.Canceled {
		t.Fatalf("late grant=%v", err)
	}
	if w.writes.Load() != 0 {
		t.Fatal("late grant reached runtime")
	}
	// The writer remains usable for an ordinary denial.
	if err := c.respond([]byte(`"request"`), map[string]string{"decision": "decline"}); err != nil {
		t.Fatal(err)
	}
	if w.writes.Load() != 1 {
		t.Fatal("denial not written")
	}
}

func TestCodexApprovalExpiryEndsTurnAfterConsumption(t *testing.T) {
	for _, path := range []string{"waiting for writer", "write started", "stalled consumer", "synchronous response"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, err := approvals.Open(filepath.Join(t.TempDir(), "approvals", "db"), approvals.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				inR, inW := io.Pipe() // The runtime never reads stdin.
				defer inR.Close()
				defer inW.Close()
				client := newCodexRPCClient(inW, strings.NewReader(""))
				defer client.shutdown()
				if path != "write started" {
					go func() { _ = client.notify("fixture/block-writer", nil) }()
					synctest.Wait()
				}
				var consumedID string
				ctx := WithApprover(context.Background(), func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					binding := approvals.Binding{Actor: req.Agent, Target: req.Target, Action: req.Method, PayloadHash: approvals.HashPayload(req.Payload)}
					r, err := store.CreateNativeUntil(ctx, binding, "fixture approval", time.Minute, time.Now().Add(time.Second), req.Options)
					if err != nil {
						t.Error(err)
						return ApprovalDecision{}, err
					}
					if _, err := store.DecideNative(ctx, r.ID, ApprovalApprove, "fixture", approvals.ViaLocalUI); err != nil {
						t.Error(err)
						return ApprovalDecision{}, err
					}
					r, err = store.Consume(ctx, r.ID, binding)
					if err != nil {
						t.Error(err)
						return ApprovalDecision{}, err
					}
					consumedID = r.ID
					return ApprovalDecision{Decision: r.NativeDecision, ExpiresAt: r.ExpiresAt}, nil
				})
				run := &codexRun{agentName: "fixture", done: make(chan struct{})}
				var reaped, released atomic.Bool
				events := make(chan ChatEvent, 2)
				if path == "stalled consumer" {
					events <- ChatEvent{Type: "fixture"}
					events <- ChatEvent{Type: "fixture"}
				}
				go runCodexStream(ctx, &lockedBuffer{}, client, run, events,
					func() { _ = inW.Close(); reaped.Store(true) },
					func() { released.Store(true); close(run.done) }, time.Second)
				client.incoming <- codexRPCMessage{ID: json.RawMessage(`"approval"`), Method: codexMethodCommandApproval, Params: json.RawMessage(`{"itemId":"item","command":"fixture"}`)}
				synctest.Wait()
				if consumedID == "" {
					t.Fatal("grant not consumed before dispatch")
				}
				r, err := store.Get(context.Background(), consumedID)
				if err != nil || r.State != approvals.Consumed {
					t.Fatalf("record=%+v err=%v", r, err)
				}
				switch path {
				case "stalled consumer":
					client.incoming <- codexRPCMessage{Method: "item/agentMessage/delta", Params: json.RawMessage(`{"delta":"fixture"}`)}
				case "synchronous response":
					client.incoming <- codexRPCMessage{ID: json.RawMessage(`"other-request"`), Method: "item/tool/requestUserInput", Params: json.RawMessage(`{}`)}
				}
				synctest.Wait()
				time.Sleep(time.Second)
				synctest.Wait()
				// Check teardown before draining even one event: terminal
				// delivery must not keep the consumed grant's runtime alive.
				if !reaped.Load() || !released.Load() {
					t.Fatal("turn not reaped and released before terminal event")
				}
				var terminal ChatEvent
				for event := range events {
					terminal = event
				}
				if terminal.Type != "error" || !strings.Contains(terminal.Error, "approval response delivery failed") {
					t.Fatalf("terminal=%+v", terminal)
				}
				run.mu.Lock()
				state := run.approvalState
				run.mu.Unlock()
				if state != "denied" {
					t.Fatalf("approval state=%s", state)
				}
				if n, _ := inR.Read(make([]byte, 1)); n != 0 {
					t.Fatal("uncertain grant replayed after teardown")
				}
			})
		})
	}
}

func TestCodexApprovalAutomaticDenialDeliveryFailureEndsTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inR, inW := io.Pipe()
		defer inR.Close()
		_ = inW.Close()
		client := newCodexRPCClient(inW, strings.NewReader(""))
		defer client.shutdown()
		var reaped atomic.Bool
		events := make(chan ChatEvent, 4)
		go runCodexStream(context.Background(), &lockedBuffer{}, client, nil, events,
			func() { reaped.Store(true) }, func() {}, time.Second)
		client.incoming <- codexRPCMessage{ID: json.RawMessage(`"approval"`), Method: codexMethodCommandApproval, Params: json.RawMessage(`{"itemId":"item","command":"fixture"}`)}
		synctest.Wait()
		var terminal ChatEvent
		for event := range events {
			terminal = event
		}
		if terminal.Type != "error" || !strings.Contains(terminal.Error, "server request response delivery failed") || !reaped.Load() {
			t.Fatalf("denial left the runtime waiting: terminal=%+v reaped=%v", terminal, reaped.Load())
		}
	})
}

func TestCodexPendingApprovalCancellationReapsAndReleases(t *testing.T) {
	for _, via := range []string{"context", "kill"} {
		t.Run(via, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &approvalCountingWriter{}
				client := newCodexRPCClient(w, strings.NewReader(""))
				defer client.shutdown()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				started, ended := make(chan struct{}), make(chan struct{})
				ctx = WithApprover(ctx, func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					close(started)
					<-ctx.Done()
					defer close(ended)
					return ApprovalDecision{Decision: ApprovalApprove, ExpiresAt: time.Now().Add(time.Minute)}, nil
				})
				run := &codexRun{agentName: "fixture", done: make(chan struct{})}
				var reaped, released atomic.Bool
				events := make(chan ChatEvent, 1)
				go runCodexStream(ctx, &lockedBuffer{}, client, run, events,
					func() { reaped.Store(true) },
					func() { released.Store(true); close(run.done) }, time.Second)
				client.incoming <- codexRPCMessage{ID: json.RawMessage(`"approval"`), Method: codexMethodCommandApproval, Params: json.RawMessage(`{"itemId":"item","command":"fixture"}`)}
				<-started
				synctest.Wait()
				if via == "context" {
					cancel()
				} else {
					run.kill()
				}
				<-run.done
				<-ended
				synctest.Wait()
				if !reaped.Load() || !released.Load() {
					t.Fatal("pending approval retained the cancelled turn or slot")
				}
				if w.writes.Load() != 0 {
					t.Fatal("cancelled approval dispatched a stale grant or denial")
				}
				run.mu.Lock()
				state := run.approvalState
				run.mu.Unlock()
				if state != "denied" {
					t.Fatalf("cancelled approval state = %q", state)
				}
				event, ok := <-events
				// A cancelled caller may already be gone. A force-kill still
				// delivers its terminal notice to this listening consumer.
				if ok && event.Type != "error" || via == "kill" && !ok {
					t.Fatalf("cancelled terminal = %+v, delivered=%t", event, ok)
				}
			})
		})
	}
}
