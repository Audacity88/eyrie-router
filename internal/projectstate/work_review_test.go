package projectstate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestWorkApprovalRequestAuditValidation(t *testing.T) {
	for _, change := range []string{"legacy", "snapshot", "timestamp", "gate", "mutation-without-version"} {
		t.Run(change, func(t *testing.T) {
			f := newWorkFixture(t)
			f.approved()
			w := f.item
			action, gate, result := "merge-yes/request", "", ""
			switch change {
			case "snapshot":
				w.Spec = "Unapproved change"
			case "timestamp":
				w.UpdatedAt++
			case "gate":
				gate, result = "tests", "pass"
			case "mutation-without-version":
				action = "edit"
			}
			err := f.g.store.writeTransaction(ctx, writeRetryBudget, func(ctx context.Context, tx *sql.Tx) error {
				if change == "legacy" {
					return recordWork(ctx, tx, w, w, "alice", action, "", "legacy-request", "hash", "pending-approval", "", "", "", w.UpdatedAt+1)
				}
				return appendWorkEvent(ctx, tx, f.item, w, "alice", action, gate, "invalid-audit", "hash", "pending-approval", result, "", "", w.UpdatedAt)
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if change == "legacy" {
				record, err := f.g.store.GetWork(ctx, "project", f.item.ID)
				if err != nil {
					t.Fatal(err)
				}
				f.item = record.Item
				f.request("reviewer", "merge-yes/request", WorkRequest{Submission: w.Submission, Head: w.Head, TargetBranch: w.TargetBranch})
				peer := workPeerGuard(t, f.g)
				workAssertReplay(t, peer.store)
			} else {
				_, err := Open(mustWorkPath(t, f.g.store), Options{})
				assertWorkErr(t, err, ErrCorrupt)
			}
		})
	}
}

func TestWorkApprovalRequestsPreserveItemAndRecovery(t *testing.T) {
	for _, step := range []string{"merge-yes", "lower-gates", "abort-dispatch"} {
		t.Run(step, func(t *testing.T) {
			f := newWorkFixture(t)
			register(t, f.g.store, "other-owner")
			execRaw(t, f.g.store.db, `INSERT INTO owners VALUES ('project','merge','other-owner'),('project','approver','other-owner')`)
			f.approved()
			req := WorkRequest{Submission: f.item.Submission, Head: f.item.Head, TargetBranch: f.item.TargetBranch}
			if step == "lower-gates" {
				req = WorkRequest{Risky: workBool(false), GatesRequired: []string{"tests", "merge_yes"}}
			}
			if step == "abort-dispatch" {
				f.gate("merge_yes")
				workReserve(f, "runner")
				req = WorkRequest{DispatchID: f.item.DispatchID}
			}
			before := f.item
			actor := "reviewer"
			if step == "lower-gates" {
				actor = "alice"
			}
			a := f.request(actor, step+"/request", req)
			if !reflect.DeepEqual(before, f.item) {
				t.Fatal("unapproved request mutated item")
			}
			approve(t, f.g, a)
			apply := req
			apply.RequestID, apply.ApprovalID, apply.Version = "recover-after-request", a.ID, f.item.Version
			f.g.store.testApplyPhase = func(phase string) error {
				if phase == "after_consume" {
					return errors.New("injected commit failure")
				}
				return nil
			}
			_, err := f.call(actor, step+"/apply", "", apply)
			assertWorkErr(t, err, ErrRetrySameChange)
			f.g.store.testApplyPhase = nil
			// Other eligible owners may ask Operator without invalidating recovery,
			// including the original requester.
			for _, actor := range []string{"other-owner", actor} {
				f.request(actor, step+"/request", req)
				if !reflect.DeepEqual(before, f.item) {
					t.Fatal("another pending request mutated item")
				}
			}
			if _, err := f.call(actor, step+"/apply", "", apply); err != nil {
				t.Fatal("pending request fenced legitimate recovery:", err)
			}
			if _, err := f.call(actor, step+"/apply", "", apply); err != nil {
				t.Fatal("committed apply replay:", err)
			}
			peer := workPeerGuard(t, f.g) // Reopen validates request audit replay.
			workAssertReplay(t, peer.store)
		})
	}
}

func TestWorkOwnerWritesAtLazyExpiry(t *testing.T) {
	for _, action := range []string{"block", "edit-content", "edit-policy"} {
		t.Run(action, func(t *testing.T) {
			f := newWorkFixture(t)
			claimed := f.run("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token, LeaseS: 1})
			f.clock.mu.Lock()
			f.clock.t = time.UnixMilli(claimed.LeaseExpiresAt)
			f.clock.mu.Unlock()
			spec := "Updated after expiry"
			req := WorkRequest{Version: claimed.Version, Reason: "Owner paused work"}
			op := action
			if action == "edit-content" {
				op, req.Reason, req.Spec = "edit", "", &spec
			} else if action == "edit-policy" {
				op, req.Reason, req.Risky = "edit", "", workBool(true)
			}
			// A genuinely stale ETag must still fail and roll back expiry.
			stale := req
			stale.Version--
			unchanged := f.unchanged()
			_, err := f.call("alice", op, "", stale)
			assertWorkErr(t, err, ErrWorkStaleVersion)
			unchanged()
			f.run("alice", op, "", req)
			if f.item.Version != claimed.Version+2 || f.item.LeaseTokenSHA256 != "" || f.item.LeaseExpiresAt != 0 {
				t.Fatal("expiry and owner write did not commit together")
			}
			record, err := f.g.store.GetWork(ctx, "project", f.item.ID)
			if err != nil {
				t.Fatal(err)
			}
			if record.Events[1].Action != "expire" {
				t.Fatal("missing expiry before owner write")
			}
			workAssertReplay(t, f.g.store)
		})
	}
}

func TestWorkLowerGatesApplyAtLazyExpiry(t *testing.T) {
	for _, failCommit := range []bool{false, true} {
		t.Run(fmt.Sprintf("recover=%t", failCommit), func(t *testing.T) {
			f := newWorkFixture(t)
			claimed := f.run("bob", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token, LeaseS: 1})
			policy := WorkRequest{Risky: workBool(false), GatesRequired: []string{"tests", "merge_yes"}}
			a := f.request("alice", "lower-gates/request", policy)
			approve(t, f.g, a)
			policy.RequestID, policy.ApprovalID, policy.Version = "lower-at-expiry", a.ID, f.item.Version
			f.clock.mu.Lock()
			f.clock.t = time.UnixMilli(claimed.LeaseExpiresAt)
			f.clock.mu.Unlock()
			if failCommit {
				unchanged := f.unchanged()
				f.g.store.testApplyPhase = func(phase string) error {
					if phase == "after_consume" {
						return errors.New("injected commit failure after expiry")
					}
					return nil
				}
				_, err := f.call("alice", "lower-gates/apply", "", policy)
				assertWorkErr(t, err, ErrRetrySameChange)
				f.g.store.testApplyPhase = nil
				unchanged()
			}
			f.run("alice", "lower-gates/apply", "", policy)
			if f.item.Version != claimed.Version+2 || f.item.Status != "open" || contains(f.item.GatesRequired, "astra") || f.item.LeaseTokenSHA256 != "" {
				t.Fatal("expiry and approved policy change did not commit together")
			}
			before := f.unchanged()
			f.run("alice", "lower-gates/apply", "", policy)
			before()
			workAssertReplay(t, f.g.store)
		})
	}
}

func TestWorkNextSkipsPreferredExpiredLease(t *testing.T) {
	f := newWorkFixture(t)
	f.approved()
	f.run("alice", "send-back", "", WorkRequest{Reason: "Revise"})
	f.token = workSchemaToken(t)
	preferred := f.run("alice", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token, LeaseS: 1})
	f.clock.mu.Lock()
	f.clock.t = time.UnixMilli(preferred.LeaseExpiresAt)
	f.clock.mu.Unlock()
	f.run("alice", "create", "", WorkRequest{ID: "later", Kind: "code", Title: "Available", TargetBranch: "main"})
	f.run("bob", "claim", "", WorkRequest{LeaseToken: workSchemaToken(t)})
	if f.item.ID != "later" || f.item.Claimant != "bob" {
		t.Fatal("next failed to skip another claimant's preference window")
	}
	// After the original verdict's preference expires the older item wins.
	f.clock.mu.Lock()
	f.clock.t = f.clock.t.Add(15 * time.Minute)
	f.clock.mu.Unlock()
	f.run("bob", "claim", "", WorkRequest{LeaseToken: workSchemaToken(t)})
	if f.item.ID != preferred.ID || f.item.Epoch != preferred.Epoch+1 {
		t.Fatal("expired preference kept older work inaccessible")
	}
	workAssertReplay(t, f.g.store)
}

func TestWorkAttemptLimitBlocksAndOwnerResets(t *testing.T) {
	for _, expire := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%t", expire), func(t *testing.T) {
			f := newWorkFixture(t)
			f.run("alice", "create", "", WorkRequest{ID: "limited", Kind: "code", Title: "Limited", TargetBranch: "main", MaxAttempts: 2})
			for attempt := 1; attempt <= 2; attempt++ {
				token := workSchemaToken(t)
				f.run("bob", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: token, LeaseS: 1})
				if f.item.Attempts != attempt {
					t.Fatal("claim did not count attempt")
				}
				if expire {
					f.clock.mu.Lock()
					f.clock.t = time.UnixMilli(f.item.LeaseExpiresAt)
					f.clock.mu.Unlock()
				} else {
					f.run("bob", "release", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: token})
				}
			}
			_, err := f.call("bob", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: workSchemaToken(t)})
			assertWorkErr(t, err, ErrBadTransition)
			record, err := f.g.store.GetWork(ctx, "project", f.item.ID)
			if err != nil {
				t.Fatal(err)
			}
			f.item = record.Item
			if f.item.Status != "blocked" || f.item.BlockedReason != "attempt limit" || f.item.BlockedFrom != "open" || f.item.Attempts != 2 || f.item.Epoch != 2 || f.item.LeaseTokenSHA256 != "" || f.item.LeaseExpiresAt != 0 {
				t.Fatal("attempt limit did not preserve fenced blocked state")
			}
			last := record.Events[0]
			if last.Actor != "eyrie" || last.Action != "block" || last.RequestID != "limit:limited:2" || last.ItemVersion != f.item.Version {
				t.Fatal("missing system attempt-limit event")
			}
			before := f.unchanged()
			_, err = f.call("bob", "unblock", "", WorkRequest{})
			assertWorkErr(t, err, ErrForbidden)
			before()
			_, err = f.call("bob", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: workSchemaToken(t)})
			assertWorkErr(t, err, ErrBadTransition)
			before()
			f.run("alice", "unblock", "", WorkRequest{})
			if f.item.Status != "open" || f.item.Attempts != 0 || f.item.BlockedReason != "" {
				t.Fatal("owner did not reset attempts")
			}
			f.run("bob", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: workSchemaToken(t)})
			if f.item.Attempts != 1 || f.item.Epoch != 3 {
				t.Fatal("claim after reset reused epoch or attempts")
			}
			workAssertReplay(t, f.g.store)
		})
	}
}
