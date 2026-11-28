package projectstate

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

// Snapshot every queue row, including the full audit log and outbox. A refused
// apply must preserve both databases, not just the item's status.
func workApprovalRefusalUnchanged(t *testing.T, f *workFixture, id string, state approvals.State) func() {
	t.Helper()
	snapshot := func() map[string][][]any {
		t.Helper()
		out := map[string][][]any{}
		for _, query := range []string{
			`SELECT * FROM work_items ORDER BY id`,
			`SELECT * FROM work_gate_results ORDER BY item_id,gate`,
			`SELECT * FROM work_events ORDER BY seq`,
			`SELECT * FROM work_outbox ORDER BY id`,
		} {
			rows, err := f.g.store.db.QueryContext(ctx, query)
			if err != nil {
				t.Fatal(err)
			}
			columns, err := rows.Columns()
			if err != nil {
				rows.Close()
				t.Fatal(err)
			}
			for rows.Next() {
				values := make([]any, len(columns))
				pointers := make([]any, len(columns))
				for i := range values {
					pointers[i] = &values[i]
				}
				if err := rows.Scan(pointers...); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				for i, value := range values {
					if b, ok := value.([]byte); ok {
						values[i] = string(b)
					}
				}
				out[query] = append(out[query], values)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	before := snapshot()
	rights := snapshotRights(t, f.g.store)
	approval, err := f.g.appr.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if approval.State != state || state == approvals.Approved && !approval.ConsumedAt.IsZero() {
		t.Fatal("unexpected approval state before refusal")
	}
	return func() {
		t.Helper()
		if !reflect.DeepEqual(before, snapshot()) {
			t.Fatal("refused apply changed queue rows, gates, audit log, or outbox")
		}
		rightsUnchanged(t, f.g, rights)
		after, err := f.g.appr.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(approval, after) {
			t.Fatal("refused apply changed or consumed approval")
		}
		workAssertReplay(t, f.g.store)
	}
}

func TestWorkA7_FirstUseMergeApprovalRejectsChangedArtifact(t *testing.T) {
	for _, change := range []string{"head", "submission", "target_branch"} {
		t.Run(change, func(t *testing.T) {
			f := newWorkFixture(t)
			f.approved()
			original := f.item
			a := f.request("reviewer", "merge-yes/request", WorkRequest{Submission: original.Submission, Head: original.Head, TargetBranch: original.TargetBranch})
			approve(t, f.g, a)

			// Use real transitions to replace the artifact, then restore approved
			// status so refusal must check the binding rather than just status.
			f.run("alice", "send-back", "", WorkRequest{Reason: "Revise artifact"})
			head := original.Head
			if change == "head" {
				head = strings.Repeat("d", 40)
			}
			if change == "target_branch" {
				f.run("alice", "edit", "", WorkRequest{TargetBranch: "release"})
			}
			f.token = workSchemaToken(t)
			f.run("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
			f.run("alice", "submit", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token, Head: head, Branch: "work/" + f.item.ID})
			f.gate("tests")
			f.gate("astra")
			f.gate("dow")
			if f.item.Status != "approved" || f.item.Submission <= original.Submission {
				t.Fatal("replacement artifact was not approved as a new submission")
			}
			if change == "submission" && (f.item.Head != original.Head || f.item.TargetBranch != original.TargetBranch) {
				t.Fatal("same-head resubmission changed another artifact field")
			}
			unchanged := workApprovalRefusalUnchanged(t, f, a.ID, approvals.Approved)
			_, err := f.call("reviewer", "merge-yes/apply", "", WorkRequest{ApprovalID: a.ID})
			assertWorkErr(t, err, approvals.ErrMismatch)
			unchanged()
		})
	}
}

func TestWorkA7_MergeApprovalCannotApplyToAnotherItem(t *testing.T) {
	for _, consumed := range []bool{false, true} {
		name := "first-use"
		if consumed {
			name = "already-consumed"
		}
		t.Run(name, func(t *testing.T) {
			f := newWorkFixture(t)
			f.approved()
			source := f.item
			a := f.request("reviewer", "merge-yes/request", WorkRequest{Submission: source.Submission, Head: source.Head, TargetBranch: source.TargetBranch})
			approve(t, f.g, a)
			state := approvals.Approved
			if consumed {
				f.run("reviewer", "merge-yes/apply", "", WorkRequest{RequestID: "apply-source", ApprovalID: a.ID})
				state = approvals.Consumed
			}

			f.run("alice", "create", "", WorkRequest{ID: "other", Kind: "code", Title: "Other item", TargetBranch: source.TargetBranch})
			f.approved()
			if f.item.Head != source.Head || f.item.Submission != source.Submission || f.item.TargetBranch != source.TargetBranch {
				t.Fatal("cross-item test differs in more than item identity")
			}
			// A separate valid request on B does not permit using A's approval.
			f.request("reviewer", "merge-yes/request", WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: f.item.TargetBranch})
			unchanged := workApprovalRefusalUnchanged(t, f, a.ID, state)
			_, err := f.call("reviewer", "merge-yes/apply", "", WorkRequest{RequestID: "apply-other-fresh", ApprovalID: a.ID})
			assertWorkErr(t, err, approvals.ErrMismatch)
			unchanged()
		})
	}
}

func TestWorkA7l_FirstUseAbortApprovalRefusals(t *testing.T) {
	for _, refusal := range []string{"wrong-decider-case", "wrong-decider-ui", "wrong-status", "later-reservation"} {
		t.Run(refusal, func(t *testing.T) {
			f := newWorkFixture(t)
			f.approved()
			f.gate("merge_yes")
			reserved := workReserve(f, "runner")
			a := f.request("reviewer", "abort-dispatch/request", WorkRequest{DispatchID: reserved.DispatchID})
			decider := OperatorDecider
			if refusal == "wrong-decider-case" {
				decider = "Operator"
			} else if refusal == "wrong-decider-ui" {
				decider = "operator (eyrie web; account confirmed)"
			}
			if _, err := f.g.appr.Decide(ctx, a.ID, true, decider, approvals.ViaLocalUI); err != nil {
				t.Fatal(err)
			}
			want := ErrForbidden
			if refusal == "wrong-status" || refusal == "later-reservation" {
				f.run("runner", "merge/abort", "", WorkRequest{DispatchID: reserved.DispatchID, Reason: "Push stopped and will not be retried"})
				// Ending D1 also clears its binding fields, so a first-use apply
				// must reject the mismatch before reaching the status guard.
				want = approvals.ErrMismatch
				if refusal == "later-reservation" {
					second := workReserve(f, "runner")
					if second.DispatchID == reserved.DispatchID {
						t.Fatal("new reservation reused dispatch id")
					}
				} else if f.item.Status != "approved" {
					t.Fatal("runner abort did not end reservation")
				}
			}
			unchanged := workApprovalRefusalUnchanged(t, f, a.ID, approvals.Approved)
			_, err := f.call("reviewer", "abort-dispatch/apply", "", WorkRequest{ApprovalID: a.ID})
			assertWorkErr(t, err, want)
			unchanged()
		})
	}
}

func TestWorkA7c_FirstUseLowerGatesRefusals(t *testing.T) {
	for _, refusal := range []string{"different-gates", "different-risky", "wrong-decider", "merging"} {
		t.Run(refusal, func(t *testing.T) {
			f := newWorkFixture(t)
			f.approved()
			policy := WorkRequest{GatesRequired: []string{"tests", "merge_yes"}, Risky: workBool(false)}
			a := f.request("alice", "lower-gates/request", policy)
			decider := OperatorDecider
			if refusal == "wrong-decider" {
				decider = "Operator"
			}
			if _, err := f.g.appr.Decide(ctx, a.ID, true, decider, approvals.ViaLocalUI); err != nil {
				t.Fatal(err)
			}
			policy.ApprovalID = a.ID
			want := approvals.ErrMismatch
			switch refusal {
			case "different-gates":
				policy.GatesRequired = []string{"astra", "merge_yes"}
			case "different-risky":
				policy.Risky = workBool(true)
			case "wrong-decider":
				want = ErrForbidden
			case "merging":
				f.gate("merge_yes")
				workReserve(f, "runner")
				want = ErrBadTransition
			}
			unchanged := workApprovalRefusalUnchanged(t, f, a.ID, approvals.Approved)
			_, err := f.call("alice", "lower-gates/apply", "", policy)
			assertWorkErr(t, err, want)
			unchanged()
		})
	}
}

func TestWorkA8_FirstUseMergeApprovalRefusals(t *testing.T) {
	for _, refusal := range []string{"wrong-status", "wrong-decider-case", "wrong-decider-ui"} {
		t.Run(refusal, func(t *testing.T) {
			f := newWorkFixture(t)
			f.approved()
			a := f.request("reviewer", "merge-yes/request", WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: f.item.TargetBranch})
			decider := OperatorDecider
			if refusal == "wrong-decider-case" {
				decider = "Operator"
			} else if refusal == "wrong-decider-ui" {
				decider = "operator (eyrie web; account confirmed)"
			}
			if _, err := f.g.appr.Decide(ctx, a.ID, true, decider, approvals.ViaLocalUI); err != nil {
				t.Fatal(err)
			}
			want := ErrForbidden
			if refusal == "wrong-status" {
				f.run("alice", "send-back", "", WorkRequest{Reason: "Revise before merge"})
				want = ErrBadTransition
			}
			unchanged := workApprovalRefusalUnchanged(t, f, a.ID, approvals.Approved)
			_, err := f.call("reviewer", "merge-yes/apply", "", WorkRequest{ApprovalID: a.ID})
			assertWorkErr(t, err, want)
			unchanged()
		})
	}
}
