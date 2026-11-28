package registry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestFRUNSetupFrameworksWithoutInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	client, err := NewClient("")
	if err != nil {
		t.Fatal(err)
	}
	for _, refresh := range []bool{false, true} {
		frameworks, err := client.ListFrameworks(context.Background(), refresh)
		if err != nil || len(frameworks) == 0 {
			t.Fatalf("frameworks with refresh=%v: %v, %v", refresh, frameworks, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".eyrie", "registry.json")); !os.IsNotExist(err) {
		t.Fatalf("embedded fallback should not write a user registry: %v", err)
	}
}

func TestFRUNSetupFrameworkUserFilePreferred(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".eyrie")
	if err := os.MkdirAll(filepath.Join(dir, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	user := []byte(`{"frameworks":[{"id":"user-framework"}]}`)
	path := filepath.Join(dir, "registry.json")
	if err := os.WriteFile(path, user, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cache", "registry.json"), []byte(`{"frameworks":[{"id":"cached-framework"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient("")
	if err != nil {
		t.Fatal(err)
	}
	for _, refresh := range []bool{false, true} {
		frameworks, err := client.ListFrameworks(context.Background(), refresh)
		if err != nil || len(frameworks) != 1 || frameworks[0].ID != "user-framework" {
			t.Fatalf("user framework: %v, %v", frameworks, err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(user) {
		t.Fatalf("user registry changed: %q, %v", got, err)
	}
}

func TestFRUNSetupFrameworkCachedDefault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir, err := getCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "registry.json"), []byte(`{"frameworks":[{"id":"cached-framework"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient("")
	if err != nil {
		t.Fatal(err)
	}
	frameworks, err := client.ListFrameworks(context.Background(), false)
	if err != nil || len(frameworks) != 1 || frameworks[0].ID != "cached-framework" {
		t.Fatalf("cached framework: %v, %v", frameworks, err)
	}
}

func TestFRUNSetupFrameworkExplicitURLAndCache(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"frameworks":[{"id":"remote-framework"}]}`))
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	for i, refresh := range []bool{false, false, true} {
		frameworks, err := client.ListFrameworks(context.Background(), refresh)
		if err != nil || len(frameworks) != 1 || frameworks[0].ID != "remote-framework" {
			t.Fatalf("remote framework: %v, %v", frameworks, err)
		}
		wantCalls := []int{1, 1, 2}[i]
		if calls.Load() != int32(wantCalls) {
			t.Fatalf("remote calls = %d, want %d", calls.Load(), wantCalls)
		}
	}
	path := filepath.Join(t.TempDir(), "explicit.json")
	if err := os.WriteFile(path, []byte(`{"frameworks":[{"id":"explicit-framework"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err = NewClient((&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String())
	if err != nil {
		t.Fatal(err)
	}
	frameworks, err := client.ListFrameworks(context.Background(), false)
	if err != nil || len(frameworks) != 1 || frameworks[0].ID != "explicit-framework" {
		t.Fatalf("explicit file framework: %v, %v", frameworks, err)
	}
}
