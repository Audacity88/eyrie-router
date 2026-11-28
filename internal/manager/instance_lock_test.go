package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/fileutil"
)

func TestZeroClawLifecycleSharesRepairLock(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.toml")
	old := zeroClawInstanceLifecycle
	t.Cleanup(func() { zeroClawInstanceLifecycle = old })
	calls := 0
	zeroClawInstanceLifecycle = func(context.Context, string, LifecycleAction, []string) error { calls++; return nil }
	release, err := fileutil.LockInstance(context.Background(), configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, withEnv := range []bool{false, true} {
		for _, action := range []LifecycleAction{ActionStart, ActionStop, ActionRestart} {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			if withEnv {
				err = ExecuteWithConfigEnv(ctx, "zeroclaw", configPath, action, nil)
			} else {
				err = ExecuteWithConfig(ctx, "zeroclaw", configPath, action)
			}
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || calls != 0 {
				t.Fatal("lifecycle commands bypassed repair's held instance lock")
			}
		}
	}
	release()
	if err := ExecuteWithConfig(context.Background(), "zeroclaw", configPath, ActionStart); err != nil || calls != 1 {
		t.Fatal("lifecycle did not proceed after repair unlocked")
	}
}

func TestZeroClawLifecycleHoldsLockUntilCommandCompletes(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.toml")
	old := zeroClawInstanceLifecycle
	t.Cleanup(func() { zeroClawInstanceLifecycle = old })
	entered, finish := make(chan struct{}), make(chan struct{})
	zeroClawInstanceLifecycle = func(context.Context, string, LifecycleAction, []string) error { close(entered); <-finish; return nil }
	done := make(chan error, 1)
	go func() { done <- ExecuteWithConfigEnv(context.Background(), "zeroclaw", configPath, ActionRestart, nil) }()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	release, err := fileutil.LockInstance(ctx, configPath)
	cancel()
	if release != nil {
		release()
	}
	close(finish)
	commandErr := <-done
	if !errors.Is(err, context.DeadlineExceeded) || commandErr != nil {
		t.Fatal("lifecycle released the instance lock before command completion")
	}
}

func TestZeroClawLifecycleCanonicalDirectory(t *testing.T) {
	real := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	expected, err := fileutil.InstanceConfigPath(filepath.Join(real, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	old := zeroClawInstanceLifecycle
	t.Cleanup(func() { zeroClawInstanceLifecycle = old })
	zeroClawInstanceLifecycle = func(_ context.Context, path string, _ LifecycleAction, _ []string) error {
		if path != expected {
			t.Fatal("lifecycle used an alias instead of the lock's canonical directory")
		}
		return nil
	}
	for _, dir := range []string{real, alias} {
		for _, withEnv := range []bool{false, true} {
			path := filepath.Join(dir, "config.toml")
			if withEnv {
				err = ExecuteWithConfigEnv(context.Background(), "zeroclaw", path, ActionStart, nil)
			} else {
				err = ExecuteWithConfig(context.Background(), "zeroclaw", path, ActionStart)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestInstanceDaemonPatternMountAliases(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS mount aliases")
	}
	pattern := regexp.MustCompile(instanceDaemonPattern("/private/var/tmp/fixture"))
	for _, dir := range []string{"/private/var/tmp/fixture", "/var/tmp/fixture"} {
		if !pattern.MatchString("/opt/custom daemon --config-dir " + dir) {
			t.Fatal("daemon mount alias missed")
		}
		if pattern.MatchString("/opt/custom daemon --config-dir " + dir + "-other") {
			t.Fatal("different directory matched")
		}
	}
}
