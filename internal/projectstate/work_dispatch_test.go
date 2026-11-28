package projectstate

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

func workBeginRequest(w WorkItem) WorkRequest {
	return WorkRequest{Submission: w.Submission, Head: w.Head, TargetBranch: w.TargetBranch, TargetTip: strings.Repeat("c", 40)}
}
func workMergeRequest(w WorkItem, commit string) WorkRequest {
	return WorkRequest{DispatchID: w.DispatchID, MergeCommit: commit, Submission: w.Submission, Head: w.Head, TargetBranch: w.TargetBranch, TargetTip: w.DispatchTargetTip}
}
func workReserve(f *workFixture, actor string) WorkItem {
	f.t.Helper()
	return f.run(actor, "merge/begin", "", workBeginRequest(f.item))
}
func workAssertReplayValid(t *testing.T, f *workFixture) {
	t.Helper()
	tx, err := f.g.store.readDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := validateWorkContents(tx); err != nil {
		t.Fatal(err)
	}
}

func TestWorkA7b_MergeCommitObjectIsExact(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.gate("merge_yes")
	reserved := workReserve(f, "runner")
	before := f.unchanged()
	// The trusted Git verifier rejects a merge whose second parent is H2.
	// The branch may have advanced, but the reserved commit remains H.
	_, err := f.call("runner", "merge", "", workMergeRequest(reserved, strings.Repeat("d", 40)))
	assertWorkErr(t, err, ErrStaleHead)
	before()
	if f.item.Head != strings.Repeat("a", 40) || f.item.Status != "merging" {
		t.Fatal("reservation followed a moving branch")
	}
	merged := f.run("runner", "merge", "", workMergeRequest(reserved, strings.Repeat("b", 40)))
	if merged.Status != "merged" {
		t.Fatal("exact commit merge was refused")
	}
	workAssertReplayValid(t, f)
}

func TestWorkA7e_AddedGateRecomputesApproval(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.gate("merge_yes")
	submission := f.item.Submission
	gates := append(append([]string{}, f.item.GatesRequired...), "probe")
	f.run("alice", "edit", "", WorkRequest{GatesRequired: gates})
	if f.item.Status != "in_review" || f.item.Submission != submission {
		t.Fatal("gate addition failed to invalidate approval independently of submission")
	}
	before := f.unchanged()
	_, err := f.call("runner", "merge/begin", "", workBeginRequest(f.item))
	assertWorkErr(t, err, ErrBadTransition)
	before()
	f.gate("probe")
	if f.item.Status != "approved" {
		t.Fatal("current-head probe did not restore approval")
	}
	workReserve(f, "runner")
	workAssertReplayValid(t, f)
}

func TestWorkA7f_MergingFreezesEveryMutation(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.gate("merge_yes")
	lower := f.request("alice", "lower-gates/request", WorkRequest{GatesRequired: []string{"tests", "merge_yes"}, Risky: workBool(false)})
	approve(t, f.g, lower)
	reserved := workReserve(f, "runner")
	content := "a changed specification"
	for _, test := range []struct {
		actor, action, gate string
		req                 WorkRequest
	}{
		{"alice", "send-back", "", WorkRequest{Reason: "conflict"}},
		{"alice", "submit", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token, Head: f.item.Head, Branch: "work/item"}},
		{"alice", "edit", "", WorkRequest{Spec: &content}},
		{"alice", "block", "", WorkRequest{Reason: "pause"}},
		{"reviewer", "gate", "tests", WorkRequest{Submission: f.item.Submission, Head: f.item.Head, Result: "pass"}},
		{"alice", "lower-gates/apply", "", WorkRequest{ApprovalID: lower.ID, GatesRequired: []string{"tests", "merge_yes"}, Risky: workBool(false)}},
		{"reviewer", "merge/begin", "", workBeginRequest(f.item)},
	} {
		t.Run(test.action, func(t *testing.T) {
			before := f.unchanged()
			_, err := f.call(test.actor, test.action, test.gate, test.req)
			assertWorkErr(t, err, ErrBadTransition)
			before()
		})
	}
	before := f.unchanged()
	_, err := f.call("reviewer", "merge", "", workMergeRequest(reserved, strings.Repeat("b", 40)))
	assertWorkErr(t, err, ErrForbidden)
	before()
	a, err := f.g.appr.Get(ctx, lower.ID)
	if err != nil || !a.ConsumedAt.IsZero() {
		t.Fatal("refused gate lowering consumed approval")
	}
}

