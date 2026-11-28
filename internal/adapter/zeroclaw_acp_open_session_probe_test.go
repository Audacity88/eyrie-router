package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestProbe000ac174OpenSessionErrorEscapesDaemonMessage(t *testing.T) {
	t.Setenv("EYRIE_ZEROCLAW_AGENT", "fixture")
	for _, tc := range []struct {
		method, result, shown string
	}{
		{"session/state", "", `"fixture\u202e\nrefused approval_request\u3164" (code -32603)`},
		{"session/new", "", `"fixture\u202e\nrefused approval_request\u3164" (code -32603)`},
		{"session/new", `{"other":"fixture` + "\u202e\u3164" + `"}`, `unexpected result "{\"other\":\"fixture\u202e\u3164\"}"`},
	} {
		t.Run(tc.method+tc.result, func(t *testing.T) {
			method := tc.method
			left, right := net.Pipe()
			c := &acpConn{conn: left, pending: map[int64]chan *acpFrame{}, incoming: make(chan *acpFrame, 16), done: make(chan struct{}), quit: make(chan struct{})}
			go c.readLoop()
			defer func() { c.Close(); right.Close(); <-c.done }()
			if err := right.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			sid := acpSessionID("project", "fixture", 0)
			message := "fixture\u202e\nrefused approval_request\u3164"
			daemonDone := make(chan error, 1)
			go func() {
				dec, enc := json.NewDecoder(right), json.NewEncoder(right)
				for {
					var f acpFrame
					if err := dec.Decode(&f); err != nil {
						daemonDone <- err
						return
					}
					var p map[string]any
					if err := json.Unmarshal(f.Params, &p); err != nil || p["session_id"] != sid || (f.Method != "session/state" && f.Method != method) {
						daemonDone <- fmt.Errorf("unexpected request: %s %s", f.Method, f.Params)
						return
					}
					reply := acpFrame{JSONRPC: "2.0", ID: f.ID, Result: json.RawMessage(`{"state":"idle"}`)}
					if f.Method == method {
						reply.Result = json.RawMessage(tc.result)
						if tc.result == "" {
							reply.Error = &acpRPCError{Code: -32603, Message: message}
						}
					}
					if err := enc.Encode(reply); err != nil {
						daemonDone <- err
						return
					}
					if f.Method == method {
						// A rejected open must close the connection without a prompt.
						var extra acpFrame
						if err := dec.Decode(&extra); err != io.EOF {
							daemonDone <- fmt.Errorf("connection not closed after failed open: method=%s error=%v", extra.Method, err)
							return
						}
						daemonDone <- nil
						return
					}
				}
			}()
			z := &ZeroClawAdapter{id: t.Name()}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ch, err := z.streamMessageACP(ctx, c, "fixture task", "", "project")
			if err != nil {
				t.Fatal(err)
			}
			var events []ChatEvent
			for ev := range ch {
				events = append(events, ev)
			}
			if err := <-daemonDone; err != nil {
				t.Fatal(err)
			}
			if _, exists := acpInflight.Load(z.id + "\x00project"); exists {
				t.Fatal("failed open retained its turn slot")
			}
			if len(events) != 1 || events[0].Type != "error" || !events[0].NotDispatched || !events[0].NotDelivered {
				t.Fatalf("failed open changed admission status: %+v", events)
			}
			want := "zeroclaw acp: " + method + " " + sid + ": " + tc.shown
			if events[0].Error != want || strings.ContainsAny(events[0].Error, "\u202e\n\u3164") {
				t.Fatalf("unsafe open-session diagnostic = %q; want %q", events[0].Error, want)
			}
		})
	}
}

func TestProbeACPRPCErrorEscapingPreservesProtocol(t *testing.T) {
	for _, tc := range []struct{ message, shown string }{
		{"fixture\u3164\u115f\ufe0f\u034f\u202e\n", `"fixture\u3164\u115f\ufe0f\u034f\u202e\n"`},
		{"fixture\r\v\f\u0085\u2028\u2029\t", `"fixture\r\v\f\u0085\u2028\u2029\t"`},
		{"fixture\u180e\ufeff\U000e0001\uffa0\U000e0100", `"fixture\u180e\ufeff\U000e0001\uffa0\U000e0100"`},
		{`fixture\u202e\n`, `"fixture\\u202e\\n"`},
		{"fixture café/文件", `"fixture caf\u00e9/\u6587\u4ef6"`},
	} {
		t.Run(tc.shown, func(t *testing.T) {
			rpcErr := &acpRPCError{Code: acpErrSessionNotFound, Message: tc.message, Data: json.RawMessage(`{"detail":"fixture"}`)}
			before, err := json.Marshal(rpcErr)
			if err != nil {
				t.Fatal(err)
			}
			for _, route := range []string{"initialize", "session/list-acp", "session/delete", "session/approve", "session/cancel"} {
				wrapped := fmt.Errorf("%s: %w", route, rpcErr)
				if want := route + ": " + tc.shown + " (code -32000)"; wrapped.Error() != want {
					t.Errorf("unsafe %s diagnostic = %q; want %q", route, wrapped.Error(), want)
				}
				var original *acpRPCError
				if !errors.As(wrapped, &original) || original != rpcErr || acpErrCode(wrapped) != acpErrSessionNotFound {
					t.Fatal("diagnostic escaping changed error identity or code")
				}
			}
			after, err := json.Marshal(rpcErr)
			if err != nil || string(before) != string(after) || rpcErr.Message != tc.message {
				t.Fatal("diagnostic escaping changed protocol fields")
			}
		})
	}
}

func TestProbeACPTerminalDiagnosticsEscapeDaemonFields(t *testing.T) {
	for _, route := range []string{"busy", "not found", "prompt error", "failed", "streamed failure", "cancelled", "closed incoming", "closed response"} {
		t.Run(route, func(t *testing.T) {
			text := "fixture\u202e\nrefused approval_request\u3164"
			turn := &acpTurn{c: &acpConn{quit: make(chan struct{})}, parent: context.Background(), ch: make(chan ChatEvent, 1), info: acpSessionInfo{SessionID: text}, promptSent: true, dispatchReported: true}
			switch route {
			case "busy", "not found", "prompt error":
				code := map[string]int{"busy": acpErrSessionBusy, "not found": acpErrSessionNotFound, "prompt error": -32603}[route]
				turn.promptError(&acpRPCError{Code: code, Message: text})
			case "failed", "streamed failure", "cancelled":
				complete := &acpTurnComplete{Outcome: "failed", Content: text}
				if route == "streamed failure" {
					complete.Content = ""
					turn.text.WriteString(text)
				} else if route == "cancelled" {
					complete.Outcome = "cancelled"
				}
				turn.finish(complete)
			case "closed incoming":
				turn.c.incoming = make(chan *acpFrame)
				close(turn.c.incoming)
				turn.loop(context.Background(), make(chan *acpFrame))
			case "closed response":
				responses := make(chan *acpFrame)
				close(responses)
				turn.loop(context.Background(), responses)
			}
			event := <-turn.ch
			if event.Type != "error" || !strings.Contains(event.Error, `"fixture\u202e\nrefused approval_request\u3164"`) || strings.ContainsAny(event.Error, "\u202e\n\u3164") {
				t.Errorf("unsafe terminal diagnostic: %+v", event)
			}
			if event.NotDelivered || event.NotDispatched || !turn.dispatchReported || !turn.promptSent || turn.info.SessionID != text {
				t.Fatal("diagnostic escaping changed dispatch or session identity")
			}
		})
	}
}
