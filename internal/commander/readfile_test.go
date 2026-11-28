package commander

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func readFileFixture(t *testing.T) (root, outside string, tool Tool) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(base, "root")
	outside = filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(root, "docs"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(root, "docs", "a.txt"), []byte("inside"), 0o644)
	os.WriteFile(filepath.Join(outside, "a.txt"), []byte("SECRET"), 0o644)
	return root, outside, readFileTool([]string{root})
}

func read(t *testing.T, tool Tool, p string) (string, error) {
	t.Helper()
	return tool.Execute(context.Background(), map[string]any{"path": p})
}

func TestReadFileInsideRoot(t *testing.T) {
	root, _, tool := readFileFixture(t)
	got, err := read(t, tool, filepath.Join(root, "docs", "a.txt"))
	if err != nil || got != "inside" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestReadFileRefusesOutside(t *testing.T) {
	root, outside, tool := readFileFixture(t)
	for _, p := range []string{
		filepath.Join(outside, "a.txt"),
		filepath.Join(root, "..", "outside", "a.txt"),
		root, // the root itself is not a file
		"relative.txt",
	} {
		if got, err := read(t, tool, p); err == nil || strings.Contains(got, "SECRET") {
			t.Errorf("%s: %q %v", p, got, err)
		}
	}
}

// Codex #524 P1: a directory under the root replaced by a symlink to
// outside (the swap the old check-then-open allowed) is refused at open.
func TestReadFileSymlinkedComponentRefused(t *testing.T) {
	root, outside, tool := readFileFixture(t)
	if err := os.RemoveAll(filepath.Join(root, "docs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "docs")); err != nil {
		t.Fatal(err)
	}
	got, err := read(t, tool, filepath.Join(root, "docs", "a.txt"))
	if err == nil || strings.Contains(got, "SECRET") {
		t.Fatalf("read through a symlinked component: %q %v", got, err)
	}
}

// A relative symlink that stays inside the root still works. An absolute
// one is refused even when it points inside: os.Root treats any absolute
// link as an escape, which is stricter than needed and safe.
func TestReadFileInternalSymlinks(t *testing.T) {
	root, _, tool := readFileFixture(t)
	if err := os.Symlink("docs", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if got, err := read(t, tool, filepath.Join(root, "alias", "a.txt")); err != nil || got != "inside" {
		t.Errorf("relative internal link: %q %v", got, err)
	}
	if err := os.Symlink(filepath.Join(root, "docs"), filepath.Join(root, "abs")); err != nil {
		t.Fatal(err)
	}
	if _, err := read(t, tool, filepath.Join(root, "abs", "a.txt")); err == nil {
		t.Error("absolute link accepted; os.Root semantics changed, re-check the escape test")
	}
}

// Codex #524 P1, the race itself: the path is checked while docs/ is a
// real directory, then docs/ is swapped for a symlink to outside before
// the open. The read must not return the outside file.
func TestReadFileSwapAfterCheckRefused(t *testing.T) {
	root, outside, tool := readFileFixture(t)
	readFileAfterCheck = func() {
		os.RemoveAll(filepath.Join(root, "docs"))
		os.Symlink(outside, filepath.Join(root, "docs"))
	}
	t.Cleanup(func() { readFileAfterCheck = nil })
	got, err := read(t, tool, filepath.Join(root, "docs", "a.txt"))
	if err == nil || strings.Contains(got, "SECRET") {
		t.Fatalf("read after a swap: %q %v", got, err)
	}
}

// Codex #536 P1: replacing the allowed root itself (or an ancestor) after
// the tool is built must not redirect reads; the tool keeps the directory
// it opened.
func TestReadFileRootReplacedRefused(t *testing.T) {
	root, outside, tool := readFileFixture(t)
	// Move the real root away and put a symlink to outside in its place.
	if err := os.Rename(root, root+".orig"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, root); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(outside, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(outside, "docs", "a.txt"), []byte("SECRET"), 0o644)
	got, err := read(t, tool, filepath.Join(root, "docs", "a.txt"))
	if strings.Contains(got, "SECRET") {
		t.Fatalf("read followed a replaced root: %q %v", got, err)
	}
	// The handle still points at the original directory.
	if got != "inside" {
		t.Logf("after root replacement: %q %v (original tree still read)", got, err)
	}
}

// Codex #548 P2: a FIFO (no writer) is refused, not opened and waited on.
func TestReadFileFIFORefusedWithoutBlocking(t *testing.T) {
	root, _, tool := readFileFixture(t)
	fifo := filepath.Join(root, "docs", "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() { _, err := read(t, tool, fifo); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("fifo: %v", err)
		}
	case <-time.After(3 * time.Second):
		// Unblock the stuck open so the test process can exit.
		if w, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil {
			w.Close()
		}
		t.Fatal("read_file blocked on a FIFO")
	}
	// A directory is refused the same way.
	if _, err := read(t, tool, filepath.Join(root, "docs")); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("directory: %v", err)
	}
}
