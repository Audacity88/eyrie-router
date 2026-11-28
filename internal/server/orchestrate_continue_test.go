package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func TestExchangeTimeoutOverride(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"", 15 * time.Minute}, {"20m", 20 * time.Minute}, {"30m", 25 * time.Minute},
		{"100h", 25 * time.Minute}, {"invalid", 15 * time.Minute}, {"0s", 15 * time.Minute}, {"-1m", 15 * time.Minute},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("EYRIE_EXCHANGE_TIMEOUT", tc.value)
			for _, n := range []int{0, 1} {
				if got := exchangeTimeout(n); got != tc.want {
					t.Fatalf("exchangeTimeout(%d) = %s, want %s", n, got, tc.want)
				}
			}
			if got := exchangeTimeout(2); got != 11*time.Minute {
				t.Fatalf("override changed multi-participant budget: %s", got)
			}
		})
	}
}

// Seed cutoff fixtures with the identity that a real timed-out dispatch stores.
func continueFixtureMessage(p *project.Project, id, sender, role, content string) project.ChatMessage {
	m := msg(id, sender, role, content)
	if role != "captain" && role != "talon" && role != "commander" {
		return m
	}
	participant := projectParticipant{name: sender, agent: adapter.DiscoveredAgent{Name: sender}}
	for i := range p.TargetBindings {
		if p.TargetBindings[i].RuntimeAlias == sender {
			participant.agent = captainDiscovery(p.TargetBindings[i]).Agents[0].Agent
			participant.binding = &p.TargetBindings[i]
			break
		}
	}
	m.ExchangeTimedOut = strings.HasSuffix(content, cutOffMarker)
	m.ContinuationSession = participantSessionIdentity(p, participant)
	return m
}

type continueCall struct{ message, session string }
type continueAgent struct {
	adapter.Agent
	calls   chan continueCall
	release chan struct{}
	text    string
}

func (a *continueAgent) StreamMessage(ctx context.Context, message, session string) (<-chan adapter.ChatEvent, error) {
	a.calls <- continueCall{message, session}
	ch := make(chan adapter.ChatEvent)
	go func() {
		defer close(ch)
		if a.text != "" {
			select {
			case ch <- adapter.ChatEvent{Type: "delta", Content: a.text}:
			case <-ctx.Done():
				return
			}
		}
		select {
		case <-ctx.Done():
		case <-a.release:
			select {
			case ch <- adapter.ChatEvent{Type: "done", Content: "resumed work @captain"}:
			case <-ctx.Done():
			}
		}
	}()
	return ch, nil
}
func (a *continueAgent) Interrupt(context.Context, string) error { return nil }

type boundContinueAgent struct {
	*continueAgent
	binding project.TargetBinding
}

func (a *boundContinueAgent) Status(context.Context) (*adapter.AgentStatus, error) {
	return &adapter.AgentStatus{Model: a.binding.ConfigModel}, nil
}

func (a *boundContinueAgent) CheckTargetSession(session, thread string) error {
	if session != a.binding.NativeSessionID || thread != a.binding.NativeThreadID {
		return errors.New("fixture thread changed")
	}
	return nil
}

func TestProjectChatContinueRejectsReboundSession(t *testing.T) {
	for _, change := range []string{"unchanged", "session", "thread", "runtime", "config", "missing identity"} {
		t.Run(change, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			b := localCaptainBinding(t)
			b.ProjectID, b.ConfigPath = p.ID, "/tmp/captain/config.json"
			p.OrchestratorID, p.TargetBindings = b.AgentID, []project.TargetBinding{b}
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			t.Setenv("EYRIE_EXCHANGE_TIMEOUT", "200ms")
			fake := &boundContinueAgent{
				continueAgent: &continueAgent{calls: make(chan continueCall, 2), release: make(chan struct{}), text: "partial work"},
				binding:       b,
			}
			factoryCalls := 0
			factory := func(adapter.DiscoveredAgent) adapter.Agent { factoryCalls++; return fake }
			discover := func(context.Context) discovery.Result {
				disc := captainDiscovery(b)
				disc.Agents[0].Agent.ConfigPath = b.ConfigPath
				return disc
			}
			request := func(body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/chat", strings.NewReader(body))
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				s.projectChatSend(w, r, discover, factory)
				return w
			}
			receive := func() continueCall {
				t.Helper()
				select {
				case call := <-fake.calls:
					return call
				case <-time.After(5 * time.Second):
					t.Fatal("no bound adapter call")
					return continueCall{}
				}
			}
			request(`{"message":"do the work"}`)
			first := receive()
			messages, err := s.chatStore.Messages(p.ID, 0)
			if err != nil {
				t.Fatal(err)
			}
			var cut project.ChatMessage
			for _, m := range messages {
				if m.Sender == b.RuntimeInstanceID && strings.HasSuffix(m.Content, cutOffMarker) {
					cut = m
				}
			}
			if cut.ID == "" || cut.ContinuationSession == nil ||
				cut.ContinuationSession.NativeSessionID != first.session || first.session != b.NativeSessionID ||
				cut.ContinuationSession.NativeThreadID != b.NativeThreadID || cut.ContinuationSession.RuntimeInstanceID != b.RuntimeInstanceID {
				t.Fatal("cut-off reply did not persist its dispatched runtime/session identity")
			}
			switch change {
			case "session":
				b.NativeSessionID = "replacement-session"
			case "thread":
				b.NativeThreadID = "replacement-thread"
			case "runtime":
				b.RuntimeInstanceID = "replacement-runtime"
			case "config":
				b.ConfigPath = "/tmp/replacement/config.json"
			case "missing identity":
				cut.ContinuationSession = nil
				if err := s.chatStore.Append(p.ID, cut); err != nil {
					t.Fatal(err)
				}
			}
			// Target updates retain the old reply and sender name. The replacement
			// adapter would pass normal model/thread preflight if reached.
			fresh, err := s.projectStore.Get(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.projectStore.SetTargetBindings(p.ID, fresh.Revision, []project.TargetBinding{b}, []project.CatalogOffering{
				{ID: b.OfferingID, Runtime: b.Runtime, Model: b.ModelMapping.Model, ConfigAliases: []string{b.ConfigModel}},
			}); err != nil {
				t.Fatal(err)
			}
			fake.binding = b
			close(fake.release)
			body, _ := json.Marshal(map[string]string{"continue_message_id": cut.ID})
			response := request(string(body))
			if change == "unchanged" {
				if response.Code != http.StatusOK || factoryCalls != 2 {
					t.Fatalf("same-session continuation = %d %s", response.Code, response.Body.String())
				}
				if resumed := receive(); resumed.session != first.session {
					t.Fatalf("resumed in %q instead of %q", resumed.session, first.session)
				}
				return
			}
			wantCode, wantError := http.StatusConflict, `"code":"stale_continuation"`
			if change == "runtime" {
				// The saved runtime ID no longer resolves after replacement.
				wantCode, wantError = http.StatusInternalServerError, "cut-off participant is no longer available"
			}
			if response.Code != wantCode || !strings.Contains(response.Body.String(), wantError) {
				t.Fatalf("stale continuation = %d %s", response.Code, response.Body.String())
			}
			if factoryCalls != 1 || len(fake.calls) != 0 {
				t.Fatal("stale continuation reached the adapter")
			}
			after, err := s.chatStore.Messages(p.ID, 0)
			if err != nil || len(after) != len(messages) {
				t.Fatal("stale continuation appended a trigger")
			}
			if _, busy := s.activeChats.Load(p.ID); busy {
				t.Fatal("stale continuation left project busy")
			}
		})
	}
}

