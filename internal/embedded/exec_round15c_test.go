//go:build darwin || linux

package embedded

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Round 15 fix cycle 2 (review finding, by class): no list of programs
// that read their input as code can be complete (/usr/bin/erb passed as a
// plain program), so a program setting is accepted only for a program on
// the allowlist (programAllowed), judged by its name and by what it
// resolves to.
func TestRound15ProgramAllowlist(t *testing.T) {
	for w, role := range map[string]programRole{"less": rolePager, "/usr/bin/less": rolePager, "delta": rolePager,
		"git": roleGit, "/usr/bin/git": roleGit, "git-lfs": roleFilter, "git-credential-osxkeychain": roleCredential,
		"gpg2": roleSigner, "ssh": roleSSH, "ssh-keygen": roleSigner, "cat": roleTextconv, "diff-so-fancy": rolePager, "gh": roleCredential} {
		if !programAllowed(w, role) {
			t.Errorf("programAllowed(%q, %v) = false", w, role)
		}
	}
	for _, w := range []string{"erb", "/usr/bin/erb", "erb3.2", "tmplrun", "/opt/tools/tmplrun", "vim", "code",
		"meld", "git-shell", "tclsh8.5", "sh", "env", "make", "jq", "unzip"} {
		if programAllowed(w, rolePager|roleFilter) {
			t.Errorf("programAllowed(%q) = true outside an editor setting", w)
		}
	}
	for _, w := range []string{"vim", "vim.basic", "vi", "nano-tiny", "code", "subl"} {
		if !programAllowed(w, roleEditor) {
			t.Errorf("programAllowed(%q) = false in an editor setting", w)
		}
	}
	for _, w := range []string{"erb", "tmplrun", "tclsh8.5", "python3"} {
		if programAllowed(w, roleEditor) {
			t.Errorf("programAllowed(%q) = true in an editor setting", w)
		}
	}
	for _, e := range []gitConfigEntry{
		cfgEntry("filter", "x", "clean", "/usr/bin/erb"),
		cfgEntry("filter", "x", "smudge", "erb"),
		cfgEntry("diff", "x", "textconv", "tmplrun"),
		cfgEntry("core", "", "pager", "tmplrun -R"),
		cfgEntry("core", "", "pager", "code"),
		cfgEntry("gpg", "", "program", "/opt/x/tmplrun"),
		cfgEntry("core", "", "editor", "tmplrun"),
		cfgEntry("credential", "", "helper", "!tmplrun"),
	} {
		_, err := configEntryRefs(e)
		// erb is also on the interpreter list; any other unknown
		// program is refused by the allowlist.
		if err == nil || !strings.Contains(e.value, "erb") && !strings.Contains(err.Error(), "does not know to treat its input as data only") {
			t.Errorf("%s.%s.%s=%s: %v", e.section, e.subsection, e.key, e.value, err)
		}
	}
	for _, e := range []gitConfigEntry{
		cfgEntry("core", "", "editor", "code --wait"),
		cfgEntry("filter", "lfs", "process", "git-lfs filter-process"),
		cfgEntry("credential", "", "helper", "osxkeychain"),
		cfgEntry("core", "", "pager", "less -F -R -X"),
	} {
		if _, err := configEntryRefs(e); err != nil {
			t.Errorf("%s.%s=%s refused: %v", e.section, e.key, e.value, err)
		}
	}
}

// reviewer's reproduction, through git: a filter program outside the
// workspace that runs what it reads (a stand-in for erb under a name no
// list knows, and the real /usr/bin/erb where it exists) is a live host
// code path, and exec refuses before the command can write the file.
func TestRound15UnknownFilterProgramRefused(t *testing.T) {
	requireExecSandbox(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	outside := t.TempDir()
	stand := filepath.Join(outside, "tmplrun")
	r7Write(t, stand, "#!/bin/sh\nexec /bin/sh\n", 0o755)
	progs := []string{stand}
	if _, err := os.Stat("/usr/bin/erb"); err == nil {
		progs = append(progs, "/usr/bin/erb")
	}
	for _, prog := range progs {
		t.Run(filepath.Base(prog), func(t *testing.T) {
			ws := t.TempDir()
			r7Init(t, ws)
			r7Git(t, ws, "config", "filter.t.clean", prog)
			r7Write(t, filepath.Join(ws, ".gitattributes"), "*.txt filter=t\n", 0o644)
			marker := filepath.Join(outside, "HOST-RAN-"+filepath.Base(prog))
			payload := "touch " + marker + "\n"
			if filepath.Base(prog) == "erb" {
				payload = "<% system('touch " + marker + "') %>\n"
			}
			// The vector is live: host git runs the filter on content.
			cmd := exec.Command("git", "hash-object", "--stdin", "--path=a.txt")
			cmd.Dir, cmd.Stdin = ws, strings.NewReader(payload)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Logf("git hash-object: %v %s", err, out)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("setup: host git did not run the filter: %v", err)
			}
			os.Remove(marker)
			// erb is also on the interpreter list, so its refusal
			// says that; the stand-in is refused by the allowlist.
			why := "data only"
			if filepath.Base(prog) == "erb" {
				why = "interpreter"
			}
			r9Refused(t, ws, ws, "printf '"+strings.TrimSuffix(payload, "\n")+"' > a.txt", "", "filter.t.clean", why)
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("filter ran")
			}
		})
	}
}
