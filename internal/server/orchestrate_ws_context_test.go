package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/project"
	"nhooyr.io/websocket"
)

// Exercise the actual HTTP upgrade and WebSocket frames without binding a
// socket or contacting a daemon. The dialer connects only these in-memory pipes.
type contextWSListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *contextWSListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *contextWSListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}
func (l *contextWSListener) Addr() net.Addr { return &net.TCPAddr{} }

func projectContextWSFixture(t *testing.T) <-chan string {
	t.Helper()
	return projectChatWSFixture(t, adapter.FrameworkZeroClaw, false)
}

func projectChatWSFixture(t *testing.T, framework string, stall bool) <-chan string {
	return projectChatWSFixtureWithHook(t, framework, stall, nil)
}

func projectChatWSFixtureWithHook(t *testing.T, framework string, stall bool, beforeSend func(context.Context, *websocket.Conn) bool) <-chan string {
	t.Helper()
	prompts := make(chan string, 4)
	listener := &contextWSListener{conns: make(chan net.Conn), done: make(chan struct{})}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		valid := r.URL.Path == "/ws/chat" && r.URL.Query().Get("agent") == "fixture"
		if framework == adapter.FrameworkPicoClaw {
			valid = r.URL.Path == "/pico/ws" && r.URL.Query().Get("session_id") != ""
		}
		if !valid {
			t.Errorf("unexpected fixture request: %s", r.URL)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("fixture upgrade: %v", err)
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if beforeSend != nil && beforeSend(ctx, conn) {
			return
		}
		if framework == adapter.FrameworkZeroClaw {
			if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session_start"}`)); err != nil {
				t.Errorf("fixture session start: %v", err)
				return
			}
		}
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Errorf("fixture read: %v", err)
			return
		}
		var frame struct {
			Type    string `json:"type"`
			Content string `json:"content"`
			Payload struct {
				Content string `json:"content"`
			} `json:"payload"`
		}
		messageType := "message"
		if framework == adapter.FrameworkPicoClaw {
			messageType = "message.send"
		}
		if err := json.Unmarshal(data, &frame); err != nil || frame.Type != messageType {
			t.Errorf("fixture message: %s, %v", data, err)
			return
		}
		if framework == adapter.FrameworkPicoClaw {
			frame.Content = frame.Payload.Content
		}
		prompts <- frame.Content
		if stall {
			chunk := `{"type":"chunk","content":"partial work"}`
			if framework == adapter.FrameworkPicoClaw {
				chunk = `{"type":"message.update","payload":{"content":"partial work"}}`
			}
			if err := conn.Write(ctx, websocket.MessageText, []byte(chunk)); err != nil {
				t.Errorf("fixture partial reply: %v", err)
				return
			}
			// The adapter must close on the exchange deadline, never send a done frame.
			_, _, _ = conn.Read(ctx)
			return
		}
		done := `{"type":"done","full_response":"fixture reply"}`
		if framework == adapter.FrameworkPicoClaw {
			done = `{"type":"message.create","payload":{"content":"fixture reply"}}`
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte(done)); err != nil {
			t.Errorf("fixture completion: %v", err)
		}
	})}
	served := make(chan struct{})
	go func() { defer close(served); _ = server.Serve(listener) }()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		client, peer := net.Pipe()
		select {
		case listener.conns <- peer:
			return client, nil
		case <-ctx.Done():
			_ = client.Close()
			_ = peer.Close()
			return nil, ctx.Err()
		}
	}}
	original := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: transport}
	t.Cleanup(func() {
		http.DefaultClient = original
		transport.CloseIdleConnections()
		_ = server.Close()
		_ = listener.Close()
		<-served
	})
	return prompts
}

