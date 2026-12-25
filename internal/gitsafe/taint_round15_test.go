package gitsafe

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// Round 15 (ZeroClaw TS-1): a record Eyrie cannot read keeps its own
// workspace refused and breaks nothing else; records are written
// atomically into a 0700 directory; overlap is decided by file identity.

func TestTaintCorruptRecord(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	tdir := filepath.Join(dir, "taint")
	defer SetTaintDirForTesting(tdir)()
	os.MkdirAll(tdir, 0o700)
	ws := filepath.Join(dir, "ws")
	other := filepath.Join(dir, "other")
	os.MkdirAll(filepath.Join(ws, "sub"), 0o755)
	os.MkdirAll(other, 0o755)
	if err := os.WriteFile(taintFile(tdir, ws), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A name Eyrie never writes names no workspace.
	os.WriteFile(filepath.Join(tdir, "000000000000000000000000x.json"), []byte("{"), 0o600)
	os.WriteFile(filepath.Join(tdir, "x.json"), []byte("{"), 0o600)
	for _, p := range []string{ws, filepath.Join(ws, "sub")} {
		var te *TaintedError
		if err := CheckTainted(p); !errors.As(err, &te) || te.Taint.Workspace != ws || !strings.Contains(err.Error(), "unreadable") {
			t.Errorf("CheckTainted(%s) = %v; want refused by the corrupt record", p, err)
		}
	}
	if err := CheckTainted(other); err != nil {
		t.Errorf("a corrupt record refused an unrelated workspace: %v", err)
	}
	taints, err := Taints()
	if err != nil || len(taints) != 3 {
		t.Fatalf("Taints() = %d records, %v; want the 3 unreadable ones listed", len(taints), err)
	}
	if found, err := ClearTaint(ws); !found || err != nil {
		t.Fatalf("clear of the corrupt record: %v %v", found, err)
	}
	if err := CheckTainted(ws); err != nil {
		t.Fatalf("after clear: %v", err)
	}
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		return
	}
	// A record that cannot be read (no permission) is the same case.
	if _, err := MarkTainted(ws, "x"); err != nil {
		t.Fatal(err)
	}
	os.Chmod(taintFile(tdir, ws), 0o000)
	defer os.Chmod(taintFile(tdir, ws), 0o600)
	SetTaintDirForTesting(tdir) // restart: memory marks are gone
	if err := CheckTainted(ws); err == nil {
		t.Error("unreadable record did not refuse its workspace")
	}
	if err := CheckTainted(other); err != nil {
		t.Errorf("unreadable record refused an unrelated workspace: %v", err)
	}
}

func TestTaintRecordAtomicPrivate(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	tdir := filepath.Join(dir, "taint")
	os.MkdirAll(tdir, 0o755)
	defer SetTaintDirForTesting(tdir)()
	ws := filepath.Join(dir, "ws")
	os.Mkdir(ws, 0o755)
	for i := 0; i < 3; i++ {
		if _, err := MarkTainted(ws, "x"); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(tdir)
	if len(entries) != 1 || entries[0].Name() != filepath.Base(taintFile(tdir, ws)) {
		t.Fatalf("taint directory holds %v; want exactly the one record (no temporary files)", entries)
	}
	if info, _ := os.Stat(tdir); info.Mode().Perm() != 0o700 {
		t.Fatalf("taint directory mode %v; want 0700", info.Mode().Perm())
	}
}

// A tainted workspace spelled another way (a symlinked parent, another
// letter case on a case-insensitive volume) is still refused.
func TestTaintIdentityMatch(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	defer SetTaintDirForTesting(filepath.Join(dir, "taint"))()
	ws := filepath.Join(dir, "Proj")
	os.MkdirAll(filepath.Join(ws, "sub"), 0o755)
	if _, err := MarkTainted(ws, "x"); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "l")
	os.Symlink(dir, link)
	for _, p := range []string{filepath.Join(link, "Proj"), filepath.Join(link, "Proj", "sub"), link} {
		if err := CheckTainted(p); err == nil {
			t.Errorf("CheckTainted(%s) accepted an alias of a tainted workspace", p)
		}
	}
	alt := filepath.Join(dir, "proj")
	a, aerr := os.Stat(alt)
	w, _ := os.Stat(ws)
	if aerr != nil || !os.SameFile(a, w) {
		t.Log("volume is case-sensitive; letter-case case skipped")
		return
	}
	// canonical() keeps the spelling; only identity can match it.
	for _, p := range []string{alt, filepath.Join(alt, "sub")} {
		if err := CheckTainted(p); err == nil {
			t.Errorf("CheckTainted(%s) accepted a letter-case spelling of a tainted workspace", p)
		}
	}
}

func TestExecStateDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	defer SetTaintDirForTesting(filepath.Join(home, "t"))()
	dirs, err := ExecStateDirs()
	if err != nil || len(dirs) != 3 {
		t.Fatalf("ExecStateDirs() = %v, %v", dirs, err)
	}
	if dirs[0].Path != filepath.Join(home, "t") || !dirs[0].RefuseInside {
		t.Errorf("taint dir entry %+v does not follow the live taint directory", dirs[0])
	}
	if dirs[1].Path != filepath.Join(home, ".eyrie") || dirs[1].RefuseInside {
		t.Errorf("state dir entry %+v", dirs[1])
	}
	if dirs[2].Path != filepath.Join(home, ".eyrie", "exec-marks") || !dirs[2].RefuseInside {
		t.Errorf("marker dir entry %+v", dirs[2])
	}
}

// Round 15 fix cycle 1 (Astra on d250df1 #2): a refusal describes the
// marked folder only relative to the refused workspace; it never spells a
// path outside it, and a reason that could is withheld. Detail (operator
// CLI) keeps the full text.
func TestTaintRefusalDoesNotSpellOutsidePaths(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	defer SetTaintDirForTesting(filepath.Join(dir, "taint"))()
	marked := filepath.Join(dir, "SECRET-marked")
	inner := filepath.Join(marked, "proj")
	holder := filepath.Join(dir, "holder")
	os.MkdirAll(inner, 0o755)
	os.MkdirAll(filepath.Join(holder, "a"), 0o755)
	if _, err := MarkTainted(marked, "quarantine failed: /etc/SECRET-reason"); err != nil {
		t.Fatal(err)
	}
	if _, err := MarkTainted(filepath.Join(holder, "a"), "quarantine failed: sb/HEAD"); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "alias")
	if err := os.Symlink(marked, link); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ path, want string }{
		{marked, "refused: this workspace is marked unsafe"},
		{inner, "a folder that contains this workspace"},
		{holder, `the folder "a" inside this workspace`},
		{link, "this workspace"},
	}
	for _, c := range cases {
		err := CheckTainted(c.path)
		var te *TaintedError
		if !errors.As(err, &te) {
			t.Fatalf("CheckTainted(%s) = %v", c.path, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, c.want) || strings.Contains(msg, "SECRET") || strings.Contains(msg, dir) {
			t.Errorf("CheckTainted(%s) = %q; want %q and no outside path or path-like reason", c.path, msg, c.want)
		}
		if s := SafeText(err); s != msg {
			t.Errorf("SafeText changed the refusal: %q", s)
		}
		if !strings.Contains(msg, "eyrie exec-taint list") || !strings.Contains(msg, "eyrie exec-taint clear") {
			t.Errorf("refusal does not say how to clear: %q", msg)
		}
		if !strings.Contains(te.Detail(), strconv.Quote(te.Taint.Workspace)) {
			t.Errorf("Detail lost the path: %q", te.Detail())
		}
	}
	// This workspace's own record shows a Label-shaped reason.
	if err := CheckTainted(filepath.Join(holder, "a")); err == nil || !strings.Contains(err.Error(), "quarantine failed: sb/HEAD") {
		t.Errorf("own reason not shown: %v", err)
	}
	// A record for another folder never shows its reason, even a Label-shaped one.
	if err := CheckTainted(holder); err == nil || strings.Contains(err.Error(), "sb/HEAD") {
		t.Errorf("another folder's reason shown: %v", err)
	}
	for r, ok := range map[string]bool{"x: sb/HEAD": true, "/etc/x": false, "x (/etc/x)": false, "a ~/x": false, "a ../b": false, "a\nb": false, `a\b`: false} {
		if reasonShowable(r) != ok {
			t.Errorf("reasonShowable(%q) = %v", r, !ok)
		}
	}
}
