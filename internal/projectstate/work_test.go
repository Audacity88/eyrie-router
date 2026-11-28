package projectstate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

type workFixture struct {
	t     *testing.T
	g     *Guard
	clock *testClock
	item  WorkItem
	seq   int
	token string
}

func newWorkFixture(t *testing.T) *workFixture {
	t.Helper()
	s, c, _ := projectStore(t)
	for _, id := range []string{"alice", "bob", "reviewer", "runner"} {
		register(t, s, id)
	}
	a, e := approvals.Open(filepath.Join(t.TempDir(), "approvals.db"), approvals.Options{Now: c.now})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { a.Close() })
	for _, p := range []struct{ target, actor string }{{"work", "alice"}, {"work", "bob"}, {"approver", "alice"}, {"merge", "reviewer"}, {"merge", "runner"}, {"gate:tests", "reviewer"}, {"gate:dow", "reviewer"}, {"gate:astra", "reviewer"}, {"gate:probe", "reviewer"}, {"gate:rubric", "reviewer"}, {"gate:accept", "reviewer"}} {
		if _, e := s.db.Exec(`INSERT INTO owners(project_id,target,agent_id) VALUES(?,?,?)`, "project", p.target, p.actor); e != nil {
			t.Fatal(e)
		}
	}
	f := &workFixture{t: t, g: NewGuard(s, a), clock: c, token: workSchemaToken(t)}
	f.g.SetWorkMergeVerifier(func(_ context.Context, p, commit, tip, head string) error {
		if p != "project" || commit != strings.Repeat("b", 40) || tip != strings.Repeat("c", 40) || head != strings.Repeat("a", 40) {
			return ErrStaleHead
		}
		return nil
	})
	f.run("alice", "create", "", WorkRequest{ID: "item", Kind: "code", Title: "Card", TargetBranch: "main"})
	return f
}
func (f *workFixture) call(actor, action, gate string, r WorkRequest) (WorkItem, error) {
	f.t.Helper()
	f.seq++
	if r.RequestID == "" {
		r.RequestID = fmt.Sprintf("op-%d", f.seq)
	}
	if r.Version == 0 {
		r.Version = f.item.Version
	}
	item := f.item.ID
	if action == "create" || action == "claim" {
		item = ""
	}
	w, e := f.g.Work(ctx, actor, "project", item, action, gate, r)
	if e == nil {
		f.item = w
	}
	return w, e
}
func (f *workFixture) run(actor, action, gate string, r WorkRequest) WorkItem {
	f.t.Helper()
	w, e := f.call(actor, action, gate, r)
	if e != nil {
		f.t.Fatalf("%s actor=%s: %v", action, actor, e)
	}
	return w
}
func (f *workFixture) gate(g string) {
	f.t.Helper()
	f.run("reviewer", "gate", g, WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: f.item.TargetBranch, Result: "pass"})
}
func (f *workFixture) approved() {
	f.t.Helper()
	f.run("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
	f.run("alice", "submit", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token, Head: strings.Repeat("a", 40), Branch: "work/" + f.item.ID})
	f.gate("tests")
	f.gate("astra")
	f.gate("dow")
	if f.item.Status != "approved" {
		f.t.Fatal("not approved")
	}
}

func TestWorkKindChangeEnforcesProfile(t *testing.T) {
	for _, from := range []string{"code", "noncode"} {
		for _, risky := range []bool{false, true} {
			for _, explicit := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/risky=%t/explicit=%t", from, risky, explicit), func(t *testing.T) {
					f := newWorkFixture(t)
					f.run("alice", "create", "", WorkRequest{ID: "profile", Kind: from, Title: "Profile change", TargetBranch: "main", Risky: &risky})
					old := f.item
					to := "code"
					if from == "code" {
						to = "noncode"
					}
					req := WorkRequest{Kind: to}
					if explicit {
						req.GatesRequired = append(append([]string{}, old.GatesRequired...), "merge_yes")
					}
					f.run("alice", "edit", "", req)
					for _, gate := range append(append([]string{}, old.GatesRequired...), profile(to, risky)...) {
						if !contains(f.item.GatesRequired, gate) {
							t.Fatalf("kind change omitted gate %s: %v", gate, f.item.GatesRequired)
						}
					}
					if f.item.Submission != old.Submission+1 {
						t.Fatal("kind change did not advance submission")
					}
					workAssertReplay(t, f.g.store)
				})
			}
		}
	}
}

