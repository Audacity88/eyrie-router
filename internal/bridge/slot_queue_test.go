package bridge

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func waitForSlotQueue(t *testing.T, s *requestSlots, count int) {
	t.Helper()
	until := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		got := len(s.queues[0])
		s.mu.Unlock()
		if got == count {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("queued reads = %d, want %d", got, count)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSlotQueuePreventsRenewalStarvation(t *testing.T) {
	s := newRequestSlots()
	for i := 0; i < maxConcurrent; i++ {
		if !s.acquire(fmt.Sprintf("holder-%d", i), true, false) {
			t.Fatal("initial admission failed")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	admitted := make(chan string, 3)
	queue := func(principal string) {
		go func() {
			if s.admit(ctx, principal, true, false) {
				admitted <- principal
			}
		}()
	}
	queue("victim")
	waitForSlotQueue(t, s, 1)
	queue("renewed")
	queue("renewed")
	waitForSlotQueue(t, s, 3)
	if s.admit(ctx, "renewed", false, false) {
		t.Fatal("queued requests did not count toward the mixed principal cap")
	}
	if !s.admit(ctx, "chief", true, true) {
		t.Fatal("agent queue consumed the chief reservation")
	}
	s.release("chief", true, true)
	s.release("holder-0", true, false)
	select {
	case got := <-admitted:
		if got != "victim" {
			t.Fatalf("new arrival passed waiting victim: %s", got)
		}
	case <-ctx.Done():
		t.Fatal("victim was never admitted")
	}
	s.release("victim", true, false)
	for i := 0; i < 2; i++ {
		select {
		case got := <-admitted:
			if got != "renewed" {
				t.Fatalf("unexpected admission %s", got)
			}
			s.release("renewed", true, false)
		case <-ctx.Done():
			t.Fatal("renewal did not finish queue")
		}
	}
	for i := 1; i < maxConcurrent; i++ {
		s.release(fmt.Sprintf("holder-%d", i), true, false)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.principals) != 0 || len(s.queues[0]) != 0 || s.pools[0].used != 0 {
		t.Fatalf("queue leaked reservations: %+v", s)
	}
}

func TestSlotQueueCancellationReleasesPrincipal(t *testing.T) {
	s := newRequestSlots()
	for i := 0; i < maxConcurrent; i++ {
		if !s.acquire(fmt.Sprintf("holder-%d", i), true, false) {
			t.Fatal("initial admission failed")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() { done <- s.admit(ctx, "canceled", true, false) }()
	waitForSlotQueue(t, s, 1)
	cancel()
	select {
	case got := <-done:
		if got {
			t.Fatal("canceled waiter was admitted")
		}
	case <-time.After(time.Second):
		t.Fatal("canceled waiter retained its reservation")
	}
	if !s.acquire("canceled", false, false) {
		t.Fatal("canceled reservation was retained")
	}
	s.release("canceled", false, false)
	for i := 0; i < maxConcurrent; i++ {
		s.release(fmt.Sprintf("holder-%d", i), true, false)
	}
	if s.occupied(true) != 0 {
		t.Fatal("slot leaked after cancel and release")
	}
}

func TestIneligibleWriteRejectedBeforeSlotUnderBusyDatabase(t *testing.T) {
	f := newStateFixture(t)
	release := holdStateWriteLock(t, f)
	defer release()
	f.srv.beforeHandler = func(_ *http.Request) { t.Error("ineligible write took a handler slot") }
	for _, tc := range []struct{ method, path, body string }{
		{"PUT", stateProjectPath + "/sections/state", `{"body":"denied","summary":"write","based_on":0}`},
		{"POST", stateProjectPath + "/sections/state/revert", `{"to_version":1,"based_on":0}`},
	} {
		start := time.Now()
		stateWantStatus(t, f.do(t, tc.method, tc.path, f.reader, tc.body), 403)
		if time.Since(start) > time.Second || f.srv.slots.occupied(false) != 0 {
			t.Fatal("ineligible write waited on the writer lock")
		}
	}
}
