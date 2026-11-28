package embedded

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Round 16 (ZeroClaw on 15aa4e4): the allowlist folded names (first dot,
// version, ".exe", case), so less.sh (macOS's vim wrapper) passed as less
// with less's flags, including -e. Names now match exactly.
func TestRound16ExactProgramNames(t *testing.T) {
	refused := []struct{ sec, sub, key, val string }{
		{"core", "", "pager", "less.sh"},
		{"core", "", "pager", "less.sh -e"},
		{"core", "", "pager", "/usr/share/vim/vim91/macros/less.sh -R"},
		{"core", "", "pager", "foo.sh"},
		{"core", "", "pager", "less.exe"},
		{"core", "", "pager", "less-668"},
		{"core", "", "pager", "less2"},
		{"core", "", "pager", "Less"},
		{"core", "", "pager", "cat.pl"},
		{"core", "", "editor", "vim.sh"},
		{"core", "", "editor", "vim9"},
		{"core", "", "editor", "nano-tiny.sh"},
		{"core", "", "sshcommand", "ssh.sh"},
		{"gpg", "", "program", "gpg.wrapper"},
		{"diff", "d", "textconv", "strings.py -a"},
		{"filter", "f", "clean", "git-lfs.sh clean -- %f"},
		{"credential", "", "helper", "osxkeychain.sh"},
	}
	for _, c := range refused {
		if _, err := configEntryRefs(cfgEntry(c.sec, c.sub, c.key, c.val)); err == nil {
			t.Errorf("%s.%s = %q accepted", c.sec, c.key, c.val)
		}
	}
	accepted := []struct{ sec, sub, key, val string }{
		{"core", "", "pager", "less -R"},
		{"core", "", "pager", "batcat --plain"},
		{"core", "", "editor", "vim.basic"},
		{"core", "", "editor", "nano-tiny"},
		{"core", "", "editor", "code --wait"},
		{"gpg", "", "program", "gpg2"},
		{"credential", "", "helper", "osxkeychain"},
	}
	for _, c := range accepted {
		if _, err := configEntryRefs(cfgEntry(c.sec, c.sub, c.key, c.val)); err != nil {
			t.Errorf("%s.%s = %q refused: %v", c.sec, c.key, c.val, err)
		}
	}
	for _, n := range []string{"less.sh", "vim.sh", "vim9", "Vim", "nano-tiny.sh", "vi.exe"} {
		if programKind(n) == editorProgram {
			t.Errorf("programKind(%q) is the editor kind", n)
		}
	}
}

// The file a setting resolves to is judged by its own exact base name: a
// link "less" to a wrapper named less.sh (or foo.sh) is not less.
func TestRound16ResolvedWrapperRefused(t *testing.T) {
	requireExecSandbox(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	for _, target := range []string{"less.sh", "foo.sh", "less.exe"} {
		t.Run(target, func(t *testing.T) {
			ws, outside := t.TempDir(), t.TempDir()
			r7Init(t, ws)
			r7Write(t, filepath.Join(outside, target), "#!/bin/false\n", 0o755)
			r7Symlink(t, filepath.Join(outside, target), filepath.Join(outside, "less"))
			r7Git(t, ws, "config", "core.pager", filepath.Join(outside, "less"))
			r9Refused(t, ws, ws, "true", "", "core.pager", "resolves to")
			// Named directly too.
			r7Git(t, ws, "config", "core.pager", filepath.Join(outside, target))
			r9Refused(t, ws, ws, "true", "", "core.pager")
			// Found on PATH under git's default name.
			r7Git(t, ws, "config", "--unset", "core.pager")
			bin := t.TempDir()
			r7Symlink(t, filepath.Join(outside, target), filepath.Join(bin, "less"))
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			r9Refused(t, ws, ws, "true", "", "PATH entry 1")
		})
	}
}

// The real macOS vim wrapper, where present.
func TestRound16RealLessShRefused(t *testing.T) {
	requireExecSandbox(t)
	matches, _ := filepath.Glob("/usr/share/vim/vim*/macros/less.sh")
	if len(matches) == 0 {
		t.Skip("no vim less.sh on this host")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	ws := t.TempDir()
	r7Init(t, ws)
	for _, v := range []string{matches[0], matches[0] + " -e", matches[0] + " -R"} {
		r7Git(t, ws, "config", "core.pager", v)
		r9Refused(t, ws, ws, "true", "", "core.pager")
	}
}

// ZeroClaw's false positive, kept on purpose: a "!" alias is a shell
// command, and a git command word ("log") is not a flag. Accepting
// subcommand words would accept "!git apply --unsafe-paths", "!git -C
// <dir> ..." shapes again, so it stays refused; the plain alias form runs
// the same command and is accepted.
func TestRound16BangGitAliasDocumented(t *testing.T) {
	if _, err := configEntryRefs(cfgEntry("alias", "", "x", "!git log --all")); err == nil || !strings.Contains(err.Error(), "not a flag") {
		t.Fatalf("!git log --all: err=%v; want the documented not-a-flag refusal", err)
	}
	if _, err := configEntryRefs(cfgEntry("alias", "", "x", "log --all")); err != nil {
		t.Fatalf("alias.x = log --all refused: %v", err)
	}
}

// Round 16: Debian's listed names stand for their program (flags and
// flagged identity), and nothing else does.
func TestRound16DistroNames(t *testing.T) {
	for _, v := range []string{"vim.basic -f", "vim.gtk3 -f", "nano-tiny"} {
		if _, err := configEntryRefs(cfgEntry("core", "", "editor", v)); err != nil {
			t.Errorf("core.editor = %q refused: %v", v, err)
		}
	}
	for _, c := range [][2]string{{"/usr/bin/vim.basic", "vim"}, {"/usr/bin/vim", "vim.basic"}, {"/usr/bin/vim.tiny", "/usr/bin/vim.nox"}, {"/bin/nano-tiny", "nano"}} {
		if !sameProgram(c[0], c[1]) {
			t.Errorf("sameProgram(%q, %q) = false", c[0], c[1])
		}
	}
	for _, c := range [][2]string{{"/usr/share/vim/vim91/macros/less.sh", "less"}, {"/x/vim.sh", "vim"}, {"/x/less.exe", "less"}, {"/x/Less", "less"}, {"/usr/bin/vim.basic", "vi"}, {"/x/less-668", "less"}} {
		if sameProgram(c[0], c[1]) {
			t.Errorf("sameProgram(%q, %q) = true", c[0], c[1])
		}
	}
}

// A flagged setting naming vim, resolved through Debian's alternatives
// link to vim.basic, still runs (the class fix keeps the distribution
// names listed explicitly).
func TestRound16FlaggedDistroLinkAccepted(t *testing.T) {
	requireExecSandbox(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	ws, outside := t.TempDir(), t.TempDir()
	r7Init(t, ws)
	r7Write(t, filepath.Join(outside, "vim.basic"), "#!/bin/false\n", 0o755)
	r7Symlink(t, filepath.Join(outside, "vim.basic"), filepath.Join(outside, "vim"))
	r7Git(t, ws, "config", "core.editor", filepath.Join(outside, "vim")+" -f")
	if _, err := builtinExec(ws, allowExec).Execute(t.Context(), execArgs("true")); err != nil {
		t.Fatalf("refused: %v", err)
	}
	// The same link to vim.sh is refused.
	r7Write(t, filepath.Join(outside, "vim.sh"), "#!/bin/false\n", 0o755)
	os.Remove(filepath.Join(outside, "vim"))
	r7Symlink(t, filepath.Join(outside, "vim.sh"), filepath.Join(outside, "vim"))
	r9Refused(t, ws, ws, "true", "", "core.editor")
}
