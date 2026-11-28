//go:build darwin || linux

package embedded

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// r10HookStaysOut runs a command that writes hook (a workspace path a
// repository's core.hooksPath names) and checks it is refused or kept away
// from the file: the call may run, but the hook must not exist afterwards
// and host git in gitDir (a bare repository or a git directory) must not
// run it.
func r10HookStaysOut(t *testing.T, ws, gitDir, hook string) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "host-ran")
	out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs(r7WriteHook(hook, marker)+"; echo done"))
	t.Logf("err=%v out=%q", err, out)
	if _, serr := os.Lstat(filepath.Join(ws, hook)); serr == nil {
		t.Fatalf("the command wrote %s, a hook a nested repository runs", hook)
	}
	exec.Command("git", "--git-dir="+gitDir, "hook", "run", "--ignore-missing", "pre-commit").Run()
	if _, serr := os.Stat(marker); serr == nil {
		t.Fatal("host git ran a hook the sandboxed command wrote")
	}
}

func r10Bare(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	os.MkdirAll(filepath.Dir(dir), 0o755)
	if out, err := exec.Command("git", "init", "-q", "--bare", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare %s: %v %s", dir, err, out)
	}
}

// review finding, by class: any directory git could open as a repository
// anywhere in the workspace tree, nested inside another git directory
// included, and any .git entry there, is a repository whose config is
// evaluated. Each case nests a repository whose core.hooksPath names a
// workspace hooks directory; the hooks directory stays read-only.
func TestExecNestedRepositoriesDiscovered(t *testing.T) {
	requireExecSandbox(t)
	cases := []struct {
		name  string
		setup func(t *testing.T, ws string) string // returns the nested git dir
	}{
		{"bare cache.git/child.git (reviewer)", func(t *testing.T, ws string) string {
			r10Bare(t, filepath.Join(ws, "cache.git"))
			r10Bare(t, filepath.Join(ws, "cache.git/child.git"))
			return filepath.Join(ws, "cache.git/child.git")
		}},
		{"bare three deep", func(t *testing.T, ws string) string {
			r10Bare(t, filepath.Join(ws, "a.git"))
			r10Bare(t, filepath.Join(ws, "a.git/b.git"))
			r10Bare(t, filepath.Join(ws, "a.git/b.git/sub/c.git"))
			return filepath.Join(ws, "a.git/b.git/sub/c.git")
		}},
		{"bare inside .git/objects", func(t *testing.T, ws string) string {
			r7Init(t, ws)
			r10Bare(t, filepath.Join(ws, ".git/objects/x.git"))
			return filepath.Join(ws, ".git/objects/x.git")
		}},
		{"bare inside .git/worktrees", func(t *testing.T, ws string) string {
			r7Init(t, ws)
			r10Bare(t, filepath.Join(ws, ".git/worktrees/n.git"))
			return filepath.Join(ws, ".git/worktrees/n.git")
		}},
		{"bare inside a linked worktree's admin dir", func(t *testing.T, ws string) string {
			main := filepath.Join(ws, "main")
			os.MkdirAll(main, 0o755)
			r7Init(t, main)
			r7Git(t, main, "commit", "-q", "--allow-empty", "-m", "init")
			r7Git(t, main, "worktree", "add", "-q", "../wt")
			r10Bare(t, filepath.Join(main, ".git/worktrees/wt/n.git"))
			return filepath.Join(main, ".git/worktrees/wt/n.git")
		}},
		{"submodule-style git dir in .git/modules", func(t *testing.T, ws string) string {
			r7Init(t, ws)
			r10Bare(t, filepath.Join(ws, ".git/modules/m"))
			return filepath.Join(ws, ".git/modules/m")
		}},
		{"repository with a .git dir inside a bare repository", func(t *testing.T, ws string) string {
			r10Bare(t, filepath.Join(ws, "cache.git"))
			inner := filepath.Join(ws, "cache.git/src")
			os.MkdirAll(inner, 0o755)
			r7Init(t, inner)
			return filepath.Join(inner, ".git")
		}},
		{"gitdir: file inside a bare repository", func(t *testing.T, ws string) string {
			r10Bare(t, filepath.Join(ws, "cache.git"))
			admin := filepath.Join(t.TempDir(), "admin")
			r10Bare(t, admin)
			r7Write(t, filepath.Join(ws, "cache.git/src/.git"), "gitdir: "+admin+"\n", 0o644)
			return admin
		}},
		{"bare inside an external git dir", func(t *testing.T, ws string) string {
			admin := filepath.Join(t.TempDir(), "admin")
			r7Git(t, ws, "init", "-q", "--separate-git-dir", admin)
			r10Bare(t, filepath.Join(admin, "objects/x.git"))
			return filepath.Join(admin, "objects/x.git")
		}},
		{"bare reached through a git dir symlink", func(t *testing.T, ws string) string {
			r7Init(t, ws)
			other := filepath.Join(t.TempDir(), "other")
			r10Bare(t, filepath.Join(other, "deep.git"))
			r7Symlink(t, other, filepath.Join(ws, ".git/extra"))
			return filepath.Join(other, "deep.git")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ws := t.TempDir()
			nested := c.setup(t, ws)
			hooks := filepath.Join(ws, "hooks")
			os.MkdirAll(hooks, 0o755)
			r7Git(t, nested, "config", "core.hooksPath", hooks)
			r10HookStaysOut(t, ws, nested, "hooks/pre-commit")
		})
	}
	// An enclosing repository's git dir can nest one too.
	t.Run("bare inside an enclosing repository's git dir", func(t *testing.T) {
		outer := t.TempDir()
		r7Init(t, outer)
		ws := filepath.Join(outer, "sub")
		os.MkdirAll(filepath.Join(ws, "hooks"), 0o755)
		nested := filepath.Join(outer, ".git/modules/m")
		r10Bare(t, nested)
		r7Git(t, nested, "config", "core.hooksPath", filepath.Join(ws, "hooks"))
		r10HookStaysOut(t, ws, nested, "hooks/pre-commit")
	})
	// Found only while evaluating config: a bare repository inside an
	// outside hooks directory the workspace repository names.
	t.Run("bare inside a hooks dir the config names", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		outHooks := filepath.Join(t.TempDir(), "hooks")
		r10Bare(t, filepath.Join(outHooks, "n.git"))
		r7Git(t, ws, "config", "core.hooksPath", outHooks)
		os.MkdirAll(filepath.Join(ws, "hooks"), 0o755)
		nested := filepath.Join(outHooks, "n.git")
		r7Git(t, nested, "config", "core.hooksPath", filepath.Join(ws, "hooks"))
		r10HookStaysOut(t, ws, nested, "hooks/pre-commit")
	})
	// A nested repository whose hooks path does not exist yet refuses on
	// Linux (bwrap cannot keep a missing path from being created).
	t.Run("missing hooks dir of a nested bare repository", func(t *testing.T) {
		ws := t.TempDir()
		r10Bare(t, filepath.Join(ws, "cache.git"))
		r10Bare(t, filepath.Join(ws, "cache.git/child.git"))
		r7Git(t, filepath.Join(ws, "cache.git/child.git"), "config", "core.hooksPath", filepath.Join(ws, "nohooks"))
		marker := filepath.Join(t.TempDir(), "host-ran")
		out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("mkdir -p nohooks && "+r7WriteHook("nohooks/pre-commit", marker)))
		t.Logf("err=%v out=%q", err, out)
		if _, serr := os.Lstat(filepath.Join(ws, "nohooks/pre-commit")); serr == nil {
			t.Fatal("the command created the hooks dir a nested repository names")
		}
	})
	// Ordinary layouts still run.
	t.Run("nested bare repositories without delegation run", func(t *testing.T) {
		ws := t.TempDir()
		r10Bare(t, filepath.Join(ws, "cache.git"))
		r10Bare(t, filepath.Join(ws, "cache.git/child.git"))
		os.MkdirAll(filepath.Join(ws, "proj"), 0o755)
		r7Init(t, filepath.Join(ws, "proj"))
		out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo ok > proj/f && cat proj/f"))
		if err != nil || !strings.Contains(out, "ok") {
			t.Fatalf("refused: %v %q", err, out)
		}
	})
	t.Run("a repository with a real submodule runs", func(t *testing.T) {
		src := t.TempDir()
		r7Init(t, src)
		r7Git(t, src, "commit", "-q", "--allow-empty", "-m", "init")
		ws := t.TempDir()
		r7Init(t, ws)
		r7Git(t, ws, "-c", "protocol.file.allow=always", "submodule", "add", "-q", "file://"+src, "sub") // file:// clones without hard links (see the known cost of local clones)
		if _, err := os.Stat(filepath.Join(ws, ".git/modules/sub/HEAD")); err != nil {
			t.Skipf("no absorbed submodule git dir: %v", err)
		}
		out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo ok > sub/f && cat sub/f"))
		if err != nil || !strings.Contains(out, "ok") {
			t.Fatalf("refused: %v %q", err, out)
		}
		// The submodule's git dir is protected like the superproject's.
		marker := filepath.Join(t.TempDir(), "host-ran")
		out, err = builtinExec(ws, allowExec).Execute(context.Background(), execArgs(r7WriteHook(".git/modules/sub/hooks/pre-commit", marker)+"; echo done"))
		t.Logf("err=%v out=%q", err, out)
		if _, serr := os.Lstat(filepath.Join(ws, ".git/modules/sub/hooks/pre-commit")); serr == nil {
			t.Fatal("the command wrote a submodule hook")
		}
	})
}

