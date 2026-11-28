package manager

import (
	"context"
	"path/filepath"
	"testing"
)

// Probe EY-NAME: global value-taking options may precede the subcommand.
// A plain daemon belongs to HOME/.zeroclaw, so the fixture must use that
// same config directory instead of claiming an unrelated default path.
func TestProbeLegacyZeroClawGlobalValueFlagBeforeDaemon(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	configDir := filepath.Join(home, ".zeroclaw")
	owner := legacyZeroClawOwnership(filepath.Join(configDir, "config.toml"), true)
	for _, argv := range [][]string{
		{"zeroclaw", "--log-level", "debug", "daemon"},
		{"zeroclaw", "--log-level", "debug", "--config-dir", configDir, "daemon"},
		{"zeroclaw", "--log-level=debug", "daemon"},
	} {
		if !owner.matches(argv) {
			t.Errorf("legacy daemon missed: %q", argv)
		}
	}
}

// Consequence: an unhealthy (alive=false) default daemon started with a
// global value flag is invisible to ownership, so Start launches a duplicate.
func TestProbeLegacyZeroClawStartDuplicatesUnhealthyDaemon(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, ".zeroclaw", "config.toml")
	running := []string{"/usr/local/bin/zeroclaw", "--log-level", "debug", "daemon"}
	started := false
	c := legacyZeroClawControl{
		installed:   func() bool { return false },
		exists:      func(o legacyZeroClawOwner) (bool, error) { return o.matches(running), nil },
		stopService: func() error { return nil },
		kill:        func(legacyZeroClawOwner) error { return nil },
		start:       func(bool) error { started = true; return nil },
	}
	err := controlDiscoveredZeroClaw(context.Background(), path, true, false, ActionStart, c)
	if err == nil || started {
		t.Fatalf("started duplicate daemon beside %q (err=%v)", running, err)
	}
}
