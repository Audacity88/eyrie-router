package adapter

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestZeroClawACPTransportSelection(t *testing.T) {
	d := newFakeDaemon(t)
	missing := filepath.Join(t.TempDir(), "nope.sock")

	cases := []struct {
		name      string
		baseURL   string
		socket    string
		forced    string
		want      string
		wantErr   string
		reasonHas string
	}{
		{"socket up -> acp", "http://127.0.0.1:1", d.sock, "", zcTransportACP, "", "answered initialize"},
		{"socket missing -> ws", "http://127.0.0.1:1", missing, "", zcTransportWS, "", "socket not found"},
		{"remote daemon -> ws", "http://10.255.1.2:42617", d.sock, "", zcTransportWS, "", "not local"},
		{"forced ws with socket up", "http://127.0.0.1:1", d.sock, "ws", zcTransportWS, "", "=ws"},
		{"forced acp with socket up", "http://10.255.1.2:42617", d.sock, "acp", zcTransportACP, "", "=acp"},
		{"forced acp with socket missing -> error", "http://127.0.0.1:1", missing, "acp", "", "unavailable", ""},
		{"invalid forced value -> error", "http://127.0.0.1:1", d.sock, "grpc", "", "want acp or ws", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			z := acpTestAdapter(t, nil)
			z.baseURL = tc.baseURL
			t.Setenv(envZCSocket, tc.socket)
			t.Setenv(envZCTransport, tc.forced)
			c, err := z.selectTransport(context.Background())
			if c.conn != nil {
				defer c.conn.Close()
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if c.Transport != tc.want || !strings.Contains(c.Reason, tc.reasonHas) {
				t.Fatalf("choice = %s (%s), want %s with reason containing %q", c.Transport, c.Reason, tc.want, tc.reasonHas)
			}
			if (c.Transport == zcTransportACP) != (c.conn != nil) {
				t.Fatalf("acp choice must carry an initialized conn; got conn=%v", c.conn != nil)
			}
		})
	}
}

func TestZeroClawACPNoConfigPathIsNotLocal(t *testing.T) {
	t.Setenv(envZCSocket, "")
	z := NewZeroClawAdapter("x", "x", "http://127.0.0.1:1", "", "")
	if ok, why := z.daemonIsLocal(); ok || !strings.Contains(why, "no config path") {
		t.Fatalf("daemonIsLocal = %v (%s), want false: no config path", ok, why)
	}
}

// observe records acpSessionInfo reports for the duration of a test.
func observe(t *testing.T) func() []acpSessionInfo {
	var mu sync.Mutex
	var got []acpSessionInfo
	acpObserver = func(i acpSessionInfo) { mu.Lock(); got = append(got, i); mu.Unlock() }
	t.Cleanup(func() { acpObserver = nil })
	return func() []acpSessionInfo { mu.Lock(); defer mu.Unlock(); return append([]acpSessionInfo{}, got...) }
}

func TestZeroClawACPStreamAndSessionStability(t *testing.T) {
	d := newFakeDaemon(t)
	z := acpTestAdapter(t, d)
	infos := observe(t)

	for turn := 0; turn < 2; turn++ {
		ch, err := z.StreamMessage(context.Background(), "hello", "proj-1")
		if err != nil {
			t.Fatal(err)
		}
		evs := collect(t, ch)
		var deltas string
		var done *ChatEvent
		for i := range evs {
			switch evs[i].Type {
			case "delta":
				deltas += evs[i].Content
			case "done":
				done = &evs[i]
			case "error":
				t.Fatalf("turn %d error event: %s", turn, evs[i].Error)
			}
		}
		if deltas != "OK" || done == nil || done.Content != "OK" {
			t.Fatalf("turn %d: deltas=%q done=%+v", turn, deltas, done)
		}
		if done.CostUSD != 0 || done.InputTokens != 0 || done.OutputTokens != 0 {
			t.Fatalf("usage must stay unset on the ACP path, got %+v", done)
		}
	}

	got := infos()
	want := acpSessionID("proj-1", "fable", 0)
	if len(got) != 2 || got[0].SessionID != want || got[1].SessionID != want {
		t.Fatalf("session ids = %+v, want both %s", got, want)
	}
	if got[0].MessageCountNew != 0 || got[1].MessageCountNew != 2 || got[1].MessageCountDone != 4 {
		t.Fatalf("message counts = %+v, want new 0 then 2, done 4", got)
	}
	if acpSessionID("proj-2", "fable", 0) == want || acpSessionID("proj-1", "ox", 0) == want {
		t.Fatal("session id must differ per project and per agent")
	}

	p := d.newParams[0]
	for k, v := range map[string]any{"chat_mode": "acp", "interaction_surface": "zerocode_code",
		"exclude_memory": true, "keep_siblings": true, "agent_alias": "fable", "session_id": want} {
		if p[k] != v {
			t.Errorf("session/new %s = %v, want %v", k, p[k], v)
		}
	}
	if _, ok := p["cwd"]; ok {
		t.Errorf("session/new must not send cwd (daemon picks the agent workspace), got %v", p["cwd"])
	}
}

