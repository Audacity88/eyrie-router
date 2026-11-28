package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/project"
)

type failedContinueAgent struct {
	*continueAgent
	fail      bool
	ambiguous bool
	async     bool
	progress  bool
}

func (a *failedContinueAgent) StreamMessage(ctx context.Context, message, session string) (<-chan adapter.ChatEvent, error) {
	if a.fail {
		if a.async {
			ch := make(chan adapter.ChatEvent, 2)
			if a.progress {
				ch <- adapter.ChatEvent{Type: "delta", Content: "accepted work"}
			}
			ch <- adapter.ChatEvent{Type: "error", Error: "fixture dispatch failed before delivery", NotDelivered: !a.ambiguous}
			close(ch)
			return ch, nil
		}
		if a.ambiguous {
			return nil, errors.Join(adapter.ErrChatDeliveryUnknown, errors.New("fixture dispatch outcome unknown"))
		}
		return nil, errors.Join(adapter.ErrMailboxNotAccepted, errors.New("fixture dispatch failed before delivery"))
	}
	return a.continueAgent.StreamMessage(ctx, message, session)
}

func TestProjectChatContinueUnknownDispatchRemainsConsumed(t *testing.T) {
	s, p := projectWriteFixture(t)
	p.OrchestratorID = "fixture"
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	cut := msg("cut", "fixture", "captain", "partial\n\n"+cutOffMarker)
	cut.ExchangeTimedOut = true
	cut.ContinuationSession = participantSessionIdentity(p, projectParticipant{
		name: "fixture", agent: adapter.DiscoveredAgent{Name: "fixture"},
	})
	if err := s.chatStore.Append(p.ID, cut); err != nil {
		t.Fatal(err)
	}
	fake := &failedContinueAgent{continueAgent: &continueAgent{}, fail: true, ambiguous: true}
	request := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
		r.SetPathValue("id", p.ID)
		w := httptest.NewRecorder()
		s.projectChatSend(w, r, func(context.Context) discovery.Result {
			return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
		}, func(adapter.DiscoveredAgent) adapter.Agent { return fake })
		return w
	}
	if w := request(); !strings.Contains(w.Body.String(), adapter.ErrChatDeliveryUnknown.Error()) {
		t.Fatalf("missing uncertain dispatch failure: %s", w.Body.String())
	}
	if w := request(); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"continuation_used"`) {
		t.Fatalf("uncertain dispatch allowed replay: %d %s", w.Code, w.Body.String())
	}
}

func TestProjectChatContinueAsyncUncertainOrAcceptedRemainsConsumed(t *testing.T) {
	for _, progress := range []bool{false, true} {
		t.Run(map[bool]string{false: "uncertain", true: "progress before error"}[progress], func(t *testing.T) {
			s, p := projectWriteFixture(t)
			p.OrchestratorID = "fixture"
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			cut := msg("cut", "fixture", "captain", "partial\n\n"+cutOffMarker)
			cut.ExchangeTimedOut = true
			cut.ContinuationSession = participantSessionIdentity(p, projectParticipant{name: "fixture", agent: adapter.DiscoveredAgent{Name: "fixture"}})
			if err := s.chatStore.Append(p.ID, cut); err != nil {
				t.Fatal(err)
			}
			fake := &failedContinueAgent{continueAgent: &continueAgent{}, fail: true, async: true, ambiguous: !progress, progress: progress}
			request := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				s.projectChatSend(w, r, func(context.Context) discovery.Result {
					return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
				}, func(adapter.DiscoveredAgent) adapter.Agent { return fake })
				return w
			}
			if w := request(); !strings.Contains(w.Body.String(), "fixture dispatch failed") {
				t.Fatalf("missing failure: %s", w.Body.String())
			}
			if w := request(); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"continuation_used"`) {
				t.Fatalf("allowed replay: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

// A failed dispatch before delivery leaves the reply resumable. An accepted
// dispatch remains one-shot.
func TestProbeProjectChatContinueFailedDispatchBurnsResume(t *testing.T) {
	testContinueFailedDispatch(t, false)
}

func TestProbeProjectChatContinueAsyncPreDeliveryFailureBurnsResume(t *testing.T) {
	testContinueFailedDispatch(t, true)
}

func testContinueFailedDispatch(t *testing.T, async bool) {
	s, p := projectWriteFixture(t)
	p.OrchestratorID = "captain"
	p.RoleAgentIDs = []string{"fixture"}
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EYRIE_EXCHANGE_TIMEOUT", "200ms")
	fake := &failedContinueAgent{continueAgent: &continueAgent{
		calls: make(chan continueCall, 8), release: make(chan struct{}), text: "partial work",
	}}
	discover := func(context.Context) discovery.Result {
		return discovery.Result{Agents: []discovery.AgentResult{
			{Agent: adapter.DiscoveredAgent{Name: "captain"}, Alive: true},
			{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true},
		}}
	}
	request := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/chat", strings.NewReader(body))
		r.SetPathValue("id", p.ID)
		w := httptest.NewRecorder()
		s.projectChatSend(w, r, discover, func(adapter.DiscoveredAgent) adapter.Agent { return fake })
		return w
	}
	request(`{"message":"@fixture do the work"}`)
	if len(fake.calls) != 1 {
		t.Fatal("precondition: initial prompt was not dispatched")
	}
	<-fake.calls
	messages, err := s.chatStore.Messages(p.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var cut project.ChatMessage
	for _, m := range messages {
		if m.Sender == "fixture" && strings.HasSuffix(m.Content, cutOffMarker) {
			cut = m
		}
	}
	if cut.ID == "" {
		t.Fatal("precondition: no cut-off reply")
	}
	body, _ := json.Marshal(map[string]string{"continue_message_id": cut.ID})
	fake.fail, fake.async = true, async
	failed := request(string(body))
	if !strings.Contains(failed.Body.String(), "fixture dispatch failed before delivery") {
		t.Fatalf("precondition: dispatch did not fail: %d %s", failed.Code, failed.Body.String())
	}
	if len(fake.calls) != 0 {
		t.Fatal("failed dispatch delivered a prompt")
	}
	if _, busy := s.activeChats.Load(p.ID); busy {
		t.Fatal("failed dispatch left project busy")
	}
	var restored *project.ChatMessage
	for _, line := range strings.Split(failed.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event struct {
			Message *project.ChatMessage `json:"message"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err == nil && event.Message != nil && event.Message.ID == cut.ID {
			restored = event.Message
		}
	}
	if restored == nil || restored.ContinuationUsed {
		t.Fatal("failed dispatch did not restore Continue in the SSE reply")
	}
	// The retry must also work after compaction and a store reopen.
	if err := s.chatStore.Compact(p.ID); err != nil {
		t.Fatal(err)
	}
	s.chatStore, err = project.NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	messages, err = s.chatStore.Messages(p.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range messages {
		if m.ID == cut.ID && m.ContinuationUsed {
			t.Fatal("failed dispatch burned the resume point: continuation_used remains true")
		}
	}
	fake.fail = false
	close(fake.release)
	retry := request(string(body))
	if retry.Code != http.StatusOK || len(fake.calls) != 1 {
		t.Fatalf("retry did not dispatch: %d %s", retry.Code, retry.Body.String())
	}
	if call := <-fake.calls; call.session != p.ID || !strings.Contains(call.message, "resume the unfinished work") {
		t.Fatalf("wrong retry dispatch: %+v", call)
	}
	second := request(string(body))
	if second.Code != http.StatusConflict || !strings.Contains(second.Body.String(), `"code":"continuation_used"`) || len(fake.calls) != 0 {
		t.Fatalf("accepted dispatch was not one-shot: %d %s", second.Code, second.Body.String())
	}
}

// Probe EY-A2 round 6: a cut-off reply is a one-shot resume point. Once a
// continuation of it has completed, the same reply id must not dispatch a
// second "resume from where you stopped" into a session that has moved on.
// The server must guard replay even when the UI has stale state.
func TestProbeProjectChatContinueSameReplyTwice(t *testing.T) {
	s, p := projectWriteFixture(t)
	p.OrchestratorID = "captain"
	p.RoleAgentIDs = []string{"fixture"}
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EYRIE_EXCHANGE_TIMEOUT", "200ms")
	fake := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{}), text: "partial work"}
	discover := func(context.Context) discovery.Result {
		return discovery.Result{Agents: []discovery.AgentResult{
			{Agent: adapter.DiscoveredAgent{Name: "captain"}, Alive: true},
			{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true},
		}}
	}
	factory := func(adapter.DiscoveredAgent) adapter.Agent { return fake }
	request := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/projects/"+p.ID+"/chat", strings.NewReader(body))
		r.SetPathValue("id", p.ID)
		w := httptest.NewRecorder()
		s.projectChatSend(w, r, discover, factory)
		return w
	}
	request(`{"message":"@fixture do the work"}`)
	<-fake.calls
	messages, _ := s.chatStore.Messages(p.ID, 0)
	var cut project.ChatMessage
	for _, m := range messages {
		if m.Sender == "fixture" && strings.HasSuffix(m.Content, cutOffMarker) {
			cut = m
		}
	}
	if cut.ID == "" {
		t.Fatal("precondition: no cut-off reply")
	}
	t.Setenv("EYRIE_EXCHANGE_TIMEOUT", "5s")
	close(fake.release) // continuation completes normally
	body, _ := json.Marshal(map[string]string{"continue_message_id": cut.ID})
	if w := request(string(body)); w.Code != http.StatusOK {
		t.Fatalf("precondition: first continue = %d %s", w.Code, w.Body.String())
	}
	<-fake.calls
	after, err := s.chatStore.Messages(p.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	consumed := false
	for _, m := range after {
		if m.ID == cut.ID {
			consumed = m.ContinuationUsed
		}
	}
	if !consumed {
		t.Fatal("stored reply did not expose consumption to the UI")
	}
	// Reopening the store must retain one-shot use, even after compaction.
	if err := s.chatStore.Compact(p.ID); err != nil {
		t.Fatal(err)
	}
	s.chatStore, err = project.NewChatStore()
	if err != nil {
		t.Fatal(err)
	}

	second := request(string(body))
	select {
	case call := <-fake.calls:
		t.Fatalf("already-continued reply dispatched again (HTTP %d): %q to session %q", second.Code, call.message, call.session)
	case <-time.After(100 * time.Millisecond):
	}
	if !strings.Contains(second.Body.String(), `"code":"continuation_used"`) {
		t.Fatalf("missing consumption conflict: %s", second.Body.String())
	}
	if second.Code != http.StatusConflict {
		t.Fatalf("second continue of the same reply = %d, want 409", second.Code)
	}
}
