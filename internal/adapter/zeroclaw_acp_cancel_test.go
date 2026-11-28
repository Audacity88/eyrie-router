package adapter

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// blockingPrompt streams one chunk, then waits for session/cancel and ends
// the turn as cancelled, like the daemon.
func blockingPrompt(d *fakeDaemon) func(fc *fakeConn, sid string, id json.RawMessage) {
	return func(fc *fakeConn, sid string, id json.RawMessage) {
		fc.update(map[string]any{"type": "agent_message_chunk", "session_id": sid, "text": "partial"})
		select {
		case <-d.cancelCh:
			fc.complete(sid, id, "cancelled", "partial")
		case <-time.After(10 * time.Second):
		}
	}
}

func TestZeroClawACPCancel(t *testing.T) {
	for _, via := range []string{"ctx", "Interrupt"} {
		t.Run(via, func(t *testing.T) {
			d := newFakeDaemon(t)
			z := acpTestAdapter(t, d)
			infos := observe(t)
			d.prompt = blockingPrompt(d)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ch, err := z.StreamMessage(ctx, "long task", "proj-cancel")
			if err != nil {
				t.Fatal(err)
			}
			if ev := <-ch; ev.Type != "delta" || ev.Content != "partial" {
				t.Fatalf("first event = %+v", ev)
			}
			if via == "ctx" {
				cancel()
			} else if err := z.Interrupt(context.Background(), "proj-cancel"); err != nil {
				t.Fatalf("Interrupt: %v", err)
			}
			evs := collect(t, ch)
			d.mu.Lock()
			cancels := d.cancels
			d.mu.Unlock()
			if cancels != 1 {
				t.Fatalf("session/cancel calls = %d, want 1", cancels)
			}
			got := infos()
			if len(got) != 1 || got[0].CancelConfirmed == nil || !*got[0].CancelConfirmed {
				t.Fatalf("cancel info = %+v, want confirmed", got)
			}
			if via == "Interrupt" {
				// Caller still listening: it gets the cancel report.
				if len(evs) != 1 || evs[0].Type != "error" || !strings.Contains(evs[0].Error, "confirmed=true") {
					t.Fatalf("events after Interrupt = %+v", evs)
				}
				if z.interruptACP("proj-cancel") {
					t.Fatal("finished turn must leave the in-flight registry")
				}
			}
		})
	}
}

func TestZeroClawACPDaemonErrors(t *testing.T) {
	t.Run("prompt error", func(t *testing.T) {
		d := newFakeDaemon(t)
		z := acpTestAdapter(t, d)
		d.promptFail = &acpRPCError{Code: -32603, Message: "provider exploded"}
		ch, err := z.StreamMessage(context.Background(), "hi", "proj-err")
		if err != nil {
			t.Fatal(err)
		}
		evs := collect(t, ch)
		if len(evs) != 1 || evs[0].Type != "error" || !strings.Contains(evs[0].Error, "provider exploded") {
			t.Fatalf("events = %+v", evs)
		}
	})
	t.Run("failed outcome", func(t *testing.T) {
		d := newFakeDaemon(t)
		z := acpTestAdapter(t, d)
		d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
			fc.complete(sid, id, "failed", "turn cancelled by daemon: thinking_level_unsupported")
		}
		evs := collect(t, mustStream(t, z, "proj-fail"))
		if len(evs) != 1 || evs[0].Type != "error" || !strings.Contains(evs[0].Error, "thinking_level_unsupported") {
			t.Fatalf("events = %+v", evs)
		}
	})
	t.Run("killed session falls through to next generation", func(t *testing.T) {
		d := newFakeDaemon(t)
		z := acpTestAdapter(t, d)
		infos := observe(t)
		d.killed[acpSessionID("proj-k", "fable", 0)] = true
		evs := collect(t, mustStream(t, z, "proj-k"))
		if evs[len(evs)-1].Type != "done" {
			t.Fatalf("events = %+v", evs)
		}
		if got := infos(); len(got) != 1 || got[0].SessionID != acpSessionID("proj-k", "fable", 1) || got[0].Generation != 1 {
			t.Fatalf("info = %+v, want generation 1 id", got)
		}
	})
}

