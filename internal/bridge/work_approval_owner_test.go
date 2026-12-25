package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

func TestWorkApprovalRoutesRequireProjectOwners(t *testing.T) {
	for _, step := range []string{"merge-yes", "lower-gates", "abort-dispatch"} {
		t.Run(step, func(t *testing.T) {
			f := newStateFixture(t)
			workHTTPGrant(t, f, "work", "owner-bot")
			workHTTPGrant(t, f, "merge", "owner-bot")
			workHTTPGrant(t, f, "gate:tests", "owner-bot")
			workHTTPGrant(t, f, "gate:astra", "owner-bot")
			workHTTPGrant(t, f, "gate:dow", "owner-bot")
			item := workHTTPCreate(t, f, "approval-owner")
			seq := 0
			run := func(actor, action, gate string, req projectstate.WorkRequest) {
				t.Helper()
				seq++
				req.RequestID, req.Version = fmt.Sprintf("setup-%d", seq), item.Version
				var err error
				item, err = f.guard.Work(context.Background(), actor, stateTestProject, item.ID, action, gate, req)
				if err != nil {
					t.Fatal(err)
				}
			}
			// Use an independent claimant so the owners can review the head.
			claimant := "claimant"
			if _, err := f.store.RegisterAgent(context.Background(), claimant); err != nil {
				t.Fatal(err)
			}
			workHTTPGrant(t, f, "work", "owner-bot", claimant)
			token := workHTTPToken(t)
			run(claimant, "claim", "", projectstate.WorkRequest{ItemID: item.ID, LeaseToken: token})
			run(claimant, "submit", "", projectstate.WorkRequest{Epoch: item.Epoch, LeaseToken: token, Head: strings.Repeat("a", 40), Branch: "work/" + item.ID})
			for _, gate := range []string{"tests", "astra", "dow"} {
				run("owner-bot", "gate", gate, projectstate.WorkRequest{Submission: item.Submission, Head: item.Head, Result: "pass"})
			}
			target := "merge"
			request := map[string]any{"request_id": "approval-request", "submission": item.Submission, "head": item.Head, "target_branch": item.TargetBranch}
			apply := map[string]any{"request_id": "approval-apply"}
			if step == "lower-gates" {
				target = "gate:astra"
				request = map[string]any{"request_id": "approval-request", "risky": false, "gates_required": []string{"tests", "dow", "merge_yes"}}
				apply["risky"], apply["gates_required"] = request["risky"], request["gates_required"]
			}
			if step == "abort-dispatch" {
				run("owner-bot", "gate", "merge_yes", projectstate.WorkRequest{Submission: item.Submission, Head: item.Head, TargetBranch: item.TargetBranch, Result: "pass"})
				run("owner-bot", "merge/begin", "", projectstate.WorkRequest{Submission: item.Submission, Head: item.Head, TargetBranch: item.TargetBranch, TargetTip: strings.Repeat("c", 40)})
				request = map[string]any{"request_id": "approval-request", "dispatch_id": item.DispatchID}
			}
			post := func(suffix, key string, body map[string]any, status int) string {
				t.Helper()
				data, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				w := workHTTP(t, f, "POST", "/"+item.ID+"/"+step+suffix, key, string(data), item.Version)
				stateWantStatus(t, w, status)
				return w.Body.String()
			}
			post("/request", f.reader, request, 403)
			apply["approval_id"] = "unowned-approval"
			post("/apply", f.reader, apply, 403)
			workHTTPGrant(t, f, target, "owner-bot", "reader-bot")
			var pending struct {
				ID string `json:"approval_id"`
			}
			if err := json.Unmarshal([]byte(post("/request", f.reader, request, 202)), &pending); err != nil {
				t.Fatal(err)
			}
			if _, err := f.appr.Decide(context.Background(), pending.ID, true, "dan", approvals.ViaLocalUI); err != nil {
				t.Fatal(err)
			}
			apply["approval_id"] = pending.ID
			workHTTPGrant(t, f, target, "owner-bot")
			post("/request", f.reader, request, 403) // Request replay also rechecks ownership.
			post("/apply", f.reader, apply, 403)
			approved, err := f.appr.Get(context.Background(), pending.ID)
			if err != nil || approved.State != approvals.Approved {
				t.Fatalf("refused apply consumed approval: %v, %v", approved.State, err)
			}
			workHTTPGrant(t, f, target, "owner-bot", "reader-bot")
			post("/apply", f.reader, apply, 200)
			workHTTPGrant(t, f, target, "owner-bot")
			post("/apply", f.reader, apply, 403) // Committed replay cannot bypass revocation.
		})
	}
}
