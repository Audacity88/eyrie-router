package persona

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

func TestFRUNSetupPersonasWithoutInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("EYRIE_CATALOG_URL", "")
	client, err := NewCatalogClient("")
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := client.Fetch(context.Background())
	if err != nil || len(catalog.Personas) == 0 {
		t.Fatalf("bundled personas: %v, %v", catalog, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".eyrie", "personas.json")); !os.IsNotExist(err) {
		t.Fatalf("embedded fallback should not write a user catalog: %v", err)
	}
}

func TestFRUNSetupPersonaUserFilePreferred(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("EYRIE_CATALOG_URL", "")
	dir := filepath.Join(home, ".eyrie")
	if err := os.MkdirAll(filepath.Join(dir, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	user := []byte(`{"personas":[{"id":"user-persona"}]}`)
	path := filepath.Join(dir, "personas.json")
	if err := os.WriteFile(path, user, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cache", "personas.json"), []byte(`{"personas":[{"id":"cached-persona"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := NewCatalogClient("")
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := client.Fetch(context.Background())
	if err != nil || len(catalog.Personas) != 1 || catalog.Personas[0].ID != "user-persona" {
		t.Fatalf("user persona: %v, %v", catalog, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(user) {
		t.Fatalf("user catalog changed: %q, %v", got, err)
	}
	if err := os.WriteFile(path, []byte(`{"personas":[{"id":"edited-persona"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	catalog, err = client.Fetch(context.Background())
	if err != nil || len(catalog.Personas) != 1 || catalog.Personas[0].ID != "edited-persona" {
		t.Fatalf("edited persona should bypass cache: %v, %v", catalog, err)
	}
}

func TestFRUNSetupPersonaExplicitURLAndCache(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"personas":[{"id":"remote-persona"}]}`))
	}))
	defer srv.Close()
	t.Setenv("EYRIE_CATALOG_URL", srv.URL)
	client, err := NewCatalogClient("")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		catalog, err := client.Fetch(context.Background())
		if err != nil || len(catalog.Personas) != 1 || catalog.Personas[0].ID != "remote-persona" {
			t.Fatalf("remote persona: %v, %v", catalog, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("remote calls = %d, want 1 with cache", calls.Load())
	}
	path := filepath.Join(t.TempDir(), "explicit.json")
	if err := os.WriteFile(path, []byte(`{"personas":[{"id":"explicit-persona"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err = NewCatalogClient((&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String())
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := client.Fetch(context.Background())
	if err != nil || len(catalog.Personas) != 1 || catalog.Personas[0].ID != "explicit-persona" {
		t.Fatalf("explicit file persona: %v, %v", catalog, err)
	}
}
