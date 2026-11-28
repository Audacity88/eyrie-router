package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
)

// Mention forwarding, LISTENING follow-ups and expected replies all consume,
// mark and store their streams through this same path.
func TestProbeEYA2UserStopIsNotMarkedCutOff(t *testing.T) {
	for _, cause := range []string{"user stop", "deadline", "complete"} {
		t.Run(cause, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			o := &ChatOrchestrator{chatStore: s.chatStore}
			ctx := context.Background()
			switch cause {
			case "user stop":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "deadline":
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
			}
			ch := make(chan adapter.ChatEvent, 1)
			ch <- adapter.ChatEvent{Type: "delta", Content: "partial work"}
			close(ch)
			w := httptest.NewRecorder()
			sse, err := NewSSEWriter(w)
			if err != nil {
				t.Fatal(err)
			}
			res := markIfCut(o.consumeAgentStream(ch, sse, projectParticipant{name: "fixture", role: "captain"}, p.ID), ctx)
			session := &adapter.ChatSessionIdentity{NativeSessionID: "fixture-session"}
			o.storeAgentResponse(res, sse, "fixture", "captain", p.ID, session)
			messages, err := s.chatStore.Messages(p.ID, 0)
			if err != nil || len(messages) != 1 {
				t.Fatalf("stored messages = %v, error = %v", messages, err)
			}
			m := messages[0]
			if m.ExchangeTimedOut != (cause == "deadline") {
				t.Fatalf("server deadline metadata = %v for %s", m.ExchangeTimedOut, cause)
			}
			if got := o.repliedSince(p.ID, "fixture", m.Timestamp); got != (cause != "deadline") {
				t.Fatalf("repliedSince = %v for %s", got, cause)
			}
			want := "partial work"
			switch cause {
			case "user stop":
				if strings.Contains(m.Content, cutOffMarker) || m.ContinuationSession != nil {
					t.Fatalf("user-stopped reply became a time-limit continuation: %#v", m)
				}
				want += "\n\n[stopped by user]"
				// The HTTP continuation gate must reject a stopped reply before
				// discovery or adapter dispatch, even if its ID is supplied manually.
				r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"`+m.ID+`"}`))
				r.SetPathValue("id", p.ID)
				response := httptest.NewRecorder()
				s.projectChatSend(response, r, nil, nil)
				if response.Code != http.StatusBadRequest {
					t.Fatalf("stopped reply accepted for Continue: %d %s", response.Code, response.Body.String())
				}
			case "deadline":
				want += "\n\n" + cutOffMarker
				if m.ContinuationSession == nil || *m.ContinuationSession != *session {
					t.Fatal("deadline reply lost its continuation identity")
				}
			case "complete":
				if m.ContinuationSession != nil {
					t.Fatal("complete reply gained a continuation identity")
				}
			}
			if m.Content != want {
				t.Fatalf("stored reply = %q, want %q", m.Content, want)
			}
			if cause == "user stop" && (!strings.Contains(w.Body.String(), "[stopped by user]") || strings.Contains(w.Body.String(), cutOffMarker)) {
				t.Fatalf("SSE misreported user stop: %s", w.Body.String())
			}
			if got := markIfCut(agentStreamResult{}, ctx); got.display != "" {
				t.Fatalf("empty reply gained content: %q", got.display)
			}
		})
	}
}

func TestExpectedFollowUpsUserStopIsNotTimeout(t *testing.T) {
	s, p := projectWriteFixture(t)
	o := &ChatOrchestrator{chatStore: s.chatStore, expect: []string{"fixture"}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w := httptest.NewRecorder()
	sse, err := NewSSEWriter(w)
	if err != nil {
		t.Fatal(err)
	}
	o.runExpectedFollowUps(ctx, p, nil, time.Now(), false, "", nil, sse)
	messages, err := s.chatStore.Messages(p.ID, 0)
	if err != nil || len(messages) != 1 {
		t.Fatalf("stored messages = %v, error = %v", messages, err)
	}
	if got := messages[0].Content; got != "no reply from fixture: stopped by user" {
		t.Fatalf("user stop misreported: %q", got)
	}
}
