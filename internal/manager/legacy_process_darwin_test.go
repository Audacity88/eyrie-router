package manager

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLegacyDarwinArgv(t *testing.T) {
	data := make([]byte, 4)
	binary.NativeEndian.PutUint32(data, 4)
	data = append(data, []byte("/usr/bin/zeroclaw\x00\x00zeroclaw\x00daemon\x00--config-dir\x00/tmp/config with spaces/\x00UNUSED=fixture\x00")...)
	argv, err := legacyDarwinArgv(data)
	want := []string{"zeroclaw", "daemon", "--config-dir", "/tmp/config with spaces/"}
	if err != nil || !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv=%v, err=%v", argv, err)
	}
	for _, invalid := range [][]byte{nil, {0, 0, 0, 0}, data[:20]} {
		if _, err := legacyDarwinArgv(invalid); err == nil {
			t.Fatal("invalid argv reported success")
		}
	}
}

func TestLegacyDarwinDefaultConfigDir(t *testing.T) {
	prefix, home := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(prefix, "Cellar"), 0700); err != nil {
		t.Fatal(err)
	}
	plain := t.TempDir()
	if err := os.WriteFile(filepath.Join(plain, "Cellar"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	unreadable := t.TempDir()
	// A symlink loop gives a deterministic metadata error without depending
	// on the test user's permissions or touching an installed Homebrew tree.
	if err := os.Symlink("Cellar", filepath.Join(unreadable, "Cellar")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, exe, home, want string
		ambiguous             bool
	}{
		{"cellar", filepath.Join(prefix, "Cellar/zeroclaw/0.8.4/bin/zeroclaw"), home, filepath.Join(prefix, "var/zeroclaw"), false},
		{"cellar without home", filepath.Join(prefix, "Cellar/zeroclaw/0.8.4/bin/zeroclaw"), "", filepath.Join(prefix, "var/zeroclaw"), false},
		{"prefix bin", filepath.Join(prefix, "bin/zeroclaw"), home, filepath.Join(prefix, "var/zeroclaw"), false},
		{"opt bin", filepath.Join(prefix, "opt/zeroclaw/bin/zeroclaw"), home, filepath.Join(prefix, "var/zeroclaw"), false},
		{"non-directory marker", filepath.Join(plain, "bin/zeroclaw"), home, filepath.Join(home, ".zeroclaw"), false},
		{"no marker", filepath.Join(home, "bin/zeroclaw"), home, filepath.Join(home, ".zeroclaw"), false},
		{"opt without marker", filepath.Join(home, "opt/zeroclaw/bin/zeroclaw"), home, filepath.Join(home, ".zeroclaw"), false},
		{"other formula", filepath.Join(prefix, "Cellar/other/0.8.4/bin/zeroclaw"), home, filepath.Join(home, ".zeroclaw"), false},
		{"marker error", filepath.Join(unreadable, "bin/zeroclaw"), home, "", true},
		{"opt marker error", filepath.Join(unreadable, "opt/zeroclaw/bin/zeroclaw"), home, "", true},
		{"missing executable", "", home, "", true},
		{"relative executable", "zeroclaw", home, "", true},
		{"wrong executable", filepath.Join(prefix, "bin/other"), home, "", true},
		{"missing home", filepath.Join(home, "bin/zeroclaw"), "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := legacyZeroClawProcessInfo{exe: tc.exe, home: tc.home, argv: []string{"zeroclaw", "daemon"}}
			got, err := info.defaultConfigDir()
			if got != tc.want || (err != nil) != tc.ambiguous {
				t.Fatalf("config=%q, err=%v", got, err)
			}
			if tc.ambiguous {
				for _, action := range []LifecycleAction{ActionStart, ActionStop, ActionRestart} {
					c := legacyZeroClawControl{
						exists:    func(owner legacyZeroClawOwner) (bool, error) { return owner.matchesProcess(info) },
						installed: func() bool { t.Fatal("ambiguous ownership reached service control"); return false },
						kill:      func(legacyZeroClawOwner) error { t.Fatal("ambiguous ownership reached signal"); return nil },
						start:     func(bool) error { t.Fatal("ambiguous ownership reached launch"); return nil },
					}
					if err := controlDiscoveredZeroClaw(context.Background(), filepath.Join(home, ".config/zeroclaw/config.toml"), true, false, action, c); err == nil {
						t.Fatalf("%s accepted ambiguous ownership", action)
					}
				}
				return
			}
			owner := legacyZeroClawOwnership(filepath.Join(tc.want, "config.toml"), false)
			if matched, err := owner.matchesProcess(info); !matched || err != nil {
				t.Fatalf("resolved config lost its owner: matched=%v, err=%v", matched, err)
			}
		})
	}
}

