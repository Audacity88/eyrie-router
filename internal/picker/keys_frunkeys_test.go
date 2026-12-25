package picker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/config"
)

func TestFRUNKeysRuntimeEngineUsesCurrentVault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{"OPENROUTER_API_KEY", "ANTHROPIC_API_KEY", "EYRIE_PICKER_FAST_SCORER_KEY", "EYRIE_COMMANDER_PROVIDER"} {
		t.Setenv(name, "")
	}
	vault, err := config.NewKeyVault()
	if err != nil {
		t.Fatal(err)
	}
	empty, err := RuntimeEngine(vault)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := empty.Recommend(context.Background(), Request{Task: "write a thing"}); !errors.Is(err, ErrRankerUnavailable) {
		t.Fatal("empty vault did not report missing configuration")
	}
	key := "TESTFAKE-" + strings.Repeat("z", 48)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("ranker received stale credentials")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": "fixture reply"}}}})
	}))
	defer srv.Close()
	if err := vault.Set("openrouter", key); err != nil {
		t.Fatal(err)
	}
	ready, err := RuntimeEngine(vault)
	if err != nil || ready.Ranker == nil || ready.RankerErr != nil {
		t.Fatal("runtime save did not configure engine")
	}
	again, err := RuntimeEngine(vault)
	if err != nil || again != ready {
		t.Fatal("unchanged credentials discarded engine caches")
	}
	ranker := ready.Ranker.(*compatLLM)
	ranker.base = srv.URL
	ranker.client = srv.Client()
	if out, _, err := ranker.Complete(context.Background(), "system", "task", 10); err != nil || out != "fixture reply" {
		t.Fatal("runtime ranker did not use fixture provider")
	}
	if err := vault.Delete("openrouter"); err != nil {
		t.Fatal(err)
	}
	deleted, err := RuntimeEngine(vault)
	if err != nil || deleted.Ranker != nil || deleted.RankerErr == nil {
		t.Fatal("deleted key remained configured")
	}
	if ready.Ranker == nil || empty.Ranker != nil {
		t.Fatal("published engine mutated during key changes")
	}
}

func TestFRUNKeysConfigurationHint(t *testing.T) {
	for provider, want := range map[string]string{"": "OpenRouter key", "anthropic": "Anthropic key", "unsupported": "not one the picker supports"} {
		t.Setenv("EYRIE_COMMANDER_PROVIDER", provider)
		hint := ConfigurationHint()
		if !strings.HasPrefix(hint, "Model Picker not configured:") || !strings.Contains(hint, want) {
			t.Fatal("incorrect setup hint")
		}
	}
}

func TestFRUNKeysRuntimeEnvironmentOverrides(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("EYRIE_PICKER_FAST_SCORER_KEY", "")
	t.Setenv("EYRIE_COMMANDER_PROVIDER", "openrouter")
	t.Setenv("OPENROUTER_API_KEY", "TESTFAKE-env-first")
	vault, err := config.NewKeyVault()
	if err != nil {
		t.Fatal(err)
	}
	first, err := RuntimeEngine(vault)
	if err != nil || first.Ranker == nil {
		t.Fatal("environment key not configured")
	}
	t.Setenv("OPENROUTER_API_KEY", "TESTFAKE-env-replaced")
	second, err := RuntimeEngine(vault)
	if err != nil || second == first || second.Ranker.(*compatLLM).key != "TESTFAKE-env-replaced" {
		t.Fatal("environment override left stale provider")
	}
	t.Setenv("OPENROUTER_API_KEY", "")
	last, err := RuntimeEngine(vault)
	if err != nil || last.Ranker != nil {
		t.Fatal("removed environment key left configured provider")
	}
}
