package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

// Argument fixtures use a non-Homebrew executable. Runtime ownership also
// includes the kernel executable path and the process environment.
func (owner legacyZeroClawOwner) matches(argv []string) bool {
	home, _ := os.UserHomeDir()
	matched, _ := owner.matchesProcess(legacyZeroClawProcessInfo{exe: "/usr/bin/zeroclaw", argv: argv, home: home})
	return matched
}

func TestLegacyZeroClawOwnershipArguments(t *testing.T) {
	t.Setenv("HOME", "/tmp")
	owner := legacyZeroClawOwnership("/tmp/.config/zeroclaw/config.toml", true)
	for _, command := range []string{"zeroclaw daemon", "/usr/bin/zeroclaw daemon", "/usr/bin/zeroclaw daemon --config-dir /tmp/.zeroclaw", "/usr/bin/zeroclaw --config-dir /tmp/.zeroclaw daemon"} {
		if !owner.matches(strings.Fields(command)) {
			t.Fatalf("legacy daemon missed: %s", command)
		}
	}
	for _, command := range []string{"zeroclaw daemon --config-dir /tmp/other", "zeroclaw --config-dir /tmp/other daemon", "zeroclaw daemon --config-dir /tmp/.zeroclaw-other", "zeroclaw --config-dir /tmp/.zeroclaw-other daemon", "sh -c zeroclaw daemon", "zeroclaw daemon --config /tmp/other", "zeroclaw daemon --ephemeral --config-dir /tmp/other", "zeroclaw daemon --config-dir=/tmp/.zeroclaw-other/", "zeroclaw --config-dir=/tmp/other daemon", "/usr/bin/not-zeroclaw daemon --config-dir /tmp/.zeroclaw", "/usr/bin/zeroclaw-helper daemon --config-dir /tmp/.zeroclaw", "zeroclaw agent daemon --config-dir /tmp/.zeroclaw", "zeroclaw daemon --config-dir /tmp/.zeroclaw --config-dir /tmp/other", "zeroclaw --log-level daemon --config-dir /tmp/.zeroclaw", "zeroclaw --log-level=info agent --config-dir /tmp/.zeroclaw"} {
		if owner.matches(strings.Fields(command)) {
			t.Fatalf("unowned command matched: %s", command)
		}
	}
	if legacyZeroClawOwnership("/tmp/custom/config.toml", false).matches([]string{"zeroclaw", "daemon"}) {
		t.Fatal("plain daemon attributed to a custom config")
	}
}

func TestLegacyZeroClawCanonicalOwnership(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config with spaces")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(filepath.Dir(dir), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	owner := legacyZeroClawOwnership(filepath.Join(alias, "config.toml"), false)
	for _, path := range []string{dir, dir + "/", dir + "/../config with spaces", alias} {
		if !owner.matches([]string{"/usr/bin/zeroclaw", "daemon", "--ephemeral", "--config-dir=" + path}) {
			t.Fatalf("canonical config alias missed: %s", path)
		}
	}
}

