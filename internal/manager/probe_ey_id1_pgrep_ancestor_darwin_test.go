package manager

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// macOS (BSD) pgrep never selects its own ancestors unless -a is passed.
// When Eyrie itself runs under a ZeroClaw daemon (e.g. started from an
// agent's shell tool), `pgrep -x zeroclaw` hides that daemon, so ownership
// enumeration reports "not running": Stop with health down reports success
// without signalling, and Start launches a duplicate daemon on the same config.
//
// The helper below copies the test binary to <tmp>/zeroclaw and runs it with
// argv "zeroclaw -test.run=... daemon --config-dir <dir>", which the matcher
// accepts. The control proves a non-ancestor copy is found; the probe asks
// the same question from inside the "daemon" (i.e. as its descendant).
func TestProbeLegacyZeroClawAncestorDaemonVisible(t *testing.T) {
	// The macOS sandbox can deny even the non-ancestor control. Keep the
	// behavioral assertion active on hosts that permit process enumeration.
	if out, err := exec.Command("pgrep", "-a", "-x", "eyrie-probe-preflight").CombinedOutput(); err != nil && strings.Contains(string(out), "sysmond service not found") {
		t.Skip("sandbox denies macOS process enumeration")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := filepath.Join(dir, "cfg")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "zeroclaw")
	src, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(bin, os.O_CREATE|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	owner := legacyZeroClawOwnership(filepath.Join(cfg, "config.toml"), false)

	// Control: a sibling (non-ancestor) fake daemon is found.
	sleeper := exec.Command(bin, "-test.run=^TestProbeLegacyZeroClawAncestorSleep$", "daemon", "--config-dir", cfg)
	sleeper.Env = append(os.Environ(), "EY_ID1_PROBE_SLEEP=1")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	found, err := legacyZeroClawProcess(context.Background(), false, owner)
	_ = sleeper.Process.Kill()
	_ = sleeper.Wait()
	if err != nil || !found {
		t.Fatalf("control: sibling fake daemon not found (found=%v err=%v)", found, err)
	}

	// Probe: the same fake daemon asks from inside its own process tree.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "-test.run=^TestProbeLegacyZeroClawAncestorHelper$", "-test.v", "daemon", "--config-dir", cfg).CombinedOutput()
	if !strings.Contains(string(out), "ANCESTOR_FOUND=") {
		t.Fatalf("helper did not run: err=%v out=%s", err, out)
	}
	if !strings.Contains(string(out), "ANCESTOR_FOUND=true") {
		t.Fatalf("daemon that is an ancestor of the caller is invisible to ownership enumeration: %s",
			strings.TrimSpace(string(out)))
	}
	if err != nil {
		t.Fatalf("ancestor lifecycle checks failed: %s", strings.TrimSpace(string(out)))
	}
}

func TestProbeLegacyZeroClawAncestorSleep(t *testing.T) {
	if os.Getenv("EY_ID1_PROBE_SLEEP") != "1" {
		t.Skip("helper")
	}
	time.Sleep(10 * time.Second)
}

func TestProbeLegacyZeroClawAncestorHelper(t *testing.T) {
	if filepath.Base(os.Args[0]) != "zeroclaw" {
		t.Skip("helper")
	}
	cfg := os.Args[len(os.Args)-1]
	owner := legacyZeroClawOwnership(filepath.Join(cfg, "config.toml"), false)
	// Run the lookup from a child, as Eyrie would when it is a descendant.
	found, err := legacyZeroClawProcess(context.Background(), false, owner)
	t.Logf("ANCESTOR_FOUND=%v err=%v", found, err)
	if err != nil || !found {
		t.Fatal("owned ancestor was not found")
	}
	wrong := legacyZeroClawOwnership(filepath.Join(cfg+"-other", "config.toml"), false)
	if matched, err := legacyZeroClawProcess(context.Background(), false, wrong); err != nil || matched {
		t.Fatalf("wrong config claimed ancestor: matched=%v err=%v", matched, err)
	}
	// Exercise unhealthy lifecycle decisions while mocking all signals/launches.
	for _, action := range []LifecycleAction{ActionStart, ActionStop, ActionRestart} {
		running, killed, started := true, false, false
		control := legacyZeroClawControl{
			installed: func() bool { return false },
			exists: func(o legacyZeroClawOwner) (bool, error) {
				if !running {
					return false, nil
				}
				return legacyZeroClawProcess(context.Background(), false, o)
			},
			kill: func(legacyZeroClawOwner) error { killed, running = true, false; return nil },
			start: func(bool) error {
				if running {
					t.Fatal("duplicate ancestor daemon launched")
				}
				started = true
				return nil
			},
		}
		err := controlDiscoveredZeroClaw(context.Background(), filepath.Join(cfg, "config.toml"), false, false, action, control)
		if (err != nil) != (action == ActionStart) || killed != (action != ActionStart) || started != (action == ActionRestart) {
			t.Fatalf("%s: killed=%v started=%v err=%v", action, killed, started, err)
		}
		if action != ActionStart {
			running, started = true, false
			control.kill = func(legacyZeroClawOwner) error { return nil }
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := controlDiscoveredZeroClaw(ctx, filepath.Join(cfg, "config.toml"), false, false, action, control)
			if err == nil || started {
				t.Fatal("unexited ancestor reported success or launched a duplicate")
			}
		}
	}
}
