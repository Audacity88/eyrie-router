package project

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
)

func TestContinuationRequiresServerDeadlineUnderReservationLock(t *testing.T) {
	cs := &ChatStore{dir: t.TempDir()}
	const pid = "deadline-evidence"
	reply := ChatMessage{
		ID: "reply", Sender: "captain", Role: "captain", Content: CutOffMarker,
		ContinuationSession: &adapter.ChatSessionIdentity{NativeSessionID: pid},
	}
	if err := cs.Append(pid, reply); err != nil {
		t.Fatal(err)
	}
	trigger := ChatMessage{ID: "trigger", Role: "user", ContinueMessageID: reply.ID}
	assertRefused := func() {
		t.Helper()
		messages, err := cs.Messages(pid, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ContinuationSender(messages, reply.ID); !errors.Is(err, ErrInvalidContinuation) {
			t.Fatalf("content/session-only eligibility = %v", err)
		}
		if err := cs.AppendContinuation(pid, reply.ID, reply.Sender, trigger); !errors.Is(err, ErrInvalidContinuation) {
			t.Fatalf("content/session-only append = %v", err)
		}
		if err := cs.ReserveContinuationForReply(pid, reply.Sender, trigger); !errors.Is(err, ErrInvalidContinuation) {
			t.Fatalf("content/session-only reservation = %v", err)
		}
		if _, err := os.Stat(cs.continuationPath(pid)); !os.IsNotExist(err) {
			t.Fatal("rejected reservation left a continuation journal")
		}
	}
	assertRefused()
	// Even if an earlier check passed, replacing the snapshot before either
	// lock-protected dispatch claim must invalidate it without consuming it.
	reply.ExchangeTimedOut = true
	if err := cs.Append(pid, reply); err != nil {
		t.Fatal(err)
	}
	if _, err := ContinuationSender([]ChatMessage{reply}, reply.ID); err != nil {
		t.Fatal(err)
	}
	reply.ExchangeTimedOut = false
	if err := cs.Append(pid, reply); err != nil {
		t.Fatal(err)
	}
	assertRefused()
	if messages, err := cs.Messages(pid, 0); err != nil || len(messages) != 1 || messages[0].ContinuationUsed {
		t.Fatalf("rejected claims consumed reply: %+v, %v", messages, err)
	}
}

func TestAppendContinuationClaimsOnce(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cs, err := NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	const pid = "continuation-race"
	reply := ChatMessage{ID: "cut", Sender: "captain", Role: "captain", Content: "partial\n\n" + CutOffMarker, ExchangeTimedOut: true}
	if err := cs.Append(pid, reply); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 16)
	for i := 0; i < cap(results); i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results <- cs.AppendContinuation(pid, reply.ID, reply.Sender, ChatMessage{ID: fmt.Sprint(i), Role: "user", Content: ContinuationPrompt})
		}(i)
	}
	wg.Wait()
	close(results)
	accepted := 0
	for err := range results {
		if err == nil {
			accepted++
		} else if !errors.Is(err, ErrInvalidContinuation) {
			t.Fatal(err)
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d simultaneous continuations, want 1", accepted)
	}
	// The claim survives a new store and compaction, even with no agent reply.
	if err := cs.Compact(pid); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := reloaded.AppendContinuation(pid, reply.ID, reply.Sender, ChatMessage{ID: "again", Role: "user"}); !errors.Is(err, ErrInvalidContinuation) {
		t.Fatalf("reloaded claim = %v", err)
	}
	messages, err := reloaded.Messages(pid, 0)
	if err != nil || len(messages) != 2 || messages[1].ContinueMessageID != reply.ID {
		t.Fatalf("stored continuation = %+v, error %v", messages, err)
	}
}