func TestWorkA7g_OwnerRemovalPreservesOnlyExistingReservation(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.gate("merge_yes")
	reserved := workReserve(f, "reviewer")
	// Exercise the real Operator-only owner-change flow after reservation commit.
	setOwners(t, f.g, "merge", "runner")
	before := f.unchanged()
	_, err := f.call("runner", "merge", "", workMergeRequest(reserved, strings.Repeat("b", 40)))
	assertWorkErr(t, err, ErrForbidden)
	before()
	f.run("reviewer", "merge/abort", "", WorkRequest{DispatchID: reserved.DispatchID, Reason: "push did not land and will not be retried"})
	before = f.unchanged()
	_, err = f.call("reviewer", "merge/begin", "", workBeginRequest(f.item))
	assertWorkErr(t, err, ErrForbidden)
	before()
	workReserve(f, "runner")
	workAssertReplayValid(t, f)
}

func TestWorkA7i_LostBeginAndMergeResponsesRecordOnce(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.gate("merge_yes")
	begin := workBeginRequest(f.item)
	begin.RequestID = "lost-begin"
	begin.Version = f.item.Version
	reserved := f.run("runner", "merge/begin", "", begin)
	replay := f.run("runner", "merge/begin", "", begin)
	if !reflect.DeepEqual(reserved, replay) {
		t.Fatal("lost begin retry changed reservation")
	}
	var checks int
	f.g.SetWorkMergeVerifier(func(_ context.Context, p, commit, tip, head string) error {
		checks++
		if p != "project" || commit != strings.Repeat("b", 40) || tip != strings.Repeat("c", 40) || head != strings.Repeat("a", 40) {
			return ErrStaleHead
		}
		return nil
	})
	merge := workMergeRequest(reserved, strings.Repeat("b", 40))
	merge.RequestID = "lost-merge"
	merge.Version = f.item.Version
	merged := f.run("runner", "merge", "", merge)
	replay = f.run("runner", "merge", "", merge)
	if !reflect.DeepEqual(merged, replay) || checks != 1 {
		t.Fatal("lost merge response re-recorded or re-dispatched merge")
	}
	// Fetching Git and resending the same confirmed commit uses the same stored
	// outcome; a fresh request cannot make a second terminal transition.
	before := f.unchanged()
	_, err := f.call("runner", "merge", "", workMergeRequest(reserved, merge.MergeCommit))
	assertWorkErr(t, err, ErrBadTransition)
	before()
	var count int
	if err := f.g.store.db.QueryRow(`SELECT count(*) FROM work_events WHERE item_id='item' AND action='merge'`).Scan(&count); err != nil || count != 1 {
		t.Fatal("merge was recorded more than once")
	}
	workAssertReplayValid(t, f)
}

