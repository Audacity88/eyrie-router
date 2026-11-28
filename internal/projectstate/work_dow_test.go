package projectstate

import (
	"strings"
	"testing"
)

func TestWorkDoWIndependentGate(t *testing.T) {
	f := newWorkFixture(t)
	if !contains(f.item.GatesRequired, "dow") {
		t.Fatal("code profile does not require DoW")
	}
	register(t, f.g.store, "dow-reviewer")
	setOwners(t, f.g, "gate:dow", "dow-reviewer")
	// A tests owner has no authority to record DoW, and vice versa.
	f.run("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
	f.run("alice", "submit", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token, Head: strings.Repeat("a", 40), Branch: "work/" + f.item.ID})
	req := WorkRequest{Submission: f.item.Submission, Head: f.item.Head, Result: "pass"}
	for _, tc := range []struct{ actor, gate string }{{"reviewer", "dow"}, {"dow-reviewer", "tests"}} {
		unchanged := f.unchanged()
		_, err := f.call(tc.actor, "gate", tc.gate, req)
		assertWorkErr(t, err, ErrForbidden)
		unchanged()
	}
	f.gate("tests")
	f.gate("astra")
	if f.item.Status != "in_review" {
		t.Fatal("other review gates bypassed DoW")
	}
	unchanged := f.unchanged()
	_, err := f.call("reviewer", "gate", "merge_yes", WorkRequest{Submission: req.Submission, Head: req.Head, TargetBranch: "main", Result: "pass"})
	assertWorkErr(t, err, ErrBadTransition)
	unchanged()
	for _, stale := range []WorkRequest{
		{Submission: req.Submission, Head: strings.Repeat("b", 40), Result: "pass"},
		{Submission: req.Submission + 1, Head: req.Head, Result: "pass"},
	} {
		_, err := f.call("dow-reviewer", "gate", "dow", stale)
		assertWorkErr(t, err, ErrStaleHead)
		unchanged()
	}
	f.run("dow-reviewer", "gate", "dow", req)
	if f.item.Status != "approved" {
		t.Fatal("current DoW verdict did not complete review")
	}
	record, err := f.g.store.GetWork(ctx, "project", f.item.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, gate := range record.Gates {
		if gate.Gate == "dow" && gate.ByAgent == "dow-reviewer" && gate.Head == req.Head && gate.Submission == req.Submission {
			found = true
		}
	}
	if !found {
		t.Fatal("DoW verdict lost its reviewer or artifact binding")
	}
	f.run("dow-reviewer", "gate", "dow", WorkRequest{Submission: req.Submission, Head: req.Head, Result: "fail"})
	if f.item.Status != "changes_requested" {
		t.Fatal("failed DoW did not request changes")
	}
	f.token = workSchemaToken(t)
	f.run("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
	f.run("alice", "submit", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token, Head: req.Head, Branch: "work/" + f.item.ID})
	record, err = f.g.store.GetWork(ctx, "project", f.item.ID)
	if err != nil || len(record.Gates) != 0 {
		t.Fatal("same-head resubmission retained gate verdicts", err)
	}
	unchanged = f.unchanged()
	_, err = f.call("dow-reviewer", "gate", "dow", req)
	assertWorkErr(t, err, ErrStaleHead)
	unchanged()
	peer := workPeerGuard(t, f.g)
	workAssertReplay(t, peer.store)
}

func TestWorkDoWClaimAndSelfReviewRefused(t *testing.T) {
	f := newWorkFixture(t)
	setOwners(t, f.g, "gate:dow", "alice")
	unchanged := f.unchanged()
	_, err := f.call("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
	assertWorkErr(t, err, ErrForbidden)
	unchanged()
	setOwners(t, f.g, "gate:dow")
	f.run("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
	f.run("alice", "submit", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token, Head: strings.Repeat("a", 40), Branch: "work/" + f.item.ID})
	setOwners(t, f.g, "gate:dow", "alice")
	unchanged = f.unchanged()
	_, err = f.call("alice", "gate", "dow", WorkRequest{Submission: f.item.Submission, Head: f.item.Head, Result: "pass"})
	assertWorkErr(t, err, ErrForbidden)
	unchanged()
}

func TestWorkDoWPolicyRequiresApprovedLowering(t *testing.T) {
	f := newWorkFixture(t)
	f.run("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
	f.run("alice", "submit", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token, Head: strings.Repeat("a", 40), Branch: "work/" + f.item.ID})
	f.gate("tests")
	f.gate("astra")
	policy := WorkRequest{GatesRequired: []string{"tests", "astra", "merge_yes"}, Risky: workBool(false)}
	unchanged := f.unchanged()
	_, err := f.call("alice", "edit", "", policy)
	assertWorkErr(t, err, ErrForbidden)
	unchanged()
	a := f.request("alice", "lower-gates/request", policy)
	approve(t, f.g, a)
	policy.ApprovalID = a.ID
	f.run("alice", "lower-gates/apply", "", policy)
	if f.item.Status != "approved" {
		t.Fatal("approved lowering did not recompute review")
	}
	// Stored policies without DoW remain readable and can opt in explicitly.
	peer := workPeerGuard(t, f.g)
	workAssertReplay(t, peer.store)
	f.run("alice", "edit", "", WorkRequest{GatesRequired: append(append([]string{}, f.item.GatesRequired...), "dow")})
	if f.item.Status != "in_review" {
		t.Fatal("adding DoW accepted a missing verdict")
	}
	f.gate("dow")
	if f.item.Status != "approved" {
		t.Fatal("DoW did not complete the raised gate policy")
	}
	workAssertReplay(t, f.g.store)
}