func TestAppendContinuationRechecksLatestAndSender(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cs, err := NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	const pid = "continuation-stale"
	reply := ChatMessage{ID: "cut", Sender: "captain", Role: "captain", Content: CutOffMarker, ExchangeTimedOut: true}
	if err := cs.Append(pid, reply); err != nil {
		t.Fatal(err)
	}
	if err := cs.AppendContinuation(pid, reply.ID, "wrong-sender", ChatMessage{ID: "wrong", Role: "user"}); !errors.Is(err, ErrInvalidContinuation) {
		t.Fatalf("changed sender = %v", err)
	}
	if err := cs.Append(pid, ChatMessage{ID: "new", Sender: reply.Sender, Role: "talon", Content: CutOffMarker, ExchangeTimedOut: true}); err != nil {
		t.Fatal(err)
	}
	if err := cs.AppendContinuation(pid, reply.ID, reply.Sender, ChatMessage{ID: "stale", Role: "user"}); !errors.Is(err, ErrInvalidContinuation) {
		t.Fatalf("superseded reply = %v", err)
	}
	if err := cs.AppendContinuation(pid, "new", reply.Sender, ChatMessage{ID: "accepted", Role: "user"}); err != nil {
		t.Fatal(err)
	}
	messages, err := cs.Messages(pid, 0)
	if err != nil || len(messages) != 3 {
		t.Fatalf("rejected requests appended messages: %+v, %v", messages, err)
	}
}

func TestContinuationSenderLatestConversationTurn(t *testing.T) {
	reply := ChatMessage{ID: "cut", Sender: "captain", Role: "captain", Content: CutOffMarker, ExchangeTimedOut: true}
	for _, tc := range []struct {
		name string
		next ChatMessage
		want bool
	}{
		{"unrelated reply", ChatMessage{ID: "other", Sender: "talon", Role: "talon", Content: "finished"}, false},
		{"other continuation", ChatMessage{ID: "trigger", Role: "user", Content: ContinuationPrompt, ContinueMessageID: "other"}, false},
		{"new user task", ChatMessage{ID: "task", Sender: "user", Role: "user", Content: "new task"}, false},
		{"external task", ChatMessage{ID: "task", Sender: "outside", Role: "external", Content: "new task"}, false},
		{"system notice", ChatMessage{ID: "notice", Sender: "eyrie", Role: "system", Content: "cut off"}, true},
		{"legacy continuation", ChatMessage{ID: "legacy", Role: "user", Content: ContinuationPrompt}, false},
		{"accepted continuation", ChatMessage{ID: "accepted", Role: "user", ContinueMessageID: reply.ID}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender, err := ContinuationSender([]ChatMessage{reply, tc.next}, reply.ID)
			if tc.want {
				if err != nil || sender != reply.Sender {
					t.Fatalf("eligible sender = %q, %v", sender, err)
				}
			} else if !errors.Is(err, ErrInvalidContinuation) {
				t.Fatalf("consumed reply = %q, %v", sender, err)
			}
		})
	}
}

func TestAppendContinuationConfirmedNonDeliveryReleasesPersistedClaim(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cs, err := NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	const pid = "continuation-release"
	reply := ChatMessage{ID: "cut", Sender: "captain", Role: "captain", Content: CutOffMarker, ExchangeTimedOut: true}
	if err := cs.Append(pid, reply); err != nil {
		t.Fatal(err)
	}
	trigger := ChatMessage{ID: "reserved", Role: "user", Content: ContinuationPrompt}
	if err := cs.AppendContinuation(pid, reply.ID, reply.Sender, trigger); err != nil {
		t.Fatal(err)
	}
	// Replace the reservation snapshot only after confirmed non-delivery.
	trigger.Sender, trigger.Role = "eyrie", "system"
	trigger.Content = "Continue was not delivered. You can try again."
	if err := cs.Append(pid, trigger); err != nil {
		t.Fatal(err)
	}
	if err := cs.Compact(pid); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewChatStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := reloaded.AppendContinuation(pid, reply.ID, reply.Sender, ChatMessage{ID: "retry", Role: "user"}); err != nil {
		t.Fatalf("confirmed non-delivery kept claim after restart: %v", err)
	}
}
