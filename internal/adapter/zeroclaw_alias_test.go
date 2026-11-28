package adapter

import (
	"os"
	"path/filepath"
	"testing"
)

func TestZeroClawAgentAliasMatchesDiscoveryAndTransport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[acp]\ndefault_agent = \" fable \"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	z := &ZeroClawAdapter{configPath: path}
	for _, tc := range []struct{ override, want string }{{"", "fable"}, {" custom ", "custom"}} {
		t.Setenv("EYRIE_ZEROCLAW_AGENT", tc.override)
		if got := ZeroClawAgentAlias(path); got != tc.want || z.agentAlias() != got {
			t.Fatalf("discovery alias %q, transport alias %q, want %q", got, z.agentAlias(), tc.want)
		}
	}
	t.Setenv("EYRIE_ZEROCLAW_AGENT", "")
	for _, path := range []string{"", filepath.Join(t.TempDir(), "missing.toml")} {
		if got := ZeroClawAgentAlias(path); got != "" {
			t.Fatalf("unconfigured alias %q", got)
		}
	}
}