type continueSendFailureAgent struct {
	adapter.Agent
	err  error
	sent []continueCall
}

func (a *continueSendFailureAgent) StreamMessage(_ context.Context, message, session string) (<-chan adapter.ChatEvent, error) {
	if a.err != nil {
		a.sent = append(a.sent, continueCall{message, session})
		return nil, a.err
	}
	return nil, errors.Join(adapter.ErrMailboxNotAccepted, errors.New("fixture send failed before delivery"))
}

func TestProjectChatContinueUncertainSynchronousDelivery(t *testing.T) {
	for _, dispatchErr := range []error{io.EOF, context.DeadlineExceeded, errors.New("codex turn/start: internal RPC error"), errors.New(adapter.ErrMailboxNotAccepted.Error()), errors.New(adapter.ErrChatNotDispatched.Error()), errors.New(adapter.ErrMailboxStopped.Error())} {
		t.Run(dispatchErr.Error(), func(t *testing.T) {
			s, p := projectWriteFixture(t)
			p.OrchestratorID = "fixture"
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			if err := s.chatStore.Append(p.ID, continueFixtureMessage(p, "cut", "fixture", "captain", "partial\n\n"+cutOffMarker)); err != nil {
				t.Fatal(err)
			}
			discover := func(context.Context) discovery.Result {
				return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
			}
			request := func(agent adapter.Agent) *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				s.projectChatSend(w, r, discover, func(adapter.DiscoveredAgent) adapter.Agent { return agent })
				return w
			}
			uncertain := &continueSendFailureAgent{err: dispatchErr}
			failed := request(uncertain)
			if !strings.Contains(failed.Body.String(), dispatchErr.Error()) {
				t.Fatalf("missing synchronous failure: %s", failed.Body.String())
			}
			if len(uncertain.sent) != 1 || uncertain.sent[0].session != p.ID || strings.Count(uncertain.sent[0].message, "Please resume") != 1 {
				t.Fatalf("uncertain error did not follow dispatch: %+v", uncertain.sent)
			}
			cs, err := project.NewChatStore()
			if err != nil {
				t.Fatal(err)
			}
			s = &Server{projectStore: s.projectStore, instanceStore: s.instanceStore, chatStore: cs}
			retry := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{})}
			close(retry.release)
			response := request(retry)
			if response.Code != http.StatusConflict || len(retry.calls) != 0 {
				t.Fatalf("uncertain delivery repeated work: %d %s; dispatches=%d", response.Code, response.Body.String(), len(retry.calls))
			}
		})
	}
}

func TestProjectChatContinueCodexStopAfterDiscoveryAllowsRetry(t *testing.T) {
	s, inst, p := codexCaptainFixture(t, false)
	var err error
	s.chatStore, err = project.NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	d := adapter.DiscoveredAgent{InstanceID: inst.ID, Name: inst.Name, Framework: inst.Framework, ConfigPath: inst.ConfigPath}
	cut := continueFixtureMessage(p, "cut", inst.Name, "captain", "partial\n\n"+cutOffMarker)
	cut.ContinuationSession = participantSessionIdentity(p, projectParticipant{name: inst.ID, agent: d})
	if err := s.chatStore.Append(p.ID, cut); err != nil {
		t.Fatal(err)
	}
	launchLog := filepath.Join(t.TempDir(), "launches")
	binary := "#!/bin/sh\nprintf 'launch\\n' >> '" + launchLog + "'\n" + strings.TrimPrefix(codexCaptainBriefFixture, "#!/bin/sh\n")
	if err := os.WriteFile(os.Getenv("EYRIE_CODEX_BINARY"), []byte(binary), 0o700); err != nil {
		t.Fatal(err)
	}
	a := discovery.NewAgent(d)
	key := p.ID + "\x00" + inst.ID
	sentSinceStart.Delete(key)
	t.Cleanup(func() { sentSinceStart.Delete(key); _ = a.Stop(context.Background()) })
	stopBeforeSend := true
	request := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
		r.SetPathValue("id", p.ID)
		w := httptest.NewRecorder()
		s.projectChatSend(w, r, func(context.Context) discovery.Result {
			// The running observation becomes stale before adapter dispatch.
			return discovery.Result{Agents: []discovery.AgentResult{{Agent: d, Alive: true}}}
		}, func(adapter.DiscoveredAgent) adapter.Agent {
			if stopBeforeSend {
				stopBeforeSend = false
				stopped := httptest.NewRecorder()
				s.mux.ServeHTTP(stopped, httptest.NewRequest("POST", "/api/agents/"+inst.Name+"/stop", nil))
				if stopped.Code != http.StatusOK {
					t.Fatalf("stop = %d %s", stopped.Code, stopped.Body.String())
				}
			}
			return a
		})
		return w
	}
	for range 2 {
		failed := request()
		if !strings.Contains(failed.Body.String(), adapter.ErrMailboxStopped.Error()) {
			t.Fatalf("missing actual Codex stop refusal: %s", failed.Body.String())
		}
		messages, err := s.chatStore.Messages(p.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if sender, err := project.ContinuationSender(messages, "cut"); err != nil || sender != inst.Name {
			t.Fatalf("known non-delivery consumed Continue: sender=%q err=%v", sender, err)
		}
		if _, err := os.Stat(launchLog); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stopped adapter launched a process: %v", err)
		}
		if _, busy := s.activeChats.Load(p.ID); busy {
			t.Fatal("stop refusal retained project admission")
		}
		if _, sent := sentSinceStart.Load(key); sent {
			t.Fatal("stop refusal consumed first-delivery context")
		}
		assertCodexHandlerLifecycle(t, s, inst, instance.StatusStopped)
		s.chatStore, err = project.NewChatStore()
		if err != nil {
			t.Fatal(err)
		}
	}
	started := httptest.NewRecorder()
	s.mux.ServeHTTP(started, httptest.NewRequest("POST", "/api/agents/"+inst.Name+"/start", nil))
	if started.Code != http.StatusOK {
		t.Fatalf("explicit start = %d %s", started.Code, started.Body.String())
	}
	assertCodexHandlerLifecycle(t, s, inst, instance.StatusRunning)
	retried := request()
	if retried.Code != http.StatusOK || strings.Contains(retried.Body.String(), `"type":"error"`) {
		t.Fatalf("retry after start = %d %s", retried.Code, retried.Body.String())
	}
	if repeated := request(); repeated.Code != http.StatusConflict || !strings.Contains(repeated.Body.String(), `"code":"continuation_used"`) {
		t.Fatalf("accepted continuation repeated: %d %s", repeated.Code, repeated.Body.String())
	}
	launches, err := os.ReadFile(launchLog)
	if err != nil || string(launches) != "launch\n" {
		t.Fatalf("explicit start did not permit exactly one dispatch: %q %v", launches, err)
	}
}

