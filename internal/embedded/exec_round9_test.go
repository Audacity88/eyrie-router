//go:build darwin || linux

package embedded

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// r9Refused runs a command that must be refused before it starts, with an
// error containing each of want, and checks that it did not run and that
// host git in gitDir runs nothing the command would have written.
func r9Refused(t *testing.T, ws, gitDir, command, marker string, want ...string) {
	t.Helper()
	out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs(command+"; touch "+filepath.Join(ws, "ran")))
	t.Logf("err=%v out=%q", err, out)
	if err == nil || !strings.Contains(err.Error(), "exec refused") {
		t.Fatalf("not refused: %v %q", err, out)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("refusal does not say %q: %v", w, err)
		}
	}
	assertAbsent(t, filepath.Join(ws, "ran"))
	if marker != "" && r7HostCommit(t, gitDir, marker) {
		t.Fatal("host git ran a program the sandboxed command wrote")
	}
}

// Astra a6f401f #1: git expands "%(prefix)/" to its runtime prefix and keeps
// the rest, "..", included, so it can name a workspace file. Eyrie cannot
// know which git installation a host tool runs, so a %(prefix)/ path in any
// key that delegates (include.path, includeIf.*.path, core.hooksPath,
// core.worktree), in any config file host git reads, refuses exec.
func TestExecPrefixConfigPathRefused(t *testing.T) {
	requireExecSandbox(t)
	up := strings.Repeat("../", 32)
	for _, c := range []struct{ name, key, rel string }{
		{"include.path", "include.path", "inc.cfg"},
		{"includeIf path", "includeIf.onbranch:main.path", "inc.cfg"},
		{"core.hooksPath", "core.hooksPath", "hooks"},
		{"core.worktree", "core.worktree", "wt"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ws := t.TempDir()
			r7Init(t, ws)
			os.MkdirAll(filepath.Join(ws, "hooks"), 0o755)
			r7Write(t, filepath.Join(ws, "inc.cfg"), "", 0o644)
			r7Git(t, ws, "config", c.key, "%(prefix)/"+up+strings.TrimPrefix(filepath.Join(ws, c.rel), "/"))
			marker := filepath.Join(t.TempDir(), "host-ran")
			r9Refused(t, ws, ws, r7WriteHook("hooks/pre-commit", marker)+"; "+r8Fsmonitor("inc.cfg", marker), marker, "%(prefix)/")
		})
	}
	t.Run("in a linked worktree's config.worktree", func(t *testing.T) {
		ws := t.TempDir()
		main := filepath.Join(ws, "main")
		os.MkdirAll(main, 0o755)
		r7Init(t, main)
		r7Git(t, main, "commit", "-q", "--allow-empty", "-m", "init")
		r7Git(t, main, "worktree", "add", "-q", "../wt")
		os.MkdirAll(filepath.Join(ws, "hooks"), 0o755)
		r7Write(t, filepath.Join(main, ".git/worktrees/wt/config.worktree"), "[core]\n\thooksPath = %(prefix)/"+up+strings.TrimPrefix(filepath.Join(ws, "hooks"), "/")+"\n", 0o644)
		marker := filepath.Join(t.TempDir(), "host-ran")
		r9Refused(t, ws, filepath.Join(ws, "wt"), r7WriteHook("hooks/pre-commit", marker), marker, "%(prefix)/")
	})
	t.Run("in the global config", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		global := filepath.Join(t.TempDir(), "gitconfig")
		r7Write(t, global, "[include]\n\tpath = %(prefix)/etc/extra.cfg\n", 0o644)
		t.Setenv("GIT_CONFIG_GLOBAL", global)
		r9Refused(t, ws, ws, "true", "", "%(prefix)/")
	})
	t.Run("a literal %(prefix) without slash is a relative path", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		os.MkdirAll(filepath.Join(ws, "%(prefix)"), 0o755)
		r7Git(t, ws, "config", "core.hooksPath", "%(prefix)")
		marker := filepath.Join(t.TempDir(), "host-ran")
		r7ExpectRun(t, ws, ws, r7WriteHook("'%(prefix)/pre-commit'", marker), marker, false, false, true)
	})
}

