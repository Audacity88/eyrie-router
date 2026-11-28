package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

func stateSubscriptionFixture(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if _, _, err := runStateCommand("project", "create", "demo", "Demonstration project"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runStateCommand("agent", "add", "watcher"); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestStateSubscribeCLI(t *testing.T) {
	stateSubscriptionFixture(t)
	add := func(sections, ref string) {
		t.Helper()
		out, warning, err := runStateCommand("subscribe", "add", "--project", "demo", "--agent", "watcher", "--sections", sections, "--wake-ref", ref)
		if err != nil || out != "" || warning != "" {
			t.Fatalf("add: stdout=%q stderr=%q error=%v", out, warning, err)
		}
	}
	list := func(args ...string) []projectstate.Subscription {
		t.Helper()
		out, warning, err := runStateCommand(append([]string{"subscribe", "list"}, args...)...)
		if err != nil || warning != "" {
			t.Fatalf("list: stderr=%q error=%v", warning, err)
		}
		var subscriptions []projectstate.Subscription
		if err := json.Unmarshal([]byte(out), &subscriptions); err != nil {
			t.Fatal(err)
		}
		return subscriptions
	}
	add("state,open_items", "watcher-primary")
	listed := list("--project", "demo", "--agent", "watcher")
	if len(listed) != 1 || listed[0].ProjectID != "demo" || listed[0].AgentID != "watcher" || listed[0].WakeRef != "watcher-primary" || len(listed[0].Sections) != 2 || listed[0].CreatedAt.IsZero() {
		t.Fatalf("unexpected subscription metadata: %+v", listed)
	}
	add("all", "watcher-secondary")
	listed = list()
	if len(listed) != 1 || listed[0].WakeRef != "watcher-secondary" || len(listed[0].Sections) != 1 || listed[0].Sections[0] != "all" {
		t.Fatalf("add did not replace the existing subscription: %+v", listed)
	}
	if got := list("--agent", "other-agent"); len(got) != 0 {
		t.Fatalf("agent filter returned %d subscriptions", len(got))
	}
	for _, args := range [][]string{
		{"subscribe", "add", "--project", "demo", "--agent", "watcher"},
		{"subscribe", "add", "--project", "demo", "--agent", "watcher", "--wake-ref", "safe-ref", "--sections", "state/1"},
		{"subscribe", "add", "--project", "demo", "--agent", "watcher", "--wake-ref", "safe-ref", "--sections", "all,state"},
		{"subscribe", "add", "--project", "demo", "--agent", "unknown-agent", "--wake-ref", "safe-ref"},
		{"subscribe", "remove", "--project", "demo"},
		{"subscribe", "list", "unexpected"},
		{"notify", "status", "unexpected"},
	} {
		if _, _, err := runStateCommand(args...); err == nil {
			t.Fatalf("invalid command accepted: %q", args)
		}
	}
	if out, warning, err := runStateCommand("subscribe", "remove", "--project", "demo", "--agent", "watcher"); err != nil || out != "" || warning != "" {
		t.Fatalf("remove: stdout=%q stderr=%q error=%v", out, warning, err)
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("remove left %d subscriptions", len(got))
	}

	// Subscription administration must leave the existing owner boundary intact.
	path, err := projectstate.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := projectstate.Open(path, projectstate.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	record, err := store.Get(context.Background(), "demo")
	if err != nil || record.Project.Version != 0 || len(record.Sections) != 0 {
		t.Fatalf("subscription changed project state or ownership: %+v, %v", record, err)
	}
}

func TestStateNotifyStatusNoSecrets(t *testing.T) {
	home := stateSubscriptionFixture(t)
	// Status needs only SQLite metadata. It must never open or render the private
	// destination file's URL or key, or a sender error containing those values.
	wakeURL, wakeKey := "https://private.invalid/wake?token=private-value", "private-test-value"
	data, err := json.Marshal(map[string]any{"watcher-primary": map[string]string{"url": wakeURL, "key": wakeKey}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".eyrie", "state", "wake-urls.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runStateCommand("subscribe", "add", "--project", "demo", "--agent", "watcher", "--wake-ref", "watcher-primary"); err != nil {
		t.Fatal(err)
	}
	path, err := projectstate.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	store, err := projectstate.Open(path, projectstate.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, _, err := store.PutSection(context.Background(), projectstate.PutRequest{
		ProjectID: "demo", Section: "state", Body: "A changed record", Summary: "Record updated", Actor: "other-writer",
	}); err != nil {
		t.Fatal(err)
	}
	notifier := projectstate.NewNotifier(store, cliFailedWakeSender{err: errors.New(wakeURL + " " + wakeKey)}, projectstate.NotifyOptions{
		RetryDelays: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond},
	})
	for range 4 {
		if err := notifier.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"subscribe", "list"},
		{"notify", "status"},
		{"notify", "status", "--project", "demo"},
		{"subscribe", "add", "--project", "demo", "--agent", "watcher", "--wake-ref", wakeURL},
	} {
		out, warning, err := runStateCommand(args...)
		combined := out + warning
		if err != nil {
			combined += err.Error()
		}
		if args[0] == "subscribe" && args[1] == "add" && err == nil {
			t.Fatal("accepted a URL as an opaque wake reference")
		}
		for _, secret := range []string{wakeURL, wakeKey, "private-value"} {
			if strings.Contains(combined, secret) {
				t.Fatalf("command %q exposed wake credentials", args[:2])
			}
		}
		if args[0] == "notify" {
			if err != nil || warning != "" {
				t.Fatalf("status: stderr=%q error=%v", warning, err)
			}
			var status map[string]json.RawMessage
			if err := json.Unmarshal([]byte(out), &status); err != nil {
				t.Fatal(err)
			}
			if len(status) != 2 || status["projects"] == nil || status["failed"] == nil {
				t.Fatalf("status metadata fields = %v", status)
			}
			var delivered projectstate.NotifyStatus
			if err := json.Unmarshal([]byte(out), &delivered); err != nil {
				t.Fatal(err)
			}
			if len(delivered.Projects) != 1 || delivered.Projects[0].ProjectID != "demo" || delivered.Projects[0].Pending != 0 || delivered.Projects[0].Sent != 0 || delivered.Projects[0].Failed != 1 {
				t.Fatalf("status counts: %+v", delivered.Projects)
			}
			if len(delivered.Failed) != 1 || delivered.Failed[0].ID == "" || delivered.Failed[0].AgentID != "watcher" || delivered.Failed[0].Attempts != 4 || delivered.Failed[0].LastErrorClass == "" {
				t.Fatalf("failed delivery metadata: %+v", delivered.Failed)
			}
		}
	}
}

type cliFailedWakeSender struct{ err error }

func (s cliFailedWakeSender) SendStateWake(context.Context, string, projectstate.StateWakePayload) error {
	return s.err
}
