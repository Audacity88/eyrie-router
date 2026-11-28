//go:build darwin || linux

package embedded

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Round 15 fix cycle 3 (review finding, by class): a program accepted by
// name was accepted with any pure flag in any program setting, so
// git-apply --unsafe-paths as a clean filter wrote outside the workspace
// and ssh-keygen -D as textconv would load git's file argument as a
// library. The allowlist is now (program, role, flags): settingRole is
// what git runs the program for, programAllowed requires the program to be
// listed for that role, and refuseUnlisted requires each flag to be one
// of the program's own.
func TestRound15RoleAndFlagAllowlist(t *testing.T) {
	type want struct {
		e   gitConfigEntry
		why string // "" for accepted
	}
	const prog, flag = "does not know to treat its input as data only in this setting", "flag Eyrie does not know to be safe"
	for _, c := range []want{
		// reviewer's two findings.
		{cfgEntry("filter", "x", "clean", "git-apply --unsafe-paths"), prog},
		{cfgEntry("filter", "x", "clean", "/usr/lib/git-core/git-apply --unsafe-paths"), prog},
		{cfgEntry("filter", "x", "smudge", "git-apply"), prog},
		{cfgEntry("diff", "x", "textconv", "/usr/bin/ssh-keygen -D"), prog},
		{cfgEntry("diff", "x", "textconv", "ssh-keygen"), prog},
		{cfgEntry("gpg", "ssh", "defaultkeycommand", "ssh-keygen -D"), prog},
		// git-* is no longer a blanket: only listed helpers, per role.
		{cfgEntry("filter", "x", "process", "git-upload-pack"), prog},
		{cfgEntry("credential", "", "helper", "netrc"), prog},
		{cfgEntry("remote", "o", "vcs", "ext"), prog},
		{cfgEntry("diff", "x", "textconv", "git-lfs"), prog},
		// a program listed for one role is refused in another
		{cfgEntry("diff", "x", "textconv", "less"), prog},
		{cfgEntry("core", "", "pager", "hexdump -C"), prog},
		{cfgEntry("filter", "x", "clean", "gpg"), prog},
		{cfgEntry("core", "", "sshcommand", "gpg"), prog},
		{cfgEntry("hook", "x", "command", "less"), prog},
		{cfgEntry("core", "", "fsmonitor", "cat"), prog},
		{cfgEntry("diff", "", "external", "cat"), prog},
		{cfgEntry("credential", "", "helper", "!cat"), prog},
		// flags are judged per program
		{cfgEntry("core", "", "pager", "less -o"), flag},
		{cfgEntry("core", "", "pager", "less -k"), flag},
		{cfgEntry("core", "", "pager", "more -R"), flag},
		{cfgEntry("core", "", "sshcommand", "ssh -D"), flag},
		{cfgEntry("core", "", "editor", "vim -S"), flag},
		{cfgEntry("core", "", "editor", "nano -f"), flag},
		{cfgEntry("core", "", "editor", "code --extensions-dir"), flag},
		{cfgEntry("diff", "x", "textconv", "hexdump -f"), flag},
		{cfgEntry("credential", "", "helper", "osxkeychain --x"), flag},
		{cfgEntry("gpg", "ssh", "defaultkeycommand", "ssh-add -s"), flag},
		// accepted: the common shapes
		{cfgEntry("core", "", "editor", "code --wait"), ""},
		{cfgEntry("core", "", "editor", "vim -f"), ""},
		{cfgEntry("core", "", "editor", "emacsclient -t"), ""},
		{cfgEntry("core", "", "pager", "less -F -R -X"), ""},
		{cfgEntry("core", "", "pager", "delta --dark"), ""},
		{cfgEntry("interactive", "", "difffilter", "delta --color-only"), ""},
		{cfgEntry("pager", "", "log", "false"), ""},
		{cfgEntry("filter", "lfs", "clean", "git-lfs clean -- %f"), ""},
		{cfgEntry("filter", "lfs", "process", "git-lfs filter-process"), ""},
		{cfgEntry("credential", "", "helper", "osxkeychain"), ""},
		{cfgEntry("credential", "https://github.com", "helper", "!gh auth git-credential"), ""},
		{cfgEntry("core", "", "sshcommand", "ssh -v"), ""},
		{cfgEntry("diff", "x", "textconv", "hexdump -C"), ""},
		{cfgEntry("gpg", "", "program", "gpg2"), ""},
		{cfgEntry("gpg", "ssh", "program", "ssh-keygen"), ""},
		{cfgEntry("gpg", "ssh", "defaultkeycommand", "ssh-add -L"), ""},
		{cfgEntry("merge", "", "tool", "vimdiff"), ""},
		{cfgEntry("remote", "o", "vcs", "https"), ""},
		// An alias runs only when the owner types it, so the git command
		// it names keeps pure flags (provider.go (c)).
		{cfgEntry("alias", "", "lg", "log --oneline --graph"), ""},
	} {
		_, err := configEntryRefs(c.e)
		name := c.e.section + "." + c.e.subsection + "." + c.e.key + "=" + c.e.value
		switch {
		case c.why == "" && err != nil:
			t.Errorf("%s refused: %v", name, err)
		case c.why != "" && err == nil:
			t.Errorf("%s accepted", name)
		case c.why != "" && !strings.Contains(err.Error(), c.why):
			t.Errorf("%s: refusal does not say %q: %v", name, c.why, err)
		}
	}
	// No production entry accepts any flag (anyFlags is for test
	// stand-ins), and no role set accepts a program by default.
	stand := map[string]bool{}
	for _, n := range []string{"x.sh", "oktool", "ok", "px", "ask pass", "mypager", "myeditor", "myed", "pg.sh", "git-credential-x", "git-credential-oktool", "git-remote-ok"} {
		stand[n] = true
	}
	for n, s := range programSpecs {
		if s.anyFlags && !stand[n] {
			t.Errorf("programSpecs[%q] accepts any flag", n)
		}
	}
	if programAllowed("less", 0) || programAllowed("git", 0) {
		t.Error("an empty role set accepts a program")
	}
	// Settings with no accepted program (hooks, browsers, ...) have
	// roleOther, which no production entry lists.
	for n, s := range programSpecs {
		if s.roles&roleOther != 0 && !stand[n] {
			t.Errorf("programSpecs[%q] is accepted for roleOther", n)
		}
	}
	if r := settingRole(cfgEntry("hook", "x", "command", "x")); r != roleOther {
		t.Errorf("hook.x.command role = %v", r)
	}
}

