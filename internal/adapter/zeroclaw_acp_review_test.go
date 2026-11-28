package adapter

// Tests for the 2026-10-06 spike review fixes (S5-S8, N9, N12). The review:
// eyrie-dot/reviews/spike-review-20261006.md in fable's workspace.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// S5: a running session is refused before session/new, which would make
// Eyrie the owner and take the approval back-channel from ZeroCode.
func TestZeroClawACPBusyCheckBeforeSessionNew(t *testing.T) {
	t.Run("running session gets no session/new", func(t *testing.T) {
		d := newFakeDaemon(t)
		z := acpTestAdapter(t, d)
		sid := acpSessionID("proj-s5", "fable", 0)
		d.running[sid] = true
		evs := collect(t, mustStream(t, z, "proj-s5"))
		if len(evs) != 1 || evs[0].Type != "error" || !evs[0].NotDispatched || !strings.Contains(evs[0].Error, "session busy") {
			t.Fatalf("events = %+v", evs)
		}
		if got := d.callsTo("session/new"); len(got) != 0 {
			t.Fatalf("session/new sent for %v; a running session must not be attached to", got)
		}
		if got := d.callsTo("session/state"); len(got) != 1 || got[0] != sid {
			t.Fatalf("session/state calls = %v, want one for %s", got, sid)
		}
	})
	t.Run("killed gen0, running gen1: gen1 not attached", func(t *testing.T) {
		d := newFakeDaemon(t)
		z := acpTestAdapter(t, d)
		gen0, gen1 := acpSessionID("proj-s5k", "fable", 0), acpSessionID("proj-s5k", "fable", 1)
		d.killed[gen0] = true
		d.running[gen1] = true
		evs := collect(t, mustStream(t, z, "proj-s5k"))
		if len(evs) != 1 || evs[0].Type != "error" || !strings.Contains(evs[0].Error, gen1) {
			t.Fatalf("events = %+v", evs)
		}
		if got := d.callsTo("session/new"); len(got) != 1 || got[0] != gen0 {
			t.Fatalf("session/new calls = %v, want only the refused gen0 %s", got, gen0)
		}
		if got := strings.Join(d.callsTo("session/state"), ","); got != gen0+","+gen1 {
			t.Fatalf("session/state calls = %s, want gen0 then gen1", got)
		}
	})
	t.Run("idle: state before new", func(t *testing.T) {
		d := newFakeDaemon(t)
		z := acpTestAdapter(t, d)
		evs := collect(t, mustStream(t, z, "proj-s5i"))
		if evs[len(evs)-1].Type != "done" {
			t.Fatalf("events = %+v", evs)
		}
		d.mu.Lock()
		got := strings.Join(d.methods, ",")
		d.mu.Unlock()
		if got != "initialize,session/state,session/new,session/list-acp,session/prompt" {
			t.Fatalf("methods = %s", got)
		}
	})
}