func TestProjectChatContinueStartupFailureAllowsRetryAfterReopen(t *testing.T) {
	for _, startup := range []string{"transport-selection", "acp-unavailable", "zeroclaw-websocket", "picoclaw-websocket"} {
		t.Run(startup, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			p.OrchestratorID = "fixture"
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			if err := s.chatStore.Append(p.ID, continueFixtureMessage(p, "cut", "fixture", "captain", "partial\n\n"+cutOffMarker)); err != nil {
				t.Fatal(err)
			}
			key := p.ID + "\x00fixture"
			sentSinceStart.Delete(key)
			t.Cleanup(func() { sentSinceStart.Delete(key) })
			discover := func(context.Context) discovery.Result {
				return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
			}
			request := func(agent adapter.Agent) *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				s.projectChatSend(w, r, discover, func(adapter.DiscoveredAgent) adapter.Agent { return agent })
				return w
			}
			var unavailable adapter.Agent
			switch startup {
			case "transport-selection":
				t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "invalid")
				unavailable = adapter.NewZeroClawAdapter("fixture", "fixture", "http://fixture.invalid", "", "")
			case "acp-unavailable":
				t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "acp")
				t.Setenv("EYRIE_ZEROCLAW_SOCKET", filepath.Join(t.TempDir(), "missing.sock"))
				unavailable = adapter.NewZeroClawAdapter("fixture", "fixture", "http://fixture.invalid", "", "")
			case "zeroclaw-websocket":
				t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "ws")
				unavailable = adapter.NewZeroClawAdapter("fixture", "fixture", "http://127.0.0.1", "", "")
			case "picoclaw-websocket":
				unavailable = adapter.NewPicoClawAdapter("fixture", "fixture", "127.0.0.1", 80, "", "")
			}
			websocketStartup := strings.HasSuffix(startup, "websocket")
			if websocketStartup {
				// Simulate an outage before HTTP upgrade without opening a socket.
				original := http.DefaultClient
				transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
					return nil, syscall.ECONNREFUSED
				}}
				http.DefaultClient = &http.Client{Transport: transport}
				t.Cleanup(func() { http.DefaultClient = original; transport.CloseIdleConnections() })
			}
			failed := request(unavailable)
			if !strings.Contains(failed.Body.String(), adapter.ErrChatNotDispatched.Error()) {
				t.Fatalf("startup failure lacks non-delivery evidence: %s", failed.Body.String())
			}
			messages, err := s.chatStore.Messages(p.ID, 0)
			if err != nil || len(messages) != 2 || messages[0].ID != "cut" || messages[1].Role != "system" {
				t.Fatalf("startup failure consumed continuation: %+v, %v", messages, err)
			}
			if _, busy := s.activeChats.Load(p.ID); busy {
				t.Fatal("startup failure left project busy")
			}
			if _, sent := sentSinceStart.Load(key); sent {
				t.Fatal("startup failure consumed first-delivery context")
			}
			cs, err := project.NewChatStore()
			if err != nil {
				t.Fatal(err)
			}
			s = &Server{projectStore: s.projectStore, instanceStore: s.instanceStore, chatStore: cs}
			fake := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{})}
			close(fake.release)
			var recovered adapter.Agent = fake
			var prompts <-chan string
			if websocketStartup {
				t.Setenv("EYRIE_ZEROCLAW_AGENT", "fixture")
				prompts = projectChatWSFixture(t, unavailable.Framework(), false)
				recovered = unavailable
			}
			retried := request(recovered)
			if retried.Code != http.StatusOK {
				t.Fatalf("retry after recovery = %d %s", retried.Code, retried.Body.String())
			}
			if websocketStartup {
				if len(prompts) != 1 || !strings.Contains(retried.Body.String(), "fixture reply") {
					t.Fatalf("missing recovered reply: %s; prompts=%d", retried.Body.String(), len(prompts))
				}
				if prompt := <-prompts; strings.Count(prompt, "Please resume") != 1 {
					t.Fatalf("wrong retry prompt: %s", prompt)
				}
			} else {
				if len(fake.calls) != 1 {
					t.Fatalf("retry dispatch count = %d", len(fake.calls))
				}
				if call := <-fake.calls; call.session != p.ID || strings.Count(call.message, "Please resume") != 1 {
					t.Fatalf("wrong retry dispatch: %+v", call)
				}
			}
			repeated := request(recovered)
			if repeated.Code != http.StatusConflict || !strings.Contains(repeated.Body.String(), `"code":"continuation_used"`) || len(fake.calls) != 0 || len(prompts) != 0 {
				t.Fatalf("accepted continuation was repeated: %d %s", repeated.Code, repeated.Body.String())
			}
		})
	}
}

func TestProbeS204ContinueSendFailureBurnsResume(t *testing.T) {
	s, p := projectWriteFixture(t)
	p.OrchestratorID = "fixture"
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	if err := s.chatStore.Append(p.ID, continueFixtureMessage(p, "cut", "fixture", "captain", "partial\n\n"+cutOffMarker)); err != nil {
		t.Fatal(err)
	}
	discover := func(context.Context) discovery.Result {
		return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
	}
	key := p.ID + "\x00fixture"
	sentSinceStart.Delete(key)
	t.Cleanup(func() { sentSinceStart.Delete(key) })
	request := func(agent adapter.Agent) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
		r.SetPathValue("id", p.ID)
		w := httptest.NewRecorder()
		s.projectChatSend(w, r, discover, func(adapter.DiscoveredAgent) adapter.Agent { return agent })
		return w
	}
	failed := request(&continueSendFailureAgent{})
	if !strings.Contains(failed.Body.String(), "fixture send failed") {
		t.Fatalf("missing dispatch failure: %d %s", failed.Code, failed.Body.String())
	}
	messages, err := s.chatStore.Messages(p.ID, 0)
	if err != nil || len(messages) != 2 || messages[0].ID != "cut" || messages[1].Role != "system" {
		t.Fatalf("failed send consumed continuation: %+v, %v", messages, err)
	}
	if _, busy := s.activeChats.Load(p.ID); busy {
		t.Fatal("failed send left project busy")
	}
	if _, sent := sentSinceStart.Load(key); sent {
		t.Fatal("failed send consumed first-delivery context")
	}
	fake := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{})}
	close(fake.release)
	retried := request(fake)
	if retried.Code != http.StatusOK || len(fake.calls) != 1 {
		t.Fatalf("retry after send failure = %d %s; dispatches=%d", retried.Code, retried.Body.String(), len(fake.calls))
	}
	if call := <-fake.calls; call.session != p.ID || strings.Count(call.message, "Please resume") != 1 {
		t.Fatalf("wrong retry dispatch: %+v", call)
	}
}

type continueDeferredAgent struct {
	adapter.Agent
	started chan struct{}
	release chan struct{}
	events  []adapter.ChatEvent
}

func (a *continueDeferredAgent) DeferredChatDispatch() {}

func (a *continueDeferredAgent) StreamMessage(ctx context.Context, _, _ string) (<-chan adapter.ChatEvent, error) {
	ch := make(chan adapter.ChatEvent, len(a.events))
	close(a.started)
	go func() {
		defer close(ch)
		select {
		case <-a.release:
		case <-ctx.Done():
			return
		}
		for _, ev := range a.events {
			ch <- ev
		}
	}()
	return ch, nil
}

