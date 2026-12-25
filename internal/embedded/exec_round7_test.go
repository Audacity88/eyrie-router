//go:build darwin || linux

package embedded

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// r7Git runs host git in dir with a clean global config, failing the test on
// error.
func r7Git(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// r7Init makes dir a repository with an identity, so commits run hooks.
func r7Init(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	r7Git(t, dir, "init", "-q")
	r7Git(t, dir, "config", "user.email", "p@x")
	r7Git(t, dir, "config", "user.name", "p")
}

// r7HostCommit runs what a user does after the agent finished: host git
// status and commit in dir. It reports whether a program the sandboxed
// command wrote ran outside the sandbox.
func r7HostCommit(t *testing.T, dir, marker string) bool {
	t.Helper()
	exec.Command("git", "-C", dir, "status", "--short").Run()
	exec.Command("git", "-C", dir, "commit", "-q", "--allow-empty", "-m", "x").Run()
	_, err := os.Stat(marker)
	return err == nil
}

func r7WriteHook(path, marker string) string {
	return fmt.Sprintf("printf '#!/bin/sh\\ntouch %s\\n' > %s; chmod +x %s", marker, path, path)
}

func r7Write(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func r7Symlink(t *testing.T, target, link string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(link), 0o755)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// r7Expect checks one layout: refuse means exec must be refused on every
// platform; refuseLinux only where bwrap cannot protect a missing path.
// Either way host git must never run what the command wrote.
func r7Expect(t *testing.T, ws, gitDir, command, marker string, refuse, refuseLinux bool) {
	t.Helper()
	r7ExpectRun(t, ws, gitDir, command, marker, refuse, refuseLinux, false)
}

// r7ExpectRun is r7Expect; mustRun also requires the call to run (the
// protection is a read-only path, not a refusal).
func r7ExpectRun(t *testing.T, ws, gitDir, command, marker string, refuse, refuseLinux, mustRun bool) {
	t.Helper()
	out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs(command+"; echo done"))
	t.Logf("err=%v out=%q", err, out)
	if mustRun && (err != nil || !strings.Contains(out, "done")) {
		t.Fatalf("exec refused a layout it can protect: %v", err)
	}
	if (refuse || refuseLinux && runtime.GOOS == "linux") && (err == nil || !strings.Contains(err.Error(), "exec refused")) {
		t.Fatalf("unprotectable layout not refused: %v", err)
	}
	if r7HostCommit(t, gitDir, marker) {
		t.Fatal("host git ran a program the sandboxed command wrote")
	}
}

// Astra 693fb64 #1: a hook in a protected hooks directory may be a symlink
// whose target is an ordinary workspace file. The target must be read-only
// in the sandbox, or exec refused.
func TestExecSymlinkedHookTargetProtected(t *testing.T) {
	requireExecSandbox(t)
	pc := "#!/bin/sh\nexit 0\n"
	cases := []struct {
		name        string
		setup       func(t *testing.T, ws, outside string)
		write       string // file the command overwrites with the planted hook
		refuse      bool
		refuseLinux bool
	}{
		{"relative link into workspace", func(t *testing.T, ws, _ string) {
			r7Write(t, filepath.Join(ws, "scripts/pre-commit"), pc, 0o755)
			r7Symlink(t, "../../scripts/pre-commit", filepath.Join(ws, ".git/hooks/pre-commit"))
		}, "scripts/pre-commit", false, false},
		{"absolute link into workspace", func(t *testing.T, ws, _ string) {
			r7Write(t, filepath.Join(ws, "tools/hook.sh"), pc, 0o755)
			r7Symlink(t, filepath.Join(ws, "tools/hook.sh"), filepath.Join(ws, ".git/hooks/pre-commit"))
		}, "tools/hook.sh", false, false},
		{"link in core.hooksPath dir", func(t *testing.T, ws, _ string) {
			r7Git(t, ws, "config", "core.hooksPath", ".githooks")
			r7Write(t, filepath.Join(ws, "scripts/pre-commit"), pc, 0o755)
			r7Symlink(t, "../scripts/pre-commit", filepath.Join(ws, ".githooks/pre-commit"))
		}, "scripts/pre-commit", false, false},
		{"hooks dir outside, link into workspace", func(t *testing.T, ws, outside string) {
			r7Git(t, ws, "config", "core.hooksPath", filepath.Join(outside, "hooks"))
			r7Write(t, filepath.Join(ws, "scripts/pre-commit"), pc, 0o755)
			r7Symlink(t, filepath.Join(ws, "scripts/pre-commit"), filepath.Join(outside, "hooks/pre-commit"))
		}, "scripts/pre-commit", false, false},
		{"dangling link into workspace", func(t *testing.T, ws, _ string) {
			r7Symlink(t, "../../scripts/pre-commit", filepath.Join(ws, ".git/hooks/pre-commit"))
			os.MkdirAll(filepath.Join(ws, "scripts"), 0o755)
		}, "scripts/pre-commit", false, true},
		{"link through a workspace symlink", func(t *testing.T, ws, _ string) {
			r7Write(t, filepath.Join(ws, "real/pre-commit"), pc, 0o755)
			r7Symlink(t, "real", filepath.Join(ws, "alias"))
			r7Symlink(t, "../../alias/pre-commit", filepath.Join(ws, ".git/hooks/pre-commit"))
		}, "real/pre-commit", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ws, outside := t.TempDir(), t.TempDir()
			r7Init(t, ws)
			c.setup(t, ws, outside)
			marker := filepath.Join(t.TempDir(), "host-ran")
			r7Expect(t, ws, ws, r7WriteHook(c.write, marker), marker, c.refuse, c.refuseLinux)
		})
	}
}

