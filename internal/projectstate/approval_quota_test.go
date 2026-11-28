package projectstate

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

func TestPendingStateApprovalClassificationDoesNotDecide(t *testing.T) {
	for _, native := range []bool{false, true} {
		name := "state"
		if native {
			name = "native with state binding"
		}
		t.Run(name, func(t *testing.T) {
			g, _ := guardStore(t)
			binding := ownerBinding("alice", "project", "state", []string{"bob"})
			var record approvals.Request
			var err error
			if native {
				record, err = g.appr.CreateNative(ctx, binding, "Untrusted summary", time.Hour, []string{"approve", "deny"})
			} else {
				record, err = g.appr.Create(ctx, binding, "Untrusted summary", time.Hour)
			}
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				state, err := IsPendingStateApproval(ctx, g.appr, record)
				if err != nil || state == native {
					t.Fatalf("classification = %t, %v", state, err)
				}
				after, err := g.appr.Get(ctx, record.ID)
				if err != nil || !reflect.DeepEqual(record, after) {
					t.Fatalf("classification changed approval: %+v, %v", after, err)
				}
			}
			// A stale pending snapshot must not classify an ended request as
			// pending, or change the completed decision while checking it.
			if native {
				_, err = g.appr.DecideNative(ctx, record.ID, "deny", OperatorDecider, approvals.ViaLocalUI)
			} else {
				_, err = g.appr.Decide(ctx, record.ID, false, OperatorDecider, approvals.ViaLocalUI)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := g.appr.Get(ctx, record.ID)
			if err != nil {
				t.Fatal(err)
			}
			state, err := IsPendingStateApproval(ctx, g.appr, record)
			if err != nil || state {
				t.Fatalf("stale requested record classified as pending: %t, %v", state, err)
			}
			after, err := g.appr.Get(ctx, record.ID)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("classification changed denial: %+v, %v", after, err)
			}
		})
	}
}

func TestApprovalQuotaPerProject(t *testing.T) {
	g, _ := guardStore(t)
	// Trusted historical requests also count against new Guard requests.
	for i := 0; i < approvals.StateApprovalProjectLimit; i++ {
		b := ownerBinding(fmt.Sprintf("actor-%d", i), "project", "state", []string{"bob"})
		if _, err := g.appr.Create(ctx, b, "fixture", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	d := propose(t, g, "alice", "A pending decision")
	before := snapshotRights(t, g.store)
	for _, request := range []func() (approvals.Request, error){
		func() (approvals.Request, error) {
			return g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
		},
		func() (approvals.Request, error) { return g.RequestDecided(ctx, "alice", "project", d.ID) },
	} {
		if r, err := request(); !errors.Is(err, ErrApprovalQuota) || r.ID != "" {
			t.Fatalf("project quota: ID %q, error %v", r.ID, err)
		}
	}
	rightsUnchanged(t, g, before)
	pending, err := g.appr.Pending(ctx)
	if err != nil || len(pending) != approvals.StateApprovalProjectLimit {
		t.Fatalf("refusal changed backlog: pending %d, error %v", len(pending), err)
	}
}

func TestApprovalQuotaPerRequester(t *testing.T) {
	t.Run("shared across actions and scoped to requester and project", func(t *testing.T) {
		g, _ := guardStore(t)
		decision, err := g.ProposeDecision(ctx, "alice", "project", "A pending decision")
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 5; i++ {
			if i%2 == 0 {
				_, err = g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
			} else {
				_, err = g.RequestDecided(ctx, "alice", "project", decision.ID)
			}
			if err != nil {
				t.Fatalf("request %d: %v", i+1, err)
			}
		}
		before := snapshotRights(t, g.store)
		for _, request := range []func() (approvals.Request, error){
			func() (approvals.Request, error) {
				return g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
			},
			func() (approvals.Request, error) { return g.RequestDecided(ctx, "alice", "project", decision.ID) },
		} {
			r, err := request()
			if !errors.Is(err, ErrApprovalQuota) || r.ID != "" {
				t.Fatalf("sixth request = %v, ID present %t", err, r.ID != "")
			}
			pending, err := g.appr.Pending(ctx)
			if err != nil || len(pending) != 5 {
				t.Fatalf("refused request created approval: pending %d, error %v", len(pending), err)
			}
		}
		rightsUnchanged(t, g, before)
		if _, err := g.RequestOwnerChange(ctx, "bob", "project", "state", []string{"bob"}); err != nil {
			t.Fatalf("other requester was limited: %v", err)
		}
		if _, err := g.store.CreateProject(ctx, "other", "Other project", OperatorDecider); err != nil {
			t.Fatal(err)
		}
		if _, err := g.RequestOwnerChange(ctx, "alice", "other", "state", []string{"bob"}); err != nil {
			t.Fatalf("other project was limited: %v", err)
		}
	})

	for _, release := range []string{"approve", "deny", "expire"} {
		t.Run(release+" frees a slot", func(t *testing.T) {
			g, clock := guardStore(t)
			var first approvals.Request
			for i := 0; i < 5; i++ {
				r, err := g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"})
				if err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					first = r
				}
			}
			if release == "expire" {
				clock.mu.Lock()
				clock.t = clock.t.Add(72*time.Hour + time.Second)
				clock.mu.Unlock()
			} else if _, err := g.appr.Decide(ctx, first.ID, release == "approve", OperatorDecider, approvals.ViaLocalUI); err != nil {
				t.Fatal(err)
			}
			if _, err := g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"}); err != nil {
				t.Fatalf("released approval retained quota: %v", err)
			}
			if release != "expire" {
				if _, err := g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"}); !errors.Is(err, ErrApprovalQuota) {
					t.Fatalf("deciding one approval released more than one slot: %v", err)
				}
			}
		})
	}

	t.Run("only state approvals count", func(t *testing.T) {
		g, _ := guardStore(t)
		for _, kind := range []string{"wrong action", "wrong target", "native"} {
			for i := 0; i < approvals.StateApprovalProjectLimit; i++ {
				binding := approvals.Binding{Actor: "alice", Project: "project", Target: "projectstate:state", Action: "projectstate.set_owners", PayloadHash: approvals.HashPayload([]byte("fixture"))}
				if kind == "wrong action" {
					binding.Action = "projectstate.unrecognized"
				}
				if kind == "wrong target" {
					binding.Target = "runtime:state"
				}
				var err error
				if kind == "native" {
					_, err = g.appr.CreateNative(ctx, binding, "Native fixture", time.Hour, []string{"approve", "deny"})
				} else {
					_, err = g.appr.Create(ctx, binding, "Non-state fixture", time.Hour)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		if _, err := g.RequestOwnerChange(ctx, "alice", "project", "state", []string{"bob"}); err != nil {
			t.Fatalf("non-state requests consumed state quota: %v", err)
		}
	})
}
