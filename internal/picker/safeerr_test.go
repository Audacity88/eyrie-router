package picker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/embedded"
)

// Codex #536 P2: a provider error body is never carried into the error
// (which gets logged); only the status and a short code are.
func TestProviderErrorBodyNotInError(t *testing.T) {
	const secret = "sk-or-v1-SECRETSECRET and the user's private prompt"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"error":{"code":"invalid_api_key","message":"bad key ` + secret + `"}}`))
	}))
	defer srv.Close()
	l := newCompatLLM(srv.URL, "k", "m", nil)
	_, _, err := l.Complete(context.Background(), "s", "u", 10)
	if err == nil {
		t.Fatal("no error")
	}
	if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "private prompt") {
		t.Errorf("error carries the body: %v", err)
	}
	if !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "invalid_api_key") {
		t.Errorf("error lost status or code: %v", err)
	}
}

func TestSafeErrorCode(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":{"code":"rate_limited","message":"x"}}`:   " (rate_limited)",
		`{"error":{"code":429}}`:                            " (429)",
		`{"error":"model_not_found"}`:                       " (model_not_found)",
		`{"error":"Your key sk-abc is invalid for prompt"}`: "",
		`{"type":"overloaded_error"}`:                       " (overloaded_error)",
		`not json, echoing the prompt`:                      "",
	} {
		if got := safeErrorCode([]byte(body)); got != want {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
}

// Codex #548 P2: short credential-shaped strings are not codes.
func TestSafeErrorCodeRejectsSecretShapes(t *testing.T) {
	for _, body := range []string{
		`{"error":"sk-example-secret"}`,
		`{"error":{"code":"sk-ant-api03-abc"}}`,
		`{"code":"AKIAIOSFODNN7EXAMPLE"}`,
		`{"type":"ghp_abcdef0123456789"}`,
	} {
		if got := safeErrorCode([]byte(body)); got != "" {
			t.Errorf("%s: kept %q", body, got)
		}
	}
}

// Codex #548 P2: the native-provider path (Anthropic) drops the body too.
func TestProviderLLMRedactsEmbeddedErrors(t *testing.T) {
	for in, want := range map[string]string{
		`anthropic API returned 401: {"error":{"message":"bad key sk-ant-SECRET"}}`: "m returned 401",
		`dial tcp: lookup api.anthropic.com: no such host sk-SECRET`:                "m: request failed",
	} {
		got := redactProviderError("m", errors.New(in)).Error()
		if got != want || strings.Contains(got, "SECRET") {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
	if err := redactProviderError("m", context.DeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("deadline lost: %v", err)
	}
}

// Codex #548 P2, through the real path: providerLLM over the embedded
// Anthropic provider, against a server that returns a body with a secret.
func TestProviderLLMAnthropicErrorRedacted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key sk-ant-SECRET for prompt: private text"}}`))
	}))
	defer srv.Close()
	l := providerLLM{p: embedded.NewAnthropicProvider("k", srv.URL), model: "claude-x"}
	_, _, err := l.Complete(context.Background(), "s", "u", 10)
	if err == nil {
		t.Fatal("no error")
	}
	if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "private text") {
		t.Errorf("error carries the body: %v", err)
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("status lost: %v", err)
	}
}

// Codex #562 P2: a 200 reply with invalid, sensitive content must not
// carry that content into the error (which engine.go logs).
func TestClassifierErrorsCarryNoModelOutput(t *testing.T) {
	const secret = "sk-or-v1-SECRET my private prompt"
	for name, reply := range map[string]string{
		"invalid types": `{"types":["` + secret + `"]}`,
		"not json":      secret,
	} {
		c := NewLLMClassifier(&fakeLLM{replies: []string{reply}})
		_, _, err := c.Classify(context.Background(), "task")
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "private prompt") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// FastScorer's rejected choice and model never enter the error.
func TestFastScorerErrorsCarryNoModelOutput(t *testing.T) {
	const secret = "SECRET-choice-echo"
	for name, body := range map[string]string{
		"bad choice": `{"model":"` + defaultFastScorerModel + `","answers":{"task_type":{"type":"choice","choice":"` + secret + `"}}}`,
		"bad model":  `{"model":"` + secret + `","answers":{}}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
		jc, err := NewFastScorerClassifier(&FastScorerClient{URL: srv.URL, Key: "k", client: srv.Client()})
		if err != nil {
			srv.Close()
			t.Fatal(err)
		}
		_, _, err = jc.Classify(context.Background(), "task")
		srv.Close()
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
