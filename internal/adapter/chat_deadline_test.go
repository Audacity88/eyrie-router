package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestProjectChatDeadlineOverridesAdapterDefaults(t *testing.T) {
	ctx, cancel := WithProjectChatTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	want, _ := ctx.Deadline()
	for _, fallback := range []time.Duration{5 * time.Minute, 120 * time.Second, time.Millisecond} {
		turn, stop := chatTurnContext(ctx, fallback)
		got, ok := turn.Deadline()
		if !ok || !got.Equal(want) {
			t.Fatalf("fallback %s shortened exchange: got %s want %s", fallback, got, want)
		}
		// Even an already elapsed adapter default must not end the exchange.
		select {
		case <-turn.Done():
			t.Fatalf("adapter default ended project chat: %v", turn.Err())
		case <-time.After(5 * time.Millisecond):
		}
		stop()
		if ctx.Err() != nil {
			t.Fatal("ending an adapter turn cancelled the exchange")
		}
	}
}

func TestProjectChatDeadlineEndsAdapterTurn(t *testing.T) {
	ctx, cancel := WithProjectChatTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	turn, stop := chatTurnContext(ctx, 5*time.Minute)
	defer stop()
	<-turn.Done()
	if !errors.Is(turn.Err(), context.DeadlineExceeded) || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("turn and exchange must expire together: turn=%v exchange=%v", turn.Err(), ctx.Err())
	}
}

func TestChatTurnContextPreservesOtherCallerLimits(t *testing.T) {
	// A worker's approved deadline is not an interactive project-chat override.
	parent, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	for _, ctx := range []context.Context{context.Background(), parent} {
		start := time.Now()
		turn, stop := chatTurnContext(ctx, 5*time.Minute)
		deadline, ok := turn.Deadline()
		if !ok || deadline.Before(start.Add(5*time.Minute)) || deadline.After(time.Now().Add(5*time.Minute)) {
			t.Fatalf("non-project caller lost its adapter limit: %s", deadline)
		}
		stop()
	}
	short, stopShort := context.WithTimeout(context.Background(), time.Millisecond)
	defer stopShort()
	turn, stop := chatTurnContext(short, 5*time.Minute)
	defer stop()
	<-turn.Done()
	if !errors.Is(turn.Err(), context.DeadlineExceeded) {
		t.Fatal("shorter approved deadline was not respected")
	}
}

func TestChatDispatchReceiptSurvivesCancellation(t *testing.T) {
	ch := make(chan ChatEvent, 1)
	reportChatDispatch(context.Background(), ch)
	if len(ch) != 0 {
		t.Fatal("ordinary chat emitted an internal delivery receipt")
	}
	ctx, cancel := context.WithCancel(WithChatDispatchReceipt(context.Background()))
	cancel()
	reportChatDispatch(ctx, ch)
	if ev := <-ch; ev.Type != "dispatched" {
		t.Fatalf("accepted delivery lost to cancellation: %+v", ev)
	}
}

func TestACPPreDispatchReceiptSurvivesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	turn := &acpTurn{parent: ctx, ch: make(chan ChatEvent, 2)}
	turn.failBeforeDispatch("not sent: %v", ctx.Err())
	if ev := <-turn.ch; ev.Type != "error" || !ev.NotDispatched || !ev.NotDelivered {
		t.Fatalf("cancelled startup lost its delivery receipt: %+v", ev)
	}
}

func TestACPChatDispatchReceiptDistinguishesRejectedPrompt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, delivered := range []bool{false, true} {
		turn := &acpTurn{c: &acpConn{quit: make(chan struct{})}, parent: WithChatDispatchReceipt(context.Background()), ch: make(chan ChatEvent, 4),
			z: &ZeroClawAdapter{name: "fixture"}, sessionKey: "receipt", message: "fixture prompt", info: acpSessionInfo{SessionID: "owned"}}
		if delivered {
			// An unrelated session cannot acknowledge our prompt.
			turn.handleUpdate(turn.parent, json.RawMessage(`{"type":"agent_thought_chunk","session_id":"other"}`), time.Now())
			if len(turn.ch) != 0 {
				t.Fatal("unrelated session consumed the dispatch receipt")
			}
			turn.handleUpdate(turn.parent, json.RawMessage(`{"type":"agent_thought_chunk","session_id":"owned"}`), time.Now())
			if ev := <-turn.ch; ev.Type != "dispatched" {
				t.Fatalf("thinking turn did not acknowledge dispatch: %+v", ev)
			}
			turn.reportDispatch()
			if len(turn.ch) != 0 {
				t.Fatal("dispatch was acknowledged twice")
			}
		}
		turn.promptError(&acpRPCError{Code: acpErrSessionBusy, Message: "fixture refusal"})
		ev := <-turn.ch
		if ev.Type != "error" || ev.NotDispatched == delivered || ev.NotDelivered == delivered {
			t.Fatalf("delivery=%v; rejection receipt=%+v", delivered, ev)
		}
		if strings.Contains(ev.Error, "Message not delivered") == delivered {
			t.Fatalf("delivery=%v; error misstates delivery: %s", delivered, ev.Error)
		}
	}
}