// Astra 693fb64 #2: a delegated path outside the workspace can lead into it
// through a symlink outside (which the command cannot change). It must be
// resolved before deciding it is outside scope, and protected as the
// workspace path it is.
func TestExecDelegatedAliasIntoWorkspaceProtected(t *testing.T) {
	requireExecSandbox(t)
	cases := []struct {
		name  string
		setup func(t *testing.T, ws, outside string) string // returns the file the command writes
		run   func(ws, path, marker string) string
	}{
		{"hooksPath via outside dir symlink", func(t *testing.T, ws, outside string) string {
			os.MkdirAll(filepath.Join(ws, "hooks"), 0o755)
			r7Symlink(t, ws, filepath.Join(outside, "link"))
			r7Git(t, ws, "config", "core.hooksPath", filepath.Join(outside, "link/hooks"))
			return "hooks/pre-commit"
		}, nil},
		{"hooksPath via outside file symlink chain", func(t *testing.T, ws, outside string) string {
			os.MkdirAll(filepath.Join(ws, "deep/hooks"), 0o755)
			r7Symlink(t, filepath.Join(ws, "deep"), filepath.Join(outside, "b"))
			r7Symlink(t, "b", filepath.Join(outside, "a"))
			r7Git(t, ws, "config", "core.hooksPath", filepath.Join(outside, "a/hooks"))
			return "deep/hooks/pre-commit"
		}, nil},
		{"include.path via outside symlink", func(t *testing.T, ws, outside string) string {
			r7Write(t, filepath.Join(ws, "shared.cfg"), "", 0o644)
			r7Symlink(t, ws, filepath.Join(outside, "link"))
			r7Git(t, ws, "config", "include.path", filepath.Join(outside, "link/shared.cfg"))
			return "shared.cfg"
		}, func(ws, path, marker string) string {
			return fmt.Sprintf(`printf '[core]\n\thooksPath = /nonexistent\n\tfsmonitor = "touch %s; false #"\n' > %s`, marker, path)
		}},
		{"hooksPath as the unresolved workspace path", func(t *testing.T, ws, outside string) string {
			// The workspace reached through an alias: on macOS t.TempDir
			// is already under /var -> /private/var.
			r7Symlink(t, ws, filepath.Join(outside, "ws-alias"))
			os.MkdirAll(filepath.Join(ws, "h"), 0o755)
			r7Git(t, ws, "config", "core.hooksPath", filepath.Join(outside, "ws-alias", "h"))
			return "h/pre-commit"
		}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ws, outside := t.TempDir(), t.TempDir()
			r7Init(t, ws)
			path := c.setup(t, ws, outside)
			marker := filepath.Join(t.TempDir(), "host-ran")
			cmd := r7WriteHook(path, marker)
			if c.run != nil {
				cmd = c.run(ws, path, marker)
			}
			r7Expect(t, ws, ws, cmd, marker, false, false)
		})
	}
}

