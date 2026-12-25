package server

import (
	"bytes"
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
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/bridge"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/mailbox"
	"github.com/google/uuid"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

// Fake agents use only in-memory connections to the real HTTP/WebSocket stack.
func realtimeFixture(t *testing.T) (*Server, *http.Client) {
	t.Helper()
	store, err := mailbox.Open(filepath.Join(t.TempDir(), "mailbox.db"), mailbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{mux: http.NewServeMux(), mailboxStore: store}
	s.registerRealtimeMailboxRoutes()
	listener := &contextWSListener{conns: make(chan net.Conn), done: make(chan struct{})}
	httpServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = "127.0.0.1:1234"
		managementHandler(s.mux, "127.0.0.1").ServeHTTP(w, r)
	})}
	served := make(chan struct{})
	go func() { defer close(served); _ = httpServer.Serve(listener) }()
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
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.stopMailboxStreams(ctx); err != nil {
			t.Error(err)
		}
		transport.CloseIdleConnections()
		_ = httpServer.Close()
		_ = listener.Close()
		<-served
		_ = store.Close()
	})
	return s, &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

func connectRealtime(t *testing.T, client *http.Client, agent, key string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://127.0.0.1/api/mailbox/agents/"+agent+"/events", &websocket.DialOptions{HTTPClient: client, HTTPHeader: http.Header{"Authorization": {"Bearer " + key}}})
	if err != nil {
		t.Fatal("connect failed", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	frame := readRealtime(t, conn)
	if frame.Type != "connected" || frame.Agent != agent {
		t.Fatal("wrong stream identity")
	}
	conn.SetReadLimit(mailbox.MaxFrameBytes)
	return conn
}

func readRealtime(t *testing.T, conn *websocket.Conn) mailbox.Frame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var frame mailbox.Frame
	if err := wsjson.Read(ctx, conn, &frame); err != nil {
		t.Fatal("stream did not deliver within one second", err)
	}
	return frame
}

func ackRealtime(t *testing.T, conn *websocket.Conn, frame mailbox.Frame) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, conn, mailbox.Frame{Type: "ack", ID: frame.ID, Receipt: frame.Receipt}); err != nil {
		t.Fatal(err)
	}
	receipt := readRealtime(t, conn)
	if receipt.Type != "delivered" || receipt.ID != frame.ID {
		t.Fatal("missing durable delivery receipt")
	}
}