func TestProjectChatContinueWebSocketStartupFailure(t *testing.T) {
	for _, mode := range []string{"disconnect", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			p.OrchestratorID = "fixture"
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			if err := s.chatStore.Append(p.ID, continueFixtureMessage(p, "cut", "fixture", "captain", "partial\n\n"+cutOffMarker)); err != nil {
				t.Fatal(err)
			}
			t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "ws")
			t.Setenv("EYRIE_ZEROCLAW_AGENT", "fixture")
			t.Setenv("EYRIE_EXCHANGE_TIMEOUT", "100ms")
			var calls atomic.Int32
			prompts := projectChatWSFixtureWithHook(t, adapter.FrameworkZeroClaw, false, func(ctx context.Context, conn *websocket.Conn) bool {
				if calls.Add(1) != 1 {
					return false
				}
				if mode == "deadline" {
					_, _, _ = conn.Read(ctx) // no session_start; wait for cancellation
				}
				return true
			})
			discover := func(context.Context) discovery.Result {
				return discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "fixture"}, Alive: true}}}
			}
			agent := adapter.NewZeroClawAdapter(t.Name(), "fixture", "http://127.0.0.1", "", "")
			request := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				s.projectChatSend(w, r, discover, func(adapter.DiscoveredAgent) adapter.Agent { return agent })
				return w
			}
			failed := request()
			if !strings.Contains(failed.Body.String(), "waiting for session_start") {
				t.Fatalf("missing startup failure: %s", failed.Body.String())
			}
			messages, err := s.chatStore.Messages(p.ID, 0)
			if err != nil || len(messages) != 2 || messages[0].ID != "cut" || messages[1].Role != "system" || len(prompts) != 0 {
				t.Fatalf("startup failure consumed continuation: %+v, %v; prompts=%d", messages, err, len(prompts))
			}
			if _, busy := s.activeChats.Load(p.ID); busy {
				t.Fatal("startup failure left project busy")
			}
			t.Setenv("EYRIE_EXCHANGE_TIMEOUT", "5s")
			retried := request()
			if retried.Code != http.StatusOK || len(prompts) != 1 || !strings.Contains(retried.Body.String(), "fixture reply") {
				t.Fatalf("retry = %d %s; prompts=%d", retried.Code, retried.Body.String(), len(prompts))
			}
			if prompt := <-prompts; strings.Count(prompt, "Please resume") != 1 {
				t.Fatalf("retry repeated trigger: %s", prompt)
			}
		})
	}
}

func TestProjectChatContinueWebSocketDeliveryReceipt(t *testing.T) {
	for _, framework := range []string{adapter.FrameworkZeroClaw, adapter.FrameworkPicoClaw} {
		t.Run(framework, func(t *testing.T) {
			s, p := projectWriteFixture(t)
			p.OrchestratorID = "fixture"
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			cut := continueFixtureMessage(p, "cut", "fixture", "captain", "partial\n\n"+cutOffMarker)
			cut.ContinuationSession = participantSessionIdentity(p, projectParticipant{name: "fixture", agent: adapter.DiscoveredAgent{Name: "fixture", Framework: framework, Host: "127.0.0.1", Port: 80}})
			if err := s.chatStore.Append(p.ID, cut); err != nil {
				t.Fatal(err)
			}
			t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "ws")
			t.Setenv("EYRIE_ZEROCLAW_AGENT", "fixture")
			prompts := projectChatWSFixture(t, framework, false)
			discover := func(context.Context) discovery.Result {
				return discovery.Result{Agents: []discovery.AgentResult{{Alive: true, Agent: adapter.DiscoveredAgent{Name: "fixture", Framework: framework, Host: "127.0.0.1", Port: 80}}}}
			}
			request := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest("POST", "/chat", strings.NewReader(`{"continue_message_id":"cut"}`))
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				s.projectChatSend(w, r, discover, discovery.NewAgent)
				return w
			}
			response := request()
			if response.Code != http.StatusOK || len(prompts) != 1 || !strings.Contains(response.Body.String(), "fixture reply") || strings.Contains(response.Body.String(), `"type":"dispatched"`) {
				t.Fatalf("delivery = %d %s; prompts=%d", response.Code, response.Body.String(), len(prompts))
			}
			messages, err := s.chatStore.Messages(p.ID, 0)
			if err != nil || len(messages) != 3 || messages[1].Role != "user" || !strings.Contains(messages[1].Content, "Please resume") || messages[2].Content != "fixture reply" {
				t.Fatalf("delivery history: %+v, %v", messages, err)
			}
			if repeated := request(); repeated.Code != http.StatusConflict || len(prompts) != 1 {
				t.Fatalf("delivered continuation was reused: %d %s", repeated.Code, repeated.Body.String())
			}
		})
	}
}

