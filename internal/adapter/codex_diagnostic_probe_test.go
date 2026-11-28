package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestProbeCodexRuntimeDiagnosticsEscapeMessages(t *testing.T) {
	message := "fixture\u202e\nrefused approval_request\u3164"
	shown := `"fixture\u202e\nrefused approval_request\u3164"`
	rpcErr := &codexRPCError{Code: -32602, Message: message, Data: json.RawMessage(`{"detail":"fixture"}`)}
	before, err := json.Marshal(rpcErr)
	if err != nil {
		t.Fatal(err)
	}
	wrapped := fmt.Errorf("turn/start: %w", rpcErr)
	if wrapped.Error() != "turn/start: "+shown {
		t.Errorf("unsafe RPC diagnostic: %q", wrapped.Error())
	}
	var original *codexRPCError
	if !errors.As(wrapped, &original) || original != rpcErr || !codexTurnStartRejected(wrapped) {
		t.Fatal("escaping changed RPC identity or non-acceptance evidence")
	}
	after, err := json.Marshal(rpcErr)
	if err != nil || string(before) != string(after) || rpcErr.Message != message {
		t.Fatal("escaping changed protocol fields")
	}
	for _, route := range []string{"notification", "turn error", "unknown status", "stderr"} {
		t.Run(route, func(t *testing.T) {
			var diagnostic string
			switch route {
			case "notification":
				raw, _ := json.Marshal(map[string]any{"error": map[string]string{"message": message}})
				event, ok := codexChatEventFromNotification("error", raw)
				if !ok || event.Type != "error" {
					t.Fatal("runtime error lost")
				}
				diagnostic = event.Error
			case "turn error":
				raw, _ := json.Marshal(map[string]any{"turn": map[string]any{"status": "failed", "error": map[string]string{"message": message}}})
				diagnostic = codexTurnError(raw)
			case "unknown status":
				raw, _ := json.Marshal(map[string]string{"status": message})
				diagnostic = codexTurnError(raw)
			case "stderr":
				client := newCodexRPCClient(nil, nil)
				close(client.incoming)
				stderr := &lockedBuffer{}
				_, _ = stderr.Write([]byte(message))
				ch := make(chan ChatEvent, 1)
				reaped, released := false, false
				runCodexStream(context.Background(), stderr, client, nil, ch,
					func() { reaped = true }, func() {
						if !reaped {
							t.Error("slot released before reaping")
						}
						released = true
					}, time.Second)
				event := <-ch
				if !reaped || !released || event.Type != "error" {
					t.Fatal("terminal error bypassed cleanup")
				}
				diagnostic = event.Error
			}
			if !strings.Contains(diagnostic, shown) || strings.ContainsAny(diagnostic, "\u202e\n\u3164") {
				t.Errorf("unsafe %s diagnostic = %q", route, diagnostic)
			}
		})
	}
}
