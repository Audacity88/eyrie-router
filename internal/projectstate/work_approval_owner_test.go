package projectstate

import (
	"errors"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

func TestWorkApproverHasNoMergeAuthority(t *testing.T) {
	for _, step := range []string{"merge-yes", "abort-dispatch"} {
		t.Run(step, func(t *testing.T) {
			f := newWorkFixture(t) // Alice holds work and approver, but not merge.
			f.approved()
			req := WorkRequest{RequestID: "approver-request", Version: f.item.Version, Submission: f.item.Submission, Head: f.item.Head, TargetBranch: f.item.TargetBranch}
			if step == "abort-dispatch" {
				f.gate("merge_yes")
				workReserve(f, "runner")
				req.Version, req.DispatchID = f.item.Version, f.item.DispatchID
			}
			before := f.unchanged()
			_, err := f.g.RequestWorkApproval(ctx, "alice", "project", f.item.ID, step+"/request", req)
			assertWorkErr(t, err, ErrForbidden)
			req.RequestID, req.ApprovalID = "approver-apply", "foreign-approval"
			_, err = f.call("alice", step+"/apply", "", req)
			assertWorkErr(t, err, ErrForbidden)
			before()
		})
	}
}

func TestWorkLowerGatesOwnerScope(t *testing.T) {
	for _, tc := range []struct {
		name      string
		targets   []string
		gates     []string
		risky     bool
		keepRisky bool
		allow     bool
	}{
		// New code items require dow, so cases that are not about dow keep it.
		{"unrelated-gate", []string{"gate:tests"}, []string{"tests", "dow", "merge_yes"}, false, false, false},
		{"gate-owner", []string{"gate:astra"}, []string{"tests", "dow", "merge_yes"}, false, false, true},
		{"partial-ownership", []string{"gate:astra"}, []string{"dow", "merge_yes"}, false, false, false},
		{"all-removed-gates", []string{"gate:astra", "gate:tests"}, []string{"dow", "merge_yes"}, false, false, true},
		{"merge-gate-needs-merge", []string{"gate:astra"}, []string{"tests", "astra", "dow"}, false, false, false},
		{"merge-gate-owner", []string{"merge"}, []string{"tests", "astra", "dow"}, false, false, true},
		{"risky-needs-probe", []string{"gate:astra"}, []string{"tests", "astra", "dow", "probe", "merge_yes"}, true, false, false},
		{"risky-probe-owner", []string{"gate:probe"}, []string{"tests", "astra", "dow", "probe", "merge_yes"}, true, false, true},
		{"project-approver", []string{"approver"}, []string{"merge_yes"}, true, false, true},
		{"name-is-not-authority", nil, []string{"tests", "dow", "merge_yes"}, false, false, false},
		{"implicit-probe-retained", []string{"gate:astra"}, []string{"tests", "dow", "merge_yes"}, true, true, true},
		{"dow-needs-gate-dow", []string{"gate:astra", "gate:tests"}, []string{"tests", "merge_yes"}, false, false, false},
		{"dow-gate-owner", []string{"gate:astra", "gate:dow"}, []string{"tests", "merge_yes"}, false, false, true},
		{"dow-tests-owner-is-not-dow", []string{"gate:tests"}, []string{"tests", "astra", "merge_yes"}, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkFixture(t)
			register(t, f.g.store, "commander")
			if tc.risky {
				f.run("alice", "edit", "", WorkRequest{Risky: workBool(true)})
			}
			for _, target := range tc.targets {
				setOwners(t, f.g, target, "commander")
			}
			req := WorkRequest{RequestID: "scope", Version: f.item.Version, Risky: workBool(tc.keepRisky), GatesRequired: tc.gates}
			before := f.unchanged()
			a, err := f.g.RequestWorkApproval(ctx, "commander", "project", f.item.ID, "lower-gates/request", req)
			if !tc.allow {
				assertWorkErr(t, err, ErrForbidden)
				before()
				// Even an approval created outside the work route cannot grant
				// the missing project/gate ownership at the apply boundary.
				binding, err := workApprovalBinding("commander", f.item, "lower-gates/apply", req)
				if err != nil {
					t.Fatal(err)
				}
				a, err = f.g.appr.Create(ctx, binding, "Scope test", approvalTTL)
				if err != nil {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			approve(t, f.g, a)
			req.RequestID, req.ApprovalID = "apply-scope", a.ID
			_, err = f.call("commander", "lower-gates/apply", "", req)
			if !tc.allow {
				assertWorkErr(t, err, ErrForbidden)
				before()
				approved, err := f.g.appr.Get(ctx, a.ID)
				if err != nil || approved.State != approvals.Approved {
					t.Fatalf("refusal consumed approval: %v, %v", approved.State, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			workAssertReplay(t, f.g.store)
		})
	}
}

func TestWorkApprovalRecoveryRechecksProjectOwners(t *testing.T) {
	for _, step := range []string{"merge-yes", "lower-gates", "abort-dispatch"} {
		t.Run(step, func(t *testing.T) {
			f := newWorkFixture(t)
			f.approved()
			target := "merge"
			req := WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: f.item.TargetBranch}
			if step == "lower-gates" {
				target = "gate:astra"
				req = WorkRequest{Risky: workBool(false), GatesRequired: []string{"tests", "merge_yes"}}
			}
			if step == "abort-dispatch" {
				f.gate("merge_yes")
				workReserve(f, "runner")
				req = WorkRequest{DispatchID: f.item.DispatchID}
			}
			a := f.request("reviewer", step+"/request", req)
			approve(t, f.g, a)
			req.RequestID, req.ApprovalID, req.Version = "owner-recovery", a.ID, f.item.Version
			f.g.store.testApplyPhase = func(phase string) error {
				if phase == "after_consume" {
					return errors.New("injected commit failure")
				}
				return nil
			}
			_, err := f.call("reviewer", step+"/apply", "", req)
			assertWorkErr(t, err, ErrRetrySameChange)
			f.g.store.testApplyPhase = nil
			peer := workPeerGuard(t, f.g)
			setOwners(t, peer, target, "runner")
			// The same role in another project must not authorize recovery.
			if _, err := peer.store.CreateProject(ctx, "foreign", "Foreign", "operator"); err != nil {
				t.Fatal(err)
			}
			if _, err := peer.store.db.Exec(`INSERT INTO owners VALUES ('foreign',?,'reviewer')`, target); err != nil {
				t.Fatal(err)
			}
			before := f.unchanged()
			_, err = f.call("reviewer", step+"/apply", "", req)
			assertWorkErr(t, err, ErrForbidden)
			before()
			request := req
			request.RequestID, request.ApprovalID = "foreign-owner-request", ""
			_, err = f.g.RequestWorkApproval(ctx, "reviewer", "project", f.item.ID, step+"/request", request)
			assertWorkErr(t, err, ErrForbidden)
			before()
			setOwners(t, peer, target, "runner", "reviewer")
			f.run("reviewer", step+"/apply", "", req)
			workAssertReplay(t, peer.store)
		})
	}
}
