//go:build darwin || linux

package embedded

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every limit on what protectGit inspects refuses exec when reached; none
// stops early and runs with part of the metadata unchecked.
func TestExecGitLimitsRefuse(t *testing.T) {
	requireExecSandbox(t)
	refused := func(t *testing.T, ws, want string) {
		t.Helper()
		_, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("touch ran"))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("limit not refused (want %q): %v", want, err)
		}
		assertAbsent(t, filepath.Join(ws, "ran"))
	}
	set := func(t *testing.T, p *int, v int) {
		old := *p
		*p = v
		t.Cleanup(func() { *p = old })
	}
	t.Run("git directories", func(t *testing.T) {
		set(t, &execMaxGitDirs, 3)
		ws := t.TempDir()
		for i := 0; i < 5; i++ {
			os.MkdirAll(filepath.Join(ws, fmt.Sprintf("r%d/.git", i)), 0o755)
		}
		refused(t, ws, "git directories")
	})
	t.Run("metadata entries", func(t *testing.T) {
		set(t, &execMaxGitMetaWalk, 5)
		ws := t.TempDir()
		r7Init(t, ws)
		refused(t, ws, "entries")
	})
	t.Run("include depth", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		r7Git(t, ws, "config", "include.path", "../inc0.cfg")
		for i := 0; i < 12; i++ {
			r7Write(t, filepath.Join(ws, fmt.Sprintf("inc%d.cfg", i)), fmt.Sprintf("[include]\n\tpath = inc%d.cfg\n", i+1), 0o644)
		}
		refused(t, ws, "nest more than")
	})
	t.Run("alternates depth", func(t *testing.T) {
		set(t, &execMaxAltDepth, 2)
		ws := t.TempDir()
		r7Init(t, ws)
		prev := filepath.Join(ws, ".git/objects")
		for i := 0; i < 4; i++ {
			next := filepath.Join(t.TempDir(), "o")
			os.MkdirAll(next, 0o755)
			r7Write(t, filepath.Join(prev, "info/alternates"), next+"\n", 0o644)
			prev = next
		}
		refused(t, ws, "alternates nested")
	})
	t.Run("symlink hops", func(t *testing.T) {
		ws, outside := t.TempDir(), t.TempDir()
		r7Init(t, ws)
		for i := 0; i < execMaxSymlinkHops+2; i++ {
			r7Symlink(t, fmt.Sprintf("l%d", i+1), filepath.Join(outside, fmt.Sprintf("l%d", i)))
		}
		r7Git(t, ws, "config", "core.hooksPath", filepath.Join(outside, "l0"))
		refused(t, ws, "too many symlinks")
	})
}

// The resolver applies ".." to the directory reached, pins the workspace
// directories it passes through, and refuses hops it cannot keep fixed.
func TestExecPathResolver(t *testing.T) {
	ws, outside := t.TempDir(), t.TempDir()
	root, _ := filepath.EvalSymlinks(ws)
	os.MkdirAll(filepath.Join(ws, "sub"), 0o755)
	r7Symlink(t, filepath.Join(ws, "sub"), filepath.Join(outside, "link"))
	r, err := newPathResolver(root)
	if err != nil {
		t.Fatal(err)
	}
	hp, err := r.resolve(filepath.Join(outside, "link")+"/../hooks", nil)
	if err != nil || !hp.inside || hp.exists || hp.path != root+"/hooks" {
		t.Fatalf("outside/link/../hooks = %+v %v, want missing %s/hooks", hp, err, root)
	}
	if len(r.pins) != 1 || r.pins[0] != root+"/sub" {
		t.Fatalf("pins = %v, want [%s/sub]", r.pins, root)
	}
	r7Symlink(t, "sub", filepath.Join(ws, "alias"))
	if _, err := r.resolve(root+"/alias/x", nil); err == nil {
		t.Fatal("a hop through a workspace symlink was not refused")
	}
	if _, err := r.resolve(root+"/nope/../x", nil); err == nil {
		t.Fatal("a missing workspace component followed by .. was not refused")
	}

}