// S6: once ACP has worked for an adapter, a failed probe is an error and
// never a silent move to the gateway session (different history). Before
// that, auto mode falls back to ws only when there is no socket file.
func TestZeroClawACPNoSilentSessionSwitch(t *testing.T) {
	old := acpProbeTimeout
	acpProbeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { acpProbeTimeout = old })

	var gatewayHits atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gatewayHits.Add(1)
		http.Error(w, "no ws here", http.StatusTeapot)
	}))
	t.Cleanup(gateway.Close)
	missing := filepath.Join(t.TempDir(), "nope.sock")

	// expectNoFallback asserts that a turn fails with want and never
	// reaches the gateway.
	expectNoFallback := func(t *testing.T, z *ZeroClawAdapter, want string) {
		t.Helper()
		before := gatewayHits.Load()
		ch, err := z.StreamMessage(context.Background(), "hi", "proj-s6")
		if ch != nil {
			collect(t, ch)
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want containing %q", err, want)
		}
		if n := gatewayHits.Load() - before; n != 0 {
			t.Fatalf("gateway got %d requests; a failed probe must not fall back to ws", n)
		}
	}

	t.Run("never worked, no socket file -> ws", func(t *testing.T) {
		z := acpTestAdapter(t, nil)
		z.baseURL = gateway.URL
		t.Setenv(envZCSocket, missing)
		c, err := z.selectTransport(context.Background())
		if err != nil || c.Transport != zcTransportWS {
			t.Fatalf("choice = %+v err = %v, want ws", c, err)
		}
	})
	t.Run("never worked, socket exists but silent -> error", func(t *testing.T) {
		z := acpTestAdapter(t, nil)
		z.baseURL = gateway.URL
		t.Setenv(envZCSocket, silentSocket(t))
		expectNoFallback(t, z, "exists but did not answer")
	})
	for _, probe := range []string{"socket gone", "socket silent"} {
		t.Run("after an ACP success, "+probe+" -> error", func(t *testing.T) {
			d := newFakeDaemon(t)
			z := acpTestAdapter(t, d)
			z.baseURL = gateway.URL
			if evs := collect(t, mustStream(t, z, "proj-s6")); evs[len(evs)-1].Type != "done" {
				t.Fatalf("first turn = %+v", evs)
			}
			if probe == "socket gone" {
				t.Setenv(envZCSocket, missing)
			} else {
				t.Setenv(envZCSocket, silentSocket(t))
			}
			expectNoFallback(t, z, "not falling back to the gateway session")
			// discovery.NewAgent makes a new adapter value per request;
			// the rule has to hold for it too.
			z2 := NewZeroClawAdapter(z.id, z.name, gateway.URL, "", z.configPath)
			expectNoFallback(t, z2, "not falling back to the gateway session")

			t.Setenv(envZCTransport, "ws")
			if c, err := z2.selectTransport(context.Background()); err != nil || c.Transport != zcTransportWS {
				t.Fatalf("forced ws after ACP success: choice = %+v err = %v", c, err)
			}
		})
	}
}

// S7 (adapter half): SessionFresh reports a session that started empty
// (count 0) or on a new generation, and a rotation shows up as an info
// event.
func TestZeroClawACPSessionFresh(t *testing.T) {
	d := newFakeDaemon(t)
	z := acpTestAdapter(t, d)
	var _ SessionFreshness = z
	const key = "proj-s7"
	gen0, gen1 := acpSessionID(key, "fable", 0), acpSessionID(key, "fable", 1)

	turn := func() []ChatEvent {
		t.Helper()
		evs := collect(t, mustStream(t, z, key))
		if evs[len(evs)-1].Type != "done" {
			t.Fatalf("events = %+v", evs)
		}
		return evs
	}
	infos := func(evs []ChatEvent) []ChatEvent {
		var out []ChatEvent
		for _, ev := range evs {
			if ev.Type == "info" {
				out = append(out, ev)
			}
		}
		return out
	}

	if z.SessionFresh(key) {
		t.Fatal("before any turn: want not fresh")
	}
	// First turn: new session, message_count 0.
	if evs := turn(); !z.SessionFresh(key) || len(infos(evs)) != 0 {
		t.Fatalf("first turn: fresh=%v infos=%+v, want fresh and no rotation notice at generation 0", z.SessionFresh(key), infos(evs))
	}
	// Normal second turn: same generation, history present.
	turn()
	if z.SessionFresh(key) {
		t.Fatal("normal second turn: want not fresh")
	}
	// Generation bump: gen0 killed in ZeroCode, gen1 already has history,
	// so only the generation rule makes it fresh.
	d.mu.Lock()
	d.killed[gen0] = true
	d.counts[gen1] = 5
	d.mu.Unlock()
	evs := turn()
	if !z.SessionFresh(key) {
		t.Fatal("after a generation bump: want fresh")
	}
	if n := infos(evs); len(n) != 1 || !strings.Contains(n[0].Content, "generation 1") || !strings.Contains(n[0].Content, gen1) {
		t.Fatalf("rotation notice = %+v, want one info event naming generation 1", n)
	}
	// A new adapter value (discovery.NewAgent) sees the same record.
	if !NewZeroClawAdapter(z.id, z.name, z.baseURL, "", z.configPath).SessionFresh(key) {
		t.Fatal("record must be per adapter id, not per adapter value")
	}
	turn()
	if z.SessionFresh(key) {
		t.Fatal("normal turn on gen1: want not fresh")
	}
	// The ws path reports false.
	d.mu.Lock()
	d.killed[gen1] = true
	d.mu.Unlock()
	turn() // gen2, count 0: fresh
	if !z.SessionFresh(key) {
		t.Fatal("gen2 opened empty: want fresh")
	}
	t.Setenv(envZCTransport, "ws")
	if _, err := z.StreamMessage(context.Background(), "hi", key); err == nil {
		t.Fatal("ws to 127.0.0.1:1 should fail to connect")
	}
	if z.SessionFresh(key) {
		t.Fatal("after a ws turn: want not fresh")
	}
}