func (a *continueDeferredAgent) Interrupt(context.Context, string) error { return nil }

func TestProjectChatContinueDeferredDispatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []adapter.ChatEvent
		retry  bool
	}{
		{"not-sent", []adapter.ChatEvent{{Type: "error", Error: "not sent", NotDispatched: true}}, true},
		{"notice-before-not-sent", []adapter.ChatEvent{{Type: "info", Content: "opened session"}, {Type: "error", Error: "not sent", NotDispatched: true}}, true},
		{"error-after-delivery", []adapter.ChatEvent{{Type: "dispatched"}, {Type: "error", Error: "turn failed"}}, false},
		{"non-delivery-after-receipt", []adapter.ChatEvent{{Type: "dispatched"}, {Type: "error", Error: "late refusal", NotDelivered: true, NotDispatched: true}}, false},
		{"unknown-delivery", []adapter.ChatEvent{{Type: "error", Error: "connection lost"}}, false},
		{"stream-closed", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			p.OrchestratorID = "fixture"
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			if err := s.chatStore.Append(p.ID, continueFixtureMessage(p, "cut", "fixture", "captain", "partial\n\n"+cutOffMarker)); err != nil {
				t.Fatal(err)
			}
			key := p.ID + "\x00fixture"
			sentSinceStart.Delete(key)
			t.Cleanup(func() { sentSinceStart.Delete(key) })
			discover := func(context.Context) discovery.Result {
				return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
			}
			request := func(agent adapter.Agent) *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				s.projectChatSend(w, r, discover, func(adapter.DiscoveredAgent) adapter.Agent { return agent })
				return w
			}
			fake := &continueDeferredAgent{started: make(chan struct{}), release: make(chan struct{}), events: tc.events}
			finished := make(chan *httptest.ResponseRecorder, 1)
			go func() { finished <- request(fake) }()
			select {
			case <-fake.started:
			case <-time.After(5 * time.Second):
				t.Fatal("dispatch never started")
			}
			messages, err := s.chatStore.Messages(p.ID, 0)
			if err != nil || len(messages) != 2 || messages[1].Role != "user" ||
				messages[1].ContinueMessageID != "cut" || messages[1].ContinuesMessageID != "cut" || !messages[0].ContinuationUsed {
				t.Fatalf("pending dispatch missing durable reservation: %+v, %v", messages, err)
			}
			competing := request(nil)
			if competing.Code != http.StatusConflict {
				t.Fatalf("competing continue = %d %s", competing.Code, competing.Body.String())
			}
			close(fake.release)
			select {
			case <-finished:
			case <-time.After(5 * time.Second):
				t.Fatal("dispatch never finished")
			}
			messages, err = s.chatStore.Messages(p.ID, 0)
			wantRole := "user"
			if tc.retry {
				wantRole = "system"
			}
			if err != nil || len(messages) != 2 || messages[1].Role != wantRole || messages[0].ContinuationUsed == tc.retry {
				t.Fatalf("dispatch history: %+v, %v", messages, err)
			}
			if _, sent := sentSinceStart.Load(key); sent == tc.retry {
				t.Fatalf("sent context = %v; retryable=%v", sent, tc.retry)
			}
			if _, busy := s.activeChats.Load(p.ID); busy {
				t.Fatal("dispatch left project busy")
			}
			retryAgent := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{})}
			close(retryAgent.release)
			retried := request(retryAgent)
			if tc.retry {
				if retried.Code != http.StatusOK || len(retryAgent.calls) != 1 {
					t.Fatalf("retry = %d %s", retried.Code, retried.Body.String())
				}
			} else if retried.Code != http.StatusConflict || len(retryAgent.calls) != 0 {
				t.Fatalf("accepted/unknown dispatch was retried: %d %s", retried.Code, retried.Body.String())
			}
		})
	}
}

type continuePersistenceAgent struct {
	targetAdapterSpy
	failStore          func() error
	exited             chan struct{}
	interruptedSession string
	delivery           string
	interruptResult    string
}

type continuePersistenceDeferredAgent struct{ *continuePersistenceAgent }

func (*continuePersistenceDeferredAgent) DeferredChatDispatch() {}

func (a *continuePersistenceAgent) StreamMessage(ctx context.Context, _, session string) (<-chan adapter.ChatEvent, error) {
	a.sentSession = session
	if err := a.failStore(); err != nil {
		return nil, err
	}
	ch := make(chan adapter.ChatEvent)
	go func() {
		defer close(ch)
		defer close(a.exited)
		if a.delivery == "closed" {
			return // Closing the local stream does not confirm non-delivery.
		}
		if a.delivery == "deferred" {
			ch <- adapter.ChatEvent{Type: "dispatched"}
		}
		<-ctx.Done()
	}()
	return ch, nil
}

