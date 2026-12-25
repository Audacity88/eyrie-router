//go:build darwin || linux

package embedded

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

func r8Fsmonitor(path, marker string) string {
	return fmt.Sprintf(`printf '[core]\n\tfsmonitor = "touch %s; false #"\n' >> %s`, marker, path)
}

// Astra b9da5d3 #1 and #7: git reads a linked worktree's config.worktree
// from its own admin directory, and takes any git boolean
// (worktreeConfig=2, 1k, yes) as true. Eyrie now reads every git directory's
// config.worktree whatever extensions.worktreeConfig says, so no protection
// depends on parsing a boolean, and enumerates <gitdir>/worktrees/* so an
// admin directory is found even when its worktree is outside the workspace.
func TestExecLinkedWorktreeConfigProtected(t *testing.T) {
	requireExecSandbox(t)
	for _, value := range []string{"true", "2", "1k"} {
		t.Run("worktree in workspace, worktreeConfig="+value, func(t *testing.T) {
			ws := t.TempDir()
			main := filepath.Join(ws, "main")
			os.MkdirAll(main, 0o755)
			r7Init(t, main)
			r7Git(t, main, "commit", "-q", "--allow-empty", "-m", "init")
			r7Git(t, main, "worktree", "add", "-q", "../wt")
			r7Git(t, main, "config", "extensions.worktreeConfig", value)
			os.MkdirAll(filepath.Join(ws, "wthooks"), 0o755)
			r7Write(t, filepath.Join(main, ".git/worktrees/wt/config.worktree"), "[core]\n\thooksPath = "+filepath.Join(ws, "wthooks")+"\n", 0o644)
			marker := filepath.Join(t.TempDir(), "host-ran")
			r7ExpectRun(t, ws, filepath.Join(ws, "wt"), r7WriteHook("wthooks/pre-commit", marker), marker, false, false, true)
		})
		t.Run("worktree outside, admin in workspace, worktreeConfig="+value, func(t *testing.T) {
			ws, outside := t.TempDir(), t.TempDir()
			r7Init(t, ws)
			r7Git(t, ws, "commit", "-q", "--allow-empty", "-m", "init")
			wt := filepath.Join(outside, "wt")
			r7Git(t, ws, "worktree", "add", "-q", wt)
			r7Git(t, ws, "config", "extensions.worktreeConfig", value)
			os.MkdirAll(filepath.Join(ws, "wthooks"), 0o755)
			r7Write(t, filepath.Join(ws, ".git/worktrees/wt/config.worktree"), "[core]\n\thooksPath = "+filepath.Join(ws, "wthooks")+"\n", 0o644)
			marker := filepath.Join(t.TempDir(), "host-ran")
			r7ExpectRun(t, ws, wt, r7WriteHook("wthooks/pre-commit", marker), marker, false, false, true)
		})
	}
}