func sendRealtime(t *testing.T, client *http.Client, agent, key, id, recipient, text string, want int) {
	t.Helper()
	body, _ := json.Marshal(mailbox.SendRequest{ID: id, To: recipient, Text: text})
	req, _ := http.NewRequest("POST", "http://127.0.0.1/api/mailbox/agents/"+agent+"/messages", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != want {
		t.Fatalf("send HTTP %d, want %d", resp.StatusCode, want)
	}
}

func waitRealtimeSlot(t *testing.T, s *Server, agent string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		s.mailboxMu.Lock()
		active := s.mailboxConnections[agent] != nil
		s.mailboxMu.Unlock()
		if !active {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("disconnected stream kept its slot")
}

func TestRealtimeTwoAgentsOfflineReconnectAndUnread(t *testing.T) {
	s, client := realtimeFixture(t)
	ctx := context.Background()
	a, aKey, err := s.mailboxStore.ConnectAgent(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	// Seed an unread mention before the recipient's first provisioning.
	if _, _, err := s.mailboxStore.Enqueue(ctx, "mention", "rt:b", a, "@b unread"); err != nil {
		t.Fatal(err)
	}
	b, bKey, err := s.mailboxStore.ConnectAgent(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	if msg, _ := s.mailboxStore.Get(ctx, "mention"); msg.State != mailbox.Queued {
		t.Fatal("first connect marked mention seen")
	}
	sendRealtime(t, client, a, aKey, "offline", b, "queued offline", http.StatusAccepted)
	conn := connectRealtime(t, client, b, bKey)
	for _, id := range []string{"mention", "offline"} {
		frame := readRealtime(t, conn)
		if frame.Type != "message" || frame.ID != id || frame.Sender != a {
			t.Fatal("offline message missing or out of order")
		}
		ackRealtime(t, conn, frame)
	}
	start := time.Now()
	sendRealtime(t, client, a, aKey, "live", b, "immediate", http.StatusAccepted)
	frame := readRealtime(t, conn)
	if frame.ID != "live" || time.Since(start) >= time.Second {
		t.Fatal("live message was not pushed within one second")
	}
	ackRealtime(t, conn, frame)
	_ = conn.CloseNow()
	waitRealtimeSlot(t, s, b)
	conn = connectRealtime(t, client, b, bKey)
	// A new message must be the next frame, proving reconnect didn't replay.
	sendRealtime(t, client, a, aKey, "live", b, "immediate", http.StatusAccepted)
	sendRealtime(t, client, a, aKey, "after-reconnect", b, "next", http.StatusAccepted)
	frame = readRealtime(t, conn)
	if frame.ID != "after-reconnect" {
		t.Fatal("reconnect duplicated an acknowledged message")
	}
	ackRealtime(t, conn, frame)
	messages, err := s.mailboxStore.List(ctx, b)
	if err != nil || len(messages) != 4 {
		t.Fatal("duplicate enqueue created a second mailbox row")
	}
	for _, msg := range messages {
		if msg.State != mailbox.Delivered || msg.Attempts != 1 {
			t.Fatal("delivery was not recorded once")
		}
	}
}

func TestRealtimeInvalidAckDisconnectAndAuth(t *testing.T) {
	s, client := realtimeFixture(t)
	ctx := context.Background()
	a, aKey, _ := s.mailboxStore.ConnectAgent(ctx, "a")
	b, bKey, _ := s.mailboxStore.ConnectAgent(ctx, "b")
	// A's key cannot send as B, even with same-origin browser metadata.
	req := httptest.NewRequest("POST", "/api/mailbox/agents/"+b+"/messages", strings.NewReader(`{}`))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer "+aKey)
	req.Header.Set("Origin", "http://127.0.0.1")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatal("client headers or another identity substituted for the per-agent key")
	}
	sendRealtime(t, client, a, aKey, "unacknowledged", b, "retry", http.StatusAccepted)
	conn := connectRealtime(t, client, b, bKey)
	frame := readRealtime(t, conn)
	if err := wsjson.Write(ctx, conn, mailbox.Frame{Type: "ack", ID: frame.ID, Receipt: ""}); err != nil {
		t.Fatal(err)
	}
	waitRealtimeSlot(t, s, b)
	if msg, _ := s.mailboxStore.Get(ctx, frame.ID); msg.State != mailbox.Queued || msg.Attempts != 0 {
		t.Fatal("invalid ack consumed the message")
	}
	conn = connectRealtime(t, client, b, bKey)
	frame = readRealtime(t, conn)
	_ = conn.CloseNow()
	waitRealtimeSlot(t, s, b)
	conn = connectRealtime(t, client, b, bKey)
	frame = readRealtime(t, conn)
	ackRealtime(t, conn, frame)
	// A second simultaneous stream cannot steal the current lease.
	dialCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(dialCtx, "ws://127.0.0.1/api/mailbox/agents/"+b+"/events", &websocket.DialOptions{HTTPClient: client, HTTPHeader: http.Header{"Authorization": {"Bearer " + bKey}}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusConflict {
		t.Fatal("simultaneous stream accepted")
	}
}

func TestRealtimeEncodedWorstCaseAndShutdown(t *testing.T) {
	s, client := realtimeFixture(t)
	ctx := context.Background()
	a, aKey, _ := s.mailboxStore.ConnectAgent(ctx, "a")
	b, bKey, _ := s.mailboxStore.ConnectAgent(ctx, "b")
	conn := connectRealtime(t, client, b, bKey)
	text := strings.Repeat("\x00", mailbox.MaxTextBytes)
	sendRealtime(t, client, a, aKey, "worst-case", b, text, http.StatusAccepted)
	frame := readRealtime(t, conn)
	if frame.Text != text {
		t.Fatal("encoded worst case was truncated")
	}
	ackRealtime(t, conn, frame)
	sendRealtime(t, client, a, aKey, "too-large", b, strings.Repeat("x", mailbox.MaxTextBytes+1), http.StatusRequestEntityTooLarge)
	sendRealtime(t, client, a, aKey, "stopped-pending", b, "pending", http.StatusAccepted)
	_ = readRealtime(t, conn)
	stopCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := s.stopMailboxStreams(stopCtx); err != nil {
		t.Fatal(err)
	}
	waitRealtimeSlot(t, s, b)
	msg, _ := s.mailboxStore.Get(ctx, "stopped-pending")
	if msg.State != mailbox.Queued {
		t.Fatal("shutdown lost in-flight unread work")
	}
	req := httptest.NewRequest("GET", "/api/mailbox/agents/"+b+"/events", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer "+bKey)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatal("stream registered after shutdown")
	}
}

func TestRealtimeRegistrationRacesShutdown(t *testing.T) {
	s, client := realtimeFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	const count = 12
	done := make(chan struct{}, count)
	start := make(chan struct{})
	for i := 0; i < count; i++ {
		agent, key, err := s.mailboxStore.ConnectAgent(ctx, fmt.Sprintf("race-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			defer func() { done <- struct{}{} }()
			<-start
			conn, _, err := websocket.Dial(ctx, "ws://127.0.0.1/api/mailbox/agents/"+agent+"/events", &websocket.DialOptions{HTTPClient: client, HTTPHeader: http.Header{"Authorization": {"Bearer " + key}}})
			if err == nil {
				_ = conn.CloseNow()
			}
		}()
	}
	close(start)
	if err := s.stopMailboxStreams(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < count; i++ {
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("launch racing shutdown did not exit")
		}
	}
	s.mailboxMu.Lock()
	active := len(s.mailboxConnections)
	s.mailboxMu.Unlock()
	if active != 0 {
		t.Fatal("shutdown lost to stream registration")
	}
}

func TestRealtimeDashboardOwnsMailboxWithoutBridge(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	s, err := New(config.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	// The CLI provisions through a separate local handle on this same database.
	path, _ := mailbox.DefaultPath()
	local, err := mailbox.Open(path, mailbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	a, key, err := local.ConnectAgent(context.Background(), "standalone")
	if err != nil {
		t.Fatal(err)
	}
	if s.chief != nil || !s.mailboxStore.AuthenticateAgent(context.Background(), a, key) {
		t.Fatal("mailbox depends on optional bridge configuration")
	}
	body, _ := json.Marshal(mailbox.SendRequest{ID: "standalone-send", To: a, Text: "offline"})
	req := httptest.NewRequest("POST", "/api/mailbox/agents/"+a+"/messages", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer "+key)
	req.Host = "127.0.0.1"
	rec := httptest.NewRecorder()
	s.server.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatal("standalone dashboard did not register authenticated mailbox routes")
	}
	if msg, _ := s.mailboxStore.Get(context.Background(), "standalone-send"); msg.State != mailbox.Queued {
		t.Fatal("offline message was not persisted")
	}
}

func TestRealtimeIdentityNeverDispatchesRuntime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	inst := instance.Instance{ID: "different-runtime-id", Name: "rt:b", Framework: adapter.FrameworkCodex, Status: instance.StatusRunning, ConfigPath: path}
	if target, err := mailboxInstanceTarget([]instance.Instance{inst}, "rt:b"); target != nil || err == nil {
		t.Fatal("connected identity resolved as a runtime")
	}
}

type realtimeBridgeAgent struct {
	started chan struct{}
	events  chan adapter.ChatEvent
}

func (a *realtimeBridgeAgent) Health(context.Context) (*adapter.HealthStatus, error) {
	return &adapter.HealthStatus{Alive: true}, nil
}
func (a *realtimeBridgeAgent) Status(context.Context) (*adapter.AgentStatus, error) {
	return &adapter.AgentStatus{BusyState: "idle"}, nil
}
func (a *realtimeBridgeAgent) StreamMailboxAttempt(context.Context, string, string, string) (<-chan adapter.ChatEvent, error) {
	a.started <- struct{}{}
	return a.events, nil
}
func (a *realtimeBridgeAgent) MailboxAttemptStatus(context.Context, string) (string, error) {
	return "handled", nil
}

func TestRealtimeSharedStoreWithActiveBridgePreservesDelivery(t *testing.T) {
	s, client := realtimeFixture(t)
	ctx := context.Background()
	a, aKey, err := s.mailboxStore.ConnectAgent(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	b, bKey, err := s.mailboxStore.ConnectAgent(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	crashed, crashedKey, err := s.mailboxStore.ConnectAgent(ctx, "crashed")
	if err != nil {
		t.Fatal(err)
	}
	conn := connectRealtime(t, client, b, bKey)
	sendRealtime(t, client, a, aKey, "pending-ack", b, "unread until ack", http.StatusAccepted)
	pending := readRealtime(t, conn)
	// A crashed dashboard leaves an expired generic lease. Bridge reconciliation
	// must preserve it for the WebSocket transport to reclaim after restart.
	if _, _, err := s.mailboxStore.Enqueue(ctx, "expired-realtime", crashed, a, "offline after crash"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.mailboxStore.Claim(ctx, crashed, "old-dashboard", time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	runtime := &realtimeBridgeAgent{started: make(chan struct{}, 1), events: make(chan adapter.ChatEvent, 1)}
	ingress := bridge.NewMailboxIngress(s.mailboxStore, func(_ context.Context, name string) (bridge.MailboxAgent, error) {
		if mailbox.IsRealtimeAgent(name) {
			t.Error("bridge scanned a realtime identity")
		}
		if name != "runtime" {
			return nil, errors.New("unavailable fixture target")
		}
		return runtime, nil
	})
	t.Cleanup(ingress.Close)
	bridgeKey := uuid.NewString()
	transport := bridge.NewServer(bridge.Config{BridgeTokenSHA256: bridge.HashToken(bridgeKey)}, nil, nil, nil)
	transport.AttachMailbox(ingress)
	request := httptest.NewRequest("POST", "/bridge/v1/mailbox", strings.NewReader(`{"message_id":"runtime-request","agent":"runtime","sender":"relay","text":"runtime fixture"}`))
	request.Header.Set("Authorization", "Bearer "+bridgeKey)
	response := httptest.NewRecorder()
	transport.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatal("bridge did not accept its own runtime message")
	}
	ingress.Start()
	select {
	case <-runtime.started:
	case <-time.After(time.Second):
		t.Fatal("active bridge worker did not dispatch its runtime message")
	}
	// Exercise the public reconciliation entry point while both transports are
	// active, as well as the worker scan above. It must leave ack/defer usable.
	for _, target := range []string{b, crashed} {
		if err := ingress.ReconcileTarget(ctx, target, nil); err != nil {
			t.Fatal(err)
		}
	}
	if msg, _ := s.mailboxStore.Get(ctx, pending.ID); msg.State != mailbox.Leased {
		t.Fatal("bridge changed an outstanding WebSocket lease")
	}
	runtime.events <- adapter.ChatEvent{Type: "done"}
	deadline := time.Now().Add(time.Second)
	for {
		msg, err := s.mailboxStore.Get(ctx, "runtime-request")
		if err != nil {
			t.Fatal(err)
		}
		if msg.State == mailbox.Handled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("transport isolation regressed runtime delivery")
		}
		time.Sleep(time.Millisecond)
	}
	ackRealtime(t, conn, pending)
	recovered := connectRealtime(t, client, crashed, crashedKey)
	frame := readRealtime(t, recovered)
	if frame.ID != "expired-realtime" {
		t.Fatal("bridge stranded the crashed dashboard's message")
	}
	ackRealtime(t, recovered, frame)
	sendRealtime(t, client, a, aKey, "disconnect-pending", b, "keep unread", http.StatusAccepted)
	frame = readRealtime(t, conn)
	if err := ingress.ReconcileTarget(ctx, b, runtime); err != nil {
		t.Fatal(err)
	}
	_ = conn.CloseNow()
	waitRealtimeSlot(t, s, b)
	if msg, _ := s.mailboxStore.Get(ctx, frame.ID); msg.State != mailbox.Queued {
		t.Fatal("bridge stranded disconnect cleanup")
	}
	conn = connectRealtime(t, client, b, bKey)
	frame = readRealtime(t, conn)
	if frame.ID != "disconnect-pending" {
		t.Fatal("reconnect duplicated acknowledged work")
	}
	ackRealtime(t, conn, frame)
}
