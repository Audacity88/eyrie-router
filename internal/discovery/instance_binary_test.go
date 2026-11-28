package discovery

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
)

func TestAgentBinaryExistsCodexFromInstanceConfig(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "codex-mini")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec ssh mini codex app-server\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfg, []byte(`{"binary_path":"`+wrapper+`","model":"m"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EYRIE_CODEX_BINARY", "")
	if !agentBinaryExists(adapter.FrameworkCodex, cfg) {
		t.Fatal("binary_path in the instance config should count when the env var is unset")
	}
	// The env var wins, even when it names a missing file.
	t.Setenv("EYRIE_CODEX_BINARY", filepath.Join(dir, "missing"))
	if agentBinaryExists(adapter.FrameworkCodex, cfg) {
		t.Fatal("EYRIE_CODEX_BINARY must win over the instance config")
	}
	// A binary_path that does not exist does not count.
	t.Setenv("EYRIE_CODEX_BINARY", filepath.Join(dir, "missing"))
	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte(`{"binary_path":"`+filepath.Join(dir, "nope")+`"}`), 0o600)
	if agentBinaryExists(adapter.FrameworkCodex, bad) {
		t.Fatal("missing binary_path must not count")
	}
	// Other frameworks are unchanged.
	if !agentBinaryExists(adapter.FrameworkEmbedded, cfg) {
		t.Fatal("embedded always exists")
	}
}

func TestProbeAgentCodexAliveFromConfig(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "codex-mini")
	os.WriteFile(wrapper, []byte("#!/bin/sh\n"), 0o755)
	cfg := filepath.Join(dir, "config.json")
	os.WriteFile(cfg, []byte(`{"binary_path":"`+wrapper+`"}`), 0o600)
	t.Setenv("EYRIE_CODEX_BINARY", "")
	if !probeAgent(t.Context(), adapter.DiscoveredAgent{Name: "coordinator", Framework: adapter.FrameworkCodex, ConfigPath: cfg}, "coordinator") {
		t.Fatal("codex agent with an existing binary_path should be alive")
	}
}