func TestWorkKindChangeCannotBypassCodeGates(t *testing.T) {
	f := newWorkFixture(t)
	f.run("alice", "create", "", WorkRequest{ID: "converted", Kind: "noncode", Title: "Converted work"})
	f.run("alice", "edit", "", WorkRequest{Kind: "code", TargetBranch: "main", GatesRequired: []string{"rubric", "accept", "merge_yes"}})
	f.run("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
	f.run("alice", "submit", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token, Head: strings.Repeat("a", 40), Branch: "work/converted"})
	f.gate("rubric")
	for _, gate := range []string{"accept", "merge_yes"} {
		before := f.unchanged()
		_, err := f.call("reviewer", "gate", gate, WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: "main", Result: "pass"})
		assertWorkErr(t, err, ErrBadTransition)
		before()
	}
	before := f.unchanged()
	_, err := f.call("runner", "merge/begin", "", WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: "main", TargetTip: strings.Repeat("c", 40)})
	assertWorkErr(t, err, ErrBadTransition)
	before()
	f.gate("tests")
	f.gate("astra")
	f.gate("dow")
	f.gate("accept")
	f.gate("merge_yes")
	f.run("runner", "merge/begin", "", WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: "main", TargetTip: strings.Repeat("c", 40)})
	workAssertReplay(t, f.g.store)
}

func TestWorkKindChangeCannotRemoveExistingGates(t *testing.T) {
	f := newWorkFixture(t)
	risky := true
	f.run("alice", "edit", "", WorkRequest{Risky: &risky})
	before := f.unchanged()
	_, err := f.call("alice", "edit", "", WorkRequest{Kind: "noncode", GatesRequired: []string{"rubric", "accept"}})
	assertWorkErr(t, err, ErrForbidden)
	before()
}
func (f *workFixture) request(actor, action string, r WorkRequest) approvals.Request {
	f.t.Helper()
	f.seq++
	if r.RequestID == "" {
		r.RequestID = fmt.Sprintf("req-%d", f.seq)
	}
	r.Version = f.item.Version
	a, e := f.g.RequestWorkApproval(ctx, actor, "project", f.item.ID, action, r)
	if e != nil {
		f.t.Fatal(e)
	}
	rec, e := f.g.store.GetWork(ctx, "project", f.item.ID)
	if e != nil {
		f.t.Fatal(e)
	}
	f.item = rec.Item
	return a
}
func assertWorkErr(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}
func (f *workFixture) unchanged() func() {
	f.t.Helper()
	before, e := f.g.store.GetWork(ctx, "project", f.item.ID)
	if e != nil {
		f.t.Fatal(e)
	}
	return func() {
		after, e := f.g.store.GetWork(ctx, "project", f.item.ID)
		if e != nil {
			f.t.Fatal(e)
		}
		if !reflect.DeepEqual(before, after) {
			f.t.Fatal("refused operation changed state")
		}
	}
}

func TestWorkGateComputation(t *testing.T) {
	for _, tc := range []struct {
		kind  string
		risky bool
		gates []string
	}{{"code", false, []string{"tests", "dow", "astra", "merge_yes"}}, {"code", true, []string{"tests", "dow", "astra", "probe", "merge_yes"}}, {"noncode", false, []string{"rubric", "accept"}}} {
		if !reflect.DeepEqual(profile(tc.kind, tc.risky), tc.gates) {
			t.Fatal(tc)
		}
	}
	f := newWorkFixture(t)
	f.approved()
	if _, e := f.call("runner", "merge/begin", "", WorkRequest{Head: f.item.Head, Submission: f.item.Submission, TargetBranch: "main", TargetTip: strings.Repeat("c", 40)}); !errors.Is(e, ErrBadTransition) {
		t.Fatal(e)
	}
	f.gate("merge_yes")
	f.run("runner", "merge/begin", "", WorkRequest{Head: f.item.Head, Submission: f.item.Submission, TargetBranch: "main", TargetTip: strings.Repeat("c", 40)})
}