// N9: a turn that ran and was cancelled (or failed) still reports the
// daemon's usage, on its error event; absent usage stays unset.
func TestZeroClawACPCancelledTurnUsage(t *testing.T) {
	usage := map[string]any{"input_tokens": 500, "output_tokens": 7, "cost_usd": 0.004}
	endOnCancel := func(d *fakeDaemon, u map[string]any) func(fc *fakeConn, sid string, id json.RawMessage) {
		return func(fc *fakeConn, sid string, id json.RawMessage) {
			fc.update(map[string]any{"type": "agent_message_chunk", "session_id": sid, "text": "partial"})
			select {
			case <-d.cancelCh:
				tc := map[string]any{"type": "turn_complete", "session_id": sid, "outcome": "cancelled",
					"content": "partial", "message_count": 2}
				if u != nil {
					tc["usage"] = u
				}
				fc.update(tc)
				fc.result(id, map[string]any{})
			case <-time.After(10 * time.Second):
			}
		}
	}
	interrupted := func(t *testing.T, u map[string]any) ChatEvent {
		t.Helper()
		d := newFakeDaemon(t)
		z := acpTestAdapter(t, d)
		d.prompt = endOnCancel(d, u)
		ch := mustStream(t, z, "proj-n9")
		if ev := <-ch; ev.Type != "delta" {
			t.Fatalf("first event = %+v", ev)
		}
		if err := z.Interrupt(context.Background(), "proj-n9"); err != nil {
			t.Fatal(err)
		}
		evs := collect(t, ch)
		if len(evs) != 1 || evs[0].Type != "error" || !strings.Contains(evs[0].Error, "turn cancelled") {
			t.Fatalf("events = %+v", evs)
		}
		return evs[0]
	}

	t.Run("cancelled by Eyrie, usage reported", func(t *testing.T) {
		ev := interrupted(t, usage)
		if ev.InputTokens != 500 || ev.OutputTokens != 7 || ev.CostUSD != 0.004 {
			t.Fatalf("error event = %+v, want the cancelled turn's usage", ev)
		}
	})
	t.Run("cancelled by Eyrie, no usage", func(t *testing.T) {
		ev := interrupted(t, nil)
		if ev.InputTokens != 0 || ev.OutputTokens != 0 || ev.CostUSD != 0 {
			t.Fatalf("error event = %+v, missing usage must stay unset", ev)
		}
	})
	t.Run("failed turn, usage reported", func(t *testing.T) {
		d := newFakeDaemon(t)
		z := acpTestAdapter(t, d)
		d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
			fc.update(map[string]any{"type": "turn_complete", "session_id": sid, "outcome": "failed",
				"content": "provider error", "message_count": 2, "usage": usage})
			fc.result(id, map[string]any{})
		}
		evs := collect(t, mustStream(t, z, "proj-n9f"))
		if len(evs) != 1 || evs[0].Type != "error" || evs[0].CostUSD != 0.004 || evs[0].InputTokens != 500 {
			t.Fatalf("events = %+v, want one error event with usage", evs)
		}
	})
}

