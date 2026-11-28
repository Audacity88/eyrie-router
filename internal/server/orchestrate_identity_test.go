package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
)

func TestForwardedParticipantStreamCarriesInstanceIdentity(t *testing.T) {
	// A participant discovered during forwarding has its own identity even
	// though the browser's roster still predates its provisioning.
	ch := make(chan adapter.ChatEvent, 2)
	ch <- adapter.ChatEvent{Type: "delta", Content: "reply"}
	ch <- adapter.ChatEvent{Type: "done", Content: "reply", InputTokens: 10, OutputTokens: 20, CostUSD: 0.25}
	close(ch)
	rec := httptest.NewRecorder()
	sse, err := NewSSEWriter(rec)
	if err != nil {
		t.Fatal(err)
	}
	o := &ChatOrchestrator{}
	participant := projectParticipant{name: "new-worker", role: "talon", agent: adapter.DiscoveredAgent{Name: "new-worker", InstanceID: "new-instance"}}
	o.consumeAgentStream(ch, sse, participant, "project")
	count := 0
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event struct {
			Sender     string            `json:"sender"`
			InstanceID string            `json:"sender_instance_id"`
			Event      adapter.ChatEvent `json:"event"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			t.Fatal(err)
		}
		if event.Sender != "new-worker" || event.InstanceID != "new-instance" {
			t.Fatal("forwarded event lost display or storage identity")
		}
		if event.Event.Type == "done" && (event.Event.InputTokens != 10 || event.Event.CostUSD != 0.25) {
			t.Fatal("usage did not accompany the resolved instance identity")
		}
		count++
	}
	if count != 2 {
		t.Fatalf("got %d stream events", count)
	}
}