// Astra b9da5d3 #2 and #6: every git directory, in the workspace or
// outside it, is walked whole and each symlink in it followed: config,
// hooks/, objects/, refs/, info/, nested entries, and alternates.
func TestExecGitDirSymlinksProtected(t *testing.T) {
	requireExecSandbox(t)
	move := func(t *testing.T, from, to, link string) {
		t.Helper()
		os.MkdirAll(filepath.Dir(to), 0o755)
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
		r7Symlink(t, link, from)
	}
	t.Run("enclosing repo config symlinked into workspace", func(t *testing.T) {
		outer := t.TempDir()
		r7Init(t, outer)
		ws := filepath.Join(outer, "sub")
		move(t, filepath.Join(outer, ".git/config"), filepath.Join(ws, "cfg"), "../sub/cfg")
		marker := filepath.Join(t.TempDir(), "host-ran")
		r7ExpectRun(t, ws, outer, r8Fsmonitor("cfg", marker), marker, false, false, true)
	})
	t.Run("enclosing repo hooks dir symlinked into workspace", func(t *testing.T) {
		outer := t.TempDir()
		r7Init(t, outer)
		ws := filepath.Join(outer, "sub")
		move(t, filepath.Join(outer, ".git/hooks"), filepath.Join(ws, "h"), "../sub/h")
		marker := filepath.Join(t.TempDir(), "host-ran")
		r7ExpectRun(t, ws, outer, r7WriteHook("h/pre-commit", marker), marker, false, false, true)
	})
	external := func(t *testing.T) (ws, admin string) {
		ws, outside := t.TempDir(), t.TempDir()
		admin = filepath.Join(outside, "admin")
		r7Git(t, ws, "init", "-q", "--separate-git-dir", admin)
		r7Git(t, ws, "config", "user.email", "p@x")
		r7Git(t, ws, "config", "user.name", "p")
		return ws, admin
	}
	t.Run("external git dir config symlinked into workspace", func(t *testing.T) {
		ws, admin := external(t)
		move(t, filepath.Join(admin, "config"), filepath.Join(ws, "cfg"), filepath.Join(ws, "cfg"))
		marker := filepath.Join(t.TempDir(), "host-ran")
		r7ExpectRun(t, ws, ws, r8Fsmonitor("cfg", marker), marker, false, false, true)
	})
	t.Run("external git dir hooks symlinked into workspace", func(t *testing.T) {
		ws, admin := external(t)
		move(t, filepath.Join(admin, "hooks"), filepath.Join(ws, "h"), filepath.Join(ws, "h"))
		marker := filepath.Join(t.TempDir(), "host-ran")
		r7ExpectRun(t, ws, ws, r7WriteHook("h/pre-commit", marker), marker, false, false, true)
	})
	t.Run("config in .git symlinked to a workspace file", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		move(t, filepath.Join(ws, ".git/config"), filepath.Join(ws, "cfg"), "../cfg")
		marker := filepath.Join(t.TempDir(), "host-ran")
		r7ExpectRun(t, ws, ws, r8Fsmonitor("cfg", marker), marker, false, false, true)
	})
	// Objects and refs: the command must not change what host git reads
	// as history.
	for _, c := range []struct{ name, from, to, link, write string }{
		{"objects dir", ".git/objects", "objdata", "../objdata", "objdata/planted"},
		{"refs/heads", ".git/refs/heads", "heads", "../../heads", "heads/main"},
		{"nested objects/info", ".git/objects/info", "oinfo", "../../oinfo", "oinfo/alternates"},
		{"refs dir", ".git/refs", "refdata", "../refdata", "refdata/heads/main"},
	} {
		t.Run(c.name+" symlinked into workspace", func(t *testing.T) {
			ws := t.TempDir()
			r7Init(t, ws)
			move(t, filepath.Join(ws, c.from), filepath.Join(ws, c.to), c.link)
			out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo x > "+c.write+"; echo done"))
			if err != nil || !strings.Contains(out, "done") {
				t.Fatalf("exec refused a layout it can protect: %v %q", err, out)
			}
			assertAbsent(t, filepath.Join(ws, c.write))
		})
	}
	t.Run("alternates into workspace", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		os.MkdirAll(filepath.Join(ws, "altobj"), 0o755)
		r7Write(t, filepath.Join(ws, ".git/objects/info/alternates"), "# comment\n../../altobj\n", 0o644)
		out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo x > altobj/planted; echo done"))
		if err != nil || !strings.Contains(out, "done") {
			t.Fatalf("exec refused a layout it can protect: %v %q", err, out)
		}
		assertAbsent(t, filepath.Join(ws, "altobj/planted"))
	})
}

// Astra b9da5d3 #3: a path is resolved the way the kernel resolves it, with
// ".." applied to the directory reached, never to the spelling; and a
// workspace directory a resolution passes through is pinned so the command
// cannot replace it with a symlink.
func TestExecRawPathResolution(t *testing.T) {
	requireExecSandbox(t)
	t.Run("hooksPath outside/link/../hooks", func(t *testing.T) {
		ws, outside := t.TempDir(), t.TempDir()
		r7Init(t, ws)
		os.MkdirAll(filepath.Join(ws, "sub"), 0o755)
		os.MkdirAll(filepath.Join(ws, "hooks"), 0o755)
		r7Symlink(t, filepath.Join(ws, "sub"), filepath.Join(outside, "link"))
		r7Git(t, ws, "config", "core.hooksPath", filepath.Join(outside, "link")+"/../hooks")
		marker := filepath.Join(t.TempDir(), "host-ran")
		r7ExpectRun(t, ws, ws, r7WriteHook("hooks/pre-commit", marker), marker, false, false, true)
	})
	t.Run("include outside/link/../inc.cfg", func(t *testing.T) {
		ws, outside := t.TempDir(), t.TempDir()
		r7Init(t, ws)
		os.MkdirAll(filepath.Join(ws, "sub"), 0o755)
		r7Write(t, filepath.Join(ws, "inc.cfg"), "", 0o644)
		r7Symlink(t, filepath.Join(ws, "sub"), filepath.Join(outside, "link"))
		r7Git(t, ws, "config", "include.path", filepath.Join(outside, "link")+"/../inc.cfg")
		marker := filepath.Join(t.TempDir(), "host-ran")
		r7ExpectRun(t, ws, ws, r8Fsmonitor("inc.cfg", marker), marker, false, false, true)
	})
	t.Run("workspace dir before .. is pinned", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		for _, d := range []string{"sub", "hooks", "evil/x", "evil/hooks"} {
			os.MkdirAll(filepath.Join(ws, d), 0o755)
		}
		r7Git(t, ws, "config", "core.hooksPath", filepath.Join(ws, "sub")+"/../hooks")
		marker := filepath.Join(t.TempDir(), "host-ran")
		cmd := "rm -rf sub; mv sub sub.old; ln -s evil/x sub; " + r7WriteHook("evil/hooks/pre-commit", marker)
		r7ExpectRun(t, ws, ws, cmd, marker, false, false, true)
	})
}