func TestProbeEYID1TrailingEscapeDaemon(t *testing.T) {
	path := "/tmp/custom/config.toml"
	owner := legacyZeroClawOwnership(path, false)
	wrongOwner := legacyZeroClawOwnership("/tmp/custom-other/config.toml", false)
	for _, argv := range [][]string{
		{"zeroclaw", "--config-dir", "/tmp/custom", "daemon", "--"},
		{"zeroclaw", "daemon", "--config-dir", "/tmp/custom/", "--"},
		{"zeroclaw", "--config-dir=/tmp/custom", "daemon", "--"},
		{"zeroclaw", "--log-level", "info", "daemon", "--ephemeral", "--config-dir=/tmp/custom", "--"},
		{"zeroclaw", "daemon", "--"},
	} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			info := legacyZeroClawProcessInfo{argv: argv, configDir: "/tmp/custom"}
			if matched, err := owner.matchesProcess(info); !matched || err != nil {
				t.Errorf("trailing escape missed owned daemon: matched=%v, err=%v", matched, err)
			}
			if matched, err := wrongOwner.matchesProcess(info); matched || err != nil {
				t.Fatalf("trailing escape matched wrong instance: matched=%v, err=%v", matched, err)
			}
			for _, service := range []bool{false, true} {
				for _, action := range []LifecycleAction{ActionStart, ActionStop, ActionRestart} {
					running, killed, started, stoppedService := true, false, false, false
					c := legacyZeroClawControl{
						installed: func() bool { return service },
						exists: func(o legacyZeroClawOwner) (bool, error) {
							if !running {
								return false, nil
							}
							return o.matchesProcess(info)
						},
						stopService: func() error { stoppedService = true; return nil },
						kill:        func(legacyZeroClawOwner) error { running, killed = false, true; return nil },
						start: func(bool) error {
							started = true
							if running {
								t.Error("started a duplicate daemon")
							}
							return nil
						},
					}
					err := controlDiscoveredZeroClaw(context.Background(), path, service, false, action, c)
					if (err != nil) != (action == ActionStart) || killed != (action != ActionStart) || started != (action == ActionRestart) || stoppedService != (service && action != ActionStart) {
						t.Errorf("%s/service=%v: killed=%v, started=%v, stoppedService=%v, err=%v", action, service, killed, started, stoppedService, err)
					}
					if action != ActionStart {
						// Successful signalling still requires confirmed process exit.
						c.kill = func(legacyZeroClawOwner) error { return nil }
						ctx, cancel := context.WithCancel(context.Background())
						cancel()
						running, started = true, false
						if err := controlDiscoveredZeroClaw(ctx, path, service, false, action, c); err == nil || started {
							t.Errorf("%s accepted an unexited daemon: started=%v, err=%v", action, started, err)
						}
					}
				}
			}
		})
	}
	// The escape terminates option parsing. Remaining words cannot supply a
	// daemon subcommand or a config selector and are rejected by the daemon CLI.
	for _, argv := range [][]string{
		{"zeroclaw", "--config-dir", "/tmp/custom", "--", "daemon"},
		{"zeroclaw", "--config-dir", "/tmp/custom", "daemon", "--", "extra"},
		{"zeroclaw", "daemon", "--", "--config-dir", "/tmp/custom"},
		{"zeroclaw", "daemon", "--", "--config-dir=/tmp/custom"},
		{"zeroclaw", "daemon", "--", "--"},
		{"zeroclaw", "--config-dir", "/tmp/custom", "--"},
	} {
		if matched, err := owner.matchesProcess(legacyZeroClawProcessInfo{argv: argv, configDir: "/tmp/custom"}); matched || err != nil {
			t.Errorf("invalid escape invocation %q: matched=%v, err=%v", argv, matched, err)
		}
	}
}

