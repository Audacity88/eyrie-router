//go:build darwin || linux

package embedded

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Exercise the process-group runner separately so cancellation remains tested
// even on hosts which cannot initialize a nested OS sandbox. This direct test
// fixture is never reachable from the exec tool's production launch path.
func TestExecRunnerKillsProcessGroup(t *testing.T) {
	for _, mode := range []string{"deadline", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			workspace := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "deadline" {
				var deadlineCancel context.CancelFunc
				ctx, deadlineCancel = context.WithTimeout(ctx, time.Second)
				defer deadlineCancel()
			}
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "sleep 30 & echo $! > child.pid; echo started; wait")
			cmd.Dir = workspace
			done := make(chan error, 1)
			go func() {
				out, err := runSandbox(ctx, cmd, nil)
				if !strings.Contains(out, "started") {
					done <- errors.New("fixture never started")
					return
				}
				done <- err
			}()
			var pid int
			until := time.Now().Add(3 * time.Second)
			for time.Now().Before(until) {
				if data, err := os.ReadFile(filepath.Join(workspace, "child.pid")); err == nil {
					pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
					if pid > 0 {
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
			}
			if pid <= 0 {
				cancel()
				<-done
				t.Fatal("child PID fixture missing")
			}
			// Kill only our own fixture child if an assertion detects a leak.
			childAlive := true
			defer func() {
				if childAlive {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}()
			if mode == "cancel" {
				cancel()
			}
			select {
			case err := <-done:
				want := context.Canceled
				if mode == "deadline" {
					want = context.DeadlineExceeded
				}
				if !errors.Is(err, want) {
					t.Fatalf("runner cancellation: %v, want %v", err, want)
				}
			case <-time.After(5 * time.Second):
				cancel()
				t.Fatal("runner hung on child pipes")
			}
			until = time.Now().Add(2 * time.Second)
			for time.Now().Before(until) {
				if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
					childAlive = false
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("child process survived process-group cancellation")
		})
	}
}

// Real command failures return output plus status; a launcher that could not
// apply the sandbox stays an error, since the approved command never ran.
func TestExecRunnerExitStatusVersusLauncherRefusal(t *testing.T) {
	out, err := runSandbox(context.Background(), exec.CommandContext(context.Background(), "/bin/sh", "-c", "echo kept; exit 7"), nil)
	if err != nil || out != "kept\n\nexit status: 7" {
		t.Fatalf("nonzero exit: out=%q err=%v", out, err)
	}
	refusal := "sandbox-exec: sandbox_apply: Operation not permitted"
	code := 71
	if runtime.GOOS == "linux" {
		refusal, code = "bwrap: setting up uid map: Permission denied", 1
	}
	_, err = runSandbox(context.Background(), exec.CommandContext(context.Background(), "/bin/sh", "-c", "printf '%s\\n' "+strconv.Quote(refusal)+" >&2; exit "+strconv.Itoa(code)), nil)
	if err == nil {
		t.Fatal("launcher refusal was reported as a command result")
	}
}

// F4: hard rlimits bound processes, CPU time and file size, and the command
// cannot raise them.
func TestExecSandboxResourceLimits(t *testing.T) {
	requireExecSandbox(t)
	tool := builtinExec(t.TempDir(), allowExec)
	out, err := tool.Execute(context.Background(), execArgs("ulimit -t; ulimit -f; ulimit -H -f; ulimit -f unlimited 2>/dev/null && echo raised"))
	if err != nil || strings.Contains(out, "raised") || strings.Contains(out, "unlimited") {
		t.Fatalf("limits missing or raisable: %v %q", err, out)
	}
	if runtime.GOOS == "linux" {
		if out, err := tool.Execute(context.Background(), execArgs("ulimit -v")); err != nil || !strings.HasPrefix(out, "4194304") {
			t.Fatalf("memory limit: %v %q", err, out)
		}
	}
	t.Run("file size", func(t *testing.T) {
		defer func(n int) { execMaxFileBlocks = n }(execMaxFileBlocks)
		execMaxFileBlocks = 64 // 32 KiB
		workspace := t.TempDir()
		out, err := builtinExec(workspace, allowExec).Execute(context.Background(), execArgs("dd if=/dev/zero of=big bs=1024 count=200 2>&1"))
		info, statErr := os.Stat(filepath.Join(workspace, "big"))
		if statErr == nil && info.Size() > 64*1024 {
			t.Fatalf("file grew to %d bytes: %v %q", info.Size(), err, out)
		}
		if err == nil && !strings.Contains(out, "exit status: ") {
			t.Fatalf("oversized write reported success: %q", out)
		}
	})
	t.Run("process count", func(t *testing.T) {
		defer func(n int) { execMaxProcs = n }(execMaxProcs)
		execMaxProcs = 20
		start := time.Now()
		out, err := builtinExec(t.TempDir(), allowExec).Execute(context.Background(),
			execArgs("i=0; while [ $i -lt 200 ]; do sleep 3 & i=$((i+1)); done; echo spawned-all"))
		if err == nil && strings.Contains(out, "spawned-all") && !strings.Contains(strings.ToLower(out), "fork") {
			t.Fatalf("200 processes started under a 20 process limit: %q", out)
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("limit did not stop the run promptly")
		}
	})
}

// os.Root refuses a symlink out of the workspace at open time, independent
// of the earlier safePath check (closing the check-then-use window).
func TestInWorkspaceRefusesEscapingSymlink(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "ws")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{workspace, outside} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workspace, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := inWorkspace(workspace, func(r *os.Root) ([]byte, error) { return r.ReadFile("link/secret") }); err == nil {
		t.Fatal("read through escaping symlink succeeded")
	}
	if _, err := inWorkspace(workspace, func(r *os.Root) (struct{}, error) {
		return struct{}{}, r.WriteFile("link/planted", []byte("x"), 0o644)
	}); err == nil {
		t.Fatal("write through escaping symlink succeeded")
	}
	assertAbsent(t, filepath.Join(outside, "planted"))
}
