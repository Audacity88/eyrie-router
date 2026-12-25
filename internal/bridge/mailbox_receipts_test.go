package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/mailbox"
)

func TestMailboxReceiptLookupAcceptsSlashContainingIDs(t *testing.T) {
	_, _, s := mailboxFixture(t, filepath.Join(t.TempDir(), "mailbox.db"), &mailboxFake{})
	for _, id := range []string{"relay/task-1", "relay/task-1/", "/"} {
		body := strings.Replace(mailboxJSON, "stable-1", id, 1)
		if w := mailboxPost(s, body, testToken); w.Code != http.StatusAccepted {
			t.Fatalf("enqueue %q: %d", id, w.Code)
		}
		for _, pathID := range []string{id, url.PathEscape(id)} {
			if w := mailboxGet(s, pathID, ""); w.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated receipt %q: %d", pathID, w.Code)
			}
			w := mailboxGet(s, pathID, testToken)
			var receipt mailbox.Receipt
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt.RequestID != id || receipt.State != mailbox.Queued {
				t.Fatalf("lookup %q: %d %s", pathID, w.Code, w.Body.String())
			}
		}
	}
}

func TestMailboxRejectedDispatchBacksOffDeadLettersAndUnblocksTarget(t *testing.T) {
	now := time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC)
	store, err := mailbox.Open(filepath.Join(t.TempDir(), "mailbox.db"), mailbox.Options{
		MaxAttempts: 2, Now: func() time.Time { return now }, Backoff: func(int) time.Duration { return time.Minute },
	})
	if err != nil {
		t.Fatal(err)
	}
	a := &mailboxFake{alive: true, startErr: adapter.ErrMailboxNotAccepted}
	m := NewMailboxIngress(store, func(context.Context, string) (MailboxAgent, error) { return a, nil })
	t.Cleanup(func() { m.Close(); _ = store.Close() })
	s := NewServer(Config{BridgeTokenSHA256: HashToken(testToken)}, nil, nil, nil)
	s.AttachMailbox(m)
	mailboxPost(s, mailboxJSON, testToken)
	m.scan()
	m.wg.Wait()
	mailboxWait(t, store, mailbox.Queued, 1)
	msg, err := store.Get(context.Background(), "stable-1")
	if err != nil || !msg.NextAttemptAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("rejection backoff: %+v %v", msg, err)
	}
	m.scan()
	m.wg.Wait()
	a.mu.Lock()
	calls := a.calls
	a.mu.Unlock()
	if calls != 1 {
		t.Fatalf("retried before backoff: %d", calls)
	}
	now = now.Add(time.Minute)
	m.scan()
	m.wg.Wait()
	mailboxWait(t, store, mailbox.Dead, 2)
	mailboxPost(s, strings.Replace(mailboxJSON, "stable-1", "next-request", 1), testToken)
	m.scan()
	m.wg.Wait()
	next, err := store.Get(context.Background(), "next-request")
	if err != nil || next.State != mailbox.Queued || next.Attempts != 1 {
		t.Fatalf("rejection permanently blocked target: %+v %v", next, err)
	}
}