func TestZeroClawWebSocketProjectContext(t *testing.T) {
	for _, transport := range []string{"forced-ws", "remote", "missing-socket"} {
		for _, firstMessage := range []bool{true, false} {
			stage := "restart"
			if firstMessage {
				stage = "first-message"
			}
			t.Run(transport+"/"+stage, func(t *testing.T) {
				dir := t.TempDir()
				t.Setenv("HOME", dir)
				t.Setenv("EYRIE_ZEROCLAW_AGENT", "fixture")
				t.Setenv("EYRIE_ZEROCLAW_SOCKET", filepath.Join(dir, "absent.sock"))
				t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "")
				baseURL := "http://127.0.0.1"
				if transport == "forced-ws" {
					t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "ws")
				} else if transport == "remote" {
					baseURL = "http://remote.fixture.invalid"
				}
				cfg := filepath.Join(dir, "config.toml")
				if err := os.WriteFile(cfg, []byte("[acp]\ndefault_agent = \"fixture\"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				prompts := projectContextWSFixture(t)
				agent := adapter.NewZeroClawAdapter(t.Name(), "fixture", baseURL, "", cfg)
				cs, err := project.NewChatStore()
				if err != nil {
					t.Fatal(err)
				}
				proj := &project.Project{ID: "project-ws", Name: "Fixture project", Goal: "Fixture goal"}
				key := proj.ID + "\x00captain"
				sentSinceStart.Delete(key)
				t.Cleanup(func() { sentSinceStart.Delete(key) })
				if !firstMessage {
					for _, m := range []project.ChatMessage{
						msg("1", "user", "user", "old question"),
						msg("2", "captain", "captain", "old reply"),
					} {
						if err := cs.Append(proj.ID, m); err != nil {
							t.Fatal(err)
						}
					}
				}
				if err := cs.Append(proj.ID, msg("3", "user", "user", "new delta")); err != nil {
					t.Fatal(err)
				}
				o := &ChatOrchestrator{chatStore: cs}
				send := func(m adapter.ContextMessage) string {
					t.Helper()
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					ch, err := sendWithContext(ctx, agent, m, proj.ID)
					if err != nil {
						t.Fatal(err)
					}
					done := false
					for ev := range ch {
						if ev.Type == "error" {
							t.Fatal(ev.Error)
						}
						done = done || ev.Type == "done"
					}
					if !done {
						t.Fatal("WebSocket turn lacked completion")
					}
					select {
					case prompt := <-prompts:
						return prompt
					case <-ctx.Done():
						t.Fatal("fixture did not receive a prompt")
						return ""
					}
				}
				pair := o.unseenFor(proj.ID, "captain", "", nil, agent)
				participants := nameParticipants()
				participants[0].name = "captain"
				m := freshSessionBrief(agent, pair.wrap(joinLines), proj, participants[0], participants, participants[0].handle(), firstMessage)
				got := send(m)
				if firstMessage {
					for _, text := range []string{"CAPTAIN", "ROUTING RULES", "Fixture goal", "new delta", "Your visible chat name is @captain-a", "Project participants: @captain-a @riley"} {
						if !strings.Contains(got, text) {
							t.Fatalf("first-message WebSocket prompt omitted %q: %s", text, got)
						}
					}
				} else if !strings.Contains(got, "old question") || !strings.Contains(got, "old reply") {
					t.Fatalf("first-send WebSocket history fallback omitted: %s", got)
				}
				for _, m := range []project.ChatMessage{
					msg("4", "captain", "captain", "fixture reply"),
					msg("5", "user", "user", "follow-up delta"),
				} {
					if err := cs.Append(proj.ID, m); err != nil {
						t.Fatal(err)
					}
				}
				pair = o.unseenFor(proj.ID, "captain", "", nil, agent)
				m = freshSessionBrief(agent, pair.wrap(joinLines), proj, participants[0], participants, participants[0].handle(), false)
				if got := send(m); got != "[user]: follow-up delta" {
					t.Fatalf("follow-up repeated briefing/history: %s", got)
				}
				if got := send(adapter.ContextMessage{Delta: "DIRECT_DELTA", Full: "DIRECT_FULL"}); got != "DIRECT_DELTA" {
					t.Fatalf("caller without a fallback changed behavior: %s", got)
				}
			})
		}
	}
}

