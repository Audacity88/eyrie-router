package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/mailbox"
	"github.com/google/uuid"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

type mailboxTestListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *mailboxTestListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *mailboxTestListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *mailboxTestListener) Addr() net.Addr { return &net.TCPAddr{} }

func mailboxCLIClient(t *testing.T, handler http.Handler) *http.Client {
	t.Helper()
	l := &mailboxTestListener{conns: make(chan net.Conn), done: make(chan struct{})}
	srv := &http.Server{Handler: handler}
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(l) }()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		client, peer := net.Pipe()
		select {
		case l.conns <- peer:
			return client, nil
		case <-ctx.Done():
			_ = client.Close()
			_ = peer.Close()
			return nil, ctx.Err()
		}
	}}
	t.Cleanup(func() { transport.CloseIdleConnections(); _ = srv.Close(); _ = l.Close(); <-done })
	return &http.Client{Transport: transport}
}

type failingMailboxOutput struct{}

func (failingMailboxOutput) Write([]byte) (int, error) {
	return 0, errors.New("fixture output failure")
}

func TestConnectAgentSetupLineWorksInOneStep(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	command := newConnectAgentCommand()
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetArgs([]string{"fixture"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(strings.TrimSpace(output.String()), "'")
	if len(parts) != 5 || parts[0] != "EYRIE_AGENT_URL=" || parts[2] != " EYRIE_AGENT_KEY=" || parts[4] != " eyrie mailbox listen" {
		t.Fatal("connect action did not yield one copyable setup line")
	}
	endpoint, key := parts[1], parts[3]
	t.Setenv("EYRIE_AGENT_URL", endpoint)
	t.Setenv("EYRIE_AGENT_KEY", key)
	if _, _, err := mailboxCredentials(); err != nil {
		t.Fatal(err)
	}
	path, _ := mailbox.DefaultPath()
	store, err := mailbox.Open(path, mailbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, test := range []struct {
		name    string
		output  io.Writer
		wantAck bool
	}{
		{"receives-and-acks", nil, true},
		{"output-failure-does-not-ack", failingMailboxOutput{}, false},
		{"short-output-does-not-ack", shortMailboxSetupOutput{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			received := make(chan bool, 1)
			client := mailboxCLIClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/mailbox/agents/rt:fixture/events" || !store.AuthenticateAgent(r.Context(), "rt:fixture", strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) {
					http.Error(w, "wrong setup", http.StatusUnauthorized)
					return
				}
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				ctx, cancel := context.WithTimeout(r.Context(), time.Second)
				defer cancel()
				receipt := uuid.NewString()
				_ = wsjson.Write(ctx, conn, mailbox.Frame{Type: "message", ID: "fixture-message", Sender: "rt:sender", Text: strings.Repeat("\x00", mailbox.MaxTextBytes), Receipt: receipt})
				var ack mailbox.Frame
				err = wsjson.Read(ctx, conn, &ack)
				received <- err == nil && ack.Type == "ack" && ack.ID == "fixture-message" && ack.Receipt == receipt
			}))
			var lines bytes.Buffer
			var writer io.Writer = &lines
			if test.output != nil {
				writer = test.output
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = listenMailbox(ctx, endpoint, key, client, writer)
			select {
			case acked := <-received:
				if acked != test.wantAck {
					t.Fatal("ack did not follow successful output")
				}
			case <-ctx.Done():
				t.Fatal("setup line failed to reach the fixture")
			}
			if test.wantAck && (!strings.Contains(lines.String(), "fixture-message") || strings.Contains(lines.String(), "receipt")) {
				t.Fatal("listener output missing message or exposing receipt")
			}
		})
	}
}