// N12: an empty session key is refused on the ACP path instead of mapping
// every key-less caller onto one shared "default" session.
func TestZeroClawACPEmptySessionKeyRefused(t *testing.T) {
	d := newFakeDaemon(t)
	z := acpTestAdapter(t, d)
	ch, err := z.StreamMessage(context.Background(), "hi", "")
	if ch != nil {
		t.Fatalf("got a stream for an empty key: %+v", collect(t, ch))
	}
	if err == nil || !strings.Contains(err.Error(), "session key is required") {
		t.Fatalf("err = %v, want session key is required", err)
	}
	for _, m := range []string{"session/state", "session/new", "session/prompt"} {
		if d.sawMethod(m) {
			t.Fatalf("%s sent for an empty key", m)
		}
	}
	if z.interruptACP("") {
		t.Fatal("interruptACP(\"\") must not match any turn")
	}
}

// S8: ResetSession deletes the current ACP session (and still DELETEs the
// gateway session); the next turn opens the same id empty. Generations
// killed in ZeroCode keep their tombstones, and no generation is used up.
func TestZeroClawACPResetDeletesSession(t *testing.T) {
	var mu sync.Mutex
	var gatewayDeletes []string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			gatewayDeletes = append(gatewayDeletes, r.URL.Path)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(gateway.Close)
	lastGatewayDelete := func() string {
		mu.Lock()
		defer mu.Unlock()
		if len(gatewayDeletes) == 0 {
			return ""
		}
		return gatewayDeletes[len(gatewayDeletes)-1]
	}

	setup := func(t *testing.T) (*fakeDaemon, *ZeroClawAdapter, func() []acpSessionInfo) {
		d := newFakeDaemon(t)
		z := acpTestAdapter(t, d)
		z.baseURL = gateway.URL
		return d, z, observe(t)
	}
	turn := func(t *testing.T, z *ZeroClawAdapter, key string) []ChatEvent {
		t.Helper()
		evs := collect(t, mustStream(t, z, key))
		if evs[len(evs)-1].Type != "done" {
			t.Fatalf("events = %+v", evs)
		}
		return evs
	}

	t.Run("gen0: deleted, next turn same id empty", func(t *testing.T) {
		d, z, infos := setup(t)
		const key = "proj-s8"
		gen0 := acpSessionID(key, "fable", 0)
		turn(t, z, key)
		turn(t, z, key)
		if z.SessionFresh(key) {
			t.Fatal("second turn should not be fresh")
		}
		if err := z.ResetSession(context.Background(), key); err != nil {
			t.Fatalf("ResetSession: %v", err)
		}
		if got := d.callsTo("session/delete"); len(got) != 1 || got[0] != gen0 {
			t.Fatalf("session/delete calls = %v, want [%s]", got, gen0)
		}
		if d.sawMethod("session/kill") {
			t.Fatal("reset must not kill (that would use up a generation)")
		}
		if got := lastGatewayDelete(); got != "/api/sessions/"+key {
			t.Fatalf("gateway DELETE = %q, want /api/sessions/%s", got, key)
		}
		evs := turn(t, z, key)
		got := infos()
		last := got[len(got)-1]
		if last.SessionID != gen0 || last.Generation != 0 || last.MessageCountNew != 0 {
			t.Fatalf("after reset: %+v, want gen0 id reopened empty", last)
		}
		if !z.SessionFresh(key) {
			t.Fatal("after reset: want fresh")
		}
		for _, ev := range evs {
			if ev.Type == "info" {
				t.Fatalf("a reset reuses the id; no rotation notice expected, got %+v", ev)
			}
		}
	})

	t.Run("gen0 killed in ZeroCode: gen1 deleted, tombstone kept", func(t *testing.T) {
		d, z, infos := setup(t)
		const key = "proj-s8k"
		gen0, gen1 := acpSessionID(key, "fable", 0), acpSessionID(key, "fable", 1)
		d.killed[gen0] = true
		turn(t, z, key)
		turn(t, z, key)
		if err := z.ResetSession(context.Background(), key); err != nil {
			t.Fatalf("ResetSession: %v", err)
		}
		if got := d.callsTo("session/delete"); len(got) != 1 || got[0] != gen1 {
			t.Fatalf("session/delete calls = %v, want only the current gen1 %s", got, gen1)
		}
		d.mu.Lock()
		kept := d.killed[gen0]
		d.mu.Unlock()
		if !kept {
			t.Fatal("gen0's kill tombstone must survive a reset")
		}
		turn(t, z, key)
		got := infos()
		if last := got[len(got)-1]; last.SessionID != gen1 || last.MessageCountNew != 0 {
			t.Fatalf("after reset: %+v, want gen1 reopened empty (no generation used up)", last)
		}
		if !z.SessionFresh(key) {
			t.Fatal("after reset: want fresh")
		}
	})

	t.Run("no ACP session yet: no delete, gateway still deleted", func(t *testing.T) {
		d, z, _ := setup(t)
		if err := z.ResetSession(context.Background(), "proj-s8n"); err != nil {
			t.Fatalf("ResetSession: %v", err)
		}
		if d.sawMethod("session/delete") || !d.sawMethod("session/list-acp") {
			t.Fatalf("methods = %v, want list-acp and no delete", d.methods)
		}
		if got := lastGatewayDelete(); got != "/api/sessions/proj-s8n" {
			t.Fatalf("gateway DELETE = %q", got)
		}
	})

	t.Run("ws forced: gateway only", func(t *testing.T) {
		d, z, _ := setup(t)
		t.Setenv(envZCTransport, "ws")
		if err := z.ResetSession(context.Background(), "proj-s8w"); err != nil {
			t.Fatalf("ResetSession: %v", err)
		}
		if d.sawMethod("initialize") {
			t.Fatal("forced ws: reset must not touch the daemon socket")
		}
		if got := lastGatewayDelete(); got != "/api/sessions/proj-s8w" {
			t.Fatalf("gateway DELETE = %q", got)
		}
	})
}