func mailboxGet(s *Server, id, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/bridge/v1/mailbox/"+id, nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestMailboxReceiptLookupQueuedHandledAndDeadLetter(t *testing.T) {
	a := &mailboxFake{alive: true, stream: make(chan adapter.ChatEvent, 1)}
	_, m, s := mailboxFixture(t, filepath.Join(t.TempDir(), "mailbox.db"), a)
	mailboxPost(s, mailboxJSON, testToken)
	if w := mailboxGet(s, "stable-1", ""); w.Code != 401 {
		t.Fatalf("unauthenticated receipt: %d", w.Code)
	}
	if w := mailboxGet(s, "missing", testToken); w.Code != 404 {
		t.Fatalf("missing receipt: %d", w.Code)
	}
	read := func(want mailbox.State) mailbox.Receipt {
		t.Helper()
		w := mailboxGet(s, "stable-1", testToken)
		var receipt mailbox.Receipt
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt.State != want || receipt.RequestID != "stable-1" {
			t.Fatalf("receipt: %d %s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "review the card") || strings.Contains(w.Body.String(), "private") {
			t.Fatal("receipt exposed content")
		}
		return receipt
	}
	read(mailbox.Queued)
	a.stream <- adapter.ChatEvent{Type: "done"}
	m.scan()
	m.wg.Wait()
	r := read(mailbox.Handled)
	if len(r.Attempts) != 1 || r.AttemptID == "" || r.Attempts[0].DeliveredAt.IsZero() || r.Attempts[0].HandledAt.IsZero() {
		t.Fatalf("missing receipts: %+v", r)
	}
	// A bounded store with one confirmed failure makes dead-letter visible.
	path := filepath.Join(t.TempDir(), "dead.db")
	deadStore, err := mailbox.Open(path, mailbox.Options{MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer deadStore.Close()
	deadIngress := NewMailboxIngress(deadStore, nil)
	defer deadIngress.Close()
	s.AttachMailbox(deadIngress)
	mailboxPost(s, mailboxJSON, testToken)
	msg, err := deadStore.ClaimDelivery(context.Background(), "codex", "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deadStore.RecordDelivery(context.Background(), msg.ID, msg.LeaseToken, "failed"); err != nil {
		t.Fatal(err)
	}
	read(mailbox.Dead)
}

func TestMailboxUncertainAcceptanceAndClosedStreamBlockResend(t *testing.T) {
	for _, mode := range []string{"timeout", "closed"} {
		t.Run(mode, func(t *testing.T) {
			a := &mailboxFake{alive: true, outcome: "unknown", stream: make(chan adapter.ChatEvent)}
			if mode == "timeout" {
				a.startErr = context.DeadlineExceeded
			} else {
				close(a.stream)
			}
			st, m, s := mailboxFixture(t, filepath.Join(t.TempDir(), "mailbox.db"), a)
			mailboxPost(s, mailboxJSON, testToken)
			m.scan()
			m.wg.Wait()
			mailboxWait(t, st, mailbox.Unknown, 1)
			for i := 0; i < 3; i++ {
				mailboxPost(s, mailboxJSON, testToken)
				m.scan()
				m.wg.Wait()
			}
			a.mu.Lock()
			calls := a.calls
			a.mu.Unlock()
			if calls != 1 {
				t.Fatalf("uncertain attempt redispatched %d times", calls)
			}
		})
	}
}

func TestMailboxRestartReconcilesLiveThenHandledWithoutDispatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mailbox.db")
	a := &mailboxFake{alive: true, outcome: "live"}
	st, m, s := mailboxFixture(t, path, a)
	mailboxPost(s, mailboxJSON, testToken)
	first, err := st.ClaimDelivery(context.Background(), "codex", "old-worker", time.Nanosecond)
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	_ = st.Close()
	st, m, s = mailboxFixture(t, path, a)
	for i := 0; i < 3; i++ {
		m.scan()
		m.wg.Wait()
	}
	mailboxWait(t, st, mailbox.Delivered, 1)
	a.mu.Lock()
	a.outcome = "handled"
	a.mu.Unlock()
	m.scan()
	m.wg.Wait()
	mailboxWait(t, st, mailbox.Handled, 1)
	mailboxPost(s, mailboxJSON, testToken)
	m.scan()
	m.wg.Wait()
	r, err := st.DeliveryReceipt(context.Background(), "stable-1")
	if err != nil || len(r.Attempts) != 1 || r.AttemptID != first.LeaseToken {
		t.Fatalf("reconciled identity: %+v %v", r, err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.calls != 0 {
		t.Fatalf("restart redispatched %d times", a.calls)
	}
}

func TestMailboxRestartWithoutEvidenceBecomesUnknownAndConfirmedFailureBacksOff(t *testing.T) {
	st, m, s := mailboxFixture(t, filepath.Join(t.TempDir(), "mailbox.db"), &mailboxFake{alive: true})
	mailboxPost(s, mailboxJSON, testToken)
	first, err := st.ClaimDelivery(context.Background(), "codex", "old-worker", time.Nanosecond)
	if err != nil {
		t.Fatal(err)
	}
	m.scan()
	m.wg.Wait()
	mailboxWait(t, st, mailbox.Unknown, 1)
	a := &mailboxFake{outcome: "failed"}
	if err := m.ReconcileTarget(context.Background(), "codex", a); err != nil {
		t.Fatal(err)
	}
	mailboxWait(t, st, mailbox.Queued, 1)
	msg, err := st.Get(context.Background(), first.ID)
	if err != nil || !msg.NextAttemptAt.After(time.Now()) {
		t.Fatalf("missing backoff: %+v %v", msg, err)
	}
	if _, err := st.ClaimDelivery(context.Background(), "codex", "worker", time.Minute); !errors.Is(err, mailbox.ErrNotFound) {
		t.Fatalf("early retry: %v", err)
	}
}

func TestMailboxBridgeExcludesRealtimeNamespace(t *testing.T) {
	st, m, s := mailboxFixture(t, filepath.Join(t.TempDir(), "mailbox.db"), &mailboxFake{alive: true})
	ctx := context.Background()
	for _, lease := range []time.Duration{0, time.Minute, time.Nanosecond} {
		id := fmt.Sprintf("realtime-%d", lease)
		agent := "rt:" + id
		if _, _, err := st.Enqueue(ctx, id, agent, "rt:sender", "unread"); err != nil {
			t.Fatal(err)
		}
		before, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if lease > 0 {
			before, err = st.Claim(ctx, agent, "websocket", lease)
			if err != nil {
				t.Fatal(err)
			}
		}
		m.scan()
		m.wg.Wait()
		if err := m.ReconcileTarget(ctx, agent, nil); err != nil {
			t.Fatal(err)
		}
		m.deliver(agent, &mailboxFake{alive: true})
		after, err := st.Get(ctx, id)
		if err != nil || after.State != before.State || after.LeaseToken != before.LeaseToken || after.Attempts != before.Attempts {
			t.Fatal("bridge changed a realtime queue or lease")
		}
		if lease > 0 {
			if _, err := st.Ack(ctx, id, before.LeaseToken); err != nil {
				t.Fatal("bridge stranded realtime acknowledgement", err)
			}
		}
	}
	// The bridge must also refuse its incompatible runtime payload for rt: recipients.
	body := strings.Replace(mailboxJSON, `"agent":"codex"`, `"agent":"rt:unprovisioned"`, 1)
	if w := mailboxPost(s, body, testToken); w.Code != http.StatusBadRequest {
		t.Fatal("bridge accepted a runtime envelope into a realtime queue")
	}
	if _, err := st.Get(ctx, "stable-1"); !errors.Is(err, mailbox.ErrNotFound) {
		t.Fatal("rejected bridge enqueue persisted a realtime message")
	}
}
