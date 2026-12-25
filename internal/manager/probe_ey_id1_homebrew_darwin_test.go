package manager

import (
	"context"
	"encoding/binary"
	"testing"
)

// ZeroClaw >= 0.8.0 on macOS (schema.rs resolve_runtime_config_dirs ->
// try_resolve_macos_homebrew_config_dir) resolves a plain `zeroclaw daemon`
// with no --config-dir and no ZEROCLAW_* env to <brew prefix>/var/zeroclaw
// when the executable lives in a Homebrew Cellar, NOT $HOME/.zeroclaw.
// KERN_PROCARGS2 carries that executable path, but the matcher discards it
// and falls back to HOME, so default-instance Stop/Restart SIGTERMs the
// Homebrew install's daemon.
func TestProbeLegacyZeroClawHomebrewDaemonNotClaimedByDefault(t *testing.T) {
	for _, exe := range []string{
		"/opt/homebrew/Cellar/zeroclaw/0.8.4/bin/zeroclaw",
		"/usr/local/Cellar/zeroclaw/0.8.4/bin/zeroclaw",
	} {
		data := binary.NativeEndian.AppendUint32(nil, 2)
		data = append(data, exe+"\x00\x00zeroclaw\x00daemon\x00HOME=/tmp/default-home\x00"...)
		info, err := legacyDarwinIdentity(data)
		if err != nil {
			t.Fatal(err)
		}
		defaultPath := "/tmp/default-home/.config/zeroclaw/config.toml"
		owner := legacyZeroClawOwnership(defaultPath, true)
		if matched, err := owner.matchesProcess(info); matched && err == nil {
			t.Errorf("%s: Homebrew daemon (config <prefix>/var/zeroclaw) claimed by default instance %s", exe, owner.configDir)
		}

		killed, running := false, true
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
			t.Errorf("%s: default-instance Stop signalled the Homebrew install's daemon", exe)
		}
	}
}
