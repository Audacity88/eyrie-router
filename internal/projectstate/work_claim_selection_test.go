package projectstate

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWorkA15_NextSkipsAndBlocksExhaustedItems(t *testing.T) {
	for _, state := range []string{"released", "expired", "changes_requested", "no_eligible_item"} {
		t.Run(state, func(t *testing.T) {
			f := newWorkFixture(t)
			tags := []string{"exhausted-lane"}
			f.run("alice", "create", "", WorkRequest{ID: "exhausted", Kind: "code", Title: "Exhausted", TargetBranch: "main", SkillTags: tags, MaxAttempts: 1})
			claimed := f.run("bob", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token, LeaseS: 1})
			switch state {
			case "expired":
				f.clock.mu.Lock()
				f.clock.t = time.UnixMilli(claimed.LeaseExpiresAt)
				f.clock.mu.Unlock()
			case "changes_requested":
				f.run("bob", "submit", "", WorkRequest{Epoch: claimed.Epoch, LeaseToken: f.token, Head: strings.Repeat("a", 40), Branch: "work/exhausted"})
				f.run("reviewer", "gate", "tests", WorkRequest{Submission: f.item.Submission, Head: f.item.Head, Result: "fail"})
			default:
				f.run("bob", "release", "", WorkRequest{Epoch: claimed.Epoch, LeaseToken: f.token})
			}
			exhausted := f.item
			before := snapshotRights(t, f.g.store)
			if state != "no_eligible_item" {
				f.clock.advance()
				f.run("alice", "create", "", WorkRequest{ID: "later", Kind: "code", Title: "Eligible", TargetBranch: "main", SkillTags: tags})
			}
			token := workSchemaToken(t)
			req := WorkRequest{RequestID: "next-after-exhaustion", SkillTags: tags, LeaseToken: token, Version: f.item.Version}
			w, err := f.call("bob", "claim", "", req)
			if state == "no_eligible_item" {
				assertWorkErr(t, err, ErrNotFound)
			} else {
				if err != nil || w.ID != "later" || w.Status != "claimed" || w.Epoch != 1 || w.Attempts != 1 {
					t.Fatalf("next did not claim the oldest eligible item: id=%s status=%s epoch=%d attempts=%d error=%v", w.ID, w.Status, w.Epoch, w.Attempts, err)
				}
				// A lost response replays the selected item, and its token works.
				f.run("bob", "claim", "", req)
				f.run("bob", "renew", "", WorkRequest{Epoch: w.Epoch, LeaseToken: token})
			}
			record, err := f.g.store.GetWork(ctx, "project", exhausted.ID)
			if err != nil {
				t.Fatal(err)
			}
			blockedFrom := "open"
			if state == "changes_requested" {
				blockedFrom = "changes_requested"
			}
			wantVersion := exhausted.Version + 1
			if state == "expired" {
				wantVersion++
				if record.Events[1].Action != "expire" || record.Events[1].Actor != "eyrie" {
					t.Fatal("expired exhausted candidate lacks a system expiry event")
				}
			}
			item := record.Item
			if item.Status != "blocked" || item.BlockedFrom != blockedFrom || item.BlockedReason != "attempt limit" || item.Version != wantVersion || item.Epoch != 1 || item.Attempts != 1 || item.LeaseTokenSHA256 != "" || item.LeaseExpiresAt != 0 {
				t.Fatalf("exhausted candidate was not fenced and blocked: status=%s from=%s reason=%s version=%d epoch=%d attempts=%d", item.Status, item.BlockedFrom, item.BlockedReason, item.Version, item.Epoch, item.Attempts)
			}
			last := record.Events[0]
			if last.Actor != "eyrie" || last.Action != "block" || last.RequestID != fmt.Sprintf("limit:%s:%d", item.ID, item.Epoch) {
				t.Fatal("missing system attempt-limit event")
			}
			if got := snapshotRights(t, f.g.store); !reflect.DeepEqual(got, before) {
				t.Fatal("queue selection changed SPS state")
			}
			workAssertReplay(t, f.g.store)
		})
	}
}

func TestWorkNextAttemptLimitBlockRollsBackWithFailedClaim(t *testing.T) {
	f := newWorkFixture(t)
	tags := []string{"exhausted-lane"}
	f.run("alice", "create", "", WorkRequest{ID: "exhausted", Kind: "code", Title: "Exhausted", TargetBranch: "main", SkillTags: tags, MaxAttempts: 1})
	f.run("bob", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: f.token})
	f.run("bob", "release", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: f.token})
	f.clock.advance()
	f.run("alice", "create", "", WorkRequest{ID: "later", Kind: "code", Title: "Eligible", TargetBranch: "main", SkillTags: tags})
	token := workSchemaToken(t)
	f.run("bob", "claim", "", WorkRequest{ItemID: f.item.ID, LeaseToken: token})
	f.run("bob", "release", "", WorkRequest{Epoch: f.item.Epoch, LeaseToken: token})
	records := map[string]WorkRecord{}
	for _, id := range []string{"exhausted", "later"} {
		record, err := f.g.store.GetWork(ctx, "project", id)
		if err != nil {
			t.Fatal(err)
		}
		records[id] = record
	}
	var before, after int
	if err := f.g.store.db.QueryRow(`SELECT count(*) FROM work_outbox`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	// Selection blocks the exhausted item first, but reusing the later item's
	// token fails. The entire transaction, including that block, must roll back.
	_, err := f.call("bob", "claim", "", WorkRequest{SkillTags: tags, LeaseToken: token})
	assertWorkErr(t, err, ErrLeaseLost)
	for id, before := range records {
		after, err := f.g.store.GetWork(ctx, "project", id)
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("failed claim changed %s: %v", id, err)
		}
	}
	if err := f.g.store.db.QueryRow(`SELECT count(*) FROM work_outbox`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("failed claim committed a partial outbox write")
	}
	workAssertReplay(t, f.g.store)
}
