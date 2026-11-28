package mailbox

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConnectAgentPreservesUnreadAndDurableIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mailbox.db")
	store, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, _, err = store.Enqueue(ctx, "unread-mention", "rt:b", "rt:a", "@b unread mention")
	if err != nil {
		t.Fatal(err)
	}
	agent, key, err := store.ConnectAgent(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	if agent != "rt:b" || !store.AuthenticateAgent(ctx, agent, key) || store.AuthenticateAgent(ctx, "b", key) || store.AuthenticateAgent(ctx, "rt:a", key) {
		t.Fatal("credential is not bound to the exact mailbox identity")
	}
	if _, _, err := store.ConnectAgent(ctx, "b"); err == nil {
		t.Fatal("duplicate provisioning replaced the key")
	}
	msg, err := store.Get(ctx, "unread-mention")
	if err != nil || msg.State != Queued || msg.Attempts != 0 || !msg.DeliveredAt.IsZero() {
		t.Fatal("connect consumed an unread mention")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if !store.AuthenticateAgent(ctx, agent, key) {
		t.Fatal("identity did not survive restart")
	}
	msg, err = store.Claim(ctx, agent, "fixture", time.Minute)
	if err != nil || msg.ID != "unread-mention" {
		t.Fatal("unread mention is not deliverable")
	}
}

func TestRealtimeNotificationAndEncodedBounds(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "mailbox.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	wake, unsubscribe := store.Subscribe("rt:b")
	defer unsubscribe()
	text := strings.Repeat("\x00", MaxTextBytes)
	_, _, err = store.Enqueue(ctx, "request", "rt:b", "rt:a", text)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("enqueue did not wake subscriber")
	}
	encoded, err := json.Marshal(Frame{Type: "message", ID: strings.Repeat("x", 128), Sender: "rt:" + strings.Repeat("x", 64), Text: text, Receipt: strings.Repeat("x", 36)})
	if err != nil || len(encoded) > MaxFrameBytes {
		t.Fatal("encoded worst case exceeds frame bound")
	}
	msg, err := store.Claim(ctx, "rt:b", "fixture", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	at, err := store.NextReadyAt(ctx, "rt:b")
	if err != nil || !at.Equal(msg.LeaseUntil) {
		t.Fatal("crash recovery does not schedule the lease expiry")
	}
}

func TestConnectAgentSetupFailureRollsBackOnlyNewIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mailbox.db")
	store, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	observer, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	ctx := context.Background()
	a, key, err := store.ConnectAgent(ctx, "existing")
	if err != nil {
		t.Fatal(err)
	}
	called := false
	publish := func(agent, key string) error { called = true; return errors.New("fixture publish failure") }
	if err := store.ConnectAgentWithSetup(ctx, "existing", publish); err == nil || called {
		t.Fatal("existing identity was overwritten or republished")
	}
	if !observer.AuthenticateAgent(ctx, a, key) {
		t.Fatal("failed provisioning changed an existing credential")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	err = store.ConnectAgentWithSetup(ctx, "canceled", func(agent, key string) error {
		if observer.AuthenticateAgent(context.Background(), agent, key) {
			t.Error("uncommitted key became active before publication succeeded")
		}
		cancel()
		return nil
	})
	if err == nil {
		t.Fatal("canceled registration committed")
	}
	present, err := observer.ConnectedAgent(context.Background(), "rt:canceled")
	if err != nil || present {
		t.Fatal("canceled setup stranded a registered identity")
	}
	if _, _, err := store.ConnectAgent(context.Background(), "canceled"); err != nil {
		t.Fatal("canceled setup could not be retried")
	}
}