// ZeroClaw trims config selectors before resolving them. An unhealthy daemon
// using a padded selector still owns that config and must prevent another Start.
func TestProbeLegacyZeroClawWhitespace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config with spaces")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.toml")
	owner := legacyZeroClawOwnership(path, false)
	wrongOwner := legacyZeroClawOwnership(filepath.Join(dir+"-other", "config.toml"), false)
	for _, selector := range []string{dir + " ", dir + "\n", " \t" + dir + "/\r\n", "\u2003" + dir + "\u2003"} {
		for _, source := range []string{"suffix", "prefix", "equals suffix", "equals prefix", "env", "tilde env"} {
			t.Run(source+"/"+selector, func(t *testing.T) {
				info := legacyZeroClawProcessInfo{argv: []string{"zeroclaw", "daemon"}}
				switch source {
				case "suffix":
					info.argv = []string{"zeroclaw", "daemon", "--ephemeral", "--config-dir", selector}
				case "prefix":
					info.argv = []string{"zeroclaw", "--log-level", "info", "--config-dir", selector, "daemon"}
				case "equals suffix":
					info.argv = append(info.argv, "--config-dir="+selector)
				case "equals prefix":
					info.argv = []string{"zeroclaw", "--config-dir=" + selector, "daemon"}
				case "env":
					info.readSelectors([]byte("ZEROCLAW_CONFIG_DIR=" + selector + "\x00"))
				case "tilde env":
					info.readSelectors([]byte("HOME=" + filepath.Dir(dir) + "\x00ZEROCLAW_CONFIG_DIR=" + strings.Replace(selector, filepath.Dir(dir), "~", 1) + "\x00"))
				}
				if matched, err := owner.matchesProcess(info); !matched || err != nil {
					t.Errorf("owned padded selector missed: matched=%v, err=%v", matched, err)
				}
				if matched, err := wrongOwner.matchesProcess(info); matched || err != nil {
					t.Fatalf("wrong instance: matched=%v, err=%v", matched, err)
				}
				for _, action := range []LifecycleAction{ActionStart, ActionStop, ActionRestart} {
					running, killed, started := true, false, false
					c := legacyZeroClawControl{
						installed: func() bool { return false },
						exists: func(o legacyZeroClawOwner) (bool, error) {
							if !running {
								return false, nil
							}
							return o.matchesProcess(info)
						},
						kill: func(legacyZeroClawOwner) error { running, killed = false, true; return nil },
						start: func(bool) error {
							started = true
							if running {
								t.Error("started a duplicate daemon")
							}
							return nil
						},
					}
					err := controlDiscoveredZeroClaw(context.Background(), path, false, false, action, c)
					if (err != nil) != (action == ActionStart) || killed != (action != ActionStart) || started != (action == ActionRestart) {
						t.Errorf("%s: killed=%v, started=%v, err=%v", action, killed, started, err)
					}
					if action != ActionStart {
						// A signal without exit must still block lifecycle completion.
						c.kill = func(legacyZeroClawOwner) error { return nil }
						running, started = true, false
						ctx, cancel := context.WithCancel(context.Background())
						cancel()
						if err := controlDiscoveredZeroClaw(ctx, path, false, false, action, c); err == nil || started {
							t.Errorf("%s accepted an unexited daemon: started=%v, err=%v", action, started, err)
						}
					}
				}
			})
		}
	}
}

// Rust env::var rejects non-UTF-8 selectors. Ignored selectors must still
// identify an unhealthy default daemon before Start, Stop or Restart.
func TestProbeLegacyZeroClawIgnoredSelectors(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".zeroclaw", "config.toml")
	owner := legacyZeroClawOwnership(path, true)
	wrongOwner := legacyZeroClawOwnership(filepath.Join(home, "other", "config.toml"), false)
	for _, selector := range []string{
		"ZEROCLAW_DATA_DIR= \t\r\n",
		"ZEROCLAW_DATA_DIR=\u2003\u00a0",
		"ZEROCLAW_CONFIG_DIR=/tmp/\xff",
		"ZEROCLAW_DATA_DIR=/tmp/\xff",
		"ZEROCLAW_WORKSPACE=/tmp/\xff",
		"ZEROCLAW_CONFIG_DIR=\xff\x00ZEROCLAW_CONFIG_DIR=/tmp/other",
		"ZEROCLAW_DATA_DIR= \t\x00ZEROCLAW_DATA_DIR=/tmp/other",
	} {
		t.Run(selector, func(t *testing.T) {
			info := legacyZeroClawProcessInfo{exe: "/usr/bin/zeroclaw", argv: []string{"zeroclaw", "daemon"}}
			info.readSelectors([]byte("HOME=" + home + "\x00" + selector + "\x00"))
			if matched, err := owner.matchesProcess(info); !matched || err != nil {
				t.Errorf("default daemon missed: matched=%v, err=%v", matched, err)
			}
			if matched, err := wrongOwner.matchesProcess(info); matched || err != nil {
				t.Errorf("wrong instance: matched=%v, err=%v", matched, err)
			}
			for _, action := range []LifecycleAction{ActionStart, ActionStop, ActionRestart} {
				running, killed, started := true, false, false
				c := legacyZeroClawControl{
					installed: func() bool { return false },
					exists: func(o legacyZeroClawOwner) (bool, error) {
						if !running {
							return false, nil
						}
						return o.matchesProcess(info)
					},
					kill: func(legacyZeroClawOwner) error { running, killed = false, true; return nil },
					start: func(bool) error {
						started = true
						if running {
							t.Error("started a duplicate default daemon")
						}
						return nil
					},
				}
				err := controlDiscoveredZeroClaw(context.Background(), path, true, false, action, c)
				if (err != nil) != (action == ActionStart) || killed != (action != ActionStart) || started != (action == ActionRestart) {
					t.Errorf("%s: killed=%v, started=%v, err=%v", action, killed, started, err)
				}
				if action != ActionStart {
					c.kill = func(legacyZeroClawOwner) error { return nil }
					running, started = true, false
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					if err := controlDiscoveredZeroClaw(ctx, path, true, false, action, c); err == nil || started {
						t.Errorf("%s accepted an unexited daemon: started=%v, err=%v", action, started, err)
					}
				}
			}
		})
	}
}

