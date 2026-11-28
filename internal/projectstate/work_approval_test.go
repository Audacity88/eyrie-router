package projectstate

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

func TestWorkApprovalRecoveryAcrossStores(t *testing.T) {
	for _, step := range []string{"merge-yes", "lower-gates", "abort-dispatch"} {
		for _, mutate := range []bool{false, true} {
			name := "unchanged"
			if mutate {
				name = "intervening-write"
			}
			t.Run(step+"/"+name, func(t *testing.T) {
				f := newWorkFixture(t)
				f.approved()
				actor := "alice"
				req := WorkRequest{}
				switch step {
				case "merge-yes":
					actor = "reviewer"
					req = WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: f.item.TargetBranch}
				case "lower-gates":
					req = WorkRequest{Risky: workBool(false), GatesRequired: []string{"tests", "merge_yes"}}
				case "abort-dispatch":
					actor = "reviewer"
					f.gate("merge_yes")
					f.run("runner", "merge/begin", "", WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: f.item.TargetBranch, TargetTip: strings.Repeat("c", 40)})
					req.DispatchID = f.item.DispatchID
				}
				a := f.request(actor, step+"/request", req)
				approve(t, f.g, a)
				req.RequestID, req.ApprovalID, req.Version = "cross-store-recovery", a.ID, f.item.Version
				peer := workPeerGuard(t, f.g)
				before := f.unchanged()
				f.g.store.testApplyPhase = func(phase string) error {
					if phase == "after_consume" {
						return errors.New("injected commit failure")
					}
					return nil
				}
				_, err := f.call(actor, step+"/apply", "", req)
				assertWorkErr(t, err, ErrRetrySameChange)
				f.g.store.testApplyPhase = nil
				before()
				if mutate {
					action := "send-back"
					mutation := WorkRequest{RequestID: "peer-mutation", Version: f.item.Version, Reason: "Intervening write"}
					by := "alice"
					if step == "abort-dispatch" {
						action, by, mutation.DispatchID = "merge/abort", "runner", f.item.DispatchID
					}
					if _, err := peer.Work(ctx, by, "project", f.item.ID, action, "", mutation); err != nil {
						t.Fatal(err)
					}
				}
				before = f.unchanged()
				type outcome struct {
					item WorkItem
					err  error
				}
				start := make(chan struct{})
				results := make(chan outcome, 2)
				for _, g := range []*Guard{f.g, peer} {
					go func(g *Guard) {
						<-start
						w, err := g.Work(ctx, actor, "project", f.item.ID, step+"/apply", "", req)
						results <- outcome{w, err}
					}(g)
				}
				close(start)
				first, second := <-results, <-results
				if mutate {
					assertWorkErr(t, first.err, ErrReconcile)
					assertWorkErr(t, second.err, ErrReconcile)
					before()
				} else if first.err != nil || second.err != nil || !reflect.DeepEqual(first.item, second.item) {
					t.Fatalf("competing recovery outcomes differ: %v, %v", first.err, second.err)
				}
				var events int
				if err := peer.store.db.QueryRow(`SELECT count(*) FROM work_events WHERE approval_id=?`, a.ID).Scan(&events); err != nil {
					t.Fatal(err)
				}
				want := 1
				if mutate {
					want = 0
				}
				if events != want {
					t.Fatalf("approval recorded %d times, want %d", events, want)
				}
				for _, g := range []*Guard{f.g, peer} {
					workAssertReplay(t, g.store)
				}
			})
		}
	}
}

func TestWorkLowerGatesCommitRecovery(t *testing.T) {
	for _, mutate := range []bool{false, true} {
		name := "same item version"
		if mutate {
			name = "intervening item version"
		}
		t.Run(name, func(t *testing.T) {
			f := newWorkFixture(t)
			f.approved()
			low := false
			a := f.request("alice", "lower-gates/request", WorkRequest{Risky: &low, GatesRequired: []string{"tests", "merge_yes"}})
			approve(t, f.g, a)
			r := WorkRequest{RequestID: "lower-recovery", ApprovalID: a.ID, Version: f.item.Version, Risky: &low, GatesRequired: []string{"tests", "merge_yes"}}
			unchanged := f.unchanged()
			f.g.store.testApplyPhase = func(phase string) error {
				if phase == "after_consume" {
					return errors.New("injected state commit failure")
				}
				return nil
			}
			_, err := f.call("alice", "lower-gates/apply", "", r)
			assertWorkErr(t, err, ErrRetrySameChange)
			unchanged()
			consumed, err := f.g.appr.Get(ctx, a.ID)
			if err != nil || consumed.State != approvals.Consumed {
				t.Fatalf("failure did not leave recoverable consumed approval: %+v %v", consumed, err)
			}
			f.g.store.testApplyPhase = nil
			if mutate {
				f.run("alice", "send-back", "", WorkRequest{Reason: "A revision before recovery"})
			}
			beforeRetry := f.unchanged()
			_, err = f.call("alice", "lower-gates/apply", "", r)
			if mutate {
				assertWorkErr(t, err, ErrReconcile)
				beforeRetry()
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if contains(f.item.GatesRequired, "astra") {
					t.Fatal("recovered lowering did not apply")
				}
				if _, err = f.call("alice", "lower-gates/apply", "", r); err != nil {
					t.Fatal("committed lowering replay", err)
				}
				workAssertReplay(t, f.g.store)
			}
		})
	}
}

