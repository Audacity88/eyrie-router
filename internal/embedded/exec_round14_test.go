//go:build darwin || linux

package embedded

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Round 14 (review finding, by class): every read or exec grant outside the
// workspace is a root-owned system root, or a Homebrew keg or link that
// homebrewGrant resolved; never a user-owned prefix, never configuration or
// data. sandboxReadGrants comes from the platform's own profile builder.
func TestSandboxGrantsRootOwnedOrKegs(t *testing.T) {
	ws := t.TempDir()
	brew := homebrewGrant(homebrewPrefix, homebrewFormulae)
	links := map[string]bool{}
	for _, l := range brew.links {
		links[l] = true
	}
	grants := sandboxReadGrants(t, ws)
	if len(grants) == 0 {
		t.Fatal("no read grants parsed from the sandbox profile")
	}
	for _, g := range grants {
		if insideDir(ws, g) || strings.HasPrefix(g, "/dev/") {
			continue
		}
		for _, d := range []string{"etc", "var", "share", "lib", "include", "Library", "Caskroom", "Frameworks"} {
			if insideDir(filepath.Join(homebrewPrefix, d), g) {
				t.Errorf("grant %s exposes Homebrew %s/", g, d)
			}
		}
		if g == homebrewPrefix || rootOwned(g) || links[g] {
			if g == homebrewPrefix {
				t.Errorf("grant %s is the whole user-owned Homebrew prefix", g)
			}
			continue
		}
		inKeg := false
		for _, k := range brew.kegs {
			inKeg = inKeg || insideDir(k, g)
		}
		if !inKeg {
			t.Errorf("grant %s is neither root-owned nor a resolved Homebrew keg or link", g)
		}
	}
}

func TestRootOwned(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	os.WriteFile(file, nil, 0o644)
	link := filepath.Join(dir, "usr-link")
	os.Symlink("/usr", link)
	for _, c := range []struct {
		path string
		want bool
	}{
		{"/", true},
		{"/usr", true},
		{"/usr/bin/eyrie-round14-absent", true},
		{dir, false},
		{file, false},
		{filepath.Join(dir, "absent"), false},
		{link, false}, // the link itself is user-owned
	} {
		if os.Geteuid() == 0 && !c.want {
			continue
		}
		if got := rootOwned(c.path); got != c.want {
			t.Errorf("rootOwned(%s) = %v, want %v", c.path, got, c.want)
		}
	}
	// Writable by group or other is refused even when root owns it.
	if fi, err := os.Stat("/tmp"); err == nil && fi.Mode().Perm()&0o022 != 0 && rootOwned("/tmp") {
		t.Errorf("rootOwned(/tmp) = true for a world-writable directory")
	}
}

// homebrewGrant on a synthetic prefix: only the requested formula, its
// receipt dependencies, and links that resolve into them; never etc/ or var/,
// never a keg outside Cellar/<name>/, a symlinked keg or a world-writable one.
func TestHomebrewGrant(t *testing.T) {
	// Resolved: homebrewGrant refuses a keg with a symlink on its path, and
	// the macOS temp directory is under the /var symlink.
	prefix, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mk := func(rel string, mode os.FileMode) {
		p := filepath.Join(prefix, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if mode.IsDir() {
			os.MkdirAll(p, 0o755)
			os.Chmod(p, mode.Perm())
			return
		}
		os.WriteFile(p, []byte("x"), mode)
	}
	ln := func(target, rel string) {
		p := filepath.Join(prefix, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	mk("Cellar/foo/1.0/bin/foo", 0o755)
	mk("Cellar/foo/1.0/etc/secret.conf", 0o644)
	os.WriteFile(filepath.Join(prefix, "Cellar/foo/1.0/INSTALL_RECEIPT.json"),
		[]byte(`{"runtime_dependencies":[{"full_name":"bar"},{"full_name":"someone/tap/baz"},{"full_name":"../etc"}]}`), 0o644)
	mk("Cellar/bar/2.0/lib/libbar.dylib", 0o644)
	mk("Cellar/baz/3.0/bin/baz", 0o755)
	mk("Cellar/ww/1.0/bin/ww", 0o755)
	os.Chmod(filepath.Join(prefix, "Cellar/ww/1.0"), 0o777)
	mk("Cellar/real/1.0/bin/real", 0o755)
	ln("real", "Cellar/sym") // Cellar/sym/1.0 is a real dir reached through a symlink
	mk("etc/app/credentials", 0o600)
	mk("var/db/data", 0o600)
	ln("../Cellar/foo/1.0", "opt/foo")
	ln("../Cellar/bar/2.0", "opt/bar")
	ln("../Cellar/baz/3.0", "opt/baz")
	ln("../etc", "opt/escape")
	ln("../Cellar/bar/2.0", "opt/wrongname")
	ln("../Cellar/ww/1.0", "opt/ww")
	ln("../Cellar/sym/1.0", "opt/sym")
	ln("../Cellar/foo/1.0/bin/foo", "bin/foo")
	ln("../etc/app/credentials", "bin/baz") // name of a keg binary, target elsewhere
	g := homebrewGrant(prefix, []string{"foo", "escape", "wrongname", "ww", "sym", "../etc", "missing"})
	want := []string{filepath.Join(prefix, "Cellar/foo/1.0"), filepath.Join(prefix, "Cellar/bar/2.0"), filepath.Join(prefix, "Cellar/baz/3.0")}
	if strings.Join(g.kegs, "|") != strings.Join(want, "|") {
		t.Errorf("kegs = %v, want %v", g.kegs, want)
	}
	wantLinks := []string{filepath.Join(prefix, "opt/foo"), filepath.Join(prefix, "bin/foo"), filepath.Join(prefix, "opt/bar"), filepath.Join(prefix, "opt/baz")}
	if strings.Join(g.links, "|") != strings.Join(wantLinks, "|") {
		t.Errorf("links = %v, want %v", g.links, wantLinks)
	}
	for _, p := range append(append(append([]string{}, g.kegs...), g.links...), g.meta...) {
		for _, d := range []string{"etc", "var"} {
			if insideDir(filepath.Join(prefix, d), p) {
				t.Errorf("grant %s is inside the prefix's %s/", p, d)
			}
		}
	}
	for _, m := range g.meta {
		if fi, err := os.Lstat(m); err != nil || !fi.IsDir() {
			t.Errorf("metadata grant %s is not a directory", m)
		}
	}
}

// quotedPaths returns the quoted absolute paths in an SBPL fragment.
var sbplQuoted = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"`)

func quotedPaths(s string) []string {
	var out []string
	for _, m := range sbplQuoted.FindAllStringSubmatch(s, -1) {
		if v, err := strconv.Unquote(`"` + m[1] + `"`); err == nil && strings.HasPrefix(v, "/") {
			out = append(out, v)
		}
	}
	return out
}