func TestZeroClawACPBusySession(t *testing.T) {
	t.Run("state running -> error, no prompt", func(t *testing.T) {
		d := newFakeDaemon(t)
		z := acpTestAdapter(t, d)
		d.running[acpSessionID("proj-busy", "fable", 0)] = true
		evs := collect(t, mustStream(t, z, "proj-busy"))
		if len(evs) != 1 || evs[0].Type != "error" || !strings.Contains(evs[0].Error, "session busy") {
			t.Fatalf("events = %+v", evs)
		}
		if d.sawMethod("session/prompt") {
			t.Fatal("a busy session must not receive session/prompt")
		}
	})
	t.Run("prompt SESSION_BUSY -> error", func(t *testing.T) {
		d := newFakeDaemon(t)
		z := acpTestAdapter(t, d)
		d.promptFail = &acpRPCError{Code: acpErrSessionBusy, Message: "Session busy: timeout"}
		evs := collect(t, mustStream(t, z, "proj-busy2"))
		if len(evs) != 1 || evs[0].Type != "error" || !strings.Contains(evs[0].Error, "session busy") {
			t.Fatalf("events = %+v", evs)
		}
	})
}

func mustStream(t *testing.T, z *ZeroClawAdapter, key string) <-chan ChatEvent {
	t.Helper()
	ch, err := z.StreamMessage(context.Background(), "hi", key)
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

// Codex #552 item 2: a second send for the same agent/session while a turn
// is running is refused, and the running turn stays interruptible.
func TestZeroClawACPOverlappingSendKeepsInterrupt(t *testing.T) {
	d := newFakeDaemon(t)
	z := acpTestAdapter(t, d)
	d.prompt = blockingPrompt(d)
	const key = "proj-overlap"

	ch, err := z.StreamMessage(context.Background(), "long task", key)
	if err != nil {
		t.Fatal(err)
	}
	if ev := <-ch; ev.Type != "delta" || ev.Content != "partial" {
		t.Fatalf("first event = %+v", ev)
	}
	// The daemon now reports the session running, as it would.
	d.mu.Lock()
	d.running[acpSessionID(key, "fable", 0)] = true
	d.mu.Unlock()

	ch2, sendErr := z.StreamMessage(context.Background(), "second", key)
	if sendErr == nil {
		// Let the accepted send finish (it fails busy at the daemon) so
		// the check below sees what its cleanup left behind.
		evs := collect(t, ch2)
		t.Errorf("overlapping send was accepted; events = %+v", evs)
	} else if !strings.Contains(sendErr.Error(), "session busy") {
		t.Errorf("overlapping send error = %v, want session busy", sendErr)
	}

	// Interrupt falls back to the gateway abort (unreachable here) when
	// the ACP entry is gone, so its error is not the signal; the daemon's
	// session/cancel count is.
	_ = z.Interrupt(context.Background(), key)
	if !z.interruptedACPForTest(t, d) {
		t.Fatal("running turn was not cancelled through Interrupt: its in-flight entry was lost")
	}
	evs := collect(t, ch)
	if len(evs) != 1 || evs[0].Type != "error" || !strings.Contains(evs[0].Error, "confirmed=true") {
		t.Fatalf("events after Interrupt = %+v", evs)
	}
	if z.interruptACP(key) {
		t.Fatal("finished turn must leave the in-flight registry")
	}
	// The slot is free again: a later send runs.
	d.mu.Lock()
	d.running[acpSessionID(key, "fable", 0)] = false
	d.prompt = nil
	d.mu.Unlock()
	if evs := collect(t, mustStream(t, z, key)); evs[len(evs)-1].Type != "done" {
		t.Fatalf("send after the turn ended: events = %+v", evs)
	}
}

// interruptedACPForTest reports whether the fake daemon saw exactly one
// session/cancel.
func (z *ZeroClawAdapter) interruptedACPForTest(t *testing.T, d *fakeDaemon) bool {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		d.mu.Lock()
		n := d.cancels
		d.mu.Unlock()
		if n == 1 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
