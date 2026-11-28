//go:build unix

package gitsafe

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExecMarkDirPrivate(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root owns everything")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	t.Cleanup(SetStateRootForTesting(root))
	t.Setenv("TMPDIR", root) // never under TMPDIR's own layout: always <state>/exec-marks
	d, err := ExecMarkDir()
	if err != nil || d != filepath.Join(root, "exec-marks") {
		t.Fatalf("ExecMarkDir = %q, %v", d, err)
	}
	os.Chmod(d, 0o755)
	if _, err := ExecMarkDir(); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(d); fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode %v, want 0700", fi.Mode().Perm())
	}
	dirs, err := ExecStateDirs()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range dirs {
		if s.Path == d && s.RefuseInside {
			found = true
		}
	}
	if !found {
		t.Fatalf("ExecStateDirs does not guard the marker directory (inside included): %+v", dirs)
	}
	// A link in its place (pointing anywhere, e.g. into a workspace) refuses.
	os.RemoveAll(d)
	ws := t.TempDir()
	if err := os.Symlink(ws, d); err != nil {
		t.Fatal(err)
	}
	if _, err := ExecMarkDir(); err == nil || !strings.Contains(err.Error(), "not a private directory") {
		t.Fatalf("symlinked marker directory: err=%v", err)
	}
}
