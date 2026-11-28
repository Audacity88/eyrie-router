package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

func TestCodexWorkerPromptWithinLimitSurvivesJSONEscaping(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, literal, escaped string
	}{
		{name: "quotes_and_newlines", prompt: strings.Repeat("\"\n", 20<<10)},
		{name: "html", prompt: strings.Repeat("<", 40<<10)},
		{name: "ascii_escaped_cjk", prompt: strings.Repeat("界", (45<<10)/3), literal: "界", escaped: `\u754c`},
		{name: "ascii_escaped_at_limit", prompt: strings.Repeat("a", 64<<10), literal: "a", escaped: `\u0061`},
		{name: "controls_at_limit", prompt: strings.Repeat("\x00", 64<<10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir, workspace := workerServerFixture(t)
			for _, attempt := range []string{"first", "retry"} {
				input := codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: attempt,
					Workspace: workspace, Prompt: tc.prompt}
				if attempt == "retry" {
					input.RetryOf = "first"
				}
				body, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				encoded := string(body)
				if tc.literal != "" {
					encoded = strings.ReplaceAll(encoded, tc.literal, tc.escaped)
				}
				if len(encoded) <= 72<<10 {
					t.Fatal("fixture does not exceed the old encoded body limit")
				}
				w := httptest.NewRecorder()
				s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(encoded)))
				if w.Code != http.StatusAccepted {
					t.Fatalf("%s: decoded prompt %d bytes, encoded body %d bytes: %d %s", attempt, len(tc.prompt), len(encoded), w.Code, w.Body)
				}
				job := waitWorkerJob(t, s, attempt)
				receipts := job.recorder.Receipts()
				if !job.exitConfirmed || len(receipts) != 3 || receipts[2].State != harness.StateSucceeded {
					t.Fatalf("%s receipts = %+v", attempt, receipts)
				}
				prompt, err := os.ReadFile(filepath.Join(dir, "prompt"))
				if err != nil || string(prompt) != tc.prompt {
					t.Fatalf("worker did not receive the decoded prompt: %v", err)
				}
			}
			if receipts := s.codexWorkers["first"].recorder.Receipts(); len(receipts) != 3 || receipts[2].State != harness.StateSucceeded {
				t.Fatal("retry changed the prior outcome")
			}
			launches, err := os.ReadFile(filepath.Join(dir, "attempts"))
			if err != nil || string(launches) != "attempt\nattempt\n" {
				t.Fatalf("launches = %q, %v", launches, err)
			}
		})
	}
}

func TestCodexWorkerBodyLimitsRejectBeforeAdmission(t *testing.T) {
	s, dir, workspace := workerServerFixtureState(t)
	for _, tc := range []struct {
		name, prompt, suffix, extra, wantError string
		wantStatus                             int
	}{
		{name: "decoded_ascii_over_limit", prompt: strings.Repeat("a", (64<<10)+1), wantStatus: http.StatusBadRequest, wantError: "64 KiB decoded size limit"},
		{name: "decoded_escaped_over_limit", prompt: strings.Repeat("\x00", (64<<10)+1), wantStatus: http.StatusBadRequest, wantError: "64 KiB decoded size limit"},
		{name: "encoded_body_over_limit", prompt: strings.Repeat("\x00", 80<<10), wantStatus: http.StatusRequestEntityTooLarge, wantError: "encoded JSON size limit"},
		{name: "trailing_whitespace_over_limit", prompt: "fixture", suffix: strings.Repeat(" ", 6*(72<<10)), wantStatus: http.StatusRequestEntityTooLarge, wantError: "encoded JSON size limit"},
		{name: "second_json_value", prompt: "fixture", suffix: `{}`, wantStatus: http.StatusBadRequest, wantError: "invalid worker request JSON"},
		{name: "malformed_suffix", prompt: "fixture", suffix: `!`, wantStatus: http.StatusBadRequest, wantError: "invalid worker request JSON"},
		{name: "unknown_field", prompt: "fixture", extra: `,"timeout":1`, wantStatus: http.StatusBadRequest, wantError: "invalid worker request JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "attempt",
				Workspace: workspace, Prompt: tc.prompt})
			if err != nil {
				t.Fatal(err)
			}
			encoded := strings.TrimSuffix(string(body), "}") + tc.extra + "}" + tc.suffix
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(encoded)))
			if w.Code != tc.wantStatus || !strings.Contains(w.Body.String(), tc.wantError) {
				t.Fatalf("response = %d %s", w.Code, w.Body)
			}
			if len(s.codexWorkers) != 0 {
				t.Fatal("invalid body retained a worker slot")
			}
			if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
				t.Fatal("invalid body launched a worker")
			}
		})
	}
}
