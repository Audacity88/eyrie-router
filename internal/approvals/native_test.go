package approvals

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNativeAbsoluteDeadline(t *testing.T) {
	for _, delay := range []time.Duration{0, 10 * time.Second, 30 * time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			s, clock, _ := open(t)
			deadline := clock.now().Add(30 * time.Second)
			s.mu.Lock()
			result := make(chan error, 1)
			go func() {
				r, err := s.CreateNativeUntil(ctx, binding(), "runtime approval", time.Hour, deadline, []string{"approve", "deny"})
				if err == nil && !r.ExpiresAt.Equal(deadline) {
					t.Errorf("expiry extended: %s", r.ExpiresAt)
				}
				result <- err
			}()
			clock.advance(delay)
			s.mu.Unlock()
			err := <-result
			if delay == 30*time.Second {
				if !errors.Is(err, ErrExpired) {
					t.Fatalf("stale create=%v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
	s, clock, _ := open(t)
	r, err := s.CreateNativeUntil(ctx, binding(), "runtime approval", time.Minute, clock.now().Add(time.Hour), []string{"approve", "deny"})
	if err != nil || !r.ExpiresAt.Equal(clock.now().Add(time.Minute)) {
		t.Fatalf("policy bound=%+v %v", r, err)
	}
	if _, err := s.CreateNativeUntil(ctx, binding(), "runtime approval", time.Hour, time.Time{}, []string{"approve", "deny"}); !errors.Is(err, ErrExpired) {
		t.Fatalf("unknown deadline=%v", err)
	}
}

func TestNativeApprovalDurabilityAndConsumption(t *testing.T) {
	s, _, path := open(t)
	r, err := s.CreateNative(ctx, binding(), "runtime approval", time.Hour, []string{"approve", "approve_session", "deny"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, r.ID, true, "operator", ViaLocalUI); !errors.Is(err, ErrOptionNotOffered) {
		t.Fatalf("boolean decision = %v", err)
	}
	for _, via := range []Via{"chat", "agent", "remote", ""} {
		if _, err := s.DecideNative(ctx, r.ID, "approve", "operator", via); !errors.Is(err, ErrUntrustedVia) {
			t.Fatalf("via %s = %v", via, err)
		}
	}
	if _, err := s.DecideNative(ctx, r.ID, "always", "operator", ViaLocalUI); !errors.Is(err, ErrOptionNotOffered) {
		t.Fatal(err)
	}
	if _, err := s.DecideNative(ctx, r.ID, "approve_session", "operator", ViaLocalUI); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DecideNative(ctx, r.ID, "deny", "operator", ViaLocalUI); !errors.Is(err, ErrNotPending) {
		t.Fatalf("duplicate = %v", err)
	}
	// Read and race Consume through another handle, as after reopening.
	s2, err := Open(path, Options{Now: s.now})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	wrong := binding()
	wrong.PayloadHash = HashPayload([]byte("different payload"))
	if _, err := s2.Consume(ctx, r.ID, wrong); !errors.Is(err, ErrMismatch) {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var successes atomic.Int32
	for _, store := range []*Store{s, s2} {
		wg.Add(1)
		go func(store *Store) {
			defer wg.Done()
			consumed, err := store.Consume(ctx, r.ID, binding())
			if err == nil {
				if consumed.NativeDecision != "approve_session" {
					t.Errorf("choice = %q", consumed.NativeDecision)
				}
				successes.Add(1)
			} else if !errors.Is(err, ErrAlreadyConsumed) {
				t.Error(err)
			}
		}(store)
	}
	wg.Wait()
	if successes.Load() != 1 {
		t.Fatalf("consumptions = %d", successes.Load())
	}
}

func TestNativeApprovalExpiryCancelAndOptions(t *testing.T) {
	for _, kind := range []string{"expiry", "cancel pending", "cancel approved", "deny", "not offered"} {
		t.Run(kind, func(t *testing.T) {
			s, c, _ := open(t)
			r, err := s.CreateNative(ctx, binding(), "runtime approval", time.Minute, []string{"approve", "deny"})
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "expiry":
				c.advance(time.Minute)
			case "cancel pending":
				if err := s.Cancel(ctx, r.ID, binding()); err != nil {
					t.Fatal(err)
				}
			case "cancel approved":
				if _, err := s.DecideNative(ctx, r.ID, "approve", "operator", ViaLocalUI); err != nil {
					t.Fatal(err)
				}
				if err := s.Cancel(ctx, r.ID, binding()); err != nil {
					t.Fatal(err)
				}
			case "deny":
				if _, err := s.DecideNative(ctx, r.ID, "deny", "operator", ViaLocalUI); err != nil {
					t.Fatal(err)
				}
			case "not offered":
				if _, err := s.DecideNative(ctx, r.ID, "approve_session", "operator", ViaLocalUI); !errors.Is(err, ErrOptionNotOffered) {
					t.Fatal(err)
				}
			}
			if _, err := s.Consume(ctx, r.ID, binding()); err == nil {
				t.Fatal("unexpected consumption")
			}
		})
	}
}