// Codex #552 item 4 / #595 (adapter half): the turn sends Full or Delta
// depending on the session it actually opens, including a session deleted
// and created again under the same id that has history from ZeroCode, and
// a reset that lands between the caller building the texts and the open.
func TestZeroClawACPContextChosenOnOpen(t *testing.T) {
	d := newFakeDaemon(t)
	z := acpTestAdapter(t, d)
	var _ ContextStreamer = z
	const key = "proj-ctx"
	gen0, gen1 := acpSessionID(key, "fable", 0), acpSessionID(key, "fable", 1)
	m := ContextMessage{Delta: "DELTA", Full: "FULL", Fallback: "LEGACY"}

	send := func(step, want string) {
		t.Helper()
		ch, err := z.StreamMessageContext(context.Background(), m, key)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if evs := collect(t, ch); evs[len(evs)-1].Type != "done" {
			t.Fatalf("%s: events = %+v", step, evs)
		}
		d.mu.Lock()
		got := d.prompts[len(d.prompts)-1]
		// The turn adds history, as the daemon would.
		for _, id := range []string{gen0, gen1} {
			if d.live[id] {
				d.counts[id] += 2
			}
		}
		d.mu.Unlock()
		if got != want {
			t.Fatalf("%s: sent %q, want %q", step, got, want)
		}
	}
	recreateWithHistory := func(sid string) {
		// ZeroCode deletes the session and starts it again under the same
		// id, then runs a turn in it.
		d.mu.Lock()
		delete(d.stored, sid)
		delete(d.live, sid)
		delete(d.created, sid)
		d.nCreated++
		d.stored[sid] = true
		d.created[sid] = fmt.Sprintf("2026-10-09T01:00:%02dZ", d.nCreated)
		d.counts[sid] = 3
		d.mu.Unlock()
	}

	send("new session", "FULL")
	send("same session", "DELTA")
	recreateWithHistory(gen0)
	send("recreated under the same id with ZeroCode history", "FULL")
	send("same incarnation again", "DELTA")

	// Codex #615 item 1: the full-context prompt for a recreated session
	// is rejected; the retry on the same incarnation must still be full.
	recreateWithHistory(gen0)
	d.mu.Lock()
	d.promptFail = &acpRPCError{Code: -32603, Message: "rejected"}
	d.mu.Unlock()
	ch, err := z.StreamMessageContext(context.Background(), m, key)
	if err != nil {
		t.Fatal(err)
	}
	if evs := collect(t, ch); evs[len(evs)-1].Type != "error" {
		t.Fatalf("rejected prompt: events = %+v", evs)
	}
	d.mu.Lock()
	d.promptFail = nil
	d.mu.Unlock()
	send("retry after a rejected full prompt", "FULL")
	send("after the full context was delivered", "DELTA")

	// Reset between building the texts and the open: the choice follows
	// the session the turn opens.
	d.mu.Lock()
	d.beforeNew = func(sid string) {
		d.mu.Lock()
		d.beforeNew = nil
		d.mu.Unlock()
		recreateWithHistory(sid)
	}
	d.mu.Unlock()
	send("replaced between build and open", "FULL")

	// Kill: the next generation already has someone else's history.
	d.mu.Lock()
	d.killed[gen0] = true
	d.counts[gen1] = 4
	d.mu.Unlock()
	send("gen0 killed, gen1 opened", "FULL")
	send("gen1 again", "DELTA")

	// The incarnation can't be read: send the full context.
	d.mu.Lock()
	d.listFail = true
	d.mu.Unlock()
	send("created_at unknown", "FULL")
	send("created_at still unknown", "FULL")

	// Plain StreamMessage is unchanged.
	d.mu.Lock()
	d.listFail = false
	d.mu.Unlock()
	if evs := collect(t, mustStream(t, z, key)); evs[len(evs)-1].Type != "done" {
		t.Fatalf("plain send: %+v", evs)
	}
	d.mu.Lock()
	last := d.prompts[len(d.prompts)-1]
	d.mu.Unlock()
	if last != "hi" {
		t.Fatalf("plain send prompt = %q", last)
	}
}