func TestZeroClawACPEventMapping(t *testing.T) {
	d := newFakeDaemon(t)
	z := acpTestAdapter(t, d)
	d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
		fc.update(map[string]any{"type": "agent_thought_chunk", "session_id": sid, "text": "thinking"})
		fc.update(map[string]any{"type": "tool_call", "session_id": sid, "tool_call_id": "t1", "name": "shell", "raw_input": map[string]any{"command": "ls"}})
		fc.update(map[string]any{"type": "tool_result", "session_id": sid, "tool_call_id": "t1", "name": "shell", "raw_output": "a\nb"})
		fc.update(map[string]any{"type": "plan", "session_id": sid, "entries": []any{}})
		fc.update(map[string]any{"type": "history_trimmed", "session_id": sid, "dropped_messages": 4, "kept_turns": 2, "reason": "cap"})
		fc.update(map[string]any{"type": "agent_message_chunk", "session_id": "someone-else", "text": "LEAK"})
		fc.update(map[string]any{"type": "agent_message_chunk", "session_id": sid, "text": "done"})
		fc.complete(sid, id, "completed", "done")
	}
	ch, err := z.StreamMessage(context.Background(), "go", "proj-map")
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, ev := range collect(t, ch) {
		types = append(types, ev.Type)
		switch ev.Type {
		case "tool_start":
			if ev.Tool != "shell" || ev.ToolID != "t1" || ev.Args["command"] != "ls" {
				t.Errorf("tool_start = %+v", ev)
			}
		case "tool_result":
			if ev.ToolID != "t1" || ev.Output != "a\nb" || ev.Success != nil {
				t.Errorf("tool_result = %+v", ev)
			}
		case "delta":
			if ev.Content == "LEAK" || ev.Content == "thinking" {
				t.Errorf("delta must not carry %q", ev.Content)
			}
		}
	}
	if strings.Join(types, ",") != "tool_start,tool_result,delta,done" {
		t.Fatalf("event types = %v", types)
	}
}

func TestZeroClawACPRefusesServerRequests(t *testing.T) {
	d := newFakeDaemon(t)
	z := acpTestAdapter(t, d)
	replies := make(chan map[string]any, 2)
	d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
		fc.request("elicitation/create", map[string]any{"session_id": sid, "mode": "form", "message": "Pick one", "requested_schema": map[string]any{}})
		replies <- <-fc.replies
		fc.request("fs/write", map[string]any{"path": "/x"})
		replies <- <-fc.replies
		fc.update(map[string]any{"type": "approval_request", "session_id": sid, "request_id": "r1", "tool_name": "shell", "arguments_summary": "rm -rf", "timeout_secs": 60})
		time.Sleep(100 * time.Millisecond) // let the reject land
		fc.complete(sid, id, "completed", "ok")
	}
	ch, err := z.StreamMessage(context.Background(), "go", "proj-req")
	if err != nil {
		t.Fatal(err)
	}
	var errs []string
	var sawDone bool
	for _, ev := range collect(t, ch) {
		if ev.Type == "error" {
			errs = append(errs, ev.Error)
		}
		sawDone = sawDone || ev.Type == "done"
	}
	elicit, other := <-replies, <-replies
	if res, _ := elicit["result"].(map[string]any); res["action"] != "decline" {
		t.Errorf("elicitation reply = %v, want action=decline", elicit)
	}
	if e, _ := other["error"].(map[string]any); e == nil || e["code"] != float64(acpErrMethodNotFound) {
		t.Errorf("unknown request reply = %v, want method-not-found error", other)
	}
	d.mu.Lock()
	approvals := append([]map[string]any{}, d.approvals...)
	d.mu.Unlock()
	if len(approvals) != 1 || approvals[0]["decision"] != "reject" || approvals[0]["request_id"] != "r1" {
		t.Errorf("approvals = %v, want one reject for r1", approvals)
	}
	joined := strings.Join(errs, " | ")
	for _, want := range []string{"elicitation/create", "fs/write", "approval_request"} {
		if !strings.Contains(joined, want) {
			t.Errorf("error events %q do not name %s", joined, want)
		}
	}
	if !sawDone {
		t.Error("turn should still finish with done after refusals")
	}
}

func TestZeroClawACPTurnUsage(t *testing.T) {
	d := newFakeDaemon(t)
	z := acpTestAdapter(t, d)
	d.prompt = func(fc *fakeConn, sid string, id json.RawMessage) {
		fc.update(map[string]any{"type": "agent_message_chunk", "session_id": sid, "text": "OK"})
		fc.update(map[string]any{"type": "turn_complete", "session_id": sid, "outcome": "completed", "content": "OK",
			"message_count": 2, "usage": map[string]any{"input_tokens": 1200, "output_tokens": 30, "tokens_used": 1230,
				"cost_usd": 0.0123, "usage_by_provider": []any{}}})
		fc.result(id, map[string]any{})
	}
	evs := collect(t, mustStream(t, z, "proj-usage"))
	done := evs[len(evs)-1]
	if done.Type != "done" || done.InputTokens != 1200 || done.OutputTokens != 30 || done.CostUSD != 0.0123 {
		t.Fatalf("done = %+v, want usage from turn_complete.usage", done)
	}
}