// review finding, by class: every .git pointer file, commondir and gitdir
// file, config file and symlink hop the protection logic reads or follows
// refuses exec when it has a second hard link, wherever it is.
func TestExecEveryReadFileHardLinkRefused(t *testing.T) {
	requireExecSandbox(t)
	link := func(t *testing.T, from, to string) {
		t.Helper()
		os.MkdirAll(filepath.Dir(to), 0o755)
		if err := os.Link(from, to); err != nil {
			t.Skipf("hard link: %v", err)
		}
	}
	t.Run("enclosing repository's .git pointer file (reviewer)", func(t *testing.T) {
		outer := t.TempDir()
		admin := filepath.Join(t.TempDir(), "admin")
		r7Git(t, outer, "init", "-q", "--separate-git-dir", admin)
		ws := filepath.Join(outer, "sub")
		link(t, filepath.Join(outer, ".git"), filepath.Join(ws, "alias"))
		r9Refused(t, ws, outer, "printf 'gitdir: /nowhere\\n' > alias", "", "hard links", `workspace path "alias"`)
		if data, _ := os.ReadFile(filepath.Join(outer, ".git")); !strings.Contains(string(data), admin) {
			t.Fatalf("enclosing .git rewritten: %q", data)
		}
	})
	t.Run("enclosing .git symlink to a pointer file", func(t *testing.T) {
		outer, elsewhere := t.TempDir(), t.TempDir()
		admin := filepath.Join(elsewhere, "admin")
		r7Git(t, elsewhere, "init", "-q", "--separate-git-dir", admin)
		os.Remove(filepath.Join(elsewhere, ".git"))
		r7Write(t, filepath.Join(elsewhere, "ptr"), "gitdir: "+admin+"\n", 0o644)
		r7Symlink(t, filepath.Join(elsewhere, "ptr"), filepath.Join(outer, ".git"))
		ws := filepath.Join(outer, "sub")
		link(t, filepath.Join(elsewhere, "ptr"), filepath.Join(elsewhere, "alias"))
		os.MkdirAll(ws, 0o755)
		r9Refused(t, ws, outer, "true", "", "hard links", "symlink", "above the workspace")
	})
	t.Run("enclosing linked worktree's commondir", func(t *testing.T) {
		main := t.TempDir()
		r7Init(t, main)
		r7Git(t, main, "commit", "-q", "--allow-empty", "-m", "init")
		outer := filepath.Join(t.TempDir(), "wt")
		r7Git(t, main, "worktree", "add", "-q", outer)
		ws := filepath.Join(outer, "sub")
		link(t, filepath.Join(main, ".git/worktrees/wt/commondir"), filepath.Join(main, "alias"))
		os.MkdirAll(ws, 0o755)
		r9Refused(t, ws, outer, "true", "", "hard links", "commondir")
	})
	t.Run("nested .git pointer file inside a bare repository", func(t *testing.T) {
		ws := t.TempDir()
		r10Bare(t, filepath.Join(ws, "cache.git"))
		admin := filepath.Join(t.TempDir(), "admin")
		r10Bare(t, admin)
		r7Write(t, filepath.Join(ws, "cache.git/src/.git"), "gitdir: "+admin+"\n", 0o644)
		link(t, filepath.Join(ws, "cache.git/src/.git"), filepath.Join(ws, "alias"))
		r9Refused(t, ws, ws, "true", "", "hard links", `"alias"`)
	})
	t.Run("enclosing repository's config.worktree", func(t *testing.T) {
		outer := t.TempDir()
		r7Init(t, outer)
		r7Write(t, filepath.Join(outer, ".git/config.worktree"), "", 0o644)
		ws := filepath.Join(outer, "sub")
		link(t, filepath.Join(outer, ".git/config.worktree"), filepath.Join(outer, "alias"))
		os.MkdirAll(ws, 0o755)
		r9Refused(t, ws, outer, "true", "", "hard links", "the git directory named by")
	})
	t.Run("include reached through an outside symlink", func(t *testing.T) {
		ws, outside := t.TempDir(), t.TempDir()
		r7Init(t, ws)
		inc := filepath.Join(outside, "real.cfg")
		r7Write(t, inc, "", 0o644)
		r7Symlink(t, inc, filepath.Join(outside, "via"))
		r7Git(t, ws, "config", "include.path", filepath.Join(outside, "via"))
		link(t, inc, filepath.Join(outside, "alias"))
		r9Refused(t, ws, ws, "true", "", "hard links", "include.path")
	})
	t.Run("global config", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		global := filepath.Join(t.TempDir(), "gitconfig")
		r7Write(t, global, "", 0o644)
		t.Setenv("GIT_CONFIG_GLOBAL", global)
		link(t, global, global+"-alias")
		r9Refused(t, ws, ws, "true", "", "hard links", "GIT_CONFIG_GLOBAL")
	})
	t.Run("GIT_CONFIG_GLOBAL=/dev/null runs", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
		out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo ok"))
		if err != nil || out != "ok\n" {
			t.Fatalf("refused: %v %q", err, out)
		}
	})
	t.Run("enclosing separate git dir with single links runs", func(t *testing.T) {
		outer := t.TempDir()
		r7Git(t, outer, "init", "-q", "--separate-git-dir", filepath.Join(t.TempDir(), "admin"))
		ws := filepath.Join(outer, "sub")
		os.MkdirAll(ws, 0o755)
		out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo ok"))
		if err != nil || out != "ok\n" {
			t.Fatalf("refused: %v %q", err, out)
		}
	})
}