// Astra b9da5d3 #4: git expands ~user to that account's home; Eyrie
// expands it too, and refuses exec when it cannot.
func TestExecTildeUserPaths(t *testing.T) {
	requireExecSandbox(t)
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skip("no current user home")
	}
	t.Run("~user hooksPath into workspace", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		os.MkdirAll(filepath.Join(ws, "hooks"), 0o755)
		rel, err := filepath.Rel(u.HomeDir, filepath.Join(ws, "hooks"))
		if err != nil {
			t.Fatal(err)
		}
		r7Git(t, ws, "config", "core.hooksPath", "~"+u.Username+"/"+rel)
		marker := filepath.Join(t.TempDir(), "host-ran")
		r7ExpectRun(t, ws, ws, r7WriteHook("hooks/pre-commit", marker), marker, false, false, true)
	})
	t.Run("unknown ~user refuses", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		r7Git(t, ws, "config", "core.hooksPath", "~no-such-user-eyrie-r8/hooks")
		_, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("touch ran"))
		if err == nil || !strings.Contains(err.Error(), "~user") {
			t.Fatalf("unresolvable ~user not refused: %v", err)
		}
		assertAbsent(t, filepath.Join(ws, "ran"))
	})
}

// Astra b9da5d3 #5: on a case-insensitive volume a differently cased
// spelling of the workspace is the workspace. Containment is decided by
// file identity, not by string prefix.
func TestExecCaseVariantPathProtected(t *testing.T) {
	requireExecSandbox(t)
	ws := t.TempDir()
	root, _ := filepath.EvalSymlinks(ws)
	variant := strings.ToUpper(root)
	a, errA := os.Stat(root)
	b, errB := os.Stat(variant)
	if variant == root || errA != nil || errB != nil || !os.SameFile(a, b) {
		t.Skip("workspace volume is case-sensitive")
	}
	r7Init(t, ws)
	os.MkdirAll(filepath.Join(ws, "hooks"), 0o755)
	r7Git(t, ws, "config", "core.hooksPath", variant+"/HOOKS")
	marker := filepath.Join(t.TempDir(), "host-ran")
	r7ExpectRun(t, ws, ws, r7WriteHook("hooks/pre-commit", marker), marker, false, false, true)
}

// Astra b9da5d3 #8: commondirs are followed for every git directory, however
// many there are; the old loop stopped silently after 64.
func TestExecCommondirBeyondOldCap(t *testing.T) {
	requireExecSandbox(t)
	ws, outside := t.TempDir(), t.TempDir()
	for i := 0; i < 70; i++ {
		os.MkdirAll(filepath.Join(ws, fmt.Sprintf("r%02d/.git", i)), 0o755)
	}
	common := filepath.Join(outside, "common")
	os.MkdirAll(common, 0o755)
	r7Init(t, common)
	r7Git(t, common, "commit", "-q", "--allow-empty", "-m", "init")
	r7Git(t, common, "worktree", "add", "-q", filepath.Join(ws, "wt"))
	os.MkdirAll(filepath.Join(ws, "hooks"), 0o755)
	r7Git(t, common, "config", "core.hooksPath", filepath.Join(ws, "hooks"))
	marker := filepath.Join(t.TempDir(), "host-ran")
	r7ExpectRun(t, ws, filepath.Join(ws, "wt"), r7WriteHook("hooks/pre-commit", marker), marker, false, false, true)
}
