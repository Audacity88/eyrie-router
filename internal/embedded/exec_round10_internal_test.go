//go:build darwin || linux

package embedded

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// Astra 8922131 #1, by class: every file the protection logic reads, and
// every symlink it follows on the way, goes through readGitFile or
// pathResolver.resolve, and either refuses a second hard link.
func TestExecGitFileReaderRefusesHardLinks(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	link := func(from, to string) {
		if err := os.Link(from, to); err != nil {
			t.Skipf("hard link: %v", err)
		}
	}
	single := write("single", "gitdir: /x\n")
	if data, ok, err := readGitFile(single, "test"); err != nil || !ok || string(data) != "gitdir: /x\n" {
		t.Fatalf("single link: %q %v %v", data, ok, err)
	}
	if _, ok, err := readGitFile(filepath.Join(dir, "missing"), "test"); err != nil || ok {
		t.Fatalf("missing: %v %v", ok, err)
	}
	if _, ok, err := readGitFile(filepath.Join(single, "under"), "test"); err != nil || ok {
		t.Fatalf("under a file: %v %v", ok, err)
	}
	if _, ok, err := readGitFile("/dev/null", "test"); err != nil || !ok {
		t.Fatalf("/dev/null: %v %v", ok, err)
	}
	if _, _, err := readGitFile(dir, "test"); err == nil {
		t.Fatal("a directory read as a file")
	}
	two := write("two", "x")
	link(two, filepath.Join(dir, "two-alias"))
	refused := func(name, path, want string) {
		t.Helper()
		_, _, err := readGitFile(path, "test")
		if err == nil || !strings.Contains(err.Error(), "hard links") || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: not refused naming %s: %v", name, want, err)
		}
	}
	refused("hard-linked file", two, "test")
	// Reached through a symlink chain: the file opened is what counts.
	os.Symlink(two, filepath.Join(dir, "l1"))
	os.Symlink("l1", filepath.Join(dir, "l2"))
	refused("through two symlinks", filepath.Join(dir, "l2"), "test")
	// A symlink with a second name.
	os.Symlink(single, filepath.Join(dir, "sl"))
	// linkat without AT_SYMLINK_FOLLOW links the symlink itself on both
	// platforms (link(2) follows it on macOS).
	if err := unix.Linkat(unix.AT_FDCWD, filepath.Join(dir, "sl"), unix.AT_FDCWD, filepath.Join(dir, "sl-alias"), 0); err != nil {
		t.Fatalf("hard-link a symlink: %v", err)
	}
	if info, err := os.Lstat(filepath.Join(dir, "sl-alias")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("sl-alias is not a symlink: %v", err)
	}
	refused("hard-linked symlink", filepath.Join(dir, "sl"), "test")
	// readPointer, used for every .git, commondir and gitdir file.
	if _, _, err := readPointer(two, "test", "gitdir:"); err == nil || !strings.Contains(err.Error(), "hard links") {
		t.Fatalf("readPointer: %v", err)
	}

	// The resolver: a hop or an end with a second link refuses.
	r, err := newPathResolver(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.resolve(two, nil); err == nil || !strings.Contains(err.Error(), "hard links") {
		t.Fatalf("resolve to a hard-linked file: %v", err)
	}
	if _, err := r.resolve(filepath.Join(dir, "l2"), nil); err == nil || !strings.Contains(err.Error(), "hard links") {
		t.Fatalf("resolve through symlinks to a hard-linked file: %v", err)
	}
	if _, err := r.resolve(single, nil); err != nil {
		t.Fatalf("resolve single: %v", err)
	}
	// A hop that is itself a hard-linked symlink, to a single-link file.
	if _, err := r.resolve(filepath.Join(dir, "sl"), nil); err == nil || !strings.Contains(err.Error(), "hard links") {
		t.Fatalf("resolve through a hard-linked symlink: %v", err)
	}
}