func TestRunProjectChatWebSocketFirstFollowUpUsesDelta(t *testing.T) {
	for _, mode := range []string{"forced-ws", "remote", "missing-socket"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("EYRIE_ZEROCLAW_AGENT", "fixture")
			t.Setenv("EYRIE_ZEROCLAW_SOCKET", filepath.Join(dir, "absent.sock"))
			t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "")
			host := "127.0.0.1"
			if mode == "forced-ws" {
				t.Setenv("EYRIE_ZEROCLAW_TRANSPORT", "ws")
			} else if mode == "remote" {
				host = "remote.fixture.invalid"
			}
			cfg := filepath.Join(dir, "config.toml")
			if err := os.WriteFile(cfg, []byte("[acp]\ndefault_agent = \"fixture\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			prompts := projectContextWSFixture(t)
			cs, err := project.NewChatStore()
			if err != nil {
				t.Fatal(err)
			}
			proj := &project.Project{ID: "project-ws-run", Name: "Fixture project", Goal: "Fixture goal", OrchestratorID: "fixture"}
			key := proj.ID + "\x00" + discovery.ConfigInstanceID(cfg)
			sentSinceStart.Delete(key)
			t.Cleanup(func() { sentSinceStart.Delete(key) })
			disc := discovery.Result{Agents: []discovery.AgentResult{{
				Alive: true,
				Agent: adapter.DiscoveredAgent{Name: "fixture", Framework: adapter.FrameworkZeroClaw, Host: host, Port: 80, ConfigPath: cfg},
			}}}
			o := &ChatOrchestrator{chatStore: cs, cfg: func(context.Context) discovery.Result { return disc }}
			run := func(message string) string {
				t.Helper()
				sse, err := NewSSEWriter(httptest.NewRecorder())
				if err != nil {
					t.Fatal(err)
				}
				if err := o.RunProjectChat(context.Background(), proj, message, sse); err != nil {
					t.Fatal(err)
				}
				select {
				case prompt := <-prompts:
					return prompt
				case <-time.After(5 * time.Second):
					t.Fatal("RunProjectChat did not dispatch to the WebSocket fixture")
					return ""
				}
			}
			// Start from an empty project, using the production path that
			// constructs its initial prompt without calling unseenFor.
			first := run("initial request")
			for _, text := range []string{"CAPTAIN", "ROUTING RULES", "Fixture goal", "initial request"} {
				if !strings.Contains(first, text) {
					t.Errorf("initial prompt omitted %q: %s", text, first)
				}
			}
			if _, delivered := sentSinceStart.Load(key); !delivered {
				t.Error("completed initial delivery was not recorded")
			}
			if got := run("follow-up request"); got != "[user]: follow-up request" {
				t.Fatalf("first follow-up replayed the initial prompt/reply: %s", got)
			}
		})
	}
}
