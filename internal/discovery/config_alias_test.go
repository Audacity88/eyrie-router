package discovery

import (
	"os"
	"path/filepath"
	"testing"
)

// A multi-agent ZeroClaw daemon has no top-level workspace/IDENTITY.md;
// the display name falls back to [acp].default_agent, the alias Eyrie
// sends as ?agent=. The Eyrie name stays "zeroclaw".
func TestScanZeroClawConfigDisplayNameFromACPAlias(t *testing.T) {
	t.Setenv("EYRIE_ZEROCLAW_AGENT", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("[gateway]\nport = 42617\n\n[acp]\ndefault_agent = \"fable\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := scanZeroClawConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "zeroclaw" || got.DisplayName != "fable" {
		t.Fatalf("got name %q display %q, want zeroclaw / fable", got.Name, got.DisplayName)
	}
}

func TestScanZeroClawConfigIdentityNameWins(t *testing.T) {
	t.Setenv("EYRIE_ZEROCLAW_AGENT", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("[acp]\ndefault_agent = \"fable\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workspace", "IDENTITY.md"), []byte("- **Name:** Danya\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := scanZeroClawConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.DisplayName != "Danya" {
		t.Fatalf("display %q, want Danya", got.DisplayName)
	}
}
