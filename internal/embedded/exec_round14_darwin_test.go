//go:build darwin

package embedded

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sandboxReadGrants: every path a darwin profile rule lets the command read
// or exec (file-read* or process-exec), excluding metadata-only rules.
func sandboxReadGrants(t *testing.T, ws string) []string {
	profile := darwinExecProfile(ws, &gitProtection{root: ws}, filepath.Join(ws, "marker"), filepath.Join(ws, "denied"))
	var out []string
	for _, rule := range strings.Split(profile, "\n(") {
		rule = strings.TrimPrefix(rule, "(")
		if !strings.HasPrefix(rule, "allow ") {
			continue
		}
		head := strings.SplitN(rule, "(", 2)[0]
		if !strings.Contains(head, "file-read* ") && !strings.Contains(head, "process-exec") {
			continue
		}
		out = append(out, quotedPaths(rule)...)
	}
	return out
}

func TestDarwinProfileNoWholeHomebrew(t *testing.T) {
	ws := t.TempDir()
	profile := darwinExecProfile(ws, &gitProtection{root: ws}, filepath.Join(ws, "marker"), filepath.Join(ws, "denied"))
	if strings.Contains(profile, `(subpath "/opt/homebrew")`) {
		t.Fatal("profile grants the whole /opt/homebrew prefix")
	}
	for _, d := range []string{"etc", "var"} {
		if !strings.Contains(profile, `(deny file-read* process-exec (subpath "/opt/homebrew/`+d+`"))`) {
			t.Errorf("profile does not deny /opt/homebrew/%s by name", d)
		}
	}
	// writeHomebrewGrants on a synthetic keg: the keg's own etc/, var/ and
	// .bottle/ are denied after the keg is allowed.
	var b strings.Builder
	keg := "/opt/homebrew/Cellar/x/1"
	writeHomebrewGrants(&b, brewGrants{kegs: []string{keg}})
	out := b.String()
	allow := strings.Index(out, `(allow file-read* process-exec (subpath "`+keg+`"))`)
	for _, d := range kegPrivate {
		deny := strings.Index(out, `(deny file-read* process-exec (subpath "`+keg+"/"+d+`"))`)
		if allow < 0 || deny < allow {
			t.Errorf("keg %s/ is not denied after the keg grant:\n%s", d, out)
		}
	}
}

// A system root that is not root-owned on this host is dropped, not granted.
func TestUserOwnedSystemRootDropped(t *testing.T) {
	user := t.TempDir()
	defer func(r []string) { darwinSystemRoots = r }(darwinSystemRoots)
	darwinSystemRoots = append(append([]string{}, darwinSystemRoots...), user)
	ws := t.TempDir()
	if p := darwinExecProfile(ws, &gitProtection{root: ws}, filepath.Join(ws, "m"), filepath.Join(ws, "d")); strings.Contains(p, user+`"`) {
		t.Fatalf("user-owned %s granted as a system root", user)
	}
}

// Astra 5cffb53 #1 at runtime: Homebrew's configuration, data and global
// packages are unreadable from an approved command, while go still runs.
func TestExecSandboxHomebrewPrivateDirsDenied(t *testing.T) {
	requireExecSandbox(t)
	if _, err := os.Stat("/opt/homebrew/etc"); err != nil {
		t.Skip("no Homebrew prefix on this host")
	}
	var files []string
	for _, root := range []string{"/opt/homebrew/etc", "/opt/homebrew/var", "/opt/homebrew/share", "/opt/homebrew/lib/node_modules", "/opt/homebrew/Library"} {
		n := 0
		filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil || n >= 15 {
				return filepath.SkipDir
			}
			if d.Type().IsRegular() {
				if f, err := os.Open(p); err == nil {
					f.Close()
					files = append(files, p)
					n++
				}
			}
			return nil
		})
	}
	for _, k := range homebrewGrant(homebrewPrefix, homebrewFormulae).kegs {
		for _, d := range kegPrivate {
			filepath.WalkDir(filepath.Join(k, d), func(p string, e os.DirEntry, err error) error {
				if err == nil && e.Type().IsRegular() {
					files = append(files, p)
				}
				return nil
			})
		}
	}
	var cmd strings.Builder
	for _, dir := range []string{"/opt/homebrew", "/opt/homebrew/etc", "/opt/homebrew/var", "/opt/homebrew/share", "/opt/homebrew/lib", "/opt/homebrew/bin", "/opt/homebrew/opt", "/opt/homebrew/Cellar", "/opt/homebrew/Library", "/opt/homebrew/Caskroom"} {
		cmd.WriteString("ls " + shellQuote(dir) + " >/dev/null 2>&1 && echo LISTED " + shellQuote(dir) + "; ")
	}
	for _, f := range files {
		cmd.WriteString("head -c 1 " + shellQuote(f) + " >/dev/null 2>&1 && echo READ " + shellQuote(f) + "; ")
	}
	cmd.WriteString("go version")
	out, err := builtinExec(ws14(t), allowExec).Execute(context.Background(), execArgs(cmd.String()))
	if err != nil {
		t.Fatalf("err=%v out=%q", err, out)
	}
	if strings.Contains(out, "LISTED ") || strings.Contains(out, "READ ") {
		t.Errorf("Homebrew configuration or data readable in the sandbox (%d files tried):\n%s", len(files), out)
	}
	if _, err := os.Stat("/opt/homebrew/bin/go"); err == nil && !strings.Contains(out, "go version go") {
		t.Errorf("go no longer runs: %q", out)
	}
}

func ws14(t *testing.T) string { return t.TempDir() }
