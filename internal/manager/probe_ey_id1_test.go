package manager

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// ZeroClaw's resolve_runtime_config_dirs honours ZEROCLAW_DATA_DIR (the
// non-deprecated replacement for ZEROCLAW_WORKSPACE) before falling back to
// $HOME/.zeroclaw. A daemon started with ZEROCLAW_DATA_DIR pointing at another
// install does NOT own ~/.zeroclaw, yet the matcher ignores the variable and
// attributes it to the default instance, so default Stop/Restart SIGTERMs a
// foreign daemon.
func TestProbeLegacyZeroClawDataDirNotClaimedByDefault(t *testing.T) {
	home := t.TempDir()
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "config.toml"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".zeroclaw"), 0o700); err != nil {
		t.Fatal(err)
	}
	defaultPath := filepath.Join(home, ".zeroclaw", "config.toml")
	owner := legacyZeroClawOwnership(defaultPath, true)

	info := legacyZeroClawProcessInfo{argv: []string{"zeroclaw", "daemon"}}
	info.readSelectors([]byte("HOME=" + home + "\x00ZEROCLAW_DATA_DIR=" + other + "\x00"))
	matched, err := owner.matchesProcess(info)
	if matched && err == nil {
		t.Fatalf("daemon with ZEROCLAW_DATA_DIR=%s claimed by default instance %s", other, owner.configDir)
	}

	killed := false
	running := true
	c := legacyZeroClawControl{
		installed: func() bool { return false },
		exists: func(o legacyZeroClawOwner) (bool, error) {
			if !running {
				return false, nil
			}
			return controlLegacyZeroClawPIDs([]int{42}, o, func(int) (legacyZeroClawProcessInfo, error) { return info, nil }, func(int) error { return nil })
		},
		kill:  func(legacyZeroClawOwner) error { killed, running = true, false; return nil },
		start: func(bool) error { return nil },
	}
	_ = controlDiscoveredZeroClaw(context.Background(), defaultPath, true, false, ActionStop, c)
	if killed {
		t.Fatal("default-instance Stop signalled a daemon that resolves its config from ZEROCLAW_DATA_DIR")
	}
}