func (a *continuePersistenceAgent) Interrupt(ctx context.Context, session string) error {
	a.interruptedSession = session
	if a.interruptResult == "failed" {
		return errors.New("fixture cancellation unconfirmed")
	}
	if a.interruptResult == "noop" {
		return nil // A framework may acknowledge without confirming exit.
	}
	select {
	case <-a.exited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestProjectChatContinuePersistenceFailureStopsDispatchedSession(t *testing.T) {
	for _, bound := range []bool{false, true} {
		for _, delivery := range []string{"immediate", "deferred", "closed"} {
			for _, interruptResult := range []string{"confirmed", "failed", "noop"} {
				t.Run(fmt.Sprintf("bound=%t/%s/%s", bound, delivery, interruptResult), func(t *testing.T) {
					s, p := projectWriteFixture(t)
					b := localCaptainBinding(t)
					b.ProjectID, b.ConfigPath = p.ID, "/tmp/captain/config.json"
					p.OrchestratorID = b.RuntimeAlias
					if bound {
						p.OrchestratorID, p.TargetBindings = b.AgentID, []project.TargetBinding{b}
					}
					if err := s.projectStore.Save(*p); err != nil {
						t.Fatal(err)
					}
					cut := continueFixtureMessage(p, "cut", b.RuntimeAlias, "captain", "partial\n\n"+cutOffMarker)
					cut.ExchangeTimedOut = true
					cut.ContinuationSession = participantSessionIdentity(p, projectParticipant{name: b.RuntimeAlias, agent: captainDiscovery(b).Agents[0].Agent})
					if err := s.chatStore.Append(p.ID, cut); err != nil {
						t.Fatal(err)
					}
					path := filepath.Join(os.Getenv("HOME"), ".eyrie", "projects", p.ID, "chat.jsonl")
					fake := &continuePersistenceAgent{targetAdapterSpy: captainSpy(b).targetAdapterSpy, exited: make(chan struct{}), delivery: delivery, interruptResult: interruptResult, failStore: func() error {
						if err := os.Rename(path, path+".saved"); err != nil {
							return err
						}
						return os.Mkdir(path, 0o700) // Append must fail after dispatch.
					}}
					request := func(agent adapter.Agent) *httptest.ResponseRecorder {
						r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
						r.SetPathValue("id", p.ID)
						w := httptest.NewRecorder()
						s.projectChatSend(w, r, func(context.Context) discovery.Result { return captainDiscovery(b) }, func(adapter.DiscoveredAgent) adapter.Agent { return agent })
						return w
					}
					var agent adapter.Agent = fake
					if delivery != "immediate" {
						agent = &continuePersistenceDeferredAgent{fake}
					}
					w := request(agent)
					wantSession := p.ID
					if bound {
						wantSession = b.NativeSessionID
					}
					if fake.sentSession != wantSession || fake.interruptedSession != wantSession || !strings.Contains(w.Body.String(), "failed to save message") {
						t.Fatalf("dispatch=%q interrupt=%q want=%q response=%s", fake.sentSession, fake.interruptedSession, wantSession, w.Body.String())
					}
					select {
					case <-fake.exited:
					default:
						t.Fatal("persistence failure returned before local stream closed")
					}
					if _, busy := s.activeChats.Load(p.ID); busy {
						t.Fatal("persistence failure retained the exchange slot")
					}
					journal := filepath.Join(filepath.Dir(path), "continuation.json")
					if _, err := os.Stat(journal); err != nil {
						t.Fatal("dispatched continuation lost its consumption guard")
					}
					retryAgent := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{})}
					close(retryAgent.release)
					if retry := request(retryAgent); retry.Code != http.StatusInternalServerError || len(retryAgent.calls) != 0 {
						t.Fatalf("retry during storage failure = %d %s", retry.Code, retry.Body.String())
					}
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(path+".saved", path); err != nil {
						t.Fatal(err)
					}
					// A failed append may have left part of this exact trigger
					// after valid prior history. Recover it across fresh stores.
					data, err := os.ReadFile(journal)
					if err != nil {
						t.Fatal(err)
					}
					f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := f.Write(data[:len(data)/2]); err != nil {
						f.Close()
						t.Fatal(err)
					}
					if err := f.Close(); err != nil {
						t.Fatal(err)
					}
					for i := 0; i < 2; i++ {
						s.chatStore, err = project.NewChatStore()
						if err != nil {
							t.Fatal(err)
						}
						if retry := request(retryAgent); retry.Code != http.StatusConflict || len(retryAgent.calls) != 0 {
							t.Fatalf("dispatched continuation retried after recovery: %d %s", retry.Code, retry.Body.String())
						}
					}
					messages, err := s.chatStore.Messages(p.ID, 0)
					if err != nil || len(messages) != 2 || messages[1].Role != "user" {
						t.Fatalf("consumed trigger not reconciled exactly once: %+v, %v", messages, err)
					}
					// Reopen the store in a fresh backend after storage recovers.
					cs, err := project.NewChatStore()
					if err != nil {
						t.Fatal(err)
					}
					restarted := &Server{projectStore: s.projectStore, instanceStore: s.instanceStore, chatStore: cs}
					retry := &targetAdapterSpy{model: b.ConfigModel, session: b.NativeSessionID, thread: b.NativeThreadID}
					r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
					r.SetPathValue("id", p.ID)
					w = httptest.NewRecorder()
					restarted.projectChatSend(w, r, func(context.Context) discovery.Result { return captainDiscovery(b) }, func(adapter.DiscoveredAgent) adapter.Agent { return retry })
					if w.Code != http.StatusConflict || retry.calls != 0 {
						t.Fatalf("storage recovery repeated delivery: %d %s; dispatches=%d", w.Code, w.Body.String(), retry.calls)
					}
					if _, err := os.Stat(journal); !os.IsNotExist(err) {
						t.Fatal("persisted trigger retained its pending guard")
					}
				})
			}
		}
	}
}

func TestProjectChatContinueReservationFailureNeverDispatches(t *testing.T) {
	s, p := projectWriteFixture(t)
	p.OrchestratorID = "fixture"
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	if err := s.chatStore.Append(p.ID, continueFixtureMessage(p, "cut", "fixture", "captain", "partial\n\n"+cutOffMarker)); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(os.Getenv("HOME"), ".eyrie", "projects", p.ID, "continuation.json")
	if err := os.Mkdir(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	fake := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{})}
	close(fake.release)
	r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
	r.SetPathValue("id", p.ID)
	w := httptest.NewRecorder()
	s.projectChatSend(w, r, func(context.Context) discovery.Result {
		return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
	}, func(adapter.DiscoveredAgent) adapter.Agent { return fake })
	if w.Code != http.StatusInternalServerError || len(fake.calls) != 0 {
		t.Fatalf("guard failure dispatched: %d %s", w.Code, w.Body.String())
	}
	messages, err := s.chatStore.Messages(p.ID, 0)
	if err != nil || len(messages) != 1 {
		t.Fatalf("undispatched continuation consumed: %+v, %v", messages, err)
	}
}

type continueStoreFaultAgent struct {
	adapter.Agent
	fault  func() error
	err    error
	events []adapter.ChatEvent
	calls  int
}

func (a *continueStoreFaultAgent) DeferredChatDispatch()                   {}
func (a *continueStoreFaultAgent) Interrupt(context.Context, string) error { return nil }

func (a *continueStoreFaultAgent) StreamMessage(context.Context, string, string) (<-chan adapter.ChatEvent, error) {
	a.calls++
	if err := a.fault(); err != nil {
		return nil, err
	}
	if a.err != nil {
		return nil, a.err
	}
	ch := make(chan adapter.ChatEvent, len(a.events))
	for _, ev := range a.events {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func TestProjectChatContinueReservationAndReleaseWriteFailures(t *testing.T) {
	for _, mode := range []string{"reservation", "sync-release", "async-release", "closed-stream", "dispatch-receipt"} {
		t.Run(mode, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			p.OrchestratorID = "fixture"
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			if err := s.chatStore.Append(p.ID, continueFixtureMessage(p, "cut", "fixture", "captain", "partial\n\n"+cutOffMarker)); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(os.Getenv("HOME"), ".eyrie", "projects", p.ID, "chat.jsonl")
			fault := func() error {
				if err := os.Rename(path, path+".saved"); err != nil {
					return err
				}
				return os.Mkdir(path, 0o700)
			}
			fake := &continueStoreFaultAgent{fault: fault}
			switch mode {
			case "sync-release":
				fake.err = adapter.ErrMailboxNotAccepted
			case "async-release":
				fake.events = []adapter.ChatEvent{{Type: "error", Error: "not sent", NotDispatched: true}}
			case "dispatch-receipt":
				fake.events = []adapter.ChatEvent{{Type: "dispatched"}}
			}
			discover := func(context.Context) discovery.Result {
				return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
			}
			request := func(backend *Server, factory func(adapter.DiscoveredAgent) adapter.Agent) *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				backend.projectChatSend(w, r, discover, factory)
				return w
			}
			failed := request(s, func(adapter.DiscoveredAgent) adapter.Agent {
				if mode == "reservation" {
					if err := fault(); err != nil {
						t.Fatal(err)
					}
				}
				return fake
			})
			if !strings.Contains(failed.Body.String(), "failed to") {
				t.Fatalf("storage failure was not returned: %s", failed.Body.String())
			}
			if mode == "reservation" && fake.calls != 0 || mode != "reservation" && fake.calls != 1 {
				t.Fatalf("unexpected dispatch count: %d", fake.calls)
			}
			if _, busy := s.activeChats.Load(p.ID); busy {
				t.Fatal("failed write retained the exchange slot")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".saved", path); err != nil {
				t.Fatal(err)
			}
			cs, err := project.NewChatStore()
			if err != nil {
				t.Fatal(err)
			}
			restarted := &Server{projectStore: s.projectStore, instanceStore: s.instanceStore, chatStore: cs}
			retry := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{})}
			close(retry.release)
			response := request(restarted, func(adapter.DiscoveredAgent) adapter.Agent { return retry })
			if mode == "reservation" {
				if response.Code != http.StatusOK || len(retry.calls) != 1 {
					t.Fatalf("failed reservation consumed cutoff: %d %s", response.Code, response.Body.String())
				}
			} else if response.Code != http.StatusConflict || len(retry.calls) != 0 {
				t.Fatalf("storage recovery lost reservation: %d %s; dispatches=%d", response.Code, response.Body.String(), len(retry.calls))
			}
		})
	}
}

