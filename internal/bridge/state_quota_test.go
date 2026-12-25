package bridge

import (
	"context"
	"net/http"
	"testing"
)

func TestStateApprovalQuota429(t *testing.T) {
	f := newStateFixture(t)
	ctx := context.Background()
	decision, err := f.guard.ProposeDecision(ctx, "owner-bot", stateTestProject, "A pending decision")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if i%2 == 0 {
			_, err = f.guard.RequestOwnerChange(ctx, "owner-bot", stateTestProject, "state", []string{"owner-bot"})
		} else {
			_, err = f.guard.RequestDecided(ctx, "owner-bot", stateTestProject, decision.ID)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	version := f.version(t)
	for _, route := range []struct{ path, body string }{
		{stateProjectPath + "/owners/request", `{"target":"state","owners":["owner-bot"]}`},
		{stateProjectPath + "/decisions/" + decision.ID + "/request-decided", `{}`},
	} {
		w := f.do(t, http.MethodPost, route.path, f.owner, route.body)
		stateWantStatus(t, w, http.StatusTooManyRequests)
		var body map[string]string
		stateDecode(t, w, &body)
		if body["error"] != "approval_quota" {
			t.Fatalf("quota response = %q", body["error"])
		}
		pending, err := f.appr.Pending(ctx)
		if err != nil || len(pending) != 5 {
			t.Fatalf("quota refusal created approval: pending %d, error %v", len(pending), err)
		}
		f.srv.limits.failMu.Lock()
		failures := len(f.srv.limits.fails)
		f.srv.limits.failMu.Unlock()
		if failures != 0 {
			t.Fatalf("approval quota charged %d failed-auth windows", failures)
		}
	}
	if f.version(t) != version {
		t.Fatal("quota refusal changed project state")
	}
	stateWantStatus(t, f.do(t, http.MethodGet, stateProjectPath+"/version", f.owner, ""), http.StatusOK)
}
