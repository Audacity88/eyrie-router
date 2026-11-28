// Package local reports what runs on Operator's machines: local models served
// through model-route, how well they fit the machine that serves them
// (llmfit), what llmfit would recommend installing, and which model and
// harness each Eyrie agent uses. Everything here is computed at request
// time and read-only: it never switches routes, starts runtimes or
// downloads models.
package local

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Runner runs argv and returns its stdout. host "" runs on this machine;
// any other value is an ssh destination and argv runs there. Tests inject
// fakes; ExecRunner is the real one.
type Runner func(ctx context.Context, host string, argv []string) ([]byte, error)

// Getter fetches a URL and returns the body (HTTP 2xx only).
type Getter func(ctx context.Context, url string) ([]byte, error)

var (
	// ErrNotInstalled: the binary does not exist on the machine asked.
	ErrNotInstalled = errors.New("binary not installed")
	// ErrUnreachable: ssh could not reach the host (ssh exit 255).
	ErrUnreachable = errors.New("host unreachable")
)

// ExecRunner runs commands as subprocesses. stdout goes to a file under
// ScratchDir, never a pipe: when a timeout kills ssh, a grandchild that
// still holds a pipe can keep Wait blocked (TOOLS.md, 2026-09-27). The
// command gets its own process group, killed as a whole on cancel.
type ExecRunner struct {
	ScratchDir string // default ~/.eyrie/cache/picker-local
}

// sshArgs are fixed: non-interactive on both ends, no tty, no password
// prompt, short connect timeout (Operator 2026-10-06: no interactive shells).
var sshArgs = []string{"-n", "-T", "-o", "RequestTTY=no", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8"}

func (r ExecRunner) Run(ctx context.Context, host string, argv []string) ([]byte, error) {
	if len(argv) == 0 {
		return nil, errors.New("empty argv")
	}
	name, args := argv[0], argv[1:]
	if host != "" {
		quoted := make([]string, len(argv))
		for i, a := range argv {
			quoted[i] = shellQuote(a)
		}
		name = "/usr/bin/ssh"
		args = append(append(append([]string{}, sshArgs...), host), strings.Join(quoted, " "))
	} else if filepath.IsAbs(name) {
		if _, err := os.Stat(name); err != nil {
			return nil, fmt.Errorf("%s: %w", name, ErrNotInstalled)
		}
	} else if _, err := exec.LookPath(name); err != nil {
		return nil, fmt.Errorf("%s: %w", name, ErrNotInstalled)
	}

	dir := r.ScratchDir
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".eyrie", "cache", "picker-local")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	out, err := os.CreateTemp(dir, "run-*.out")
	if err != nil {
		return nil, err
	}
	defer os.Remove(out.Name())
	defer out.Close()

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = out
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, n: 4096}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
	runErr := cmd.Run()

	data, readErr := os.ReadFile(out.Name())
	if readErr != nil {
		return nil, readErr
	}
	if runErr != nil {
		if ctx.Err() != nil {
			return data, fmt.Errorf("%s: %w", strings.Join(argv, " "), ctx.Err())
		}
		msg := strings.TrimSpace(stderr.String())
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			code := ee.ExitCode()
			if host != "" && code == 255 {
				return data, fmt.Errorf("ssh %s: %s: %w", host, msg, ErrUnreachable)
			}
			if host != "" && code == 127 {
				return data, fmt.Errorf("%s on %s: %s: %w", argv[0], host, msg, ErrNotInstalled)
			}
			return data, fmt.Errorf("%s exited %d: %s", strings.Join(argv, " "), code, msg)
		}
		return data, fmt.Errorf("%s: %w", strings.Join(argv, " "), runErr)
	}
	return data, nil
}

// shellQuote quotes s for a POSIX shell (the remote side of ssh).
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r == '-' || r == '_' || r == '.' || r == '/' || r == ':' || r == '=' || r == ',' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

type limitedWriter struct {
	w *bytes.Buffer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if room := l.n - l.w.Len(); room > 0 {
		if len(p) > room {
			l.w.Write(p[:room])
		} else {
			l.w.Write(p)
		}
	}
	return len(p), nil
}
