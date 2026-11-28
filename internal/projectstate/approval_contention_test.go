package projectstate

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

// Hold the real approvals handle's mutex in Get while its SQL waits on another
// connection. Exercise contention both before validation and before Consume.
func TestApplyApprovalContentionHonorsDeadline(t *testing.T) {
	for _, operation := range []string{"decided", "owners"} {
		for _, stage := range []string{"get", "consume"} {
			t.Run(operation+"/"+stage, func(t *testing.T) {
				s, clock, _ := projectStore(t)
				register(t, s, "alice")
				register(t, s, "bob")
				path := filepath.Join(t.TempDir(), "approvals.db")
				entered := make(chan struct{})
				var armed atomic.Bool
				a, err := approvals.Open(path, approvals.Options{Now: func() time.Time {
					if armed.Swap(false) {
						close(entered) // Get holds its mutex before reading the clock.
					}
					return clock.now()
				}})
				if err != nil {
					t.Fatal(err)
				}
				defer a.Close()
				g := NewGuard(s, a)
				var r approvals.Request
				var apply func(context.Context) error
				if operation == "decided" {
					d := propose(t, g, "alice", "A pending decision")
					r = requestDecision(t, g, "alice", d)
					apply = func(c context.Context) error {
						_, err := g.ApplyDecided(c, r.ID, "alice", "project", d.ID)
						return err
					}
				} else {
					setOwners(t, g, "state", "alice")
					r, err = g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
					if err != nil {
						t.Fatal(err)
					}
					apply = func(c context.Context) error {
						_, err := g.ApplyOwnerChange(c, r.ID, "alice", "project", "state", []string{"bob"})
						return err
					}
				}
				approve(t, g, r)
				before := snapshotRights(t, s)
				blocker, err := sql.Open("sqlite", sqliteDSN(path))
				if err != nil {
					t.Fatal(err)
				}
				defer blocker.Close()
				var lock *sql.Tx
				var blockerTx atomic.Pointer[sql.Tx]
				blocked := make(chan error, 1)
				var once sync.Once
				startBlocker := func() {
					once.Do(func() {
						lock, err = blocker.BeginTx(ctx, nil)
						if err != nil {
							t.Fatal(err)
						}
						blockerTx.Store(lock)
						armed.Store(true)
						go func() { _, err := a.Get(ctx, r.ID); blocked <- err }()
						select {
						case <-entered:
						case <-time.After(2 * time.Second):
							t.Fatal("approval blocker did not acquire its mutex")
						}
					})
				}
				defer func() {
					if lock != nil {
						_ = lock.Rollback()
						<-blocked
					}
				}()
				if stage == "get" {
					startBlocker()
				} else {
					// The state clock is first read after checkApproval succeeds.
					// The render then completes before the contended Consume call.
					s.now = func() time.Time { startBlocker(); return clock.now() }
				}
				short, cancel := context.WithTimeout(ctx, 75*time.Millisecond)
				defer cancel()
				// A watchdog releases contention on the unfixed implementation,
				// so a regression fails without hanging the suite.
				watchdog := time.AfterFunc(time.Second, func() {
					if tx := blockerTx.Load(); tx != nil {
						_ = tx.Rollback()
					}
				})
				start := time.Now()
				err = apply(short)
				stopped := watchdog.Stop()
				if !errors.Is(err, context.DeadlineExceeded) || !stopped || time.Since(start) >= time.Second {
					t.Fatalf("approval mutex ignored deadline: watchdog stopped=%t, error=%v", stopped, err)
				}
				if !s.mu.TryLock() {
					t.Fatal("canceled apply retained state mutex")
				}
				s.mu.Unlock()
				rightsUnchanged(t, g, before)
				if err := lock.Rollback(); err != nil {
					t.Fatal(err)
				}
				if err := <-blocked; err != nil {
					t.Fatal(err)
				}
				lock = nil
				assertApprovalStillApproved(t, g, r.ID)
				if err := apply(ctx); err != nil {
					t.Fatalf("retry with the same approval failed: %v", err)
				}
			})
		}
	}
}

func TestApprovalCancellationFencesQueuedConsume(t *testing.T) {
	g, _ := guardStore(t)
	d := propose(t, g, "alice", "A pending decision")
	r := requestDecision(t, g, "alice", d)
	approve(t, g, r)
	bounded, cancel := context.WithCancel(ctx)
	defer cancel()
	queued, release := make(chan struct{}), make(chan struct{})
	late := make(chan error, 1)
	returned := make(chan error, 1)
	go func() {
		_, err := callApproval(bounded, func(c context.Context) (approvals.Request, error) {
			close(queued)
			<-release // Model the approval mutex before any SQL context access.
			out, err := g.appr.Consume(c, r.ID, r.Binding)
			late <- err
			return out, err
		})
		returned <- err
	}()
	<-queued
	cancel()
	// Do not release the queued Consume until the caller has returned.
	select {
	case err := <-returned:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("queued call did not return cancellation: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("queued call ignored cancellation")
	}
	close(release)
	if err := <-late; !errors.Is(err, context.Canceled) {
		t.Fatalf("queued Consume executed after cancellation: %v", err)
	}
	assertApprovalStillApproved(t, g, r.ID)
}

func TestApprovalCancellationJoinsCommittedConsume(t *testing.T) {
	g, _ := guardStore(t)
	d := propose(t, g, "alice", "A pending decision")
	r := requestDecision(t, g, "alice", d)
	approve(t, g, r)
	bounded, cancel := context.WithCancel(ctx)
	defer cancel()
	committed := make(chan error, 1)
	release := make(chan struct{})
	type result struct {
		r   approvals.Request
		err error
	}
	returned := make(chan result, 1)
	go func() {
		out, err := callApproval(bounded, func(c context.Context) (approvals.Request, error) {
			out, err := g.appr.Consume(c, r.ID, r.Binding)
			committed <- err
			<-release // Cancel after COMMIT but before its result is delivered.
			return out, err
		})
		returned <- result{out, err}
	}()
	consumeErr := <-committed
	cancel()
	close(release)
	out := <-returned
	if consumeErr != nil || out.err != nil || out.r.State != approvals.Consumed {
		t.Fatalf("cancellation hid a successful Consume: consume error=%v, call error=%v, state=%s", consumeErr, out.err, out.r.State)
	}
}