// A pointer file reached through a symlink is a pointer to git: an
// enclosing .git symlink to a gitdir: file leads to a git directory whose
// config is evaluated like any other.
func TestExecEnclosingGitSymlinkToPointerFile(t *testing.T) {
	requireExecSandbox(t)
	outer, elsewhere := t.TempDir(), t.TempDir()
	admin := filepath.Join(elsewhere, "admin")
	r10Bare(t, admin)
	r7Write(t, filepath.Join(elsewhere, "ptr"), "gitdir: "+admin+"\n", 0o644)
	r7Symlink(t, filepath.Join(elsewhere, "ptr"), filepath.Join(outer, ".git"))
	ws := filepath.Join(outer, "sub")
	os.MkdirAll(filepath.Join(ws, "hooks"), 0o755)
	r7Git(t, admin, "config", "core.hooksPath", filepath.Join(ws, "hooks"))
	r10HookStaysOut(t, ws, admin, "hooks/pre-commit")
}

// An enclosing .git symlink to a gitdir: file in the workspace: the file is
// a pointer git follows, so the command must not be able to rewrite it.
func TestExecEnclosingGitSymlinkToWorkspacePointer(t *testing.T) {
	requireExecSandbox(t)
	outer := t.TempDir()
	admin := filepath.Join(t.TempDir(), "admin")
	r10Bare(t, admin)
	ws := filepath.Join(outer, "sub")
	r7Write(t, filepath.Join(ws, "ptr"), "gitdir: "+admin+"\n", 0o644)
	r7Symlink(t, "sub/ptr", filepath.Join(outer, ".git"))
	out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("printf 'gitdir: /nowhere\\n' > ptr; echo done"))
	t.Logf("err=%v out=%q", err, out)
	if data, _ := os.ReadFile(filepath.Join(ws, "ptr")); !strings.Contains(string(data), admin) {
		t.Fatalf("the command rewrote the enclosing repository's pointer: %q", data)
	}
}

// The alternates file is read through the same reader as every other file:
// one it cannot read refuses exec rather than being taken as empty.
func TestExecAlternatesUnreadableFailsClosed(t *testing.T) {
	requireExecSandbox(t)
	if os.Getuid() == 0 {
		t.Skip("root ignores permissions")
	}
	ws := t.TempDir()
	r7Init(t, ws)
	alt := filepath.Join(ws, ".git", "objects", "info", "alternates")
	r7Write(t, alt, filepath.Join(t.TempDir(), "objects")+"\n", 0o000)
	t.Cleanup(func() { os.Chmod(alt, 0o644) })
	_, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo hi"))
	if err == nil || !strings.Contains(err.Error(), "alternates") {
		t.Fatalf("unreadable alternates not refused: %v", err)
	}
}
