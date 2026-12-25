package bridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
)

// Projectstate's TestApplyAfterConsumeFailureRetrySignal injects a real failure
// after consumption for both apply paths. This tests the HTTP mapping boundary
// without adding an exported store fault-injection API.
func TestApplyAfterConsumeFailureReturnsRetryHint(t *testing.T) {
	for _, cause := range []error{errors.New("private storage diagnostic"), context.Canceled, projectstate.ErrBusy} {
		t.Run(cause.Error(), func(t *testing.T) {
			f := newStateFixture(t)
			f.srv.handler = f.srv.wrap(func(w http.ResponseWriter, r *http.Request) {
				stateFail(w, fmt.Errorf("private approval details: %w", errors.Join(projectstate.ErrRetrySameChange, cause)))
			})
			ts := fairnessServer(t, f.srv)
			req, err := http.NewRequest(http.MethodGet, ts.URL+stateProjectPath+"/version", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+f.owner)
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "1" || string(body) != "{\"error\":\"retry_same_change\"}\n" {
				t.Fatalf("retry response = %d, %q, %q", resp.StatusCode, resp.Header.Get("Retry-After"), body)
			}
			if f.srv.slots.occupied(true) != 0 || f.srv.slots.occupied(false) != 0 {
				t.Fatal("retry response retained a handler slot")
			}
		})
	}
}