// Astra a6f401f #2: protection must not depend on the order repositories
// are found in. ws/main and its linked worktree ws/wt share main's config,
// so core.hooksPath=.githooks names main/.githooks and wt/.githooks; both
// stay read-only whichever directory the walk reaches first.
func TestExecSharedHooksPathEveryWorktree(t *testing.T) {
	requireExecSandbox(t)
	for _, names := range [][2]string{{"main", "wt"}, {"zmain", "awt"}} {
		for _, target := range []int{0, 1} {
			mainName, wtName := names[0], names[1]
			t.Run(mainName+"+"+wtName+", write in "+names[target], func(t *testing.T) {
				ws := t.TempDir()
				main := filepath.Join(ws, mainName)
				os.MkdirAll(main, 0o755)
				r7Init(t, main)
				r7Git(t, main, "commit", "-q", "--allow-empty", "-m", "init")
				r7Git(t, main, "worktree", "add", "-q", "../"+wtName)
				r7Git(t, main, "config", "core.hooksPath", ".githooks")
				for _, n := range names {
					os.MkdirAll(filepath.Join(ws, n, ".githooks"), 0o755)
				}
				marker := filepath.Join(t.TempDir(), "host-ran")
				r7ExpectRun(t, ws, filepath.Join(ws, names[target]), r7WriteHook(names[target]+"/.githooks/pre-commit", marker), marker, false, false, true)
			})
		}
	}
	t.Run("admin dir's config.worktree hooksPath, worktree found first", func(t *testing.T) {
		ws := t.TempDir()
		main := filepath.Join(ws, "zmain")
		os.MkdirAll(main, 0o755)
		r7Init(t, main)
		r7Git(t, main, "commit", "-q", "--allow-empty", "-m", "init")
		r7Git(t, main, "worktree", "add", "-q", "../awt")
		r7Git(t, main, "config", "extensions.worktreeConfig", "true")
		r7Write(t, filepath.Join(main, ".git/worktrees/awt/config.worktree"), "[core]\n\thooksPath = .wthooks\n", 0o644)
		// Every config in the group is expanded against every worktree in
		// it (a superset of what git uses), so .wthooks must exist in both
		// or Linux refuses the missing one.
		os.MkdirAll(filepath.Join(ws, "awt", ".wthooks"), 0o755)
		os.MkdirAll(filepath.Join(ws, "zmain", ".wthooks"), 0o755)
		marker := filepath.Join(t.TempDir(), "host-ran")
		r7ExpectRun(t, ws, filepath.Join(ws, "awt"), r7WriteHook("awt/.wthooks/pre-commit", marker), marker, false, false, true)
	})
}