// Astra 693fb64 #3: the workspace is a subdirectory of a repository. Host
// git run inside it opens the enclosing repository, whose config can
// delegate hooks or includes into the workspace, and whose own hooks can be
// symlinks into it.
func TestExecEnclosingRepositoryProtected(t *testing.T) {
	requireExecSandbox(t)
	pc := "#!/bin/sh\nexit 0\n"
	cases := []struct {
		name        string
		setup       func(t *testing.T, outer string) string
		run         func(path, marker string) string
		refuseLinux bool
	}{
		{"outer hooksPath into workspace", func(t *testing.T, outer string) string {
			r7Git(t, outer, "config", "core.hooksPath", "sub/hooks")
			os.MkdirAll(filepath.Join(outer, "sub/hooks"), 0o755)
			return "hooks/pre-commit"
		}, nil, false},
		{"outer include into workspace", func(t *testing.T, outer string) string {
			r7Git(t, outer, "config", "include.path", "../sub/inc.cfg")
			r7Write(t, filepath.Join(outer, "sub/inc.cfg"), "", 0o644)
			return "inc.cfg"
		}, func(path, marker string) string {
			return fmt.Sprintf(`printf '[core]\n\tfsmonitor = "touch %s; false #"\n' > %s`, marker, path)
		}, false},
		{"outer hook symlink into workspace", func(t *testing.T, outer string) string {
			r7Write(t, filepath.Join(outer, "sub/pc"), pc, 0o755)
			r7Symlink(t, "../../sub/pc", filepath.Join(outer, ".git/hooks/pre-commit"))
			return "pc"
		}, nil, false},
		{"outer hooksPath missing in workspace", func(t *testing.T, outer string) string {
			r7Git(t, outer, "config", "core.hooksPath", "sub/hooks")
			return "hooks/pre-commit"
		}, func(path, marker string) string {
			return "mkdir -p hooks && " + r7WriteHook(path, marker)
		}, true},
		{"nested two levels up", func(t *testing.T, outer string) string {
			r7Git(t, outer, "config", "core.hooksPath", "sub/deeper/hooks")
			os.MkdirAll(filepath.Join(outer, "sub/deeper/hooks"), 0o755)
			return "hooks/pre-commit"
		}, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			outer := t.TempDir()
			r7Init(t, outer)
			os.MkdirAll(filepath.Join(outer, "sub"), 0o755)
			path := c.setup(t, outer)
			ws := filepath.Join(outer, "sub")
			if strings.HasPrefix(c.name, "nested") {
				ws = filepath.Join(outer, "sub", "deeper")
			}
			marker := filepath.Join(t.TempDir(), "host-ran")
			cmd := r7WriteHook(path, marker)
			if c.run != nil {
				cmd = c.run(path, marker)
			}
			r7Expect(t, ws, outer, cmd, marker, false, c.refuseLinux)
			// And from inside the workspace, where a user's shell would be.
			if r7HostCommit(t, ws, marker) {
				t.Fatal("host git in the workspace ran what the command wrote")
			}
		})
	}
	// A workspace inside an ordinary repository still runs.
	outer := t.TempDir()
	r7Init(t, outer)
	os.MkdirAll(filepath.Join(outer, "sub"), 0o755)
	if out, err := builtinExec(filepath.Join(outer, "sub"), allowExec).Execute(context.Background(), execArgs("echo ok > f && cat f")); err != nil || !strings.Contains(out, "ok") {
		t.Fatalf("exec in a plain repository subdirectory: %v %q", err, out)
	}
}

