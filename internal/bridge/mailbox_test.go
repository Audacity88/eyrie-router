package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/mailbox"
)

type mailboxFake struct {
	mu         sync.Mutex
	alive      bool
	busy       bool
	raceBusy   bool
	calls      int
	prompt     string
	session    string
	stream     chan adapter.ChatEvent
	observed   chan string
	outcome    string
	startErr   error
	attemptIDs []string
}

func (a *mailboxFake) Health(context.Context) (*adapter.HealthStatus, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return &adapter.HealthStatus{Alive: a.alive}, nil
}
func (a *mailboxFake) Status(context.Context) (*adapter.AgentStatus, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	state := "idle"
	if a.busy {
		state = "busy"
	}
	if a.observed != nil {
		select {
		case a.observed <- state:
		default:
		}
	}
	return &adapter.AgentStatus{BusyState: state}, nil
}
func (a *mailboxFake) StreamMailboxAttempt(_ context.Context, prompt, session, attemptID string) (<-chan adapter.ChatEvent, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.busy || a.raceBusy {
		return nil, adapter.ErrMailboxBusy
	}
	a.calls++
	a.attemptIDs = append(a.attemptIDs, attemptID)
	if a.startErr != nil {
		return nil, a.startErr
	}
	a.prompt, a.session = prompt, session
	return a.stream, nil
}

func (a *mailboxFake) MailboxAttemptStatus(context.Context, string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.outcome != "" {
		return a.outcome, nil
	}
	if a.calls > 0 {
		return "live", nil
	}
	return "unknown", nil
}

func mailboxFixture(t *testing.T, path string, a *mailboxFake) (*mailbox.Store, *MailboxIngress, *Server) {
	t.Helper()
	store, err := mailbox.Open(path, mailbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	m := NewMailboxIngress(store, func(context.Context, string) (MailboxAgent, error) { return a, nil })
	s := NewServer(Config{BridgeTokenSHA256: HashToken(testToken)}, nil, nil, nil)
	s.AttachMailbox(m)
	t.Cleanup(func() { m.Close(); _ = store.Close() })
	return store, m, s
}

func mailboxPost(s *Server, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/bridge/v1/mailbox", strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

const mailboxJSON = `{"message_id":"stable-1","agent":"codex","sender":"relay","text":"review the card"}`

func TestMailboxIngressAuthenticationDuplicateAndConflict(t *testing.T) {
	st, _, s := mailboxFixture(t, filepath.Join(t.TempDir(), "mailbox.db"), &mailboxFake{})
	for _, tok := range []string{"", "incorrect"} {
		if w := mailboxPost(s, mailboxJSON, tok); w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated status = %d", w.Code)
		}
	}
	if agents, err := st.PendingAgents(context.Background()); err != nil || len(agents) != 0 {
		t.Fatalf("unauthenticated enqueue: %v %v", agents, err)
	}
	for i := 0; i < 2; i++ {
		w := mailboxPost(s, mailboxJSON, testToken)
		var receipt struct {
			Accepted  bool   `json:"accepted"`
			Duplicate bool   `json:"duplicate"`
			Hash      string `json:"content_sha256"`
			State     string `json:"state"`
		}
		if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &receipt) != nil {
			t.Fatalf("acceptance: %d %s", w.Code, w.Body.String())
		}
		if !receipt.Accepted || receipt.Duplicate != (i == 1) || receipt.State != "accepted" || receipt.Hash != mailboxHash("codex", "relay", "mailbox", "review the card") {
			t.Fatalf("receipt = %+v", receipt)
		}
		if strings.Contains(w.Body.String(), "executed") || strings.Contains(w.Body.String(), "delivered") {
			t.Fatalf("queue acceptance claims execution: %s", w.Body.String())
		}
	}
	for _, changed := range []string{
		strings.Replace(mailboxJSON, "review the card", "changed text", 1),
		strings.Replace(mailboxJSON, "relay", "other sender", 1),
		strings.Replace(mailboxJSON, "codex", "other agent", 1),
		strings.Replace(mailboxJSON, `"text":`, `"session_key":"other-session","text":`, 1),
	} {
		if w := mailboxPost(s, changed, testToken); w.Code != http.StatusConflict {
			t.Fatalf("changed content accepted: %d %s", w.Code, w.Body.String())
		}
	}
	messages, err := st.List(context.Background(), "codex")
	if err != nil || len(messages) != 1 || messages[0].Attempts != 0 {
		t.Fatalf("duplicate rows = %+v %v", messages, err)
	}
	var stored mailboxBody
	if json.Unmarshal([]byte(messages[0].Body), &stored) != nil || stored.Hash == "" {
		t.Fatal("hash was not durable")
	}
	if routeLabel("/bridge/v1/mailbox") != "mailbox" {
		t.Fatal("mailbox access log route is not labelled")
	}
}

