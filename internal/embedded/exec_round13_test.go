//go:build darwin || linux

package embedded

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Round 13 (Astra e9109a9 #2, by class): every program-valued setting,
// whatever its syntax, reaches checkProgram, so the shell and wrapper ban
// holds for all of them. The test enumerates the key table itself, so a
// key added there is covered without editing this test.
func TestEveryProgramKeyBansShells(t *testing.T) {
	entryFor := func(key string) gitConfigEntry {
		parts := strings.Split(key, ".")
		switch len(parts) {
		case 2:
			return cfgEntry(parts[0], "", parts[1], "")
		case 3:
			sub := parts[1]
			if sub == "*" {
				sub = "x"
			}
			return cfgEntry(parts[0], sub, parts[2], "")
		}
		t.Fatalf("unexpected key %q", key)
		return gitConfigEntry{}
	}
	keys := map[string]gitConfigEntry{}
	for k := range programKeys {
		keys[k] = entryFor(k)
	}
	// The keys programKeyOf recognizes outside the table.
	keys["pager.log"] = cfgEntry("pager", "", "log", "")
	keys["alias.x"] = cfgEntry("alias", "", "x", "")
	keys["lfs.extension.x.clean"] = cfgEntry("lfs", "extension.x", "clean", "")
	keys["lfs.extension.x.smudge"] = cfgEntry("lfs", "extension.x", "smudge", "")
	keys["lfs.customtransfer.x.path"] = cfgEntry("lfs", "customtransfer.x", "path", "")

	shells := []string{"/bin/sh", "sh", "bash", "/usr/bin/env", "env", "python3", "/usr/bin/perl"}
	seen := map[programSyntax]bool{}
	for name, e := range keys {
		syn, ok := programKeyOf(e)
		if !ok {
			t.Errorf("%s is not recognized as program-valued", name)
			continue
		}
		seen[syn] = true
		var values, good []string
		switch syn {
		case syntaxCommand, syntaxLiteral, syntaxBoolOrCommand:
			values, good = shells, []string{"/opt/tools/ok", "oktool"}
		case syntaxGitProxy:
			for _, s := range shells {
				values = append(values, s+" for example.com")
			}
			good = []string{"/opt/tools/ok for example.com"}
		case syntaxBang, syntaxAlias:
			for _, s := range shells {
				values = append(values, "!"+s)
			}
			good = []string{"!/opt/tools/ok", "!oktool"}
		case syntaxCredentialHelper:
			for _, s := range shells {
				values = append(values, "!"+s)
				if strings.HasPrefix(s, "/") {
					values = append(values, s)
				}
			}
			good = []string{"!/opt/tools/ok", "/opt/tools/ok", "oktool"}
		case syntaxToolName:
			// A built-in tool name runs a program of that name.
			values, good = []string{"sh", "bash", "env", "python3"}, []string{"vimdiff"}
		case syntaxRemoteHelper:
			// The value names git-remote-<value>, never a shell; the
			// name still goes through checkProgram.
			e.value, e.hasValue = "ok", true
			r, err := configEntryRefs(e)
			if err != nil || len(r.progNames) == 0 || r.progNames[0] != "git-remote-ok" {
				t.Errorf("%s = ok: %+v %v", name, r, err)
			}
			continue
		default:
			t.Errorf("%s: syntax %d has no case here", name, syn)
			continue
		}
		for _, v := range values {
			e.value, e.hasValue = v, true
			if r, err := configEntryRefs(e); err == nil {
				t.Errorf("%s = %q not refused: %+v", name, v, r)
			} else if !strings.Contains(err.Error(), "shell, interpreter") {
				t.Errorf("%s = %q refused for another reason: %v", name, v, err)
			}
		}
		// A control: an ordinary program is accepted and recorded, so the
		// refusals above come from the ban, not from the syntax.
		for _, v := range good {
			e.value, e.hasValue = v, true
			r, err := configEntryRefs(e)
			if err != nil || len(r.progPaths)+len(r.progNames) == 0 {
				t.Errorf("%s = %q: %+v %v", name, v, r, err)
			}
		}
	}
	for syn := syntaxCommand; syn <= syntaxRemoteHelper; syn++ {
		if !seen[syn] {
			t.Errorf("syntax %d is not used by any program key", syn)
		}
	}
}

// Fix 2: a program setting that resolves, through a symlink, to a shell
// or wrapper refuses like one that names it: by an absolute path in
// config, and by a plain name found on PATH.
func TestExecProgramResolvingToShellRefused(t *testing.T) {
	requireExecSandbox(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Run("absolute path", func(t *testing.T) {
		ws, outside := t.TempDir(), t.TempDir()
		r7Init(t, ws)
		r7Symlink(t, "/bin/sh", filepath.Join(outside, "mypager"))
		r7Git(t, ws, "config", "core.pager", filepath.Join(outside, "mypager"))
		r9Refused(t, ws, ws, "true", "", "core.pager", "resolves to a shell")
	})
	t.Run("name on PATH", func(t *testing.T) {
		ws, bin := t.TempDir(), t.TempDir()
		r7Init(t, ws)
		r7Symlink(t, "/bin/sh", filepath.Join(bin, "mypager"))
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		r7Git(t, ws, "config", "core.pager", "mypager")
		r9Refused(t, ws, ws, "true", "", "resolves to a shell")
	})
	t.Run("ordinary program runs", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		r7Git(t, ws, "config", "core.pager", "less")
		if out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo ok")); err != nil || out != "ok\n" {
			t.Fatalf("refused: %v %q", err, out)
		}
	})
}