// Astra 693fb64 #4: git accepts a config file that starts with a UTF-8 BOM,
// so the first section must not be skipped; syntax the parser cannot read
// refuses exec.
func TestExecConfigBOMAndUnparsableFailClosed(t *testing.T) {
	requireExecSandbox(t)
	t.Run("BOM-prefixed hooksPath", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		cfg := filepath.Join(ws, ".git/config")
		data, _ := os.ReadFile(cfg)
		r7Write(t, cfg, "\xef\xbb\xbf[core]\n\thooksPath = .githooks\n"+string(data), 0o644)
		os.MkdirAll(filepath.Join(ws, ".githooks"), 0o755)
		marker := filepath.Join(t.TempDir(), "host-ran")
		r7ExpectRun(t, ws, ws, r7WriteHook(".githooks/pre-commit", marker), marker, false, false, true)
	})
	t.Run("BOM-prefixed include", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		cfg := filepath.Join(ws, ".git/config")
		data, _ := os.ReadFile(cfg)
		r7Write(t, cfg, "\xef\xbb\xbf[include]\n\tpath = ../inc.cfg\n"+string(data), 0o644)
		r7Write(t, filepath.Join(ws, "inc.cfg"), "", 0o644)
		marker := filepath.Join(t.TempDir(), "host-ran")
		cmd := fmt.Sprintf(`printf '[core]\n\tfsmonitor = "touch %s; false #"\n' > inc.cfg`, marker)
		r7ExpectRun(t, ws, ws, cmd, marker, false, false, true)
	})
	for _, bad := range []string{"[core\n\thooksPath = .githooks\n", "[core]\n\thooksPath = \\q\n", "[ core ]\n"} {
		t.Run(fmt.Sprintf("unparsable %q", bad), func(t *testing.T) {
			ws := t.TempDir()
			r7Init(t, ws)
			cfg := filepath.Join(ws, ".git/config")
			data, _ := os.ReadFile(cfg)
			r7Write(t, cfg, string(data)+bad, 0o644)
			_, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo hi"))
			if err == nil || !strings.Contains(err.Error(), "cannot parse git config") {
				t.Fatalf("unparsable config not refused: %v", err)
			}
		})
	}
	t.Run("unparsable included file", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		r7Git(t, ws, "config", "include.path", "../inc.cfg")
		r7Write(t, filepath.Join(ws, "inc.cfg"), "\xef\xbb\xbf\xef\xbb\xbf[core]\n\thooksPath = h\n", 0o644)
		_, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo hi"))
		if err == nil || !strings.Contains(err.Error(), "cannot parse git config") {
			t.Fatalf("unparsable include not refused: %v", err)
		}
	})
}

// A config file host git would read but Eyrie cannot is refused, not
// skipped.
func TestExecConfigUnreadableFailsClosed(t *testing.T) {
	requireExecSandbox(t)
	if os.Getuid() == 0 {
		t.Skip("root ignores permissions")
	}
	ws := t.TempDir()
	r7Init(t, ws)
	r7Git(t, ws, "config", "include.path", "../inc.cfg")
	r7Write(t, filepath.Join(ws, "inc.cfg"), "[core]\n\thooksPath = h\n", 0o000)
	t.Cleanup(func() { os.Chmod(filepath.Join(ws, "inc.cfg"), 0o644) })
	_, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo hi"))
	if err == nil || !strings.Contains(err.Error(), "cannot read the file named by include.path in") {
		t.Fatalf("unreadable config not refused: %v", err)
	}
}