func TestMailboxIngressValidationAndIsolation(t *testing.T) {
	st, _, s := mailboxFixture(t, filepath.Join(t.TempDir(), "mailbox.db"), &mailboxFake{})
	for _, body := range []string{mailboxJSON + `{}`, strings.Replace(mailboxJSON, `"text":`, `"unknown":true,"text":`, 1), strings.Replace(mailboxJSON, "stable-1", "", 1), strings.Replace(mailboxJSON, "review the card", "", 1)} {
		if w := mailboxPost(s, body, testToken); w.Code != http.StatusBadRequest {
			t.Fatalf("bad input: %d %s", w.Code, w.Body.String())
		}
	}
	big := strings.Replace(mailboxJSON, "review the card", strings.Repeat("x", maxReplyBytes+1), 1)
	if w := mailboxPost(s, big, testToken); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize text: %d", w.Code)
	}
	for path, status := range map[string]int{"/bridge/v1/mailbox": 405, "/bridge/v1/mailbox/": 404, "/api/agents": 404} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+testToken)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: %d, want %d", path, w.Code, status)
		}
	}
	if agents, _ := st.PendingAgents(context.Background()); len(agents) != 0 {
		t.Fatalf("invalid input persisted: %v", agents)
	}
}

func mailboxWait(t *testing.T, st *mailbox.Store, want mailbox.State, attempts int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msg, err := st.Get(context.Background(), "stable-1")
		if err == nil && msg.State == want && msg.Attempts == attempts {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	msg, err := st.Get(context.Background(), "stable-1")
	t.Fatalf("message = %+v %v, want %s attempts=%d", msg, err, want, attempts)
}

func TestMailboxRestartOfflineBusyThenIdleDispatchesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mailbox.db")
	a := &mailboxFake{stream: make(chan adapter.ChatEvent, 1), observed: make(chan string, 10)}
	st, m, s := mailboxFixture(t, path, a)
	if w := mailboxPost(s, mailboxJSON, testToken); w.Code != 202 {
		t.Fatalf("enqueue status %d", w.Code)
	}
	m.scan() // offline: not claimed
	m.wg.Wait()
	mailboxWait(t, st, mailbox.Queued, 0)
	m.Close()
	_ = st.Close()
	<-a.observed
	st, m, s = mailboxFixture(t, path, a)
	a.mu.Lock()
	a.alive, a.busy = true, true
	a.mu.Unlock()
	m.Start() // busy after restart: still not claimed
	select {
	case state := <-a.observed:
		if state != "busy" {
			t.Fatalf("startup state = %s", state)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not poll busy target")
	}
	mailboxWait(t, st, mailbox.Queued, 0)
	a.mu.Lock()
	a.busy = false
	a.mu.Unlock()
	// No wake hint: the periodic scan must detect this idle transition.
	mailboxWait(t, st, mailbox.Delivered, 1)
	m.notify()
	m.notify()
	if w := mailboxPost(s, mailboxJSON, testToken); w.Code != 202 {
		t.Fatalf("duplicate during dispatch: %d", w.Code)
	}
	a.stream <- adapter.ChatEvent{Type: "done"}
	mailboxWait(t, st, mailbox.Handled, 1)
	m.notify()
	m.Close()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.calls != 1 || a.session != "mailbox" || !strings.Contains(a.prompt, "stable-1") || !strings.Contains(a.prompt, "review the card") {
		t.Fatalf("calls=%d session=%q prompt=%q", a.calls, a.session, a.prompt)
	}
}

func TestMailboxBusyRaceRefundsClaim(t *testing.T) {
	a := &mailboxFake{alive: true, raceBusy: true}
	st, m, s := mailboxFixture(t, filepath.Join(t.TempDir(), "mailbox.db"), a)
	mailboxPost(s, mailboxJSON, testToken)
	m.scan()
	m.wg.Wait()
	mailboxWait(t, st, mailbox.Queued, 0)
}

func TestMailboxLifecycleChangeBeforeDispatchDefers(t *testing.T) {
	for _, stopAfterResolution := range []int{1, 2} {
		name := "before-claim"
		if stopAfterResolution == 2 {
			name = "during-claim"
		}
		t.Run(name, func(t *testing.T) {
			a := &mailboxFake{alive: true, stream: make(chan adapter.ChatEvent, 1)}
			a.stream <- adapter.ChatEvent{Type: "done"}
			st, m, s := mailboxFixture(t, filepath.Join(t.TempDir(), "mailbox.db"), a)
			eligible, resolutions := true, 0
			m.resolve = func(context.Context, string) (MailboxAgent, error) {
				if !eligible {
					return nil, errors.New("target stopped")
				}
				resolutions++
				if resolutions == stopAfterResolution {
					// Return the adapter resolved just before the lifecycle changed.
					eligible = false
				}
				return a, nil
			}
			if w := mailboxPost(s, mailboxJSON, testToken); w.Code != http.StatusAccepted {
				t.Fatalf("enqueue: HTTP %d", w.Code)
			}
			for range 2 {
				m.scan()
				m.wg.Wait()
				mailboxWait(t, st, mailbox.Queued, 0)
			}
			a.mu.Lock()
			calls := a.calls
			a.mu.Unlock()
			if calls != 0 {
				t.Fatalf("stopped target dispatched %d times", calls)
			}
			eligible = true
			m.scan()
			m.wg.Wait()
			mailboxWait(t, st, mailbox.Handled, 1)
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.calls != 1 {
				t.Fatalf("eligible idle target dispatched %d times", a.calls)
			}
		})
	}
}

func TestMailboxIntermediateErrorThenDoneAcknowledgesOnce(t *testing.T) {
	a := &mailboxFake{alive: true, stream: make(chan adapter.ChatEvent, 3)}
	a.stream <- adapter.ChatEvent{Type: "error", Error: "intermediate notification"}
	a.stream <- adapter.ChatEvent{Type: "delta", Content: "continued response"}
	a.stream <- adapter.ChatEvent{Type: "done"}
	st, m, s := mailboxFixture(t, filepath.Join(t.TempDir(), "mailbox.db"), a)
	if w := mailboxPost(s, mailboxJSON, testToken); w.Code != http.StatusAccepted {
		t.Fatalf("enqueue status = %d", w.Code)
	}
	m.scan()
	m.wg.Wait()
	mailboxWait(t, st, mailbox.Handled, 1)
	msg, err := st.Get(context.Background(), "stable-1")
	if err != nil || msg.LastError != "" || msg.DeliveredAt.IsZero() {
		t.Fatalf("successful receipt = %+v %v", msg, err)
	}
	// Neither a repeat wake nor duplicate ingress may replay this turn.
	if w := mailboxPost(s, mailboxJSON, testToken); w.Code != http.StatusAccepted {
		t.Fatalf("duplicate status = %d", w.Code)
	}
	m.scan()
	m.wg.Wait()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.calls != 1 {
		t.Fatalf("dispatched %d times", a.calls)
	}
}

func TestMailboxStreamFailureDoesNotAck(t *testing.T) {
	for _, terminal := range []string{"error", "closed"} {
		t.Run(terminal, func(t *testing.T) {
			a := &mailboxFake{alive: true, stream: make(chan adapter.ChatEvent, 1), outcome: "failed"}
			if terminal == "error" {
				a.stream <- adapter.ChatEvent{Type: "error", Error: "private error text"}
			}
			close(a.stream)
			st, m, s := mailboxFixture(t, filepath.Join(t.TempDir(), "mailbox.db"), a)
			mailboxPost(s, mailboxJSON, testToken)
			m.scan()
			m.wg.Wait()
			mailboxWait(t, st, mailbox.Queued, 1)
			msg, _ := st.Get(context.Background(), "stable-1")
			if msg.LastError != "dispatch failed" || msg.DeliveredAt.IsZero() {
				t.Fatalf("failure receipt: %+v", msg)
			}
		})
	}
}

func TestMailboxShutdownMarksUnknownAndCompetingWorkersDoNotDoubleDispatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mailbox.db")
	a := &mailboxFake{alive: true, stream: make(chan adapter.ChatEvent)}
	st, m, s := mailboxFixture(t, path, a)
	_, other, _ := mailboxFixture(t, path, a)
	mailboxPost(s, mailboxJSON, testToken)
	var wg sync.WaitGroup
	for _, worker := range []*MailboxIngress{m, other} {
		wg.Add(1)
		go func(worker *MailboxIngress) { defer wg.Done(); worker.scan() }(worker)
	}
	wg.Wait()
	mailboxWait(t, st, mailbox.Delivered, 1)
	m.Close()
	other.Close()
	msg, _ := st.Get(context.Background(), "stable-1")
	if msg.State != mailbox.Unknown || msg.DeliveredAt.IsZero() {
		t.Fatalf("shutdown did not preserve uncertainty: %+v", msg)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.calls != 1 {
		t.Fatalf("competing workers dispatched %d times", a.calls)
	}
}

func TestMailboxPersistenceFailureDoesNotWake(t *testing.T) {
	st, m, s := mailboxFixture(t, filepath.Join(t.TempDir(), "mailbox.db"), &mailboxFake{alive: true})
	_ = st.Close()
	if w := mailboxPost(s, mailboxJSON, testToken); w.Code != 500 {
		t.Fatalf("closed store accepted message: %d", w.Code)
	}
	select {
	case <-m.wake:
		t.Fatal("wake happened without persistence")
	default:
	}
	if _, err := st.Get(context.Background(), "stable-1"); errors.Is(err, mailbox.ErrNotFound) || err == nil {
		t.Fatalf("expected closed store error: %v", err)
	}
}