// Fix 1 (Astra e9109a9 #1, by class): the sandbox protects paths, so any
// workspace entry that is a second name for a file (a hard link) or that
// reaches outside by itself (a device node, socket or FIFO) refuses exec,
// whether or not git uses it.
func TestExecAliasedWorkspaceEntriesRefused(t *testing.T) {
	requireExecSandbox(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Run("hard link to an outside file", func(t *testing.T) {
		ws, outside := t.TempDir(), t.TempDir()
		r7Write(t, filepath.Join(outside, "target"), "x", 0o644)
		if err := os.Link(filepath.Join(outside, "target"), filepath.Join(ws, "a/b")); err != nil {
			os.MkdirAll(filepath.Join(ws, "a"), 0o755)
			if err := os.Link(filepath.Join(outside, "target"), filepath.Join(ws, "a/b")); err != nil {
				t.Skip(err)
			}
		}
		r9Refused(t, ws, ws, "true", "", "hard links", `workspace path "a/b"`, "pnpm")
		if data, _ := os.ReadFile(filepath.Join(outside, "target")); string(data) != "x" {
			t.Fatal("outside file changed")
		}
	})
	t.Run("two links inside the workspace", func(t *testing.T) {
		ws := t.TempDir()
		r7Write(t, filepath.Join(ws, "one"), "x", 0o644)
		if err := os.Link(filepath.Join(ws, "one"), filepath.Join(ws, "two")); err != nil {
			t.Skip(err)
		}
		r9Refused(t, ws, ws, "true", "", "2 workspace entries", `workspace path "one"`, `workspace path "two"`)
	})
	t.Run("FIFO", func(t *testing.T) {
		ws := t.TempDir()
		if err := syscall.Mkfifo(filepath.Join(ws, "pipe"), 0o644); err != nil {
			t.Skip(err)
		}
		r9Refused(t, ws, ws, "true", "", `workspace path "pipe" is a FIFO`)
	})
	t.Run("many links are counted, three named", func(t *testing.T) {
		ws := t.TempDir()
		for i := 0; i < 5; i++ {
			name := filepath.Join(ws, string(rune('a'+i)))
			r7Write(t, name, "x", 0o644)
			if err := os.Link(name, name+"2"); err != nil {
				t.Skip(err)
			}
		}
		r9Refused(t, ws, ws, "true", "", "10 workspace entries")
	})
	t.Run("single links and directories run", func(t *testing.T) {
		ws := t.TempDir()
		r7Init(t, ws)
		r7Write(t, filepath.Join(ws, "d/e/f"), "x", 0o644)
		r7Symlink(t, "d/e/f", filepath.Join(ws, "sl"))
		if out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo ok")); err != nil || out != "ok\n" {
			t.Fatalf("refused: %v %q", err, out)
		}
	})
}

// Round 13 self-review: a FIFO where git reads a file (a .git entry, an
// included config) would block the open; it refuses instead, promptly.
func TestExecFIFOWhereGitReadsRefused(t *testing.T) {
	requireExecSandbox(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	run := func(t *testing.T, ws string, want ...string) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			r9Refused(t, ws, ws, "true", "", want...)
		}()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("exec hung on a FIFO")
		}
	}
	t.Run(".git FIFO", func(t *testing.T) {
		ws := t.TempDir()
		os.MkdirAll(filepath.Join(ws, "sub"), 0o755)
		if err := syscall.Mkfifo(filepath.Join(ws, "sub/.git"), 0o644); err != nil {
			t.Skip(err)
		}
		run(t, ws, `workspace path "sub/.git"`, "FIFO")
	})
	t.Run("include of an outside FIFO", func(t *testing.T) {
		ws, outside := t.TempDir(), t.TempDir()
		r7Init(t, ws)
		fifo := filepath.Join(outside, "inc")
		if err := syscall.Mkfifo(fifo, 0o644); err != nil {
			t.Skip(err)
		}
		r7Git(t, ws, "config", "include.path", fifo)
		run(t, ws, "not a regular file", "include.path")
	})
}
