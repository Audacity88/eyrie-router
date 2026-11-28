//go:build unix

package adapter

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
	"golang.org/x/sys/unix"
)

func TestCodexExecUnsafeConfigReadsRefused(t *testing.T) {
	for _, location := range []string{"runtime.json", "config.toml"} {
		for _, kind := range []string{"FIFO", "FIFO symlink", "directory", "device", "oversized"} {
			t.Run(location+"/"+kind, func(t *testing.T) {
				dir, path, workspace, cfg := codexExecFixture(t)
				a, err := InspectCodexExec(path, workspace)
				if err != nil {
					t.Fatal(err)
				}
				badPath := path
				if location == "config.toml" {
					badPath = filepath.Join(cfg.CodexHome, location)
				} else if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				switch kind {
				case "FIFO", "FIFO symlink":
					fifo := badPath
					if kind == "FIFO symlink" {
						fifo = filepath.Join(dir, "fifo")
					}
					if err := unix.Mkfifo(fifo, 0o600); err != nil {
						t.Fatal(err)
					}
					if fifo != badPath {
						if err := os.Symlink(fifo, badPath); err != nil {
							t.Fatal(err)
						}
					}
				case "directory":
					if err := os.Mkdir(badPath, 0o700); err != nil {
						t.Fatal(err)
					}
				case "device":
					if err := os.Symlink(os.DevNull, badPath); err != nil {
						t.Fatal(err)
					}
				case "oversized":
					f, err := os.Create(badPath)
					if err != nil {
						t.Fatal(err)
					}
					err = f.Truncate(1 << 30) // Sparse file must be refused before allocation.
					_ = f.Close()
					if err != nil {
						t.Fatal(err)
					}
				}
				done := make(chan error, 1)
				go func() {
					checks := []func() error{
						func() error { _, err := InspectCodexExec(path, workspace); return err },
						func() error { _, err := NewCodexExec(context.Background(), path, workspace); return err },
						func() error { _, _, _, err := readWorkerConfig(path, workspace); return err },
						func() error { _, err := a.Start(context.Background(), execRequest(workspace)); return err },
					}
					if location == "runtime.json" {
						checks = append(checks,
							func() error { _, err := CodexRuntimeIdentity(path); return err },
							func() error { _, err := a.SharesRuntimeConfig(path); return err })
					}
					for _, check := range checks {
						if err := check(); !errors.Is(err, harness.ErrUnsupported) {
							done <- errors.New("unsafe configuration was not refused")
							return
						}
					}
					done <- nil
				}()
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(time.Second):
					t.Fatal("unsafe configuration read stalled admission")
				}
				if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
					t.Fatal("unsafe configuration launched a worker")
				}
			})
		}
	}
}

func TestCodexExecConfigReadSizeBoundary(t *testing.T) {
	_, path, workspace, _ := codexExecFixture(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, []byte(strings.Repeat(" ", workerConfigLimit-len(data)))...)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectCodexExec(path, workspace); err != nil {
		t.Fatalf("configuration at the size limit refused: %v", err)
	}
	if err := os.WriteFile(path, append(data, ' '), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectCodexExec(path, workspace); !errors.Is(err, harness.ErrUnsupported) {
		t.Fatalf("configuration above the size limit: %v", err)
	}
}

func TestSSHWrapperRouteRefusesNonregularFiles(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "wrapper.fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{fifo, os.DevNull, t.TempDir(), filepath.Join(t.TempDir(), "missing")} {
		if _, err := SSHWrapperRoute(path); err == nil {
			t.Fatal("unresolved wrapper must not be reported as local")
		}
	}
}
