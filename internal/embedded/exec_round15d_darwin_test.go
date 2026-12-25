//go:build darwin && cgo

package embedded

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Round 15 fix cycle 3 (Astra on 39a2f04): the process marker pair lives in
// Eyrie's TMPDIR. When that lies inside the workspace, the workspace grant
// let the call see both markers, so contains() rejected the call's own
// processes and a detached child that closed its output outlived the call.
// The pair now lives in Eyrie's private marker directory (never TMPDIR), and
// the profile also denies the negative marker and writes to the marker
// directory last.
func TestRound15MarkerDeniedLast(t *testing.T) {
	ws := t.TempDir()
	in, out := filepath.Join(ws, "tmp", "m", "in"), filepath.Join(ws, "tmp", "m", "out")
	p := darwinExecProfile(ws, &gitProtection{root: ws}, in, out)
	lines := strings.Split(strings.TrimSpace(p), "\n")
	if n := len(lines); n < 2 || !strings.Contains(lines[n-2], `(deny file-read* (literal "`+out+`"))`) ||
		!strings.Contains(lines[n-1], `(deny file-write* (subpath "`+filepath.Dir(out)+`"))`) {
		t.Fatalf("profile does not end with the marker denies:\n%s", strings.Join(lines[max(0, len(lines)-3):], "\n"))
	}
}

func TestRound15TmpdirInsideWorkspaceNoSurvivor(t *testing.T) {
	requireExecSandbox(t)
	ws := t.TempDir()
	tmp := filepath.Join(ws, "tmp")
	r7Write(t, filepath.Join(tmp, ".keep"), "", 0o644)
	t.Setenv("TMPDIR", tmp)
	tool := builtinExec(ws, allowExec)
	out, err := tool.Execute(t.Context(), execArgs("nohup sh -c 'sleep 1; touch late-tmpdir' >/dev/null 2>&1 </dev/null & echo started"))
	if err != nil || !strings.Contains(out, "started") {
		t.Fatalf("command failed: err=%v output=%q", err, out)
	}
	time.Sleep(2500 * time.Millisecond)
	assertAbsent(t, filepath.Join(ws, "late-tmpdir"))
}

// The marker pair is made in Eyrie's private marker directory, never under
// TMPDIR (which may lie inside a workspace).
func TestRound15MarkerNotUnderTmpdir(t *testing.T) {
	home, _ := r15Home(t)
	tmp := filepath.Join(t.TempDir(), "tmp")
	r7Write(t, filepath.Join(tmp, ".keep"), "", 0o644)
	t.Setenv("TMPDIR", tmp)
	m, err := newExecMark()
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()
	want := filepath.Join(home, ".eyrie", "exec-marks") + string(filepath.Separator)
	for _, p := range []string{m.allowed, m.denied} {
		if !strings.HasPrefix(p, want) || strings.HasPrefix(p, tmp) {
			t.Fatalf("marker %q not in the private marker directory %q", p, want)
		}
	}
	if fi, err := os.Stat(m.dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("marker dir mode: %v %v", fi, err)
	}
}