func TestLegacyDarwinHomebrewLifecycleAndPrecedence(t *testing.T) {
	prefix, home := t.TempDir(), t.TempDir()
	brewDir := filepath.Join(prefix, "var/zeroclaw")
	for _, tc := range []struct {
		name, selectors, want string
		argv                  []string
		ambiguous             bool
	}{
		{"plain", "", brewDir, []string{"zeroclaw", "daemon"}, false},
		{"misleading argv executable", "", brewDir, []string{"/usr/bin/zeroclaw", "daemon"}, false},
		{"empty config env", "ZEROCLAW_CONFIG_DIR=\x00", brewDir, []string{"zeroclaw", "daemon"}, false},
		{"env config", "ZEROCLAW_CONFIG_DIR=" + home + "/.zeroclaw\x00", filepath.Join(home, ".zeroclaw"), []string{"zeroclaw", "daemon"}, false},
		{"cli overrides env", "ZEROCLAW_CONFIG_DIR=" + home + "/.zeroclaw\x00ZEROCLAW_DATA_DIR=relative\x00", brewDir, []string{"zeroclaw", "--log-level", "info", "daemon", "--ephemeral", "--config-dir=" + brewDir + "/"}, false},
		{"data remains ambiguous", "ZEROCLAW_DATA_DIR=relative\x00", "", []string{"zeroclaw", "daemon"}, true},
		{"workspace remains ambiguous", "ZEROCLAW_WORKSPACE=relative\x00", "", []string{"zeroclaw", "daemon"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := binary.NativeEndian.AppendUint32(nil, uint32(len(tc.argv)))
			exe := filepath.Join(prefix, "Cellar/zeroclaw/0.8.4/bin/zeroclaw")
			data = append(data, exe+"\x00\x00"...)
			for _, arg := range tc.argv {
				data = append(data, arg+"\x00"...)
			}
			data = append(data, "HOME="+home+"\x00"+tc.selectors...)
			info, err := legacyDarwinIdentity(data)
			if err != nil || info.exe != exe {
				t.Fatalf("executable=%q, err=%v", info.exe, err)
			}
			if tc.ambiguous {
				if matched, err := legacyZeroClawOwnership(filepath.Join(brewDir, "config.toml"), false).matchesProcess(info); matched || err == nil {
					t.Fatal("Homebrew fallback ignored ambiguous environment")
				}
				return
			}
			for _, action := range []LifecycleAction{ActionStart, ActionStop, ActionRestart} {
				running, started, killed := true, false, false
				c := legacyZeroClawControl{
					installed: func() bool { return false },
					exists: func(owner legacyZeroClawOwner) (bool, error) {
						if !running {
							return false, nil
						}
						return controlLegacyZeroClawPIDs([]int{42}, owner, func(int) (legacyZeroClawProcessInfo, error) { return info, nil }, func(int) error { return nil })
					},
					kill: func(owner legacyZeroClawOwner) error {
						matched, err := owner.matchesProcess(info)
						if !matched || err != nil {
							t.Fatal("signal reached wrong instance")
						}
						running, killed = false, true
						return nil
					},
					start: func(bool) error {
						if running {
							t.Fatal("duplicate daemon launched")
						}
						started = true
						return nil
					},
				}
				path := filepath.Join(tc.want, "config.toml")
				wrong := legacyZeroClawOwnership(filepath.Join(home, "other/config.toml"), false)
				if matched, err := wrong.matchesProcess(info); matched || err != nil {
					t.Fatalf("wrong instance: matched=%v, err=%v", matched, err)
				}
				err := controlDiscoveredZeroClaw(context.Background(), path, false, false, action, c)
				if (err != nil) != (action == ActionStart) || killed != (action != ActionStart) || started != (action == ActionRestart) {
					t.Fatalf("%s: killed=%v, started=%v, err=%v", action, killed, started, err)
				}
				if action != ActionStart {
					running, started = true, false
					c.kill = func(legacyZeroClawOwner) error { return nil }
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					if err := controlDiscoveredZeroClaw(ctx, path, false, false, action, c); err == nil || started {
						t.Fatal("unexited Homebrew daemon reported success or launched a duplicate")
					}
				}
			}
		})
	}
}

