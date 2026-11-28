package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
)

func TestContinuationJournalPartialWriteRecovery(t *testing.T) {
	trigger := ChatMessage{ID: "attempt", Role: "user", Sender: "user", Content: "resume"}
	encoded, err := json.Marshal(trigger)
	if err != nil {
		t.Fatal(err)
	}
	for name, tail := range map[string]string{
		"one-byte":                 "{",
		"partial-record":           string(encoded[:len(encoded)/2]),
		"complete-without-newline": string(encoded),
		"repeated-partial-writes":  "{\"id\":\"attempt\"\n" + string(encoded[:len(encoded)/2]),
	} {
		t.Run(name, func(t *testing.T) {
			cs := &ChatStore{dir: t.TempDir()}
			prior := []ChatMessage{{ID: "user", Role: "user", Content: "task"}, {ID: "cut", Role: "captain", Content: "unfinished"}}
			for _, msg := range prior {
				if err := cs.Append("project", msg); err != nil {
					t.Fatal(err)
				}
			}
			if err := cs.ReserveContinuation("project", trigger); err != nil {
				t.Fatal(err)
			}
			appendChatTail(t, cs.chatPath("project"), tail)
			for i := 0; i < 3; i++ {
				fresh := &ChatStore{dir: cs.dir}
				if err := fresh.ReconcileContinuation("project"); err != nil {
					t.Fatal(err)
				}
				messages, err := fresh.Messages("project", 0)
				if err != nil || len(messages) != 3 {
					t.Fatalf("partial recovery history = %+v, %v", messages, err)
				}
				for j, want := range append(prior, trigger) {
					if messages[j].ID != want.ID || messages[j].Role != want.Role || messages[j].Content != want.Content {
						t.Fatalf("history changed at %d: %+v", j, messages)
					}
				}
			}
			if _, err := os.Stat(cs.continuationPath("project")); !os.IsNotExist(err) {
				t.Fatal("readable trigger retained its journal")
			}
		})
	}
}