func TestProjectChatContinue(t *testing.T) {
	for _, text := range []string{"partial work", ""} {
		t.Run("partial="+text, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			p.OrchestratorID = "captain"
			p.RoleAgentIDs = []string{"fixture"}
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			t.Setenv("EYRIE_EXCHANGE_TIMEOUT", "200ms")
			fake := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{}), text: text}
			discover := func(context.Context) discovery.Result {
				return discovery.Result{Agents: []discovery.AgentResult{
					{Agent: adapter.DiscoveredAgent{Name: "captain"}, Alive: true},
					{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true},
				}}
			}
			factory := func(d adapter.DiscoveredAgent) adapter.Agent {
				if d.Name != "fixture" {
					t.Errorf("wrong recipient: %s", d.Name)
				}
				return fake
			}
			request := func(body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/api/projects/"+p.ID+"/chat", strings.NewReader(body))
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				s.projectChatSend(w, r, discover, factory)
				return w
			}
			receive := func() continueCall {
				t.Helper()
				select {
				case call := <-fake.calls:
					return call
				case <-time.After(5 * time.Second):
					t.Fatal("no adapter call")
					return continueCall{}
				}
			}
			firstResponse := request(`{"message":"@fixture do the work"}`)
			first := receive()
			if first.session != p.ID {
				t.Fatalf("initial session = %q", first.session)
			}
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
			if cut.ID == "" || !strings.Contains(firstResponse.Body.String(), cutOffMarker) {
				t.Fatal("timeout did not store and emit a cut-off reply")
			}
			if !strings.Contains(cut.Content, text) {
				t.Fatal("partial work lost")
			}
			if len(fake.calls) != 0 {
				t.Fatal("timeout automatically resumed")
			}

			t.Setenv("EYRIE_EXCHANGE_TIMEOUT", "5s")
			s.chatStore.SetListening(p.ID, "captain")
			defer s.chatStore.ClearListening(p.ID)
			body, err := json.Marshal(map[string]string{"continue_message_id": cut.ID})
			if err != nil {
				t.Fatal(err)
			}
			finished := make(chan *httptest.ResponseRecorder, 1)
			go func() { finished <- request(string(body)) }()
			followup := receive()
			if followup.session != first.session || !strings.Contains(followup.message, "cut off") || !strings.Contains(followup.message, "resume") {
				t.Fatalf("wrong continuation: %+v", followup)
			}
			busy := request(string(body))
			if busy.Code != http.StatusConflict || !strings.Contains(busy.Body.String(), `"code":"project_busy"`) {
				t.Fatalf("second click = %d %s", busy.Code, busy.Body.String())
			}
			close(fake.release)
			select {
			case response := <-finished:
				if response.Code != http.StatusOK {
					t.Fatalf("continue = %d %s", response.Code, response.Body.String())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("continuation did not finish")
			}
			if len(fake.calls) != 0 {
				t.Fatal("continuation sent more than one follow-up")
			}
			if _, busy := s.activeChats.Load(p.ID); busy {
				t.Fatal("project stayed busy")
			}
			messages, err = s.chatStore.Messages(p.ID, 0)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, m := range messages {
				if m.Role == "user" && strings.Contains(m.Content, "Please resume") {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("stored %d continuation triggers", count)
			}
			repeated := request(string(body))
			if repeated.Code != http.StatusConflict || len(fake.calls) != 0 {
				t.Fatalf("resumed reply accepted again: %d %s", repeated.Code, repeated.Body.String())
			}
		})
	}
}

func TestProbeS204ContinueStaleCutOffReplyRefused(t *testing.T) {
	for _, later := range []project.ChatMessage{
		msg("complete", "fixture", "captain", "finished"),
		msg("other", "other-agent", "talon", "finished"),
		msg("new-cut", "fixture", "captain", "new partial\n\n"+cutOffMarker),
		msg("user", "user", "user", "new task"),
		msg("external", "outside", "external", "new task"),
		msg("commander", "eyrie", "commander", "new task"),
	} {
		t.Run(later.ID, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			p.OrchestratorID = "fixture"
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			for _, m := range []project.ChatMessage{
				continueFixtureMessage(p, "cut", "fixture", "captain", "partial\n\n"+cutOffMarker), later,
			} {
				if err := s.chatStore.Append(p.ID, m); err != nil {
					t.Fatal(err)
				}
			}
			fake := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{})}
			close(fake.release)
			r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
			r.SetPathValue("id", p.ID)
			w := httptest.NewRecorder()
			discovered := false
			s.projectChatSend(w, r, func(context.Context) discovery.Result {
				discovered = true
				return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
			}, func(adapter.DiscoveredAgent) adapter.Agent { return fake })
			if w.Code != http.StatusBadRequest || discovered || len(fake.calls) != 0 {
				t.Fatalf("stale continue = %d %s; discovery=%v, dispatches=%d", w.Code, w.Body.String(), discovered, len(fake.calls))
			}
			messages, err := s.chatStore.Messages(p.ID, 0)
			if err != nil || len(messages) != 2 {
				t.Fatalf("stale continue changed history: %+v, %v", messages, err)
			}
			if _, busy := s.activeChats.Load(p.ID); busy {
				t.Fatal("stale continue left project busy")
			}
		})
	}
}