func TestMailboxSendKeepsCredentialsAtSetupDestination(t *testing.T) {
	key := uuid.NewString()
	t.Setenv("EYRIE_AGENT_URL", "ws://127.0.0.1/api/mailbox/agents/rt:sender/events")
	t.Setenv("EYRIE_AGENT_KEY", key)
	calls := 0
	client := mailboxCLIClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/api/mailbox/agents/rt:sender/messages" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("send changed the setup identity or credential destination")
		}
		var request mailbox.SendRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.ID != "retry-id" || request.To != "rt:recipient" || request.Text != "fixture text" {
			t.Error("send did not preserve the stable ID, recipient or text")
		}
		http.Redirect(w, r, "/redirect-target", http.StatusTemporaryRedirect)
	}))
	original := http.DefaultClient
	http.DefaultClient = client
	defer func() { http.DefaultClient = original }()
	command := newMailboxCommand()
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"send", "rt:recipient", "fixture text", "--id", "retry-id"})
	if err := command.Execute(); err == nil {
		t.Fatal("send treated a redirect as accepted dispatch")
	}
	if calls != 1 {
		t.Fatal("agent credential followed a redirect")
	}
}

type shortMailboxSetupOutput struct{}

func (shortMailboxSetupOutput) Write(p []byte) (int, error) { return len(p) / 2, nil }

func TestConnectAgentFailedSetupOutputIsRetryable(t *testing.T) {
	for _, test := range []struct {
		name   string
		writer io.Writer
	}{
		{"write-error", failingMailboxOutput{}},
		{"short-write", shortMailboxSetupOutput{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			path, err := mailbox.DefaultPath()
			if err != nil {
				t.Fatal(err)
			}
			store, err := mailbox.Open(path, mailbox.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ctx := context.Background()
			if _, _, err := store.Enqueue(ctx, "unread-setup", "rt:retryable", "rt:sender", "@retryable unread"); err != nil {
				t.Fatal(err)
			}
			command := newConnectAgentCommand()
			command.SetOut(test.writer)
			command.SetErr(io.Discard)
			command.SetArgs([]string{"retryable"})
			if err := command.Execute(); err == nil {
				t.Fatal("failed setup output was accepted")
			}
			if registered, err := store.ConnectedAgent(ctx, "rt:retryable"); err != nil || registered {
				t.Fatal("failed setup permanently registered identity")
			}
			msg, err := store.Get(ctx, "unread-setup")
			if err != nil || msg.State != mailbox.Queued || msg.Attempts != 0 {
				t.Fatal("setup failure consumed unread work")
			}
			var output bytes.Buffer
			command = newConnectAgentCommand()
			command.SetOut(&output)
			command.SetErr(io.Discard)
			command.SetArgs([]string{"retryable"})
			if err := command.Execute(); err != nil {
				t.Fatal("failed setup was not retryable", err)
			}
			parts := strings.Split(strings.TrimSpace(output.String()), "'")
			if len(parts) != 5 || !store.AuthenticateAgent(ctx, "rt:retryable", parts[3]) {
				t.Fatal("retry did not publish a usable credential")
			}
			msg, err = store.Claim(ctx, "rt:retryable", "fixture", time.Minute)
			if err != nil || msg.ID != "unread-setup" {
				t.Fatal("retry lost queued mentions")
			}
		})
	}
}

func TestMailboxSendOutputFailureRetainsRetryID(t *testing.T) {
	key := uuid.NewString()
	t.Setenv("EYRIE_AGENT_URL", "ws://127.0.0.1/api/mailbox/agents/rt:sender/events")
	t.Setenv("EYRIE_AGENT_KEY", key)
	accepted := make(chan string, 1)
	client := mailboxCLIClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request mailbox.SendRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		accepted <- request.ID
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": request.ID})
	}))
	original := http.DefaultClient
	http.DefaultClient = client
	defer func() { http.DefaultClient = original }()
	command := newMailboxCommand()
	command.SetOut(failingMailboxOutput{})
	command.SetErr(io.Discard)
	command.SetArgs([]string{"send", "rt:recipient", "fixture text"})
	err := command.Execute()
	id := <-accepted
	if err == nil || !strings.Contains(err.Error(), "--id "+id) {
		t.Fatal("accepted send lost the only recoverable retry ID after output failed")
	}
}