func TestLegacyDarwinEnvironmentOwnership(t *testing.T) {
	for _, selector := range []string{"ZEROCLAW_CONFIG_DIR=/tmp/other", "ZEROCLAW_DATA_DIR=/tmp/other", "ZEROCLAW_WORKSPACE=/tmp/other"} {
		data := binary.NativeEndian.AppendUint32(nil, 2)
		data = append(data, "/usr/bin/zeroclaw\x00\x00zeroclaw\x00daemon\x00"...)
		data = append(data, selector+"\x00HOME=/tmp/default-home\x00"...)
		info, err := legacyDarwinIdentity(data)
		if err != nil {
			t.Fatal(err)
		}
		owner := legacyZeroClawOwnership("/tmp/default-home/.config/zeroclaw/config.toml", true)
		found, err := controlLegacyZeroClawPIDs([]int{42}, owner, func(int) (legacyZeroClawProcessInfo, error) { return info, nil }, func(int) error {
			t.Fatal("default instance signaled an environment-selected daemon")
			return nil
		})
		if err == nil && found {
			t.Fatalf("default instance claimed %s", selector)
		}
		if selector == "ZEROCLAW_CONFIG_DIR=/tmp/other" {
			other := legacyZeroClawOwnership("/tmp/other/config.toml", false)
			found, err := controlLegacyZeroClawPIDs([]int{42}, other, func(int) (legacyZeroClawProcessInfo, error) { return info, nil }, func(int) error { return nil })
			if err != nil || !found {
				t.Fatal("environment-selected config lost its actual owner")
			}
		} else if err == nil {
			t.Fatal("unresolved workspace ownership reported process absence")
		}
	}
}

func TestLegacyDarwinDuplicateEnvSelectorFirstWins(t *testing.T) {
	data := binary.NativeEndian.AppendUint32(nil, 2)
	data = append(data, "/usr/bin/zeroclaw\x00\x00zeroclaw\x00daemon\x00"...)
	data = append(data, "HOME=/tmp/first-home\x00HOME=/tmp/last-home\x00ZEROCLAW_CONFIG_DIR=~/.zeroclaw\x00ZEROCLAW_CONFIG_DIR=/tmp/last-config\x00"...)
	info, err := legacyDarwinIdentity(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/tmp/first-home/.config/zeroclaw/config.toml", true},
		{"/tmp/last-home/.config/zeroclaw/config.toml", false},
		{"/tmp/last-config/config.toml", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			controlled := false
			found, err := controlLegacyZeroClawPIDs([]int{42}, legacyZeroClawOwnership(tc.path, false), func(int) (legacyZeroClawProcessInfo, error) {
				return info, nil
			}, func(int) error { controlled = true; return nil })
			if err != nil || found != tc.want || controlled != tc.want {
				t.Fatalf("found=%v, controlled=%v, err=%v", found, controlled, err)
			}
		})
	}
}
