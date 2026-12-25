package embedded

import (
	"os"
	"path/filepath"
	"testing"
)

// Round 15 fix cycle 3 (Astra on 39a2f04, marker class): the macOS marker
// pair lives in Eyrie's private marker directory, which no workspace may
// contain or lie inside, on every OS (the guard is shared).
func TestRound15MarkerDirOutsideEveryWorkspace(t *testing.T) {
	requireExecSandbox(t)
	t.Run("workspace inside the marker directory", func(t *testing.T) {
		home, _ := r15Home(t)
		ws := filepath.Join(home, ".eyrie", "exec-marks", "w")
		os.MkdirAll(ws, 0o700)
		r15WantRefused(t, ws, "the workspace is inside Eyrie's exec marker directory")
	})
	t.Run("workspace is the marker directory", func(t *testing.T) {
		home, _ := r15Home(t)
		ws := filepath.Join(home, ".eyrie", "exec-marks")
		os.MkdirAll(ws, 0o700)
		r15WantRefused(t, ws, "Eyrie's exec marker directory")
	})
	t.Run("workspace reaching it through a symlink", func(t *testing.T) {
		home, _ := r15Home(t)
		os.MkdirAll(filepath.Join(home, ".eyrie", "exec-marks", "w"), 0o700)
		link := filepath.Join(t.TempDir(), "in")
		if err := os.Symlink(filepath.Join(home, ".eyrie", "exec-marks", "w"), link); err != nil {
			t.Fatal(err)
		}
		r15WantRefused(t, link, "the workspace is inside Eyrie's exec marker directory")
	})
}
