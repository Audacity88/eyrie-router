//go:build darwin || linux

package embedded

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// Read and exec grants outside the workspace (threat model (a), provider.go).
//
// Anything the sandbox may read outside the workspace, the approved command
// can print and so hand to the model. Only installed program files may be
// granted: never configuration, credentials, service data or databases. The
// rule that keeps it so: a system grant must be owned by root and writable by
// nobody else, so only the system installer can have put anything there. A
// grant that fails the rule on this host is dropped, which fails closed (the
// tools under it stop working; nothing else is exposed).
//
// The one user-owned exception is Homebrew, below: it grants only the kegs of
// homebrewFormulae and of their runtime dependencies, never the prefix.

// rootOwned reports whether path, and the file it resolves to, are owned by
// root and not writable by group or other. A path that does not exist is
// trusted when its nearest existing ancestor is: only root could create it.
func rootOwned(path string) bool {
	li, err := os.Lstat(path)
	if os.IsNotExist(err) {
		parent := filepath.Dir(path)
		return parent != path && rootOwned(parent)
	}
	if err != nil || !ownedBy(li, 0) {
		return false
	}
	if li.Mode()&os.ModeSymlink == 0 {
		return li.Mode().Perm()&0o022 == 0
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	return rootOwned(target)
}

func ownedBy(fi os.FileInfo, uid int) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

// homebrewPrefix is Homebrew on Apple silicon. The prefix belongs to the user
// who installed it and mixes program files with configuration (etc/), service
// data, logs and databases (var/), shared data (share/), and globally
// installed packages (lib/node_modules, lib/python*/site-packages), so it is
// never granted as a whole.
const homebrewPrefix = "/opt/homebrew"

// homebrewFormulae are the Homebrew tools approved commands may run: the
// toolchain the exec tool is expected to need. Each grants its keg (one
// installed version), the keg of every runtime dependency its install
// receipt names, and the opt/ and bin/ links that point into them.
var homebrewFormulae = []string{"go"}

// brewGrants is what the sandbox may read in a Homebrew prefix.
type brewGrants struct {
	kegs  []string // read and exec, minus the keg's own etc/, var/ and .bottle/
	links []string // opt/ and bin/ symlinks into a keg: read (and exec for bin/)
	meta  []string // directories on the way: metadata only, never a listing
}

// kegPrivate are the keg subdirectories that hold configuration or data
// rather than program files; the profile denies them inside a granted keg.
var kegPrivate = []string{"etc", "var", ".bottle"}

// homebrewGrant resolves formulae to their kegs under prefix. A formula is
// granted only when prefix/opt/<name> is a symlink to prefix/Cellar/<name>/<v>
// and that keg is a real directory (no symlink anywhere on its path), owned
// by root or by this user, and not world-writable. Anything else is skipped.
func homebrewGrant(prefix string, formulae []string) brewGrants {
	var g brewGrants
	cellar := filepath.Join(prefix, "Cellar")
	meta := map[string]bool{}
	seen := map[string]bool{}
	queue := append([]string{}, formulae...)
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if seen[name] || name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
			continue
		}
		seen[name] = true
		opt := filepath.Join(prefix, "opt", name)
		keg, ok := homebrewKeg(cellar, name, opt)
		if !ok {
			continue
		}
		g.kegs = append(g.kegs, keg)
		g.links = append(g.links, opt)
		for _, m := range []string{prefix, filepath.Join(prefix, "opt"), cellar, filepath.Dir(keg)} {
			meta[m] = true
		}
		for _, dir := range []string{"bin", "sbin"} {
			entries, _ := os.ReadDir(filepath.Join(keg, dir))
			for _, e := range entries {
				link := filepath.Join(prefix, dir, e.Name())
				if li, err := os.Lstat(link); err != nil || li.Mode()&os.ModeSymlink == 0 {
					continue
				}
				got, err1 := filepath.EvalSymlinks(link)
				want, err2 := filepath.EvalSymlinks(filepath.Join(keg, dir, e.Name()))
				if err1 != nil || err2 != nil || got != want || !insideDir(keg, got) || kegPrivatePath(keg, got) {
					continue
				}
				g.links = append(g.links, link)
				meta[filepath.Join(prefix, dir)] = true
			}
		}
		queue = append(queue, receiptDependencies(keg)...)
	}
	for m := range meta {
		g.meta = append(g.meta, m)
	}
	sort.Strings(g.meta)
	return g
}

func homebrewKeg(cellar, name, opt string) (string, bool) {
	li, err := os.Lstat(opt)
	if err != nil || li.Mode()&os.ModeSymlink == 0 {
		return "", false
	}
	target, err := os.Readlink(opt)
	if err != nil {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(opt), target)
	}
	keg := filepath.Clean(target)
	if filepath.Dir(keg) != filepath.Join(cellar, name) {
		return "", false
	}
	if v := filepath.Base(keg); v == "." || v == ".." {
		return "", false
	}
	if real, err := filepath.EvalSymlinks(keg); err != nil || real != keg {
		return "", false
	}
	ki, err := os.Lstat(keg)
	if err != nil || !ki.IsDir() || ki.Mode().Perm()&0o002 != 0 || !(ownedBy(ki, 0) || ownedBy(ki, os.Geteuid())) {
		return "", false
	}
	return keg, true
}

func insideDir(dir, path string) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

func kegPrivatePath(keg, path string) bool {
	for _, d := range kegPrivate {
		if insideDir(filepath.Join(keg, d), path) {
			return true
		}
	}
	return false
}

// receiptDependencies lists the runtime dependencies Homebrew recorded when it
// installed keg, by formula name.
func receiptDependencies(keg string) []string {
	data, err := os.ReadFile(filepath.Join(keg, "INSTALL_RECEIPT.json"))
	if err != nil {
		return nil
	}
	var r struct {
		Deps []struct {
			FullName string `json:"full_name"`
		} `json:"runtime_dependencies"`
	}
	if json.Unmarshal(data, &r) != nil {
		return nil
	}
	var names []string
	for _, d := range r.Deps {
		// A tap formula is "user/tap/name"; its opt/ link is the bare name.
		names = append(names, filepath.Base(d.FullName))
	}
	return names
}