func TestProjectChatContinueLatestParticipant(t *testing.T) {
	s, p := projectWriteFixture(t)
	p.OrchestratorID = "captain"
	p.RoleAgentIDs = []string{"fixture"}
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	for _, m := range []project.ChatMessage{
		continueFixtureMessage(p, "old-cut", "captain", "captain", "old partial\n\n"+cutOffMarker),
		continueFixtureMessage(p, "current-cut", "fixture", "talon", "current partial\n\n"+cutOffMarker),
		msg("notice", "eyrie", "system", "exchange time limit reached"),
	} {
		if m.ID == "current-cut" {
			m.ContinuationSession = &adapter.ChatSessionIdentity{RuntimeAlias: "fixture", NativeSessionID: p.ID}
		}
		if err := s.chatStore.Append(p.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	fake := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{})}
	close(fake.release)
	r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"current-cut"}`))
	r.SetPathValue("id", p.ID)
	w := httptest.NewRecorder()
	s.projectChatSend(w, r, func(context.Context) discovery.Result {
		return discovery.Result{Agents: []discovery.AgentResult{
			{Agent: adapter.DiscoveredAgent{Name: "captain"}, Alive: true},
			{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true},
		}}
	}, func(d adapter.DiscoveredAgent) adapter.Agent {
		if d.Name != "fixture" {
			t.Errorf("continued wrong participant: %s", d.Name)
		}
		return fake
	})
	if w.Code != http.StatusOK || len(fake.calls) != 1 {
		t.Fatalf("current continuation = %d %s; dispatches=%d", w.Code, w.Body.String(), len(fake.calls))
	}
	if call := <-fake.calls; call.session != p.ID || !strings.Contains(call.message, "Please resume") {
		t.Fatalf("wrong continuation session or prompt: %+v", call)
	}
}

type continueGateWriter struct {
	*httptest.ResponseRecorder
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (w *continueGateWriter) Header() http.Header {
	w.once.Do(func() {
		close(w.entered)
		<-w.release
	})
	return w.ResponseRecorder.Header()
}

func TestProjectChatContinueRechecksAfterExchangeReservation(t *testing.T) {
	s, p := projectWriteFixture(t)
	p.OrchestratorID = "fixture"
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	if err := s.chatStore.Append(p.ID, continueFixtureMessage(p, "cut", "fixture", "captain", "partial\n\n"+cutOffMarker)); err != nil {
		t.Fatal(err)
	}
	fake := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{})}
	close(fake.release)
	request := func(w http.ResponseWriter) {
		r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
		r.SetPathValue("id", p.ID)
		s.projectChatSend(w, r, func(context.Context) discovery.Result {
			return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
		}, func(adapter.DiscoveredAgent) adapter.Agent { return fake })
	}
	// Pause one request after HTTP setup but before it can reserve the chat
	// slot. Another click completes a continuation before the paused click
	// is admitted, so a validation performed before reservation is stale.
	delayed := &continueGateWriter{ResponseRecorder: httptest.NewRecorder(), entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(delayed.release) }) }
	defer unblock()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		request(delayed)
	}()
	select {
	case <-delayed.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach HTTP setup")
	}
	accepted := httptest.NewRecorder()
	request(accepted)
	if accepted.Code != http.StatusOK || len(fake.calls) != 1 {
		t.Fatalf("first continuation = %d %s; dispatches=%d", accepted.Code, accepted.Body.String(), len(fake.calls))
	}
	unblock()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("delayed continuation did not finish")
	}
	if delayed.Code != http.StatusConflict || len(fake.calls) != 1 {
		t.Fatalf("delayed continuation = %d %s; dispatches=%d", delayed.Code, delayed.Body.String(), len(fake.calls))
	}
	if _, busy := s.activeChats.Load(p.ID); busy {
		t.Fatal("delayed continuation left project busy")
	}
}

func TestProjectChatContinueRejectsInvalidReply(t *testing.T) {
	s, p := projectWriteFixture(t)
	for _, m := range []project.ChatMessage{
		msg("complete", "fixture", "captain", "finished"),
		continueFixtureMessage(p, "user", "user", "user", cutOffMarker),
		continueFixtureMessage(p, "system", "eyrie", "system", cutOffMarker),
	} {
		if err := s.chatStore.Append(p.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, body := range []string{
		`{"continue_message_id":"missing"}`, `{"continue_message_id":"complete"}`,
		`{"continue_message_id":"user"}`, `{"continue_message_id":"system"}`,
		`{"continue_message_id":"missing","message":"resume"}`, `{"continue_message_id":"missing","sender":"external"}`,
	} {
		r := httptest.NewRequest("POST", "/chat", strings.NewReader(body))
		r.SetPathValue("id", p.ID)
		w := httptest.NewRecorder()
		s.projectChatSend(w, r, func(context.Context) discovery.Result {
			t.Fatal("invalid request reached discovery")
			return discovery.Result{}
		}, nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("invalid continue = %d %s", w.Code, w.Body.String())
		}
	}
}

func TestProjectChatContinueUnavailableParticipant(t *testing.T) {
	s, p := projectWriteFixture(t)
	p.OrchestratorID = "replacement"
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	if err := s.chatStore.Append(p.ID, continueFixtureMessage(p, "cut", "old-captain", "captain", "partial\n\n"+cutOffMarker)); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
	r.SetPathValue("id", p.ID)
	w := httptest.NewRecorder()
	s.projectChatSend(w, r, func(context.Context) discovery.Result {
		return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "replacement"}, Alive: true}}}
	}, func(adapter.DiscoveredAgent) adapter.Agent {
		t.Fatal("unavailable sender fell back to another agent")
		return nil
	})
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "no longer available") {
		t.Fatalf("unavailable participant = %d %s", w.Code, w.Body.String())
	}
	messages, err := s.chatStore.Messages(p.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatal("failed continuation appended a trigger")
	}
	if _, busy := s.activeChats.Load(p.ID); busy {
		t.Fatal("failed continuation left project busy")
	}
	// Failure before dispatch must leave the current cut-off reply usable.
	p, err = s.projectStore.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.OrchestratorID = "old-captain"
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	fake := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{})}
	close(fake.release)
	r = httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
	r.SetPathValue("id", p.ID)
	w = httptest.NewRecorder()
	s.projectChatSend(w, r, func(context.Context) discovery.Result {
		return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "old-captain"}, Alive: true}}}
	}, func(adapter.DiscoveredAgent) adapter.Agent { return fake })
	if w.Code != http.StatusOK || len(fake.calls) != 1 {
		t.Fatalf("retry after unavailable participant = %d %s; dispatches=%d", w.Code, w.Body.String(), len(fake.calls))
	}
}

type projectDeadlineAgent struct{ adapter.Agent }

// The streaming protocol is real; interrupt stays inside the fixture so a
// timed-out test never contacts a gateway's separate management endpoint.
func (a *projectDeadlineAgent) Interrupt(context.Context, string) error { return nil }

func TestProjectChatAdapterDeadline(t *testing.T) {
	for _, framework := range []string{adapter.FrameworkZeroClaw, adapter.FrameworkPicoClaw} {
		t.Run(framework, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			t.Setenv("EYRIE_EXCHANGE_TIMEOUT", "200ms")
			t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "ws")
			t.Setenv("EYRIE_ZEROCLAW_AGENT", "fixture")
			p.OrchestratorID = "fixture"
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			prompts := projectChatWSFixture(t, framework, true)
			discover := func(context.Context) discovery.Result {
				return discovery.Result{Agents: []discovery.AgentResult{{Alive: true, Agent: adapter.DiscoveredAgent{Name: "fixture", Framework: framework, Host: "127.0.0.1", Port: 80}}}}
			}
			r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"message":"do the work"}`))
			r.SetPathValue("id", p.ID)
			w := httptest.NewRecorder()
			s.projectChatSend(w, r, discover, func(d adapter.DiscoveredAgent) adapter.Agent {
				return &projectDeadlineAgent{Agent: discovery.NewAgent(d)}
			})
			select {
			case <-prompts:
			default:
				t.Fatal("adapter never sent the prompt")
			}
			messages, err := s.chatStore.Messages(p.ID, 0)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, m := range messages {
				if m.Sender == "fixture" && strings.HasSuffix(m.Content, cutOffMarker) {
					found = strings.Contains(m.Content, "partial work")
				}
			}
			if !found || !strings.Contains(w.Body.String(), cutOffMarker) {
				t.Fatalf("adapter timeout became a complete reply: %s", w.Body.String())
			}
			if _, busy := s.activeChats.Load(p.ID); busy {
				t.Fatal("adapter timeout left project busy")
			}
		})
	}
}

