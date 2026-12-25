package bridge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

func TestOpenItemsPerAgentQuotaHTTP(t *testing.T) {
	f := newStateFixture(t)
	// Fill directly so the regression distinguishes contribution quota from
	// the HTTP request-rate bucket.
	for {
		_, _, err := f.guard.AppendOpenItem(context.Background(), "reader-bot", stateTestProject, strings.Repeat("!", 500))
		if errors.Is(err, projectstate.ErrQuota) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	w := f.do(t, "POST", stateProjectPath+"/open_items", f.reader, `{"text":"One more"}`)
	// The byte quota may still admit a small item. Exhaust the count cap too.
	for i := 0; w.Code == 200 && i < projectstate.MaxOpenItemsPerAgent; i++ {
		w = f.do(t, "POST", stateProjectPath+"/open_items", f.reader, `{"text":"One more"}`)
	}
	stateWantStatus(t, w, 429)
	var result map[string]string
	stateDecode(t, w, &result)
	if result["error"] != "quota" {
		t.Fatalf("response code = %q, want quota", result["error"])
	}
	stateWantStatus(t, f.do(t, "POST", stateProjectPath+"/open_items", f.owner, `{"text":"Another agent has room"}`), 200)
}