func TestLegacyZeroClawPIDOwnership(t *testing.T) {
	owner := legacyZeroClawOwnership("/tmp/custom/config.toml", false)
	fixtures := map[int][]string{
		1: {"/usr/bin/zeroclaw", "daemon", "--ephemeral", "--config-dir", "/tmp/custom/"},
		2: {"zeroclaw", "--config-dir=/tmp/custom", "daemon"},
		3: {"zeroclaw", "daemon", "--config-dir=/tmp/custom-other"},
		4: {"not-zeroclaw", "daemon", "--config-dir=/tmp/custom"},
	}
	var signaled []int
	inspect := func(pid int) (legacyZeroClawProcessInfo, error) {
		if pid == 5 {
			return legacyZeroClawProcessInfo{}, syscall.ESRCH
		}
		return legacyZeroClawProcessInfo{argv: fixtures[pid]}, nil
	}
	control := func(pid int) error { signaled = append(signaled, pid); return nil }
	found, err := controlLegacyZeroClawPIDs([]int{1, 2, 3, 4, 5}, owner, inspect, control)
	if err != nil || !found || !reflect.DeepEqual(signaled, []int{1, 2}) {
		t.Fatalf("found=%v, controlled PIDs=%v, err=%v", found, signaled, err)
	}
	// Failure to inspect an extant candidate cannot be reported as no daemon.
	_, err = controlLegacyZeroClawPIDs([]int{6}, owner, func(int) (legacyZeroClawProcessInfo, error) {
		return legacyZeroClawProcessInfo{}, os.ErrPermission
	}, control)
	if err == nil {
		t.Fatal("ownership inspection failure reported success")
	}
}

func TestLegacyZeroClawUnhealthyProcessBothArgumentOrders(t *testing.T) {
	for _, service := range []bool{false, true} {
		for _, command := range []string{"/usr/bin/zeroclaw daemon --config-dir /tmp/custom", "/usr/bin/zeroclaw --config-dir /tmp/custom daemon", "/usr/bin/zeroclaw daemon --ephemeral --config-dir /tmp/custom", "/usr/bin/zeroclaw daemon --config-dir=/tmp/custom", "/usr/bin/zeroclaw --config-dir=/tmp/custom daemon", "/usr/bin/zeroclaw daemon --config-dir /tmp/custom/", "zeroclaw --log-level info daemon --config-dir /tmp/custom", "zeroclaw --log-level=info --config-dir=/tmp/custom daemon"} {
			for _, action := range []LifecycleAction{ActionStop, ActionRestart} {
				t.Run(command+"/"+string(action)+fmt.Sprint(service), func(t *testing.T) {
					running, started, stoppedService := true, false, false
					c := legacyZeroClawControl{
						installed: func() bool { return service },
						exists: func(owner legacyZeroClawOwner) (bool, error) {
							return running && owner.matches(strings.Fields(command)), nil
						},
						stopService: func() error { stoppedService = true; return nil },
						kill: func(owner legacyZeroClawOwner) error {
							if !owner.matches(strings.Fields(command)) {
								t.Fatal("signal missed owned process")
							}
							running = false
							return nil
						},
						start: func(bool) error {
							if running {
								t.Fatal("duplicate daemon started")
							}
							started = true
							return nil
						},
					}
					if err := controlDiscoveredZeroClaw(context.Background(), "/tmp/custom/config.toml", service, false, action, c); err != nil {
						t.Fatal(err)
					}
					if running || started != (action == ActionRestart) || stoppedService != service {
						t.Fatal("unhealthy owned process was not stopped before lifecycle completion")
					}
					// A successful signal that leaves the same command running must
					// also block both default-service and custom daemon completion.
					c.kill = func(legacyZeroClawOwner) error { return nil }
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					running, started = true, false
					if err := controlDiscoveredZeroClaw(ctx, "/tmp/custom/config.toml", service, false, action, c); err == nil || started {
						t.Fatal("unexited owned process reported success or started a duplicate")
					}
				})
			}
		}
	}
}