// Test each reachable action from every status, retaining all prerequisites
// except status. Illegal pairs must return bad_transition (claim uses its
// dedicated already_claimed conflict, and holder calls use lease_lost).
func TestWorkTransitionTable(t *testing.T) {
	for _, action := range []string{"claim", "renew", "release", "submit", "edit", "block", "unblock", "send-back", "gate", "merge/begin", "merge", "merge/abort", "done"} {
		for _, status := range []string{"open", "claimed", "in_review", "changes_requested", "approved", "merging", "merged", "done", "blocked"} {
			t.Run(action+"/"+status, func(t *testing.T) {
				f := newWorkFixture(t)
				f.approved()
				f.gate("merge_yes")
				w := f.item
				w.Status = status
				if status == "merging" {
					w.DispatchBy = "runner"
					w.DispatchID = "reservation"
					w.DispatchTargetTip = strings.Repeat("c", 40)
				}
				if status == "claimed" {
					w.LeaseTokenSHA256 = agentKeyHash(f.token)
					w.LeaseExpiresAt = f.clock.now().UnixMilli() + 100000
				} else {
					clearLease(&w)
				}
				if status == "blocked" {
					w.BlockedFrom = "open"
				}
				tx, e := f.g.store.db.BeginTx(ctx, nil)
				if e != nil {
					t.Fatal(e)
				}
				if e := saveWork(ctx, tx, f.item, w); e != nil {
					t.Fatal(e)
				}
				if e := tx.Commit(); e != nil {
					t.Fatal(e)
				}
				f.item = w
				spec := "update"
				r := WorkRequest{Spec: &spec, Reason: "reason", Submission: w.Submission, Head: w.Head, TargetBranch: "main", TargetTip: strings.Repeat("c", 40), Result: "pass", LeaseToken: f.token, Epoch: w.Epoch, Branch: "work/item", DispatchID: w.DispatchID, MergeCommit: strings.Repeat("b", 40)}
				if action == "claim" {
					r.LeaseToken = workSchemaToken(t)
					r.ItemID = w.ID
				}
				if action == "block" {
					r.LeaseToken = ""
				}
				gate := ""
				if action == "gate" {
					gate = "tests"
				}
				actor := "alice"
				if action == "gate" {
					actor = "reviewer"
				}
				if action == "merge/begin" || action == "merge" || action == "merge/abort" {
					actor = "runner"
				}
				legal := false
				switch action {
				case "claim":
					legal = status == "open" || status == "changes_requested"
				case "renew", "release", "submit":
					legal = status == "claimed"
				case "merge", "merge/abort":
					legal = status == "merging"
				case "edit":
					legal = contains([]string{"open", "blocked", "changes_requested"}, status)
				case "block":
					legal = !terminal(status) && status != "merging" && status != "blocked"
				case "unblock":
					legal = status == "blocked"
				case "send-back", "merge/begin":
					legal = status == "approved"
				case "gate":
					legal = status == "approved" || status == "in_review"
				case "done":
					legal = false
				}
				_, e = f.call(actor, action, gate, r)
				if legal && e != nil {
					t.Fatal(e)
				}
				if !legal {
					want := ErrBadTransition
					if action == "claim" && status == "claimed" {
						want = ErrAlreadyClaimed
					}
					if contains([]string{"renew", "release", "submit"}, action) && status != "merging" && !terminal(status) {
						want = ErrLeaseLost
					}
					assertWorkErr(t, e, want)
				}
			})
		}
	}
}
func TestWorkNeverBumpsProjectVersion(t *testing.T) {
	f := newWorkFixture(t)
	before := snapshotRights(t, f.g.store)
	check := func() {
		t.Helper()
		if !reflect.DeepEqual(snapshotRights(t, f.g.store), before) {
			t.Fatal("queue changed SPS state")
		}
	}
	check()
	f.approved()
	check()
	f.gate("merge_yes")
	check()
	f.run("alice", "block", "", WorkRequest{Reason: "hold"})
	check()
	s := "new spec"
	f.run("alice", "edit", "", WorkRequest{Spec: &s})
	check()
	f.run("alice", "unblock", "", WorkRequest{})
	check()
	f.token = workSchemaToken(t)
	f.run("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
	check()
	f.run("alice", "renew", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token})
	check()
	f.run("alice", "release", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token})
	check()
}
func TestWorkSameHeadResubmitClearsMergeYes(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.gate("merge_yes")
	f.run("alice", "send-back", "", WorkRequest{Reason: "revise"})
	f.token = workSchemaToken(t)
	f.run("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
	f.run("alice", "submit", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token, Head: strings.Repeat("a", 40), Branch: "work/item"})
	r, e := f.g.store.GetWork(ctx, "project", "item")
	if e != nil || len(r.Gates) != 0 || r.Item.Submission != 2 {
		t.Fatalf("gates survive %+v %v", r, e)
	}
}
func TestWorkLowerGatesNeedsOperator(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	v := false
	_, e := f.call("alice", "edit", "", WorkRequest{Risky: &v, GatesRequired: []string{"tests", "merge_yes"}})
	assertWorkErr(t, e, ErrForbidden)
	a := f.request("alice", "lower-gates/request", WorkRequest{Risky: &v, GatesRequired: []string{"tests", "merge_yes"}})
	approve(t, f.g, a)
	f.run("alice", "lower-gates/apply", "", WorkRequest{ApprovalID: a.ID, Risky: &v, GatesRequired: []string{"tests", "merge_yes"}})
	if f.item.Status != "approved" {
		t.Fatal(f.item.Status)
	}
}
func TestWorkA7_WrongMergeApprovalBinding(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	for _, r := range []WorkRequest{{Head: strings.Repeat("d", 40), Submission: f.item.Submission, TargetBranch: "main"}, {Head: f.item.Head, Submission: 99, TargetBranch: "main"}, {Head: f.item.Head, Submission: f.item.Submission, TargetBranch: "other"}} {
		r.RequestID = "wrong"
		r.Version = f.item.Version
		_, e := f.g.RequestWorkApproval(ctx, "reviewer", "project", "item", "merge-yes/request", r)
		assertWorkErr(t, e, ErrStaleHead)
	}
	a := f.request("reviewer", "merge-yes/request", WorkRequest{Head: f.item.Head, Submission: f.item.Submission, TargetBranch: "main"})
	approve(t, f.g, a)
	check := f.unchanged()
	_, e := f.call("runner", "merge-yes/apply", "", WorkRequest{ApprovalID: a.ID})
	assertWorkErr(t, e, approvals.ErrMismatch)
	check()
	r, _ := f.g.appr.Get(ctx, a.ID)
	if r.State != approvals.Approved {
		t.Fatal("burned")
	}
}
func TestWorkA7c_LowerGatesMismatch(t *testing.T) {
	f := newWorkFixture(t)
	v := false
	a := f.request("alice", "lower-gates/request", WorkRequest{Risky: &v, GatesRequired: []string{"tests", "merge_yes"}})
	approve(t, f.g, a)
	_, e := f.call("alice", "lower-gates/apply", "", WorkRequest{ApprovalID: a.ID, Risky: &v, GatesRequired: []string{"astra", "merge_yes"}})
	assertWorkErr(t, e, approvals.ErrMismatch)
	r, _ := f.g.appr.Get(ctx, a.ID)
	if r.State != approvals.Approved {
		t.Fatal("burned")
	}
}
func TestWorkA7d_SubstantiveBlockedEdit(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.gate("merge_yes")
	f.run("alice", "block", "", WorkRequest{Reason: "edit"})
	accept := "new acceptance"
	f.run("alice", "edit", "", WorkRequest{Acceptance: &accept})
	f.run("alice", "unblock", "", WorkRequest{})
	rec, e := f.g.store.GetWork(ctx, "project", "item")
	if e != nil || len(rec.Gates) != 0 || f.item.Status != "changes_requested" {
		t.Fatalf("%+v %v", rec, e)
	}
}
func TestWorkA7h_RequestReusedAcrossRouteAndItem(t *testing.T) {
	f := newWorkFixture(t)
	r := WorkRequest{RequestID: "reused", Reason: "hold", Version: f.item.Version}
	f.run("alice", "block", "", r)
	_, e := f.g.Work(ctx, "alice", "project", "other", "block", "", r)
	assertWorkErr(t, e, ErrRequestIDReused)
	_, e = f.g.Work(ctx, "alice", "project", "item", "unblock", "", r)
	assertWorkErr(t, e, ErrRequestIDReused)
}
func TestWorkA7l_AbortApprovalBoundToReservation(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.gate("merge_yes")
	f.run("runner", "merge/begin", "", WorkRequest{Head: f.item.Head, Submission: f.item.Submission, TargetBranch: "main", TargetTip: strings.Repeat("c", 40)})
	first := f.item.DispatchID
	a := f.request("reviewer", "abort-dispatch/request", WorkRequest{DispatchID: first})
	approve(t, f.g, a)
	f.run("runner", "merge/abort", "", WorkRequest{DispatchID: first, Reason: "stopped"})
	f.run("runner", "merge/begin", "", WorkRequest{Head: f.item.Head, Submission: f.item.Submission, TargetBranch: "main", TargetTip: strings.Repeat("c", 40)})
	_, e := f.call("reviewer", "abort-dispatch/apply", "", WorkRequest{ApprovalID: a.ID})
	assertWorkErr(t, e, approvals.ErrMismatch)
	r, _ := f.g.appr.Get(ctx, a.ID)
	if r.State != approvals.Approved {
		t.Fatal("burned")
	}
}
func TestWorkA8_ApprovalCommitRecovery(t *testing.T) {
	for _, mutate := range []bool{false, true} {
		t.Run(fmt.Sprint(mutate), func(t *testing.T) {
			f := newWorkFixture(t)
			f.approved()
			a := f.request("reviewer", "merge-yes/request", WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: "main"})
			approve(t, f.g, a)
			r := WorkRequest{RequestID: "apply-recovery", ApprovalID: a.ID, Version: f.item.Version}
			f.g.store.testApplyPhase = func(phase string) error {
				if phase == "after_consume" {
					return errors.New("injected commit failure")
				}
				return nil
			}
			_, e := f.call("reviewer", "merge-yes/apply", "", r)
			assertWorkErr(t, e, ErrRetrySameChange)
			f.g.store.testApplyPhase = nil
			if mutate {
				f.run("alice", "send-back", "", WorkRequest{Reason: "intervening"})
			}
			_, e = f.call("reviewer", "merge-yes/apply", "", r)
			if mutate {
				assertWorkErr(t, e, ErrReconcile)
			} else if e != nil {
				t.Fatal(e)
			}
			if !mutate {
				_, e = f.call("reviewer", "merge-yes/apply", "", r)
				if e != nil {
					t.Fatal("committed replay", e)
				}
			}
		})
	}
	for _, by := range []string{"Operator", "operator (web)"} {
		f := newWorkFixture(t)
		f.approved()
		a := f.request("reviewer", "merge-yes/request", WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: "main"})
		if _, e := f.g.appr.Decide(ctx, a.ID, true, by, approvals.ViaLocalUI); e != nil {
			t.Fatal(e)
		}
		_, e := f.call("reviewer", "merge-yes/apply", "", WorkRequest{ApprovalID: a.ID})
		assertWorkErr(t, e, ErrForbidden)
		a, _ = f.g.appr.Get(ctx, a.ID)
		if a.State != approvals.Approved {
			t.Fatal("wrong decider consumed")
		}
	}
}
func TestWorkA8b_OtherWritesDoNotFenceRecovery(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	a := f.request("reviewer", "merge-yes/request", WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: "main"})
	approve(t, f.g, a)
	r := WorkRequest{RequestID: "recovery", ApprovalID: a.ID, Version: f.item.Version}
	f.g.store.testApplyPhase = func(p string) error {
		if p == "after_consume" {
			return errors.New("fail")
		}
		return nil
	}
	_, e := f.call("reviewer", "merge-yes/apply", "", r)
	assertWorkErr(t, e, ErrRetrySameChange)
	f.g.store.testApplyPhase = nil
	if _, _, e := f.g.store.PutSection(ctx, PutRequest{ProjectID: "project", Section: "state", Body: "unrelated project version", Actor: "alice", Summary: "update"}); e != nil {
		t.Fatal(e)
	}
	if _, e := f.g.store.CreateProject(ctx, "other-project", "Other project", "alice"); e != nil {
		t.Fatal(e)
	}
	if _, e := f.g.store.db.Exec(`INSERT INTO owners(project_id,target,agent_id) VALUES('other-project','work','bob')`); e != nil {
		t.Fatal(e)
	}
	for index, project := range []string{"project", "other-project"} {
		id := fmt.Sprintf("other-%d", index)
		if _, e := f.g.Work(ctx, "bob", project, "", "create", "", WorkRequest{RequestID: id, ID: id, Kind: "noncode", Title: "Other"}); e != nil {
			t.Fatal(e)
		}
		token := workSchemaToken(t)
		w, e := f.g.Work(ctx, "bob", project, id, "claim", "", WorkRequest{RequestID: "claim-" + id, LeaseToken: token})
		if e != nil {
			t.Fatal(e)
		}
		for n := 0; n < 100; n++ {
			if _, e := f.g.Work(ctx, "bob", project, id, "renew", "", WorkRequest{RequestID: fmt.Sprintf("renew-%s-%d", id, n), LeaseToken: token, Epoch: w.Epoch}); e != nil {
				t.Fatal(e)
			}
		}
	}

	if _, e := f.call("reviewer", "merge-yes/apply", "", r); e != nil {
		t.Fatal(e)
	}
}
func TestWorkApprovalRequestIdempotent(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	r := WorkRequest{RequestID: "request", Version: f.item.Version, Submission: f.item.Submission, Head: f.item.Head, TargetBranch: "main"}
	a, e := f.g.RequestWorkApproval(ctx, "reviewer", "project", "item", "merge-yes/request", r)
	if e != nil {
		t.Fatal(e)
	}
	b, e := f.g.RequestWorkApproval(ctx, "reviewer", "project", "item", "merge-yes/request", r)
	if e != nil || a.ID != b.ID {
		t.Fatalf("%v same=%v", e, a.ID == b.ID)
	}
	r.TargetBranch = "other"
	_, e = f.g.RequestWorkApproval(ctx, "reviewer", "project", "item", "merge-yes/request", r)
	assertWorkErr(t, e, ErrRequestIDReused)
}

