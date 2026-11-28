package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/project"
)

type completedMarkerAgent struct {
	adapter.Agent
	text string
}

func (a *completedMarkerAgent) StreamMessage(context.Context, string, string) (<-chan adapter.ChatEvent, error) {
	ch := make(chan adapter.ChatEvent, 1)
	ch <- adapter.ChatEvent{Type: "done", Content: a.text}
	close(ch)
	return ch, nil
}

func TestCompletedMarkerInMainStreamAndCommanderSummaryIsNotDeadline(t *testing.T) {
	s, p := projectWriteFixture(t)
	p.OrchestratorID = "fixture"
	text := "echoed note\n\n" + cutOffMarker
	o := &ChatOrchestrator{
		chatStore: s.chatStore, instanceStore: s.instanceStore, activeChats: &s.activeChats,
		triggerSender: "commander", triggerRole: "commander",
		cfg: func(context.Context) discovery.Result {
			return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
		},
		newAgent: func(adapter.DiscoveredAgent) adapter.Agent { return &completedMarkerAgent{text: text} },
	}
	var summary struct {
		Status   string            `json:"status"`
		Messages []exchangeMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(s.runCommanderExchange(context.Background(), p, "do the work", o, 1)), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Status != "completed" {
		t.Fatalf("completed commander summary = %+v", summary)
	}
	found := false
	for _, m := range summary.Messages {
		if m.Sender == "fixture" {
			found = true
			if m.ExchangeTimedOut || m.Content != text {
				t.Fatalf("completed commander reply = %+v", m)
			}
		}
	}
	if !found {
		t.Fatal("commander summary omitted the completed reply")
	}
	messages, err := s.chatStore.Messages(p.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range messages {
		if m.Sender != "fixture" {
			continue
		}
		if m.ExchangeTimedOut || m.ContinuationSession != nil {
			t.Fatal("main stream marked normal completion as a deadline")
		}
		if _, err := project.ContinuationSender(messages, m.ID); err == nil {
			t.Fatal("main stream accepted the echoed marker for Continue")
		}
	}
}

// Agent-authored text, including text exposed by stripping LISTENING, must
// never turn a normally completed reply into a server deadline continuation.
func TestProbeS203FCompletedReplyEndingInMarkerIsNotContinuable(t *testing.T) {
	for _, suffix := range []string{"", "\n[LISTENING]"} {
		t.Run("suffix="+suffix, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			o := &ChatOrchestrator{chatStore: s.chatStore}
			since := time.Now()
			ch := make(chan adapter.ChatEvent, 1)
			ch <- adapter.ChatEvent{Type: "done", Content: "echoed note\n\n" + cutOffMarker + suffix}
			close(ch)
			w := httptest.NewRecorder()
			sse, err := NewSSEWriter(w)
			if err != nil {
				t.Fatal(err)
			}
			res := markIfCut(o.consumeAgentStream(ch, sse, projectParticipant{name: "fixture", role: "captain"}, p.ID), context.Background())
			o.storeAgentResponse(res, sse, "fixture", "captain", p.ID, participantSessionIdentity(p, projectParticipant{
				name: "fixture", agent: adapter.DiscoveredAgent{Name: "fixture"},
			}))
			messages, err := s.chatStore.Messages(p.ID, 0)
			if err != nil || len(messages) != 1 {
				t.Fatalf("stored messages = %+v, error = %v", messages, err)
			}
			m := messages[0]
			if m.ContinuationSession != nil || m.ExchangeTimedOut {
				t.Error("completed reply gained a continuation identity from its text")
			}
			if sender, err := project.ContinuationSender(messages, m.ID); err == nil {
				t.Errorf("completed reply from %q passed continuation eligibility", sender)
			}
			if !o.repliedSince(p.ID, "fixture", since) {
				t.Error("completed reply was treated as no reply")
			}
			// Both persisted history and the SSE message must retain the text.
			if want := "echoed note\n\n" + cutOffMarker; m.Content != want {
				t.Fatalf("stored reply = %q, want %q", m.Content, want)
			}
			var event struct {
				Message *project.ChatMessage `json:"message"`
			}
			for _, line := range strings.Split(w.Body.String(), "\n") {
				if strings.HasPrefix(line, "data: ") {
					_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event)
				}
			}
			if event.Message == nil || event.Message.ContinuationSession != nil || event.Message.ExchangeTimedOut {
				t.Error("SSE exposed the completed reply as continuable")
			}
			if err := s.chatStore.Compact(p.ID); err != nil {
				t.Fatal(err)
			}
			s.chatStore, err = project.NewChatStore()
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"`+m.ID+`"}`))
			r.SetPathValue("id", p.ID)
			response := httptest.NewRecorder()
			// Rejection must precede discovery and dispatch.
			s.projectChatSend(response, r, func(context.Context) discovery.Result {
				t.Error("completed reply reached discovery")
				return discovery.Result{}
			}, func(adapter.DiscoveredAgent) adapter.Agent {
				t.Error("completed reply reached dispatch")
				return nil
			})
			if response.Code != http.StatusBadRequest {
				t.Errorf("completed reply accepted for Continue: %d %s", response.Code, response.Body.String())
			}
		})
	}
}
