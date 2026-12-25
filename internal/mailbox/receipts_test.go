package mailbox

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestLatestReceiptOmitsContentAndPrefersUnresolvedWork(t *testing.T) {
	s, c, _ := open(t, 3)
	defer s.Close()
	if r, err := s.LatestReceipt(ctx, "worker"); err != nil || r != nil {
		t.Fatalf("empty receipt: %+v %v", r, err)
	}
	mustEnqueue(t, s, "first", "worker", "private-message-body")
	m, err := s.ClaimDelivery(ctx, "worker", "owner", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordDelivery(ctx, m.ID, m.LeaseToken, "delivered"); err != nil {
		t.Fatal(err)
	}
	c.advance(time.Second)
	mustEnqueue(t, s, "later", "worker", "another-private-body")
	r, err := s.LatestReceipt(ctx, "worker")
	if err != nil || r.RequestID != "first" || r.AttemptID != m.LeaseToken || r.State != Delivered || r.DeliveredAt.IsZero() {
		t.Fatalf("unresolved hidden: %+v %v", r, err)
	}
	if r.LastError != "" || len(r.Attempts) != 0 {
		t.Fatal("unexpected receipt detail")
	}
	if _, err := s.RecordDelivery(ctx, m.ID, m.LeaseToken, "handled"); err != nil {
		t.Fatal(err)
	}
	r, err = s.LatestReceipt(ctx, "worker")
	if err != nil || r.RequestID != "later" || r.State != Queued {
		t.Fatalf("latest receipt: %+v %v", r, err)
	}
	if r, err := s.LatestReceipt(ctx, "other-worker"); err != nil || r != nil {
		t.Fatal("cross-agent receipt")
	}
}

func TestDeliveryRestartNeverReclaimsUnresolvedOrHandledAttempt(t *testing.T) {
	s, c, path := open(t, 3)
	mustEnqueue(t, s, "request", "codex", "prompt")
	first, err := s.ClaimDelivery(ctx, "codex", "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordDelivery(ctx, first.ID, first.LeaseToken, "delivered"); err != nil {
		t.Fatal(err)
	}
	before, err := s.DeliveryReceipt(ctx, first.ID)
	if err != nil || len(before.Attempts) != 1 || before.Attempts[0].DeliveredAt.IsZero() {
		t.Fatalf("receipt: %+v %v", before, err)
	}
	_ = s.Close()
	c.advance(time.Hour)
	s, err = Open(path, Options{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mustEnqueue(t, s, "later", "codex", "another prompt")
	for _, outcome := range []string{"unknown", "delivered", "handled", "handled"} {
		if _, err := s.ClaimDelivery(ctx, "codex", "restart", time.Minute); !errors.Is(err, ErrNotFound) {
			t.Fatalf("claim while %s: %v", outcome, err)
		}
		if _, err := s.RecordDelivery(ctx, first.ID, first.LeaseToken, outcome); err != nil {
			t.Fatal(err)
		}
		if outcome == "handled" {
			break
		}
	}
	if _, err := s.RecordDelivery(ctx, first.ID, first.LeaseToken, "handled"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordDelivery(ctx, first.ID, first.LeaseToken, "unknown"); !errors.Is(err, ErrNotLeaseHolder) {
		t.Fatalf("late uncertainty overwrote handled: %v", err)
	}
	r, err := s.DeliveryReceipt(ctx, first.ID)
	if err != nil || r.State != Handled || r.RequestID != "request" || r.AttemptID != first.LeaseToken || len(r.Attempts) != 1 || r.Attempts[0].HandledAt.IsZero() || !r.Attempts[0].DeliveredAt.Equal(before.Attempts[0].DeliveredAt) {
		t.Fatalf("handled receipt: %+v %v", r, err)
	}
	if got, err := s.ClaimDelivery(ctx, "codex", "restart", time.Minute); err != nil || got.ID != "later" {
		t.Fatalf("next work: %+v %v", got, err)
	}
	if msg, dup, err := s.Enqueue(ctx, "request", "codex", "chief", "prompt"); err != nil || !dup || msg.State != Handled {
		t.Fatalf("repeated request: %+v %v %v", msg, dup, err)
	}
}

func TestDeliveryConfirmedFailureBackoffDistinctAttemptsAndDeadLetter(t *testing.T) {
	s, c, _ := open(t, 2)
	mustEnqueue(t, s, "request", "codex", "prompt")
	first, err := s.ClaimDelivery(ctx, "codex", "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	failed, err := s.RecordDelivery(ctx, first.ID, first.LeaseToken, "failed")
	if err != nil || failed.State != Queued || !failed.NextAttemptAt.Equal(c.now().Add(time.Minute)) {
		t.Fatalf("failure: %+v %v", failed, err)
	}
	if _, err := s.ClaimDelivery(ctx, "codex", "worker", time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ignored backoff: %v", err)
	}
	c.advance(time.Minute)
	second, err := s.ClaimDelivery(ctx, "codex", "worker", time.Minute)
	if err != nil || second.ID != first.ID || second.LeaseToken == first.LeaseToken {
		t.Fatalf("retry identity: %+v %v", second, err)
	}
	if _, err := s.RecordDelivery(ctx, first.ID, first.LeaseToken, "handled"); !errors.Is(err, ErrNotLeaseHolder) {
		t.Fatalf("stale attempt accepted: %v", err)
	}
	dead, err := s.RecordDelivery(ctx, second.ID, second.LeaseToken, "failed")
	if err != nil || dead.State != Dead {
		t.Fatalf("dead letter: %+v %v", dead, err)
	}
	r, err := s.DeliveryReceipt(ctx, first.ID)
	if err != nil || r.State != Dead || len(r.Attempts) != 2 || r.LastError != "dispatch failed" {
		t.Fatalf("dead receipt: %+v %v", r, err)
	}
	if _, err := s.ClaimDelivery(ctx, "codex", "worker", time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dead letter redispatched: %v", err)
	}
}

func TestDeliveryUncertaintyBlocksOnlyItsTargetAndReconciliationIsBounded(t *testing.T) {
	s, c, _ := open(t, 3)
	for i := 0; i < 20; i++ {
		mustEnqueue(t, s, fmt.Sprintf("old-%02d", i), "codex", "prompt")
		if _, err := s.Claim(ctx, "codex", "legacy", time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	mustEnqueue(t, s, "other", "other-agent", "prompt")
	c.advance(time.Hour)
	candidates, err := s.ReconciliationCandidates(ctx, "codex", 100)
	if err != nil || len(candidates) != 16 {
		t.Fatalf("budget: %d %v", len(candidates), err)
	}
	for _, msg := range candidates {
		if msg.Agent != "codex" {
			t.Fatal("reconciled another target")
		}
		if _, err := s.RecordDelivery(ctx, msg.ID, msg.LeaseToken, "unknown"); err != nil {
			t.Fatal(err)
		}
	}
	remaining, err := s.ReconciliationCandidates(ctx, "codex", 16)
	if err != nil || len(remaining) != 16 || remaining[0].ID != "old-16" {
		t.Fatalf("bounded pass starved older work: %+v %v", remaining, err)
	}
	mustEnqueue(t, s, "later", "codex", "prompt")
	if _, err := s.ClaimDelivery(ctx, "codex", "worker", time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown target redispatched: %v", err)
	}
	if got, err := s.ClaimDelivery(ctx, "other-agent", "worker", time.Minute); err != nil || got.ID != "other" {
		t.Fatalf("other target blocked: %+v %v", got, err)
	}
}

func TestDeliveryConcurrentStoresClaimOnlyOneAttempt(t *testing.T) {
	s, c, path := open(t, 3)
	other, err := Open(path, Options{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	mustEnqueue(t, s, "first", "codex", "prompt")
	mustEnqueue(t, s, "second", "codex", "prompt")
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, store := range []*Store{s, other} {
		wg.Add(1)
		go func(store *Store) {
			defer wg.Done()
			_, err := store.ClaimDelivery(ctx, "codex", "worker", time.Minute)
			results <- err
		}(store)
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		} else if !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
	if wins != 1 {
		t.Fatalf("dispatch claims = %d", wins)
	}
}