func TestLegacyZeroClawControl(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		defaultConfig, service, found, alive bool
		action                               LifecycleAction
		want                                 []string
		blocked                              bool
	}{
		{"plain stop", true, false, true, true, ActionStop, []string{"kill"}, false},
		{"plain restart", true, false, true, true, ActionRestart, []string{"kill", "start daemon"}, false},
		{"service restart", true, true, true, true, ActionRestart, []string{"stop service", "kill", "start service"}, false},
		{"service without process match", true, true, false, true, ActionStop, []string{"stop service"}, false},
		{"custom unowned stop", false, false, false, true, ActionStop, nil, true},
		{"custom unowned restart", false, false, false, true, ActionRestart, nil, true},
		{"custom owned restart", false, false, true, true, ActionRestart, []string{"kill", "start daemon"}, false},
		{"already running start", true, false, true, true, ActionStart, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			found := tc.found
			c := legacyZeroClawControl{
				installed:   func() bool { return tc.service },
				exists:      func(legacyZeroClawOwner) (bool, error) { return found, nil },
				stopService: func() error { calls = append(calls, "stop service"); return nil },
				kill:        func(legacyZeroClawOwner) error { calls = append(calls, "kill"); found = false; return nil },
				start: func(service bool) error {
					kind := "daemon"
					if service {
						kind = "service"
					}
					calls = append(calls, "start "+kind)
					return nil
				},
			}
			err := controlDiscoveredZeroClaw(context.Background(), "/tmp/default/config.toml", tc.defaultConfig, tc.alive, tc.action, c)
			if (err != nil) != tc.blocked || !reflect.DeepEqual(calls, tc.want) {
				t.Fatalf("calls %v, err %v", calls, err)
			}
		})
	}
}

func TestLegacyZeroClawRestartRefusesFailedStop(t *testing.T) {
	started := false
	c := legacyZeroClawControl{
		installed:   func() bool { return true },
		exists:      func(legacyZeroClawOwner) (bool, error) { return true, nil },
		stopService: func() error { return errors.New("cannot stop service") },
		start:       func(bool) error { started = true; return nil },
	}
	if err := controlDiscoveredZeroClaw(context.Background(), "/tmp/default/config.toml", true, true, ActionRestart, c); err == nil || started {
		t.Fatal("failed stop started a duplicate")
	}
	// A successful signal is not evidence that the daemon has exited.
	c.installed = func() bool { return false }
	c.kill = func(legacyZeroClawOwner) error { return nil }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := controlDiscoveredZeroClaw(ctx, "/tmp/default/config.toml", true, true, ActionRestart, c); err == nil || started {
		t.Fatal("process still running after stop started a duplicate")
	}
}

func TestLegacyZeroClawTildeConfigOwnership(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	owner := legacyZeroClawOwnership(filepath.Join(home, ".zeroclaw", "config.toml"), true)
	for _, argv := range [][]string{
		{"zeroclaw", "daemon", "--config-dir=~/.zeroclaw"},
		{"zeroclaw", "--config-dir", "~/.zeroclaw/", "daemon"},
	} {
		if !owner.matches(argv) {
			t.Fatalf("tilde config missed: %q", argv)
		}
	}
	if owner.matches([]string{"zeroclaw", "daemon", "--config-dir=~/other"}) {
		t.Fatal("tilde config claimed by wrong instance")
	}
}