func TestWorkAllWritesPreserveSPSVersion(t *testing.T) {
	f := newWorkFixture(t)
	before := snapshotRights(t, f.g.store)
	check := func() {
		t.Helper()
		if !reflect.DeepEqual(snapshotRights(t, f.g.store), before) {
			t.Fatal("work wrote project/changes/outbox")
		}
	}
	f.approved()
	check()
	a := f.request("reviewer", "merge-yes/request", WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: "main"})
	check()
	approve(t, f.g, a)
	f.run("reviewer", "merge-yes/apply", "", WorkRequest{ApprovalID: a.ID})
	check()
	low := false
	a = f.request("alice", "lower-gates/request", WorkRequest{Risky: &low, GatesRequired: []string{"tests", "astra", "merge_yes"}})
	check()
	approve(t, f.g, a)
	f.run("alice", "lower-gates/apply", "", WorkRequest{ApprovalID: a.ID, Risky: &low, GatesRequired: []string{"tests", "astra", "merge_yes"}})
	check()
	workReserve(f, "runner")
	check()
	a = f.request("reviewer", "abort-dispatch/request", WorkRequest{DispatchID: f.item.DispatchID})
	check()
	approve(t, f.g, a)
	f.run("reviewer", "abort-dispatch/apply", "", WorkRequest{ApprovalID: a.ID})
	check()
	workReserve(f, "runner")
	check()
	f.run("runner", "merge/abort", "", WorkRequest{DispatchID: f.item.DispatchID, Reason: "stopped"})
	check()
	workReserve(f, "runner")
	check()
	f.run("runner", "merge", "", workMergeRequest(f.item, strings.Repeat("b", 40)))
	check()
}

func TestWorkNoncodeCompletion(t *testing.T) {
	f := newWorkFixture(t)
	f.run("alice", "create", "", WorkRequest{ID: "document", Kind: "noncode", Title: "Document"})
	f.run("bob", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
	f.run("bob", "submit", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token, Head: strings.Repeat("a", 64)})
	f.gate("rubric")
	_, e := f.call("alice", "done", "", WorkRequest{})
	assertWorkErr(t, e, ErrBadTransition)
	f.gate("accept")
	f.run("alice", "done", "", WorkRequest{})
	if f.item.Status != "done" {
		t.Fatal(f.item.Status)
	}
	workAssertReplayValid(t, f)
}
func TestWorkVerdictGraceDoesNotRestartAtExpiry(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.run("alice", "send-back", "", WorkRequest{Reason: "revise"})
	f.token = workSchemaToken(t)
	f.run("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
	f.clock.mu.Lock()
	f.clock.t = f.clock.t.Add(31 * time.Minute)
	f.clock.mu.Unlock()
	f.run("bob", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: workSchemaToken(t)})
	if f.item.Claimant != "bob" {
		t.Fatal("expired holder got a new grace window")
	}
	workAssertReplayValid(t, f)
}
