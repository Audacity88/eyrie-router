package config

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func frunValidationServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	oldURL, oldTimeout := openRouterValidationURL, keyValidationTimeout
	openRouterValidationURL = srv.URL + "/api/v1/key"
	keyValidationTimeout = 100 * time.Millisecond
	t.Cleanup(func() { srv.Close(); openRouterValidationURL, keyValidationTimeout = oldURL, oldTimeout })
}

func TestFRUNKeysOpenRouterRejectsFake(t *testing.T) {
	for _, status := range []int{401, 403} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			key := "sk-or-v1-" + strings.Repeat("x", 48)
			var calls atomic.Int32
			frunValidationServer(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/api/v1/key" || r.Header.Get("Authorization") != "Bearer "+key {
					t.Error("missing authenticated key probe")
				}
				w.WriteHeader(status)
			})
			err := (&KeyVault{}).ValidateKey(context.Background(), "openrouter", key)
			if err == nil || err.Error() != "OpenRouter rejected this key" || calls.Load() != 1 {
				t.Fatal("fake key was not clearly rejected once")
			}
		})
	}
}

func TestFRUNKeysOpenRouterAcceptsGood(t *testing.T) {
	frunValidationServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	if err := (&KeyVault{}).ValidateKey(context.Background(), "openrouter", "TESTFAKE-good"); err != nil {
		t.Fatal(err)
	}
}

func TestFRUNKeysOpenRouterTimeout(t *testing.T) {
	var calls atomic.Int32
	frunValidationServer(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1); <-r.Context().Done() })
	err := (&KeyVault{}).ValidateKey(context.Background(), "openrouter", "TESTFAKE-timeout")
	if err == nil || !strings.Contains(err.Error(), "could not reach OpenRouter to check the key (timeout/network): try again") || calls.Load() != 2 {
		t.Fatalf("timeout result %v, attempts %d", err, calls.Load())
	}
}

func TestFRUNKeysOpenRouterRetriesServerError(t *testing.T) {
	var calls atomic.Int32
	frunValidationServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
	})
	if err := (&KeyVault{}).ValidateKey(context.Background(), "openrouter", "TESTFAKE-retry"); err != nil || calls.Load() != 2 {
		t.Fatalf("retry result %v, attempts %d", err, calls.Load())
	}
}

func TestFRUNKeysOpenRouterUnavailableStatuses(t *testing.T) {
	for _, status := range []int{201, 302, 400, 429, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			frunValidationServer(t, func(w http.ResponseWriter, r *http.Request) {
				if status == 302 {
					w.Header().Set("Location", "/public")
					if r.URL.Path == "/public" {
						w.WriteHeader(200)
						return
					}
				}
				w.WriteHeader(status)
			})
			err := (&KeyVault{}).ValidateKey(context.Background(), "openrouter", "TESTFAKE-status")
			if err == nil || !strings.Contains(err.Error(), "could not reach OpenRouter") {
				t.Fatal("unavailable provider reported valid or rejected")
			}
		})
	}
}

func TestFRUNKeysMask(t *testing.T) {
	for _, tc := range []struct{ name, key, want string }{
		{"empty", "", "••••"},
		{"short", "1234567890123456", "••••"},
		{"long", "sk-or-v1-" + strings.Repeat("x", 48) + "abcd", "sk-or-v1-…abcd"},
		{"anthropic", "sk-ant-" + strings.Repeat("x", 48) + "abcd", "sk-ant-…abcd"},
		{"generic", "sk-" + strings.Repeat("x", 48) + "abcd", "sk-…abcd"},
		{"unknown", strings.Repeat("x", 48) + "abcd", "…abcd"},
		{"unicode", strings.Repeat("界", 20) + "一二三四", "…一二三四"},
		{"short unicode", strings.Repeat("界", 16), "••••"},
		{"whitespace", "  " + strings.Repeat("x", 48) + "abcd\n", "••••"},
		{"internal whitespace", strings.Repeat("x", 48) + "\tabcd", "••••"},
		{"control", strings.Repeat("x", 48) + "\x00abcd", "••••"},
		{"invalid UTF8", strings.Repeat("x", 48) + "\xffabcd", "••••"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if MaskKey(tc.key) != tc.want {
				t.Fatal("mask does not match expected safe form")
			}
		})
	}
}

// Other authenticated providers must also fail closed on a provider outage.
func TestFRUNKeysOtherProviders(t *testing.T) {
	original := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = original })
	for _, provider := range []string{"anthropic", "openai", "deepseek"} {
		for _, status := range []int{200, 401, 403, 429, 503} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if provider == "anthropic" {
					if r.Header.Get("x-api-key") == "" || r.Header.Get("anthropic-version") == "" {
						t.Error("missing Anthropic auth")
					}
				} else if r.Header.Get("Authorization") == "" {
					t.Error("missing bearer auth")
				}
				w.WriteHeader(status)
			}))
			http.DefaultClient = &http.Client{Transport: frunTransport(func(r *http.Request) (*http.Response, error) {
				clone := r.Clone(r.Context())
				clone.URL.Scheme = "http"
				clone.URL.Host = strings.TrimPrefix(srv.URL, "http://")
				return original.Do(clone)
			})}
			err := (&KeyVault{}).ValidateKey(context.Background(), provider, "TESTFAKE-other")
			if (err == nil) != (status == 200) {
				t.Error("provider status did not determine validity")
			}
			srv.Close()
		}
	}
}

type frunTransport func(*http.Request) (*http.Response, error)

func (f frunTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFRUNKeysNetworkErrorsDoNotEchoSecrets(t *testing.T) {
	key := "TESTFAKE-" + strings.Repeat("x", 48)
	original := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: frunTransport(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("network error containing %s", key)
	})}
	t.Cleanup(func() { http.DefaultClient = original })
	err := (&KeyVault{}).ValidateKey(context.Background(), "openrouter", key)
	if err == nil || !strings.Contains(err.Error(), "could not reach OpenRouter") || strings.Contains(err.Error(), key) {
		t.Fatal("unsafe or unclear network error")
	}
}

func TestFRUNKeysVaultRevision(t *testing.T) {
	v := &KeyVault{keys: make(map[string]string), noPersist: true}
	if v.Revision() != 0 {
		t.Fatal("new vault has a runtime revision")
	}
	if err := v.Set("testfake", "TESTFAKE-revision"); err != nil || v.Revision() != 1 {
		t.Fatal("save did not advance revision")
	}
	if err := v.Delete("testfake"); err != nil || v.Revision() != 2 {
		t.Fatal("delete did not advance revision")
	}
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	failed := &KeyVault{path: filepath.Join(blocked, "keys.json"), keys: map[string]string{"testfake": "TESTFAKE-original"}}
	if err := failed.Set("testfake", "TESTFAKE-replacement"); err == nil || failed.Revision() != 0 || failed.List()["testfake"] != "TESTFAKE-original" {
		t.Fatal("failed save changed revision or key")
	}
	if err := failed.Delete("testfake"); err == nil || failed.Revision() != 0 || failed.List()["testfake"] != "TESTFAKE-original" {
		t.Fatal("failed delete changed revision or key")
	}
}
