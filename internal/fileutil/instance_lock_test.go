//go:build darwin || linux || dragonfly || freebsd || netbsd || openbsd

package fileutil

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestInstanceLockAcrossProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	release, err := LockInstance(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	runChild := func(want string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestInstanceLockChild$")
		cmd.Env = append(os.Environ(), "EY_INST_LOCK_FIXTURE="+path, "EY_INST_LOCK_EXPECT="+want)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("lock fixture process: %v\n%s", err, out)
		}
	}
	runChild("blocked")
	release()
	runChild("acquired")
}

func TestInstanceLockChild(t *testing.T) {
	path := os.Getenv("EY_INST_LOCK_FIXTURE")
	if path == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	release, err := LockInstance(ctx, path)
	if os.Getenv("EY_INST_LOCK_EXPECT") == "blocked" {
		if !errors.Is(err, context.DeadlineExceeded) {
			if release != nil {
				release()
			}
			t.Fatal("another process acquired a held instance lock")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func TestInstanceLockAliasesAndCancellation(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	release, err := LockInstance(context.Background(), filepath.Join(dir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	other, err := LockInstance(ctx, filepath.Join(link, "config.toml"))
	if other != nil {
		other()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("aliased path bypassed the held instance lock")
	}
	st, err := os.Stat(filepath.Join(dir, ".instance.lock"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatal("instance lock permissions")
	}
	release()
	other, err = LockInstance(context.Background(), filepath.Join(link, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	other()
	// A lock file symlink cannot redirect coordination to another inode.
	if err := os.Remove(filepath.Join(dir, ".instance.lock")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "other"), filepath.Join(dir, ".instance.lock")); err != nil {
		t.Fatal(err)
	}
	if other, err := LockInstance(context.Background(), filepath.Join(dir, "config.toml")); err == nil {
		other()
		t.Fatal("symlink lock accepted")
	}
}