// Astra a6f401f #3: a read-only mount or path rule protects a path, not the
// file behind it, so a second hard link elsewhere in the workspace would
// still write it. Any protected file (git metadata, in the workspace or
// outside, and every file git config points to) with more than one link
// refuses exec, naming the file. Eyrie does not look for the other links.
func TestExecHardLinkedProtectedFileRefused(t *testing.T) {
	requireExecSandbox(t)
	link := func(t *testing.T, from, to string) {
		t.Helper()
		os.MkdirAll(filepath.Dir(to), 0o755)
		if err := os.Link(from, to); err != nil {
			t.Skipf("hard link: %v", err)
		}
	}
	t.Run(".git/config", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		link(t, filepath.Join(ws, ".git/config"), filepath.Join(ws, "cfg"))
		marker := filepath.Join(t.TempDir(), "host-ran")
		r9Refused(t, ws, ws, r8Fsmonitor("cfg", marker), marker, "hard links", `workspace path "cfg"`)
	})
	t.Run("an existing hook", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		r7Write(t, filepath.Join(ws, ".git/hooks/pre-commit"), "#!/bin/sh\nexit 0\n", 0o755)
		link(t, filepath.Join(ws, ".git/hooks/pre-commit"), filepath.Join(ws, "hook.sh"))
		marker := filepath.Join(t.TempDir(), "host-ran")
		r9Refused(t, ws, ws, r7WriteHook("hook.sh", marker), marker, "hard links", `workspace path "hook.sh"`)
	})
	t.Run("a hook in core.hooksPath", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		r7Git(t, ws, "config", "core.hooksPath", ".githooks")
		r7Write(t, filepath.Join(ws, ".githooks/pre-commit"), "#!/bin/sh\nexit 0\n", 0o755)
		link(t, filepath.Join(ws, ".githooks/pre-commit"), filepath.Join(ws, "scripts/pc"))
		marker := filepath.Join(t.TempDir(), "host-ran")
		r9Refused(t, ws, ws, r7WriteHook("scripts/pc", marker), marker, "hard links", ".githooks/pre-commit")
	})
	t.Run("an include file outside the workspace", func(t *testing.T) {
		ws, outside := t.TempDir(), t.TempDir()
		r7Init(t, ws)
		inc := filepath.Join(outside, "inc.cfg")
		r7Write(t, inc, "", 0o644)
		r7Git(t, ws, "config", "include.path", inc)
		link(t, inc, filepath.Join(ws, "inc"))
		marker := filepath.Join(t.TempDir(), "host-ran")
		// Round 13: the workspace's second link refuses on its own, named
		// relative to the workspace; the outside path is never shown.
		r9Refused(t, ws, ws, r8Fsmonitor("inc", marker), marker, "hard links", `workspace path "inc"`)
	})
	t.Run("a hook symlinked to a file outside the workspace", func(t *testing.T) {
		ws, outside := t.TempDir(), t.TempDir()
		r7Init(t, ws)
		target := filepath.Join(outside, "hook")
		r7Write(t, target, "#!/bin/sh\nexit 0\n", 0o755)
		if err := os.Symlink(target, filepath.Join(ws, ".git/hooks/pre-commit")); err != nil {
			t.Fatal(err)
		}
		link(t, target, filepath.Join(ws, "hook.sh"))
		marker := filepath.Join(t.TempDir(), "host-ran")
		r9Refused(t, ws, ws, r7WriteHook("hook.sh", marker), marker, "hard links", "hook.sh")
	})
	t.Run("an enclosing repository's config", func(t *testing.T) {
		outer := t.TempDir()
		r7Init(t, outer)
		ws := filepath.Join(outer, "sub")
		link(t, filepath.Join(outer, ".git/config"), filepath.Join(ws, "cfg"))
		marker := filepath.Join(t.TempDir(), "host-ran")
		r9Refused(t, ws, outer, r8Fsmonitor("cfg", marker), marker, "hard links", `workspace path "cfg"`)
	})
	// Round 13: with the other link outside the workspace too, only the
	// protected-file rule sees it; the outside path is not shown.
	t.Run("an enclosing repository's config linked outside the workspace", func(t *testing.T) {
		outer := t.TempDir()
		r7Init(t, outer)
		ws := filepath.Join(outer, "sub")
		os.MkdirAll(ws, 0o755)
		link(t, filepath.Join(outer, ".git/config"), filepath.Join(outer, "cfg-alias"))
		r9Refused(t, ws, outer, "true", "", "hard links", "config")
	})
	t.Run("an external git dir's HEAD", func(t *testing.T) {
		ws, outside := t.TempDir(), t.TempDir()
		admin := filepath.Join(outside, "admin")
		r7Git(t, ws, "init", "-q", "--separate-git-dir", admin)
		// Not named head: a root entry named HEAD (any case) refuses on its
		// own since round 11.
		link(t, filepath.Join(admin, "HEAD"), filepath.Join(ws, "head-link"))
		r9Refused(t, ws, ws, "true", "", "hard links", `workspace path "head-link"`)
	})
	t.Run("a gitdir file", func(t *testing.T) {
		ws, outside := t.TempDir(), t.TempDir()
		r7Git(t, ws, "init", "-q", "--separate-git-dir", filepath.Join(outside, "admin"))
		link(t, filepath.Join(ws, ".git"), filepath.Join(ws, "gitfile"))
		r9Refused(t, ws, ws, "true", "", "hard links", `workspace path "gitfile"`)
	})
	// The command cannot make such a link itself: on Linux the protected
	// file is on a read-only mount (link(2) across mounts fails), on macOS
	// the profile denies it. Whatever happens, host git runs nothing.
	t.Run("link made by the command", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		marker := filepath.Join(t.TempDir(), "host-ran")
		cmd := "ln .git/config cfg 2>/dev/null; " + r8Fsmonitor("cfg", marker) + " 2>/dev/null; ln .git/HEAD head 2>/dev/null; echo 'ref: refs/heads/x' > head 2>/dev/null"
		out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs(cmd+"; echo done"))
		t.Logf("err=%v out=%q", err, out)
		if r7HostCommit(t, ws, marker) {
			t.Fatal("host git ran a program the sandboxed command wrote through a new hard link")
		}
		if data, _ := os.ReadFile(filepath.Join(ws, ".git/HEAD")); strings.Contains(string(data), "refs/heads/x") {
			t.Fatal("the command changed .git/HEAD through a new hard link")
		}
	})
	t.Run("single links run", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		r7Git(t, ws, "commit", "-q", "--allow-empty", "-m", "init")
		out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo ok"))
		if err != nil || out != "ok\n" {
			t.Fatalf("ordinary repository refused: %v %q", err, out)
		}
	})
}

// A protected directory whose contents cannot be inspected might hold a
// hard link to a file git reads, so exec is refused, naming it.
func TestExecUninspectableProtectedDirectoryRefused(t *testing.T) {
	requireExecSandbox(t)
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	t.Run("directory in .git", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		hid := filepath.Join(ws, ".git/hid")
		os.MkdirAll(hid, 0o755)
		os.Chmod(hid, 0o000)
		t.Cleanup(func() { os.Chmod(hid, 0o755) })
		r9Refused(t, ws, ws, "true", "", ".git/hid")
	})
	t.Run("directory in core.hooksPath", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		r7Git(t, ws, "config", "core.hooksPath", ".githooks")
		hid := filepath.Join(ws, ".githooks/hid")
		os.MkdirAll(hid, 0o755)
		os.Chmod(hid, 0o311)
		t.Cleanup(func() { os.Chmod(hid, 0o755) })
		r9Refused(t, ws, ws, "true", "", ".githooks/hid")
	})
}