func TestWorkAbortDispatchCommitRecovery(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.gate("merge_yes")
	f.run("runner", "merge/begin", "", WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: f.item.TargetBranch, TargetTip: strings.Repeat("c", 40)})
	dispatch := f.item.DispatchID
	a := f.request("reviewer", "abort-dispatch/request", WorkRequest{DispatchID: dispatch})
	approve(t, f.g, a)
	r := WorkRequest{RequestID: "abort-recovery", ApprovalID: a.ID, Version: f.item.Version}
	unchanged := f.unchanged()
	f.g.store.testApplyPhase = func(phase string) error {
		if phase == "after_consume" {
			return errors.New("injected state commit failure")
		}
		return nil
	}
	_, err := f.call("reviewer", "abort-dispatch/apply", "", r)
	assertWorkErr(t, err, ErrRetrySameChange)
	unchanged()
	f.g.store.testApplyPhase = nil
	if _, err = f.call("reviewer", "abort-dispatch/apply", "", r); err != nil {
		t.Fatal(err)
	}
	if f.item.Status != "approved" || f.item.DispatchID != "" {
		t.Fatalf("abort recovery retained reservation: %+v", f.item)
	}
	if _, err = f.call("reviewer", "abort-dispatch/apply", "", r); err != nil {
		t.Fatal("committed abort replay", err)
	}
	var count int
	if err = f.g.store.db.QueryRow(`SELECT count(*) FROM work_events WHERE approval_id=?`, a.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("abort applied %d times: %v", count, err)
	}
	workAssertReplay(t, f.g.store)
}

func TestWorkApprovalBindingCanonicalHashes(t *testing.T) {
	w := WorkItem{ProjectID: "project", ID: "item", Submission: 2, Head: "H", TargetBranch: "main", Version: 9, DispatchID: "D", DispatchBy: "runner", DispatchTargetTip: "T"}
	low := false
	for _, tc := range []struct {
		action, name, payload string
		req                   WorkRequest
	}{
		{"merge-yes/apply", "work.merge", `{"head":"H","item":"item","project":"project","submission":2,"target_branch":"main"}`, WorkRequest{}},
		{"lower-gates/apply", "work.lower_gates", `{"gates_required":["astra","merge_yes","tests"],"item":"item","item_version":9,"project":"project","risky":false}`, WorkRequest{Risky: &low, GatesRequired: []string{"tests", "astra", "merge_yes"}}},
		{"abort-dispatch/apply", "work.abort_dispatch", `{"dispatch_by":"runner","dispatch_id":"D","dispatch_target_tip":"T","head":"H","item":"item","project":"project","submission":2,"target_branch":"main"}`, WorkRequest{}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			b, err := workApprovalBinding("requester", w, tc.action, tc.req)
			if err != nil {
				t.Fatal(err)
			}
			if b.Actor != "requester" || b.Project != "project" || b.Target != "work:item" || b.Action != tc.name || b.PayloadHash != approvals.HashPayload([]byte(tc.payload)) {
				t.Fatalf("binding differs from canonical contract: %+v", b)
			}
		})
	}
}

func TestWorkOrphanApprovalCannotApply(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	w := f.item
	w.Version++
	low := false
	req := WorkRequest{GatesRequired: []string{"tests", "merge_yes"}, Risky: &low}
	binding, e := workApprovalBinding("alice", w, "lower-gates/apply", req)
	if e != nil {
		t.Fatal(e)
	}
	a, e := f.g.appr.Create(ctx, binding, "Orphan request after failed state commit", approvalTTL)
	if e != nil {
		t.Fatal(e)
	}
	approve(t, f.g, a)
	f.run("alice", "block", "", WorkRequest{Reason: "Occupy the predicted version"})
	before := f.unchanged()
	_, e = f.call("alice", "lower-gates/apply", "", WorkRequest{ApprovalID: a.ID, GatesRequired: req.GatesRequired, Risky: &low})
	assertWorkErr(t, e, approvals.ErrMismatch)
	before()
	a, e = f.g.appr.Get(ctx, a.ID)
	if e != nil || a.State != approvals.Approved {
		t.Fatal("orphan approval consumed")
	}
}

func TestWorkRecoveryChangedArtifactReconciles(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	a := f.request("reviewer", "merge-yes/request", WorkRequest{Head: f.item.Head, Submission: f.item.Submission, TargetBranch: f.item.TargetBranch})
	approve(t, f.g, a)
	req := WorkRequest{RequestID: "artifact-recovery", ApprovalID: a.ID, Version: f.item.Version}
	f.g.store.testApplyPhase = func(p string) error {
		if p == "after_consume" {
			return errors.New("commit failure")
		}
		return nil
	}
	_, e := f.call("reviewer", "merge-yes/apply", "", req)
	assertWorkErr(t, e, ErrRetrySameChange)
	f.g.store.testApplyPhase = nil
	f.run("alice", "send-back", "", WorkRequest{Reason: "new artifact"})
	f.token = workSchemaToken(t)
	f.run("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
	f.run("alice", "submit", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token, Head: strings.Repeat("d", 40), Branch: "work/item"})
	before := f.unchanged()
	_, e = f.call("reviewer", "merge-yes/apply", "", req)
	assertWorkErr(t, e, ErrReconcile)
	before()
}
