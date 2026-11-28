package projectstate

import (
	"errors"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

func TestApplyAfterConsumeFailureRetrySignal(t *testing.T) {
	for _, operation := range []string{"owners", "decided"} {
		for _, phase := range []string{"before_consume", "after_consume", "after_commit"} {
			t.Run(operation+"/"+phase, func(t *testing.T) {
				g, _ := guardStore(t)
				r, apply, _ := recoveryChange(t, g, operation)
				before := snapshotRights(t, g.store)
				injected := errors.New("private storage diagnostic")
				g.store.testApplyPhase = func(p string) error {
					if p == phase {
						return injected
					}
					return nil
				}
				err := apply()
				g.store.testApplyPhase = nil
				if !errors.Is(err, injected) || errors.Is(err, ErrRetrySameChange) != (phase != "before_consume") {
					t.Fatalf("phase %s classification: %v", phase, err)
				}
				if phase != "before_consume" && strings.Contains(err.Error(), injected.Error()) {
					t.Fatal("retry error exposed storage diagnostics")
				}
				used, err := g.appr.Get(ctx, r.ID)
				wantState := approvals.Consumed
				if phase == "before_consume" {
					wantState = approvals.Approved
				}
				if err != nil || used.State != wantState {
					t.Fatalf("consumption = %s, %v", used.State, err)
				}
				if phase != "after_commit" {
					rightsUnchanged(t, g, before)
					if err := apply(); err != nil {
						t.Fatalf("exact retry: %v", err)
					}
				}
				after := snapshotRights(t, g.store)
				if err := apply(); !errors.Is(err, approvals.ErrAlreadyConsumed) {
					t.Fatalf("committed replay: %v", err)
				}
				rightsUnchanged(t, g, after)
			})
		}
	}
}

func TestConsumeForReplayMismatchPrecedence(t *testing.T) {
	for _, operation := range []string{"owners", "decided"} {
		for _, state := range []string{"unchanged", "intervening_write", "expired"} {
			t.Run(operation+"/"+state, func(t *testing.T) {
				g, clock := guardStore(t)
				other := propose(t, g, "alice", "another approved change")
				r, apply, _ := recoveryChange(t, g, operation)
				interruptAfterConsume(t, g, r, apply)
				if state == "intervening_write" {
					if _, _, err := g.AppendOpenItem(ctx, "bob", "project", "newer state"); err != nil {
						t.Fatal(err)
					}
				} else if state == "expired" {
					clock.mu.Lock()
					clock.t = r.ExpiresAt
					clock.mu.Unlock()
				}
				before := snapshotRights(t, g.store)
				var mismatches []func() error
				if operation == "owners" {
					for _, args := range []struct {
						requester, project, target string
						owners                     []string
					}{
						{"bob", "project", "state", []string{"bob"}},
						{"alice", "project", "state/1", []string{"bob"}},
						{"alice", "project", "state", []string{"alice"}},
						{"alice", "another-project", "state", []string{"bob"}},
					} {
						mismatches = append(mismatches, func() error {
							_, err := g.ApplyOwnerChange(ctx, r.ID, args.requester, args.project, args.target, args.owners)
							return err
						})
					}
				} else {
					// The original decision ID is part of the immutable binding.
					var decisionID string
					if err := g.store.db.QueryRow(`SELECT id FROM decisions WHERE id != ?`, other.ID).Scan(&decisionID); err != nil {
						t.Fatal(err)
					}
					mismatches = []func() error{
						func() error { _, err := g.ApplyDecided(ctx, r.ID, "bob", "project", decisionID); return err },
						func() error { _, err := g.ApplyDecided(ctx, r.ID, "alice", "project", other.ID); return err },
					}
				}
				for i, mismatch := range mismatches {
					if err := mismatch(); !errors.Is(err, approvals.ErrMismatch) {
						t.Fatalf("mismatch %d = %v", i, err)
					}
					rightsUnchanged(t, g, before)
				}
				// A matching binding with a foreign reference cannot prove whether
				// the project version changed. It still fails closed.
				_, err := g.checkApproval(ctx, r.ID, r.Binding, "foreign-reference")
				want := ErrReconcile
				if state == "expired" {
					want = approvals.ErrExpired
				}
				if !errors.Is(err, want) {
					t.Fatalf("foreign reference = %v, want %v", err, want)
				}
				rightsUnchanged(t, g, before)
				used, err := g.appr.Get(ctx, r.ID)
				if err != nil || used.State != approvals.Consumed {
					t.Fatalf("replay changed approval = %s, %v", used.State, err)
				}
			})
		}
	}
}