func TestWorkA7j_ExpiredDispatchIsNotOwnerAbortable(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.gate("merge_yes")
	first := workReserve(f, "runner")
	f.clock.mu.Lock()
	f.clock.t = f.clock.t.Add(16 * time.Minute)
	f.clock.mu.Unlock()
	before := f.unchanged()
	_, err := f.call("alice", "merge/abort", "", WorkRequest{DispatchID: first.DispatchID, Reason: "expired"})
	assertWorkErr(t, err, ErrForbidden)
	before()
	if f.item.Status != "merging" {
		t.Fatal("expired reservation released itself")
	}
	f.run("runner", "merge/abort", "", WorkRequest{DispatchID: first.DispatchID, Reason: "push stopped without landing"})
	second := workReserve(f, "runner")
	if second.DispatchID == first.DispatchID {
		t.Fatal("new reservation reused dispatch ID")
	}
	for _, action := range []string{"merge", "merge/abort"} {
		before = f.unchanged()
		_, err = f.call("runner", action, "", WorkRequest{DispatchID: first.DispatchID, MergeCommit: strings.Repeat("b", 40), Reason: "old attempt"})
		assertWorkErr(t, err, ErrWorkStaleVersion)
		before()
	}
	workAssertReplayValid(t, f)
}

func TestWorkA7k_UnblockAndBeginRecheckCurrentGatePolicy(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.gate("merge_yes")
	f.run("alice", "block", "", WorkRequest{Reason: "pause for probe"})
	gates := append(append([]string{}, f.item.GatesRequired...), "probe")
	f.run("alice", "edit", "", WorkRequest{GatesRequired: gates})
	f.run("alice", "unblock", "", WorkRequest{})
	if f.item.Status != "in_review" {
		t.Fatal("unblock restored stale approval")
	}
	before := f.unchanged()
	_, err := f.call("runner", "merge/begin", "", workBeginRequest(f.item))
	assertWorkErr(t, err, ErrBadTransition)
	before()
	f.gate("probe")
	if f.item.Status != "approved" {
		t.Fatal("current-head probe did not satisfy raised gate policy")
	}
	// Status alone is not authorization: a missing gate row must be detected at
	// begin even if a damaged or external writer left status=approved.
	execRaw(t, f.g.store.db, `DELETE FROM work_gate_results WHERE item_id='item' AND gate='tests'`)
	before = f.unchanged()
	_, err = f.call("runner", "merge/begin", "", workBeginRequest(f.item))
	assertWorkErr(t, err, ErrBadTransition)
	before()
}

func TestWorkA7m_UnblockNeverAdvancesChangesRequestedOrOpen(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.gate("merge_yes")
	f.run("alice", "send-back", "", WorkRequest{Reason: "resolve conflict"})
	f.run("alice", "block", "", WorkRequest{Reason: "waiting"})
	f.run("alice", "unblock", "", WorkRequest{})
	if f.item.Status != "changes_requested" {
		t.Fatal("unblock restored approval over send-back")
	}
	before := f.unchanged()
	_, err := f.call("runner", "merge/begin", "", workBeginRequest(f.item))
	assertWorkErr(t, err, ErrBadTransition)
	before()
	workAssertReplayValid(t, f)
	open := newWorkFixture(t)
	open.run("alice", "block", "", WorkRequest{Reason: "waiting"})
	open.run("alice", "unblock", "", WorkRequest{})
	if open.item.Status != "open" {
		t.Fatal("open item advanced on unblock")
	}
	open.run("bob", "claim", "", WorkRequest{ItemID: open.item.ID, LeaseToken: open.token})
	workAssertReplayValid(t, open)
}

func TestWorkA7n_RepeatedBlockPreservesOrigin(t *testing.T) {
	f := newWorkFixture(t)
	f.run("alice", "block", "", WorkRequest{Reason: "first block"})
	if f.item.BlockedFrom != "open" {
		t.Fatal("block lost original state")
	}
	before := f.unchanged()
	_, err := f.call("alice", "block", "", WorkRequest{Reason: "second block"})
	assertWorkErr(t, err, ErrBadTransition)
	before()
	f.run("alice", "unblock", "", WorkRequest{})
	if f.item.Status != "open" || f.item.BlockedFrom != "" {
		t.Fatal("unblock did not restore original open state")
	}
	workAssertReplayValid(t, f)
}

func workBool(value bool) *bool { return &value }
