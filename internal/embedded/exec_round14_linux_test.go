//go:build linux

package embedded

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sandboxReadGrants: every source the bwrap command line binds.
func sandboxReadGrants(t *testing.T, ws string) []string {
	cmd, err := sandboxCommand(context.Background(), execSpec{Workspace: ws, Tmp: ws, Command: "true", Git: &gitProtection{root: ws}})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i := 0; i+2 < len(cmd.Args); i++ {
		if a := cmd.Args[i]; a == "--ro-bind" || a == "--bind" {
			out = append(out, cmd.Args[i+1])
		}
	}
	return out
}

// No host directory beyond the system program roots is visible.
func TestExecSandboxLinuxHostDirsHidden(t *testing.T) {
	requireExecSandbox(t)
	home, _ := os.UserHomeDir()
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var cmd strings.Builder
	for _, dir := range []string{"/etc", "/home", "/root", "/usr/local", "/opt", "/var", "/srv", "/mnt", "/media", "/run", "/tmp", "/sys", "/home/linuxbrew", home} {
		if dir == "" {
			continue
		}
		// A directory on the way to the workspace shows exactly the next
		// path element and nothing else.
		want := ""
		if insideDir(dir, ws) && dir != ws {
			want = strings.SplitN(strings.TrimPrefix(ws, dir+"/"), "/", 2)[0]
		}
		cmd.WriteString(`[ "$(ls -A ` + shellQuote(dir) + ` 2>/dev/null)" != ` + shellQuote(want) + ` ] && echo VISIBLE ` + shellQuote(dir) + "; ")
	}
	cmd.WriteString("echo done")
	out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs(cmd.String()))
	if err != nil || !strings.Contains(out, "done") {
		t.Fatalf("err=%v out=%q", err, out)
	}
	if strings.Contains(out, "VISIBLE ") {
		t.Errorf("host directories visible in the sandbox:\n%s", out)
	}
}

// A system root that is not root-owned on this host is not bound.
func TestUserOwnedSystemRootDropped(t *testing.T) {
	user := t.TempDir()
	defer func(r []string) { linuxSystemRoots = r }(linuxSystemRoots)
	linuxSystemRoots = append(append([]string{}, linuxSystemRoots...), user)
	for _, g := range sandboxReadGrants(t, t.TempDir()) {
		if g == user {
			t.Fatalf("user-owned %s bound as a system root", user)
		}
	}
}

// The bwrap command line keeps every hardening flag the runtime probes
// (zz_probe4) depend on. --cap-drop ALL is redundant with unprivileged
// bubblewrap's own default (no capabilities, empty bounding set), and is
// pinned here so that a privileged or future bwrap still drops everything.
func TestLinuxSandboxHardeningFlags(t *testing.T) {
	ws := t.TempDir()
	cmd, err := sandboxCommand(context.Background(), execSpec{Workspace: ws, Tmp: ws, Command: "true", Git: &gitProtection{root: ws}})
	if err != nil {
		t.Fatal(err)
	}
	args := cmd.Args[1:]
	end := len(args)
	for i, a := range args {
		if a == "--" {
			end = i
			break
		}
	}
	args = args[:end]
	has := func(seq ...string) bool {
		for i := 0; i+len(seq) <= len(args); i++ {
			ok := true
			for j, s := range seq {
				if args[i+j] != s {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
		return false
	}
	for _, seq := range [][]string{
		{"--unshare-all"}, {"--unshare-user"}, {"--die-with-parent"}, {"--new-session"},
		{"--cap-drop", "ALL"}, {"--clearenv"}, {"--proc", "/proc"},
		{"--remount-ro", "/proc"}, {"--remount-ro", "/dev"}, {"--remount-ro", "/"},
	} {
		if !has(seq...) {
			t.Errorf("bwrap arguments lack %q: %q", seq, args)
		}
	}
	for _, bad := range []string{"--cap-add", "--share-net", "--dev-bind", "--bind-try", "--userns", "--userns2"} {
		if has(bad) {
			t.Errorf("bwrap arguments contain %s: %q", bad, args)
		}
	}
}
