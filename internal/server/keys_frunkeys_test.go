package server

import (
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
)

func frunKeysServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{"OPENROUTER_API_KEY", "ANTHROPIC_API_KEY", "TFY_API_KEY", "EYRIE_COMMANDER_PROVIDER", "EYRIE_PICKER_MODEL"} {
		t.Setenv(name, "")
	}
	t.Setenv("EYRIE_PICKER_FEEDBACK", t.TempDir())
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
	s := &Server{vault: vault}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/keys", s.handleListKeys)
	mux.HandleFunc("PUT /api/keys/{provider}", s.handleSetKey)
	mux.HandleFunc("DELETE /api/keys/{provider}", s.handleDeleteKey)
	mux.HandleFunc("POST /api/keys/{provider}/validate", s.handleValidateKey)
	mux.HandleFunc("POST /api/picker/recommend", s.handlePickerRecommend)
	return s, mux
}

func frunKeyCall(h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	r := httptest.NewRequest(method, path, strings.NewReader(string(data)))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

type frunKeysTransport func(*http.Request) (*http.Response, error)

func (f frunKeysTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func frunKeysProvider(t *testing.T) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer TESTFAKE-") {
			t.Error("provider did not receive current credentials")
			w.WriteHeader(401)
			return
		}
		if r.URL.Path == "/api/v1/key" {
			w.WriteHeader(200)
			return
		}
		if r.URL.Path != "/api/v1/chat/completions" {
			t.Error("unexpected provider endpoint")
			w.WriteHeader(404)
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
	http.DefaultTransport = frunKeysTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "openrouter.ai" {
			return nil, fmt.Errorf("network disabled in fixture")
		}
		clone := r.Clone(r.Context())
		clone.URL.Scheme = target.Scheme
		clone.URL.Host = target.Host
		return original.RoundTrip(clone)
	})
	t.Cleanup(func() { http.DefaultTransport = original; upstream.Close() })
}

func TestFRUNKeysHTTPResponses(t *testing.T) {
	_, h := frunKeysServer(t)
	frunKeysProvider(t)
	key := "TESTFAKE-" + strings.Repeat("q", 48) + "abcd"
	for _, call := range []struct {
		method, path string
		body         any
	}{
		{"PUT", "/api/keys/openrouter", map[string]any{"key": key}},
		{"GET", "/api/keys", nil},
		{"POST", "/api/keys/openrouter/validate", map[string]string{"key": key}},
	} {
		w := frunKeyCall(h, call.method, call.path, call.body)
		if w.Code != 200 {
			t.Fatalf("key response status %d", w.Code)
		}
		// Searching every five-rune secret window catches partial disclosures too.
		secret := []rune(strings.TrimPrefix(key, "TESTFAKE-"))
		for i := 0; i+5 <= len(secret); i++ {
			if strings.Contains(w.Body.String(), string(secret[i:i+5])) {
				t.Fatal("key response disclosed secret material")
			}
		}
		if strings.Contains(w.Body.String(), key) {
			t.Fatal("raw key in response")
		}
		if call.method != "POST" && !strings.Contains(w.Body.String(), "…abcd") {
			t.Fatal("missing masked key")
		}
	}
}

func TestFRUNKeysRuntimePickerSaveDelete(t *testing.T) {
	_, h := frunKeysServer(t)
	frunKeysProvider(t)
	request := map[string]any{"task": "write a thing", "surfaces": []string{"web"}}
	check := func(want int) {
		t.Helper()
		w := frunKeyCall(h, "POST", "/api/picker/recommend", request)
		if w.Code != want {
			t.Fatalf("picker status %d, want %d: %s", w.Code, want, w.Body.String())
		}
		if want == 503 && !strings.Contains(w.Body.String(), "Model Picker not configured: add an OpenRouter key in Settings") {
			t.Fatal("missing setup guidance")
		}
	}
	check(503)
	for _, suffix := range []string{"first", "replacement"} {
		w := frunKeyCall(h, "PUT", "/api/keys/openrouter", map[string]string{"key": "TESTFAKE-" + strings.Repeat(suffix, 8)})
		if w.Code != 200 {
			t.Fatal("save failed")
		}
		check(200)
	}
	if w := frunKeyCall(h, "DELETE", "/api/keys/openrouter", nil); w.Code != 200 {
		t.Fatal("delete failed")
	}
	check(503)
}

func TestFRUNKeysConcurrentRuntimeChanges(t *testing.T) {
	_, h := frunKeysServer(t)
	frunKeysProvider(t)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 15; j++ {
				if w := frunKeyCall(h, "PUT", "/api/keys/openrouter", map[string]any{"key": "TESTFAKE-concurrent", "skip_validation": true}); w.Code != 200 {
					t.Error("save failed")
				}
				if w := frunKeyCall(h, "POST", "/api/picker/recommend", map[string]any{"task": "write a thing", "surfaces": []string{"web"}}); w.Code != 200 && w.Code != 503 {
					t.Errorf("concurrent recommendation status %d", w.Code)
				}
				if w := frunKeyCall(h, "DELETE", "/api/keys/openrouter", nil); w.Code != 200 {
					t.Error("delete failed")
				}
				if w := frunKeyCall(h, "GET", "/api/keys", nil); w.Code != 200 {
					t.Error("list failed")
				}
			}
		}()
	}
	wg.Wait()
}

func TestFRUNKeysHTTPValidationFailureRedaction(t *testing.T) {
	s, h := frunKeysServer(t)
	key := "TESTFAKE-" + strings.Repeat("q", 48) + "abcd"
	original := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: frunKeysTransport(func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("transport echoed %s", key) })}
	t.Cleanup(func() { http.DefaultClient = original })
	for _, call := range []struct {
		method, path string
		status       int
	}{
		{"PUT", "/api/keys/openrouter", 400},
		{"POST", "/api/keys/openrouter/validate", 200},
	} {
		w := frunKeyCall(h, call.method, call.path, map[string]string{"key": key})
		if w.Code != call.status || !strings.Contains(w.Body.String(), "could not reach OpenRouter") {
			t.Fatal("validation failure was not clearly reported")
		}
		if strings.Contains(w.Body.String(), key) || strings.Contains(w.Body.String(), strings.Repeat("q", 5)) {
			t.Fatal("validation error exposed secret material")
		}
		if strings.Contains(w.Body.String(), `"valid":true`) {
			t.Fatal("failed validation reported valid")
		}
	}
	if s.vault.Get("openrouter") != "" {
		t.Fatal("failed validation saved a key")
	}
}