func TestProbeS203ContinueStaleCutOffReplyRefused(t *testing.T) {
	for _, role := range []string{"captain", "talon", "commander"} {
		for _, latest := range []string{"finished", "new partial\n\n" + cutOffMarker} {
			t.Run(role+"/"+latest, func(t *testing.T) {
				s, p := projectWriteFixture(t)
				p.OrchestratorID = "fixture"
				if err := s.projectStore.Save(*p); err != nil {
					t.Fatal(err)
				}
				for _, m := range []project.ChatMessage{
					continueFixtureMessage(p, "cut", "fixture", role, "partial\n\n"+cutOffMarker),
					continueFixtureMessage(p, "latest", "fixture", role, latest),
				} {
					if err := s.chatStore.Append(p.ID, m); err != nil {
						t.Fatal(err)
					}
				}
				fake := &continueAgent{calls: make(chan continueCall, 8), release: make(chan struct{})}
				close(fake.release)
				r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				s.projectChatSend(w, r, func(context.Context) discovery.Result {
					return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
				}, func(adapter.DiscoveredAgent) adapter.Agent { return fake })
				if w.Code != http.StatusBadRequest || len(fake.calls) != 0 {
					t.Fatalf("stale continuation = %d, dispatched %d calls: %s", w.Code, len(fake.calls), w.Body.String())
				}
			})
		}
	}
}

type emptyContinueAgent struct {
	adapter.Agent
	calls int
}

func (a *emptyContinueAgent) StreamMessage(context.Context, string, string) (<-chan adapter.ChatEvent, error) {
	a.calls++
	ch := make(chan adapter.ChatEvent)
	close(ch)
	return ch, nil
}

type contextEmptyContinueAgent struct{ emptyContinueAgent }

func (a *contextEmptyContinueAgent) StreamMessageContext(ctx context.Context, m adapter.ContextMessage, session string) (<-chan adapter.ChatEvent, error) {
	return a.StreamMessage(ctx, m.Delta, session)
}

func TestProjectChatContinueConsumedWithoutReply(t *testing.T) {
	for _, contextAware := range []bool{false, true} {
		t.Run(fmt.Sprint(contextAware), func(t *testing.T) {
			s, p := projectWriteFixture(t)
			p.OrchestratorID = "fixture"
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			if err := s.chatStore.Append(p.ID, continueFixtureMessage(p, "cut", "fixture", "captain", cutOffMarker)); err != nil {
				t.Fatal(err)
			}
			plain := &emptyContinueAgent{}
			contextual := &contextEmptyContinueAgent{}
			agent := adapter.Agent(plain)
			calls := &plain.calls
			if contextAware {
				agent, calls = contextual, &contextual.calls
			}
			request := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				s.projectChatSend(w, r, func(context.Context) discovery.Result {
					return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
				}, func(adapter.DiscoveredAgent) adapter.Agent { return agent })
				return w
			}
			s.activeChats.Store(p.ID, context.CancelFunc(func() {}))
			if w := request(); w.Code != http.StatusConflict {
				t.Fatalf("busy continuation = %d %s", w.Code, w.Body.String())
			}
			s.activeChats.Delete(p.ID)
			request()
			if *calls != 1 {
				t.Fatalf("accepted continuation dispatched %d times", *calls)
			}
			// Reload to prove this is a persisted claim, not an HTTP/UI flag.
			var err error
			s.chatStore, err = project.NewChatStore()
			if err != nil {
				t.Fatal(err)
			}
			w := request()
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "already been continued") || *calls != 1 {
				t.Fatalf("repeat without reply = %d, calls %d: %s", w.Code, *calls, w.Body.String())
			}
		})
	}
}

func TestProjectChatContinueRechecksAfterAdmission(t *testing.T) {
	s, p := projectWriteFixture(t)
	p.OrchestratorID = "fixture"
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	if err := s.chatStore.Append(p.ID, continueFixtureMessage(p, "cut", "fixture", "captain", cutOffMarker)); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
	r.SetPathValue("id", p.ID)
	w := httptest.NewRecorder()
	s.projectChatSend(w, r, func(context.Context) discovery.Result {
		// The HTTP check already passed. Supersede the reply before dispatch.
		if err := s.chatStore.Append(p.ID, msg("latest", "fixture", "captain", "finished")); err != nil {
			t.Fatal(err)
		}
		return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
	}, func(adapter.DiscoveredAgent) adapter.Agent {
		t.Fatal("stale reply reached adapter after preflight")
		return nil
	})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no longer the latest conversation turn") {
		t.Fatalf("stale after admission = %d %s", w.Code, w.Body.String())
	}
	messages, err := s.chatStore.Messages(p.ID, 0)
	if err != nil || len(messages) != 2 {
		t.Fatalf("stale continuation appended a trigger: %+v, %v", messages, err)
	}
	if _, busy := s.activeChats.Load(p.ID); busy {
		t.Fatal("rejected continuation retained project admission")
	}
}

func TestProjectChatContinueRechecksAtDurableReservation(t *testing.T) {
	for _, later := range []project.ChatMessage{
		msg("later-user", "user", "user", "new task"),
		msg("later-other-agent", "other-agent", "talon", "finished"),
	} {
		t.Run(later.ID, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			p.OrchestratorID = "fixture"
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			if err := s.chatStore.Append(p.ID, continueFixtureMessage(p, "cut", "fixture", "captain", cutOffMarker)); err != nil {
				t.Fatal(err)
			}
			fake := &emptyContinueAgent{}
			r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
			r.SetPathValue("id", p.ID)
			w := httptest.NewRecorder()
			s.projectChatSend(w, r, func(context.Context) discovery.Result {
				return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
			}, func(adapter.DiscoveredAgent) adapter.Agent {
				// Supersede after discovery validation, immediately before the
				// final locked reservation. Adapter construction does not send.
				if err := s.chatStore.Append(p.ID, later); err != nil {
					t.Fatal(err)
				}
				return fake
			})
			if fake.calls != 0 || !strings.Contains(w.Body.String(), "no longer the latest conversation turn") {
				t.Fatalf("superseded reservation dispatched %d times: %s", fake.calls, w.Body.String())
			}
			messages, err := s.chatStore.Messages(p.ID, 0)
			if err != nil || len(messages) != 2 {
				t.Fatalf("rejected reservation changed history: %+v, %v", messages, err)
			}
			if _, busy := s.activeChats.Load(p.ID); busy {
				t.Fatal("rejected reservation retained project admission")
			}
		})
	}
}
