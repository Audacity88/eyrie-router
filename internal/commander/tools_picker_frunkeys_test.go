package commander

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/embedded"
)

type frunPickerTransport func(*http.Request) (*http.Response, error)

func (f frunPickerTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type frunPickerEmitter struct{ results []toolResultEvent }

func (e *frunPickerEmitter) WriteEvent(v any) error {
	if r, ok := v.(toolResultEvent); ok {
		e.results = append(e.results, r)
	}
	return nil
}

func TestFRUNKeysCommanderRuntimeAndVisibleSetup(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{"OPENROUTER_API_KEY", "ANTHROPIC_API_KEY", "TFY_API_KEY", "EYRIE_COMMANDER_PROVIDER", "EYRIE_PICKER_MODEL"} {
		t.Setenv(name, "")
	}
	t.Setenv("EYRIE_PICKER_OBSERVATIONS", t.TempDir())
	dir := t.TempDir()
	t.Setenv("EYRIE_PICKER_DATA", dir)
	cat := `{"updated":"2026-10-07","offerings":[{"id":"x.m@web","model":{"id":"m","name":"M","maker":"X"},"harness":{"id":"w","name":"W","kind":"web"},"surface":"web","access":{"plans":["X Plus"],"api":false},"limits":{},"capabilities":[],"privacy":"cloud","sources":[],"updated":"2026-10-07"}]}`
	if err := os.WriteFile(filepath.Join(dir, "catalog.stub.json"), []byte(cat), 0600); err != nil {
		t.Fatal(err)
	}
	vault, err := config.NewKeyVault()
	if err != nil {
		t.Fatal(err)
	}
	key := "TESTFAKE-" + strings.Repeat("x", 48)
	var mu sync.Mutex
	expectedKey := key
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		matches := r.Header.Get("Authorization") == "Bearer "+expectedKey
		mu.Unlock()
		if !matches {
			t.Error("commander picker used stale credentials")
			w.WriteHeader(401)
			return
		}
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		content := `{"read_as_summary":"ok","candidates":[{"offering":"x.m@web","why":"w","basis":[{"kind":"judgement","text":"t","refs":[]}],"watch_out":null,"scores":{"quality":4,"price":3,"speed":3,"privacy":1}}],"conflicts":[]}`
		if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "classify") {
			content = `{"types":["other"]}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": content}, "finish_reason": "stop"}}})
	}))
	target, _ := url.Parse(upstream.URL)
	original := http.DefaultTransport
	http.DefaultTransport = frunPickerTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "openrouter.ai" {
			return nil, fmt.Errorf("network disabled in fixture")
		}
		clone := r.Clone(r.Context())
		clone.URL.Scheme = target.Scheme
		clone.URL.Host = target.Host
		return original.RoundTrip(clone)
	})
	t.Cleanup(func() { http.DefaultTransport = original; upstream.Close() })
	reg := NewRegistry(RegistryDeps{Vault: vault})
	tool := reg.Get("recommend_model")
	if !strings.Contains(tool.Description, "Do not substitute built-in model advice") {
		t.Fatal("missing commander guidance")
	}
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	c := New(Config{Store: store, Tools: reg, Pending: NewPendingStore()})
	execute := func() string {
		t.Helper()
		emit := &frunPickerEmitter{}
		history := []embedded.Message{}
		tc := embedded.ToolCall{ID: "frunkeys", Type: "function"}
		tc.Function.Name = "recommend_model"
		tc.Function.Arguments = `{"task":"write a thing","surfaces":["web"]}`
		if c.processToolCalls(context.Background(), []embedded.ToolCall{tc}, &history, emit) || len(emit.results) != 1 || len(history) != 1 {
			t.Fatal("tool result not surfaced")
		}
		if emit.results[0].Error || history[0].Content != emit.results[0].Output {
			t.Fatal("tool output not delivered to user and model")
		}
		return emit.results[0].Output
	}
	assertSetup := func() {
		t.Helper()
		out := execute()
		if !strings.Contains(out, "Model Picker not configured: add an OpenRouter key in Settings") || !strings.Contains(out, "do not substitute built-in model advice") {
			t.Fatal("missing explicit setup result")
		}
	}
	assertSetup()
	for _, next := range []string{key, "TESTFAKE-" + strings.Repeat("y", 48)} {
		mu.Lock()
		expectedKey = next
		mu.Unlock()
		if err := vault.Set("openrouter", next); err != nil {
			t.Fatal(err)
		}
		if out := execute(); !strings.Contains(out, `"rankings"`) || !strings.Contains(out, "x.m@web") || strings.Contains(out, next) {
			t.Fatal("runtime key did not produce a safe ranked result")
		}
	}
	if err := vault.Delete("openrouter"); err != nil {
		t.Fatal(err)
	}
	assertSetup()
}