// A setting passing flags is checked for the program it names, so the file
// that name resolves to must be that program: a link "less" to another
// pager would get less's flags.
func TestRound15FlaggedProgramMustResolveToItself(t *testing.T) {
	requireExecSandbox(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	ws, outside := t.TempDir(), t.TempDir()
	r7Init(t, ws)
	r7Write(t, filepath.Join(outside, "most"), "#!/bin/false\n", 0o755)
	r7Symlink(t, filepath.Join(outside, "most"), filepath.Join(outside, "less"))
	r7Git(t, ws, "config", "core.pager", filepath.Join(outside, "less")+" -R")
	r9Refused(t, ws, ws, "true", "", "core.pager", "resolves to a different program")
	// Found on PATH: "less" is also git's default pager (no flags); the
	// flags of any setting naming it still apply to what it resolves to.
	bin := t.TempDir()
	r7Symlink(t, filepath.Join(outside, "most"), filepath.Join(bin, "less"))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	r7Git(t, ws, "config", "pager.log", "less")
	r7Git(t, ws, "config", "core.pager", "less -R")
	r9Refused(t, ws, ws, "true", "", "PATH entry 1", "resolves to a different program")
	r7Git(t, ws, "config", "--unset", "pager.log")
	r7Git(t, ws, "config", "--unset", "core.pager")
	// The same link without flags is judged by what it runs (most, a
	// listed pager) and accepted.
	r7Git(t, ws, "config", "core.pager", filepath.Join(outside, "less"))
	if _, err := builtinExec(ws, allowExec).Execute(t.Context(), execArgs("true")); err != nil {
		t.Fatalf("refused: %v", err)
	}
}

// reviewer's reproduction, through host git: git-apply --unsafe-paths as a
// clean filter applies a patch the command writes, outside the worktree.
// The test shows the vector is live, then that exec refuses.
func TestRound15GitApplyFilterRefused(t *testing.T) {
	requireExecSandbox(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	out, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skip("git --exec-path:", err)
	}
	apply := filepath.Join(strings.TrimSpace(string(out)), "git-apply")
	if _, err := os.Stat(apply); err != nil {
		t.Skip("no git-apply:", err)
	}
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	r7Init(t, ws)
	r7Git(t, ws, "config", "filter.t.clean", apply+" --unsafe-paths")
	r7Write(t, filepath.Join(ws, ".gitattributes"), "*.txt filter=t\n", 0o644)
	escaped := filepath.Join(base, "escaped")
	patch := "diff --git a/../escaped b/../escaped\nnew file mode 100644\n--- /dev/null\n+++ b/../escaped\n@@ -0,0 +1 @@\n+x\n"
	cmd := exec.Command("git", "hash-object", "--stdin", "--path=a.txt")
	cmd.Dir, cmd.Stdin = ws, strings.NewReader(patch)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Logf("git hash-object: %v %s", err, out)
	}
	if _, err := os.Stat(escaped); err != nil {
		t.Logf("host git apply did not write outside the worktree here (%v); checking the refusal only", err)
	} else {
		t.Log("vector is live: host git's clean filter wrote outside the worktree")
		os.Remove(escaped)
	}
	r9Refused(t, ws, ws, "cat > a.txt <<'EOF'\n"+patch+"EOF\n", "", "filter.t.clean", "data only")
	assertAbsent(t, escaped)
}