func appendChatTail(t *testing.T, path, tail string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(tail); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestContinuationJournalReadFailureKeepsGuard(t *testing.T) {
	cs := &ChatStore{dir: t.TempDir()}
	if err := cs.Append("project", ChatMessage{ID: "cut", Role: "captain", Content: "unfinished"}); err != nil {
		t.Fatal(err)
	}
	prior, err := os.ReadFile(cs.chatPath("project"))
	if err != nil {
		t.Fatal(err)
	}
	trigger := ChatMessage{ID: "attempt", Role: "user", Content: "resume"}
	if err := cs.ReserveContinuation("project", trigger); err != nil {
		t.Fatal(err)
	}
	// Append and sync can succeed while the normal reader still fails. An
	// oversized earlier line exceeds Messages' scanner bound.
	appendChatTail(t, cs.chatPath("project"), strings.Repeat(" ", 4<<20)+"\n")
	for i := 0; i < 2; i++ {
		fresh := &ChatStore{dir: cs.dir}
		if err := fresh.ReconcileContinuation("project"); err == nil {
			t.Fatal("unreadable history released the continuation guard")
		}
		if _, err := os.Stat(cs.continuationPath("project")); err != nil {
			t.Fatal("verification failure discarded the journal")
		}
	}
	if err := os.WriteFile(cs.chatPath("project"), prior, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cs.ReconcileContinuation("project"); err != nil {
		t.Fatal(err)
	}
	if messages, err := cs.Messages("project", 0); err != nil || len(messages) != 2 || messages[1].ID != trigger.ID {
		t.Fatalf("repaired verification history = %+v, %v", messages, err)
	}
}

func TestChatAppendIsolatesIncompleteRecord(t *testing.T) {
	cs := &ChatStore{dir: t.TempDir()}
	if err := cs.Append("project", ChatMessage{ID: "prior", Role: "user", Content: "task"}); err != nil {
		t.Fatal(err)
	}
	appendChatTail(t, cs.chatPath("project"), `{"id":"partial"`)
	if err := cs.Append("project", ChatMessage{ID: "next", Role: "user", Content: "next task"}); err != nil {
		t.Fatal(err)
	}
	if messages, err := cs.Messages("project", 0); err != nil || len(messages) != 2 || messages[0].ID != "prior" || messages[1].ID != "next" {
		t.Fatalf("ordinary append lost readable history: %+v, %v", messages, err)
	}
}

func TestContinuationJournalRecovery(t *testing.T) {
	cs := &ChatStore{dir: t.TempDir()}
	trigger := ChatMessage{ID: "attempt", Role: "user", Content: "resume"}
	if err := cs.ReserveContinuation("project", trigger); err != nil {
		t.Fatal(err)
	}
	if err := cs.ReserveContinuation("project", trigger); err == nil {
		t.Fatal("reservation overwritten")
	}
	if err := os.Mkdir(cs.chatPath("project"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cs.ReconcileContinuation("project"); err == nil {
		t.Fatal("persistence failure reported success")
	}
	if err := os.Remove(cs.chatPath("project")); err != nil {
		t.Fatal(err)
	}
	// Simulate a prior successful append followed by a crash before journal
	// removal. Reconciliation must preserve exactly one logical trigger.
	if err := cs.Append("project", trigger); err != nil {
		t.Fatal(err)
	}
	fresh := &ChatStore{dir: cs.dir}
	if err := fresh.ReconcileContinuation("project"); err != nil {
		t.Fatal(err)
	}
	messages, err := fresh.Messages("project", 0)
	if err != nil || len(messages) != 1 || messages[0].ID != trigger.ID {
		t.Fatalf("reconciled history = %+v, %v", messages, err)
	}
	if _, err := os.Stat(cs.continuationPath("project")); !os.IsNotExist(err) {
		t.Fatal("reconciled journal retained")
	}
	if err := fresh.ReserveContinuation("project", trigger); err != nil {
		t.Fatal(err)
	}
	if err := fresh.ReleaseContinuation("project"); err != nil {
		t.Fatal(err)
	}
	if err := fresh.ReserveContinuation("project", trigger); err != nil {
		t.Fatal(err)
	}
	if err := fresh.ClearChat("project"); err != nil {
		t.Fatal(err)
	}
	if err := fresh.ReconcileContinuation("project"); err != nil {
		t.Fatal(err)
	}
	if messages, err := fresh.Messages("project", 0); err != nil || len(messages) != 0 {
		t.Fatalf("cleared chat resurrected: %+v, %v", messages, err)
	}
}

func TestContinuationJournalRefusesInvalidAndEncodedOversize(t *testing.T) {
	cs := &ChatStore{dir: t.TempDir()}
	trigger := ChatMessage{ID: "attempt", Role: "user", Content: "resume"}
	if err := cs.ReserveContinuation("../escape", trigger); err == nil {
		t.Fatal("invalid project reserved")
	}
	if err := cs.ReconcileContinuation("../escape"); err == nil {
		t.Fatal("invalid project reconciled")
	}
	if err := cs.ReleaseContinuation("../escape"); err == nil {
		t.Fatal("invalid project released")
	}
	trigger.Content = strings.Repeat("\x00", continuationMaxBytes/6)
	if err := cs.ReserveContinuation("project", trigger); err == nil {
		t.Fatal("JSON escaping bypassed the encoded bound")
	}
	trigger.Content = "resume"
	if err := cs.ReserveContinuation("project", trigger); err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{strings.Repeat(" ", continuationMaxBytes+1), `{"id":"attempt","role":"system"}`, "invalid JSON"} {
		if err := os.WriteFile(cs.continuationPath("project"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := cs.ReconcileContinuation("project"); err == nil {
			t.Fatal("invalid journal reconciled")
		}
	}
	if messages, err := cs.Messages("project", 0); err != nil || len(messages) != 0 {
		t.Fatalf("invalid journal consumed history: %+v, %v", messages, err)
	}
}

func TestContinuationJournalRechecksReplyAtReservation(t *testing.T) {
	for _, next := range []ChatMessage{
		{ID: "new-turn", Role: "user", Content: "another request"},
		{ID: "other-reply", Role: "talon", Sender: "other", Content: CutOffMarker, ExchangeTimedOut: true},
		{ID: "cut", Role: "captain", Sender: "changed", Content: CutOffMarker, ExchangeTimedOut: true},
	} {
		t.Run(next.ID+next.Sender, func(t *testing.T) {
			cs := &ChatStore{dir: t.TempDir()}
			const pid = "project"
			if err := cs.Append(pid, ChatMessage{ID: "cut", Role: "captain", Sender: "captain", Content: CutOffMarker, ExchangeTimedOut: true}); err != nil {
				t.Fatal(err)
			}
			if err := cs.Append(pid, next); err != nil {
				t.Fatal(err)
			}
			trigger := ChatMessage{ID: "attempt", Role: "user", Content: ContinuationPrompt, ContinueMessageID: "cut"}
			if err := cs.ReserveContinuationForReply(pid, "captain", trigger); !errors.Is(err, ErrInvalidContinuation) {
				t.Fatalf("stale reservation = %v", err)
			}
			if _, err := os.Stat(cs.continuationPath(pid)); !os.IsNotExist(err) {
				t.Fatal("rejected continuation created a journal")
			}
		})
	}
	cs := &ChatStore{dir: t.TempDir()}
	if err := cs.Append("project", ChatMessage{ID: "cut", Role: "captain", Sender: "captain", Content: CutOffMarker, ExchangeTimedOut: true}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 16)
	for i := 0; i < cap(results); i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results <- cs.ReserveContinuationForReply("project", "captain", ChatMessage{ID: fmt.Sprint(i), Role: "user", ContinueMessageID: "cut"})
		}(i)
	}
	wg.Wait()
	close(results)
	accepted := 0
	for err := range results {
		if err == nil {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d simultaneous journal reservations", accepted)
	}
}

func TestChatContinuationConsumptionSurvivesReloadAndLimit(t *testing.T) {
	store := &ChatStore{dir: t.TempDir()}
	const projectID = "continuation-fixture"
	for _, m := range []ChatMessage{
		{ID: "cut", Sender: "fixture", Role: "talon", Content: "partial reply"},
		{ID: "resume", Sender: "user", Role: "user", Content: "resume", ContinuesMessageID: "cut"},
		// A later snapshot must not erase consumption or require a completed reply.
		{ID: "cut", Sender: "fixture", Role: "talon", Content: "partial reply"},
	} {
		if err := store.Append(projectID, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Compact(projectID); err != nil {
		t.Fatal(err)
	}
	reloaded := &ChatStore{dir: store.dir}
	messages, err := reloaded.Messages(projectID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0].ID != "cut" || !messages[0].ContinuationUsed {
		t.Fatalf("limited read lost consumption: %+v", messages)
	}
}
