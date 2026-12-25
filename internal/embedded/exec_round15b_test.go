//go:build darwin || linux

package embedded

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Round 15 fix cycle 1 (Astra on d250df1 #1, by class): a program is
// classified by its name and by that name without a trailing version, and
// by what it resolves to, so a versioned interpreter (tclsh8.5) is not a
// plain program. Text editors, which read piped data as commands, are
// accepted only where git gives them the terminal (editorKeys).
func TestRound15VersionedInterpreters(t *testing.T) {
	for _, w := range []string{"tclsh8.5", "/usr/bin/tclsh8.6", "TCLSH8.5", "tclsh8.5.exe", "wish8.6", "python3.12",
		"guile-3.0", "lua5.4", "ruby3.2", "node18", "perl5.34", "php8.1", "jimsh0.82", "sqlite3", "m4", "gdb", "psql",
		"expect5.45", "osascript", "awk", "gawk5", "julia-1.10", "racket8"} {
		if k := programKind(w); k == plainProgram || k == editorProgram {
			t.Errorf("programKind(%q) = %d, want a code-running kind", w, k)
		}
	}
	for _, w := range []string{"bash5.2", "zsh-5.9", "dash0"} {
		if programKind(w) != shellProgram {
			t.Errorf("programKind(%q) is not a shell", w)
		}
	}
	for _, w := range []string{"vim", "nvim", "vi", "ex", "ed", "nano", "/usr/bin/view", "sensible-editor", "vim.basic"} {
		if programKind(w) != editorProgram {
			t.Errorf("programKind(%q) is not an editor", w)
		}
	}
	// Round 16: versioned editor names are no editor (exact names only)
	// and are listed nowhere, so they refuse in every role.
	for _, w := range []string{"vim9", "emacs-29.1"} {
		if programKind(w) == editorProgram || programAllowed(w, allRoles&^roleOther) {
			t.Errorf("versioned editor %q is accepted", w)
		}
	}
	for _, w := range []string{"less", "more", "delta", "gpg2", "ssh", "git", "ssh-keygen", "diff-so-fancy", "meld", "opendiff", "code", "subl"} {
		if programKind(w) != plainProgram {
			t.Errorf("programKind(%q) = %d, want plain", w, programKind(w))
		}
	}
}

func TestRound15EditorOnlyWhereGitGivesTheTerminal(t *testing.T) {
	refused := []gitConfigEntry{
		cfgEntry("core", "", "pager", "tclsh8.5"),
		cfgEntry("core", "", "pager", "/usr/bin/tclsh8.5"),
		cfgEntry("core", "", "pager", "vim"),
		cfgEntry("core", "", "pager", "/usr/bin/vi"),
		cfgEntry("pager", "", "log", "nano"),
		cfgEntry("interactive", "", "difffilter", "ed"),
		cfgEntry("filter", "x", "clean", "ex"),
		cfgEntry("core", "", "sshcommand", "vim"),
		cfgEntry("sendemail", "", "sendmailcmd", "emacs"),
		cfgEntry("credential", "", "helper", "!vi"),
		cfgEntry("core", "", "editor", "tclsh8.5"),
	}
	for _, e := range refused {
		if _, err := configEntryRefs(e); err == nil {
			t.Errorf("%s.%s.%s=%s accepted", e.section, e.subsection, e.key, e.value)
		}
	}
	accepted := []gitConfigEntry{
		cfgEntry("core", "", "editor", "vim"),
		cfgEntry("core", "", "editor", "/usr/bin/nano"),
		cfgEntry("sequence", "", "editor", "nvim"),
		cfgEntry("merge", "", "tool", "vimdiff"),
		cfgEntry("difftool", "x", "path", "/usr/bin/vim"),
		cfgEntry("core", "", "pager", "less"),
	}
	for _, e := range accepted {
		r, err := configEntryRefs(e)
		if err != nil {
			t.Errorf("%s.%s.%s=%s refused: %v", e.section, e.subsection, e.key, e.value, err)
		}
		if want := e.key == "pager"; (r.role == rolePager) != want || r.role == 0 {
			t.Errorf("%s.%s role = %v", e.section, e.key, r.role)
		}
	}
}

// A link named like a plain program is judged by what it resolves to: a
// versioned interpreter anywhere, an editor outside editor settings.
func TestRound15ResolvedAliasRefused(t *testing.T) {
	requireExecSandbox(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	fake := func(t *testing.T, dir, name string) string {
		p := filepath.Join(dir, name)
		r7Write(t, p, "#!/bin/false\n", 0o755)
		return p
	}
	t.Run("pager link to tclsh8.5", func(t *testing.T) {
		ws, outside := t.TempDir(), t.TempDir()
		r7Init(t, ws)
		r7Symlink(t, fake(t, outside, "tclsh8.5"), filepath.Join(outside, "mypager"))
		r7Git(t, ws, "config", "core.pager", filepath.Join(outside, "mypager"))
		r9Refused(t, ws, ws, "true", "", "core.pager", "resolves to a shell, interpreter")
	})
	t.Run("pager link on PATH to an editor", func(t *testing.T) {
		ws, bin := t.TempDir(), t.TempDir()
		r7Init(t, ws)
		r7Symlink(t, fake(t, bin, "vim"), filepath.Join(bin, "mypager"))
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		r7Git(t, ws, "config", "core.pager", "mypager")
		r9Refused(t, ws, ws, "true", "", "resolves to a shell, interpreter")
	})
	t.Run("editor link to an editor runs", func(t *testing.T) {
		ws, outside := t.TempDir(), t.TempDir()
		r7Init(t, ws)
		r7Symlink(t, fake(t, outside, "nvim"), filepath.Join(outside, "myeditor"))
		r7Git(t, ws, "config", "core.editor", filepath.Join(outside, "myeditor"))
		if out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo ok")); err != nil || out != "ok\n" {
			t.Fatalf("refused: %v %q", err, out)
		}
	})
	t.Run("same name as editor and pager", func(t *testing.T) {
		ws, bin := t.TempDir(), t.TempDir()
		r7Init(t, ws)
		r7Symlink(t, fake(t, bin, "vim"), filepath.Join(bin, "myed"))
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		r7Git(t, ws, "config", "core.editor", "myed")
		r7Git(t, ws, "config", "core.pager", "myed")
		r9Refused(t, ws, ws, "true", "", "resolves to a shell, interpreter")
	})
}
