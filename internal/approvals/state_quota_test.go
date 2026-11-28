package approvals

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func stateBinding(actor, project string, i int) Binding {
	action := "projectstate.set_owners"
	if i%2 != 0 {
		action = "projectstate.mark_decided"
	}
	return Binding{Actor: actor, Project: project, Target: fmt.Sprintf("projectstate:target-%d", i),
		Action: action, PayloadHash: HashPayload([]byte("fixture"))}
}

func TestStateApprovalQuotaConcurrentHandles(t *testing.T) {
	for _, scope := range []string{"requester", "project"} {
		t.Run(scope, func(t *testing.T) {
			s, clock, path := open(t)
			other, err := Open(path, Options{Now: clock.now})
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			limit := 5
			actor := func(i int) string { return "alice" }
			if scope == "project" {
				limit = StateApprovalProjectLimit
				actor = func(i int) string { return fmt.Sprintf("actor-%d", i) }
			}
			for i := 0; i < limit-1; i++ {
				if _, err := s.CreateState(ctx, stateBinding(actor(i), "project", i), "fixture", time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			start := make(chan struct{})
			type result struct {
				r   Request
				err error
			}
			const workers = 16
			done := make(chan result, workers)
			for i := 0; i < workers; i++ {
				go func(i int) {
					<-start
					store := []*Store{s, other}[i%2]
					r, err := store.CreateState(bounded, stateBinding(actor(limit+i), "project", i), "fixture", time.Hour)
					done <- result{r, err}
				}(i)
			}
			close(start)
			accepted := 0
			for i := 0; i < workers; i++ {
				out := <-done
				if out.err == nil {
					accepted++
					if out.r.ID == "" || out.r.State != Requested {
						t.Errorf("accepted request: %+v", out.r)
					}
				} else if !errors.Is(out.err, ErrStateQuota) || out.r.ID != "" {
					t.Errorf("refused request: %+v, %v", out.r, out.err)
				}
			}
			pending, err := s.Pending(ctx)
			if accepted != 1 || err != nil || len(pending) != limit {
				t.Fatalf("accepted %d, pending %d, limit %d, error %v", accepted, len(pending), limit, err)
			}
			if _, err := other.CreateState(ctx, stateBinding("alice", "other", 0), "fixture", time.Hour); err != nil {
				t.Fatalf("another project lost capacity: %v", err)
			}
			if scope == "requester" {
				if _, err := other.CreateState(ctx, stateBinding("bob", "project", 0), "fixture", time.Hour); err != nil {
					t.Fatalf("another requester lost capacity: %v", err)
				}
			}
		})
	}
}

func TestStateApprovalProjectQuotaRelease(t *testing.T) {
	for _, release := range []string{"approve", "deny", "expire"} {
		t.Run(release, func(t *testing.T) {
			s, clock, _ := open(t)
			var first Request
			for i := 0; i < StateApprovalProjectLimit; i++ {
				ttl := 2 * time.Hour
				if i == 0 {
					ttl = time.Hour
				}
				r, err := s.CreateState(ctx, stateBinding(fmt.Sprintf("actor-%d", i), "project", i), "fixture", ttl)
				if err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					first = r
				}
			}
			b := stateBinding("new-requester", "project", 0)
			if _, err := s.CreateState(ctx, b, "fixture", time.Hour); !errors.Is(err, ErrStateQuota) {
				t.Fatalf("crowd exceeded project cap: %v", err)
			}
			if release == "expire" {
				clock.advance(time.Hour)
			} else if _, err := s.Decide(ctx, first.ID, release == "approve", "operator", ViaLocalUI); err != nil {
				t.Fatal(err)
			}
			if _, err := s.CreateState(ctx, b, "fixture", time.Hour); err != nil {
				t.Fatalf("released project slot unavailable: %v", err)
			}
			if _, err := s.CreateState(ctx, b, "fixture", time.Hour); !errors.Is(err, ErrStateQuota) {
				t.Fatalf("released more than one project slot: %v", err)
			}
		})
	}
}