func TestLegacyZeroClawProcessSelectors(t *testing.T) {
	owner := legacyZeroClawOwnership("/tmp/daemon-home/.config/zeroclaw/config.toml", true)
	for _, tc := range []struct {
		name, env string
		argv      []string
		matched   bool
		ambiguous bool
	}{
		{"process home", "HOME=/tmp/daemon-home", nil, true, false},
		{"global split flag", "HOME=/tmp/daemon-home", []string{"zeroclaw", "--log-level", "debug", "daemon"}, true, false},
		{"global equals flag", "HOME=/tmp/daemon-home", []string{"zeroclaw", "--log-level=debug", "daemon"}, true, false},
		{"global flags and explicit config", "HOME=/tmp/foreign-home", []string{"zeroclaw", "-v", "--log-level", "debug", "--config-dir=/tmp/daemon-home/.zeroclaw", "daemon"}, true, false},
		{"global flags with foreign home", "HOME=/tmp/foreign-home", []string{"zeroclaw", "--log-level=debug", "daemon"}, false, false},
		{"foreign home", "HOME=/tmp/foreign-home", nil, false, false},
		{"missing home", "", nil, false, true},
		{"env config", "ZEROCLAW_CONFIG_DIR=/tmp/daemon-home/.zeroclaw/", nil, true, false},
		{"blank env config falls back", "HOME=/tmp/daemon-home\x00ZEROCLAW_CONFIG_DIR= \t\n", nil, true, false},
		{"blank env config preserves data guard", "HOME=/tmp/daemon-home\x00ZEROCLAW_CONFIG_DIR= \t\n\x00ZEROCLAW_DATA_DIR=/tmp/other", nil, false, true},
		{"blank env config preserves workspace guard", "HOME=/tmp/daemon-home\x00ZEROCLAW_CONFIG_DIR= \t\n\x00ZEROCLAW_WORKSPACE=/tmp/other", nil, false, true},
		{"foreign env config", "ZEROCLAW_CONFIG_DIR=/tmp/other", nil, false, false},
		{"tilde env config", "HOME=/tmp/daemon-home\x00ZEROCLAW_CONFIG_DIR=~/.zeroclaw", nil, true, false},
		{"tilde argv uses process home", "HOME=/tmp/daemon-home", []string{"zeroclaw", "daemon", "--config-dir=~/.zeroclaw/"}, true, false},
		{"tilde argv foreign home", "HOME=/tmp/foreign-home", []string{"zeroclaw", "daemon", "--config-dir=~/.zeroclaw"}, false, false},
		{"workspace only", "HOME=/tmp/daemon-home\x00ZEROCLAW_WORKSPACE=/tmp/other", nil, false, true},
		{"data directory only", "HOME=/tmp/daemon-home\x00ZEROCLAW_DATA_DIR=/tmp/other", nil, false, true},
		{"data directory without home", "ZEROCLAW_DATA_DIR=/tmp/other", nil, false, true},
		{"data directory at default", "HOME=/tmp/daemon-home\x00ZEROCLAW_DATA_DIR=/tmp/daemon-home/.zeroclaw", nil, false, true},
		{"relative data directory", "HOME=/tmp/daemon-home\x00ZEROCLAW_DATA_DIR=relative", nil, false, true},
		{"tilde data directory", "HOME=/tmp/daemon-home\x00ZEROCLAW_DATA_DIR=~/other", nil, false, true},
		{"empty data directory", "HOME=/tmp/daemon-home\x00ZEROCLAW_DATA_DIR=", nil, true, false},
		{"blank data falls back", "HOME=/tmp/daemon-home\x00ZEROCLAW_DATA_DIR= \t\n", nil, true, false},
		{"blank data preserves workspace guard", "HOME=/tmp/daemon-home\x00ZEROCLAW_DATA_DIR= \t\n\x00ZEROCLAW_WORKSPACE=/tmp/other", nil, false, true},
		{"blank workspace is not ignored", "HOME=/tmp/daemon-home\x00ZEROCLAW_WORKSPACE= \t\n", nil, false, true},
		{"non UTF-8 config falls back", "HOME=/tmp/daemon-home\x00ZEROCLAW_CONFIG_DIR=/tmp/\xff", nil, true, false},
		{"non UTF-8 config preserves data guard", "HOME=/tmp/daemon-home\x00ZEROCLAW_CONFIG_DIR=\xff\x00ZEROCLAW_DATA_DIR=/tmp/other", nil, false, true},
		{"non UTF-8 config preserves workspace guard", "HOME=/tmp/daemon-home\x00ZEROCLAW_CONFIG_DIR=\xff\x00ZEROCLAW_WORKSPACE=/tmp/other", nil, false, true},
		{"non UTF-8 data falls back", "HOME=/tmp/daemon-home\x00ZEROCLAW_DATA_DIR=/tmp/\xff", nil, true, false},
		{"non UTF-8 data preserves workspace guard", "HOME=/tmp/daemon-home\x00ZEROCLAW_DATA_DIR=\xff\x00ZEROCLAW_WORKSPACE=/tmp/other", nil, false, true},
		{"non UTF-8 workspace falls back", "HOME=/tmp/daemon-home\x00ZEROCLAW_WORKSPACE=/tmp/\xff", nil, true, false},
		{"non UTF-8 config first wins", "HOME=/tmp/daemon-home\x00ZEROCLAW_CONFIG_DIR=\xff\x00ZEROCLAW_CONFIG_DIR=/tmp/other", nil, true, false},
		{"non UTF-8 data first wins", "HOME=/tmp/daemon-home\x00ZEROCLAW_DATA_DIR=\xff\x00ZEROCLAW_DATA_DIR=/tmp/other", nil, true, false},
		{"non UTF-8 workspace first wins", "HOME=/tmp/daemon-home\x00ZEROCLAW_WORKSPACE=\xff\x00ZEROCLAW_WORKSPACE=/tmp/other", nil, true, false},
		{"relative env config", "HOME=/tmp/daemon-home\x00ZEROCLAW_CONFIG_DIR=relative", nil, false, true},
		{"relative argv config", "HOME=/tmp/daemon-home", []string{"zeroclaw", "daemon", "--config-dir=relative"}, false, true},
		{"padded relative env config", "HOME=/tmp/daemon-home\x00ZEROCLAW_CONFIG_DIR= relative \n", nil, false, true},
		{"padded relative argv config", "HOME=/tmp/daemon-home", []string{"zeroclaw", "daemon", "--config-dir= relative \n"}, false, true},
		{"blank argv does not guess ownership", "HOME=/tmp/daemon-home", []string{"zeroclaw", "daemon", "--config-dir= \t\n"}, false, true},
		{"argv overrides env", "ZEROCLAW_CONFIG_DIR=/tmp/other\x00ZEROCLAW_DATA_DIR=/tmp/other\x00ZEROCLAW_WORKSPACE=/tmp/other", []string{"zeroclaw", "--config-dir=/tmp/daemon-home/.zeroclaw", "daemon"}, true, false},
		{"padded argv overrides env", "ZEROCLAW_CONFIG_DIR=/tmp/other\x00ZEROCLAW_DATA_DIR=/tmp/other\x00ZEROCLAW_WORKSPACE=/tmp/other", []string{"zeroclaw", "--config-dir= /tmp/daemon-home/.zeroclaw \n", "daemon"}, true, false},
		{"foreign argv overrides data directory", "HOME=/tmp/daemon-home\x00ZEROCLAW_DATA_DIR=/tmp/daemon-home/.zeroclaw", []string{"zeroclaw", "daemon", "--config-dir", "/tmp/other"}, false, false},
		{"config overrides data directory", "ZEROCLAW_CONFIG_DIR=/tmp/daemon-home/.zeroclaw\x00ZEROCLAW_DATA_DIR=/tmp/other", nil, true, false},
		{"config overrides workspace", "ZEROCLAW_CONFIG_DIR=/tmp/daemon-home/.zeroclaw\x00ZEROCLAW_WORKSPACE=/tmp/other", nil, true, false},
		{"duplicate config first wins", "ZEROCLAW_CONFIG_DIR=/tmp/daemon-home/.zeroclaw\x00ZEROCLAW_CONFIG_DIR=/tmp/other", nil, true, false},
		{"duplicate foreign config first wins", "ZEROCLAW_CONFIG_DIR=/tmp/other\x00ZEROCLAW_CONFIG_DIR=/tmp/daemon-home/.zeroclaw", nil, false, false},
		{"duplicate empty config first wins", "HOME=/tmp/daemon-home\x00ZEROCLAW_CONFIG_DIR=\x00ZEROCLAW_CONFIG_DIR=/tmp/other", nil, true, false},
		{"duplicate blank config first wins", "HOME=/tmp/daemon-home\x00ZEROCLAW_CONFIG_DIR= \t\n\x00ZEROCLAW_CONFIG_DIR=/tmp/other", nil, true, false},
		{"duplicate home first wins", "HOME=/tmp/daemon-home\x00HOME=/tmp/foreign-home", nil, true, false},
		{"duplicate foreign home first wins", "HOME=/tmp/foreign-home\x00HOME=/tmp/daemon-home", nil, false, false},
		{"duplicate empty home first wins", "HOME=\x00HOME=/tmp/daemon-home", nil, false, true},
		{"duplicate data first wins", "HOME=/tmp/daemon-home\x00ZEROCLAW_DATA_DIR=/tmp/other\x00ZEROCLAW_DATA_DIR=", nil, false, true},
		{"duplicate empty data first wins", "HOME=/tmp/daemon-home\x00ZEROCLAW_DATA_DIR=\x00ZEROCLAW_DATA_DIR=/tmp/other", nil, true, false},
		{"duplicate workspace first wins", "HOME=/tmp/daemon-home\x00ZEROCLAW_WORKSPACE=/tmp/other\x00ZEROCLAW_WORKSPACE=", nil, false, true},
		{"duplicate empty workspace first wins", "HOME=/tmp/daemon-home\x00ZEROCLAW_WORKSPACE=\x00ZEROCLAW_WORKSPACE=/tmp/other", nil, true, false},
		{"bare selector is not an assignment", "HOME=/tmp/daemon-home\x00ZEROCLAW_CONFIG_DIR\x00ZEROCLAW_CONFIG_DIR=/tmp/other", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := legacyZeroClawProcessInfo{exe: "/usr/bin/zeroclaw", argv: tc.argv}
			if info.argv == nil {
				info.argv = []string{"zeroclaw", "daemon"}
			}
			info.readSelectors([]byte(tc.env + "\x00UNUSED=fixture\x00"))
			matched, err := owner.matchesProcess(info)
			if matched != tc.matched || (err != nil) != tc.ambiguous {
				t.Fatalf("matched=%v, err=%v", matched, err)
			}
			for _, action := range []LifecycleAction{ActionStart, ActionStop, ActionRestart} {
				running, killed, started := true, false, false
				c := legacyZeroClawControl{
					installed: func() bool {
						if tc.ambiguous {
							t.Fatal("ambiguous ownership reached service control")
						}
						return false
					},
					exists: func(owner legacyZeroClawOwner) (bool, error) {
						if !running {
							return false, nil
						}
						return controlLegacyZeroClawPIDs([]int{42}, owner, func(int) (legacyZeroClawProcessInfo, error) {
							return info, nil
						}, func(int) error { return nil })
					},
					kill:  func(legacyZeroClawOwner) error { running, killed = false, true; return nil },
					start: func(bool) error { started = true; return nil },
				}
				err := controlDiscoveredZeroClaw(context.Background(), "/tmp/daemon-home/.config/zeroclaw/config.toml", true, false, action, c)
				blocked := tc.ambiguous || (tc.matched && action == ActionStart)
				if (err != nil) != blocked || killed != (tc.matched && action != ActionStart) || started != (!blocked && action != ActionStop) {
					t.Fatalf("%s: killed=%v, started=%v, err=%v", action, killed, started, err)
				}
			}
		})
	}
}