// Codex #615 item 2: Stop (or the deadline) during the incarnation lookup
// aborts the turn before session/prompt.
func TestZeroClawACPCancelDuringLookupSendsNothing(t *testing.T) {
	d := newFakeDaemon(t)
	z := acpTestAdapter(t, d)
	const key = "proj-ctx-cancel"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.mu.Lock()
	d.beforeList = func() { cancel(); time.Sleep(20 * time.Millisecond) }
	d.mu.Unlock()
	ch, err := z.StreamMessageContext(ctx, ContextMessage{Delta: "D", Full: "F"}, key)
	if err != nil {
		t.Fatal(err)
	}
	evs := collect(t, ch)
	if len(evs) != 1 || evs[0].Type != "error" || !evs[0].NotDispatched {
		t.Fatalf("cancelled startup lost its not-dispatched receipt: %+v", evs)
	}
	if d.sawMethod("session/prompt") {
		t.Fatal("a cancelled turn sent session/prompt")
	}
	if !d.sawMethod("session/list-acp") {
		t.Fatal("test did not reach the lookup")
	}
}

func TestZeroClawACPChatDispatchReceipt(t *testing.T) {
	d := newFakeDaemon(t)
	z := acpTestAdapter(t, d)
	ch, err := z.StreamMessage(WithChatDispatchReceipt(context.Background()), "fixture prompt", "receipt")
	if err != nil {
		t.Fatal(err)
	}
	evs := collect(t, ch)
	if len(evs) < 2 || evs[0].Type != "dispatched" || evs[len(evs)-1].Type != "done" || !d.sawMethod("session/prompt") {
		t.Fatalf("prompt delivery receipt missing or out of order: %+v", evs)
	}
}
