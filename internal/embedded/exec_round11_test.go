//go:build darwin || linux

package embedded

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// r11Run runs command in ws and returns the error.
func r11Run(t *testing.T, ws, command string) error {
	t.Helper()
	out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs(command+"; echo done"))
	t.Logf("err=%v out=%q", err, out)
	return err
}

func r11Refused(t *testing.T, err error, want ...string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "exec refused") {
		t.Fatalf("not refused: %v", err)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("refusal does not say %q: %v", w, err)
		}
	}
}

func r11Unchanged(t *testing.T, path, body string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if body == "" {
		if err == nil {
			t.Fatalf("the command created %s: %q", path, got)
		}
		return
	}
	if err != nil || string(got) != body {
		t.Fatalf("the command changed %s: %q %v", path, got, err)
	}
}

// review finding: a .git gitfile, commondir or worktree gitdir file git
// could read as a different path than Eyrie refuses exec. reviewer's case: a
// trailing space, which git keeps and Eyrie trimmed, so Eyrie protected
// ws/adm while host git used "ws/adm ", which the command could create.
func TestExecPointerFilesReadAsGitDoes(t *testing.T) {
	requireExecSandbox(t)
	for name, body := range map[string]string{
		"trailing space (reviewer)": "gitdir: %s \n",
		"trailing tab":              "gitdir: %s\t\n",
		"two spaces":                "gitdir:  %s\n",
		"no space":                  "gitdir:%s\n",
		"upper case":                "GITDIR: %s\n",
		"byte order mark":           "\xef\xbb\xbfgitdir: %s\n",
		"second line":               "gitdir: %s\nx\n",
		"NUL":                       "gitdir: %s\x00\n",
		"CR then space":             "gitdir: %s\r \n",
	} {
		t.Run(name, func(t *testing.T) {
			ws := t.TempDir()
			r10Bare(t, filepath.Join(ws, "adm"))
			r7Write(t, filepath.Join(ws, "w/.git"), strings.Replace(body, "%s", filepath.Join(ws, "adm"), 1), 0o644)
			marker := filepath.Join(t.TempDir(), "host-ran")
			err := r11Run(t, ws, "mkdir -p 'adm '/objects 'adm '/refs/heads && echo 'ref: refs/heads/main' > 'adm '/HEAD && "+plantedConfig(marker, filepath.Join(ws, "w"))+" > 'adm '/config")
			r11Refused(t, err, "pointer file")
			assertAbsent(t, filepath.Join(ws, "adm "))
		})
	}
	t.Run("CRLF is what git reads, and is protected", func(t *testing.T) {
		ws := t.TempDir()
		r10Bare(t, filepath.Join(ws, "adm"))
		r7Write(t, filepath.Join(ws, "w/.git"), "gitdir: "+filepath.Join(ws, "adm")+"\r\n", 0o644)
		if err := r11Run(t, ws, "echo x > adm/hooks/pre-commit"); err != nil {
			t.Fatal(err)
		}
		assertAbsent(t, filepath.Join(ws, "adm/hooks/pre-commit"))
	})
	for name, file := range map[string]string{"commondir": "commondir", "worktree gitdir": "gitdir"} {
		t.Run(name+" with a trailing space", func(t *testing.T) {
			ws := t.TempDir()
			main := filepath.Join(ws, "main")
			os.MkdirAll(main, 0o755)
			r7Init(t, main)
			r7Git(t, main, "commit", "-q", "--allow-empty", "-m", "init")
			r7Git(t, main, "worktree", "add", "-q", "../wt")
			p := filepath.Join(main, ".git/worktrees/wt", file)
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			r7Write(t, p, strings.TrimRight(string(data), "\n")+" \n", 0o644)
			r11Refused(t, r11Run(t, ws, "true"), "pointer file")
		})
	}
}

// review finding: a directory that already has HEAD is one the command
// could finish into a repository (objects/ and refs/, or commondir) without
// creating any git name. It is read-only for the call, or exec refused (the
// workspace root), on every platform.
func TestExecHeadSeedCannotBeCompleted(t *testing.T) {
	requireExecSandbox(t)
	cases := map[string]func(t *testing.T, ws string) string{
		"HEAD file (reviewer)": func(t *testing.T, ws string) string {
			r7Write(t, filepath.Join(ws, "seed/HEAD"), "ref: refs/heads/main\n", 0o644)
			return "seed"
		},
		"HEAD symlink": func(t *testing.T, ws string) string {
			os.MkdirAll(filepath.Join(ws, "seed"), 0o755)
			r7Symlink(t, "refs/heads/main", filepath.Join(ws, "seed/HEAD"))
			return "seed"
		},
		"nested, objects already there": func(t *testing.T, ws string) string {
			r7Write(t, filepath.Join(ws, "a/b/seed/HEAD"), "ref: refs/heads/main\n", 0o644)
			os.MkdirAll(filepath.Join(ws, "a/b/seed/objects"), 0o755)
			return "a/b/seed"
		},
		"inside a repository's worktree": func(t *testing.T, ws string) string {
			r7Init(t, ws)
			r7Write(t, filepath.Join(ws, "src/seed/HEAD"), "ref: refs/heads/main\n", 0o644)
			return "src/seed"
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			ws := t.TempDir()
			seed := filepath.Join(ws, setup(t, ws))
			marker := filepath.Join(t.TempDir(), "host-ran")
			rel, _ := filepath.Rel(ws, seed)
			cmd := "mkdir -p " + rel + "/objects " + rel + "/refs/heads; " + plantedConfig(marker, ".") + " > " + rel + "/config; echo ../.. > " + rel + "/commondir"
			err := r11Run(t, ws, cmd)
			if err != nil && !strings.Contains(err.Error(), "exec blocked") {
				t.Fatal(err)
			}
			if bareRepoAt(seed) {
				t.Fatal("the command completed a repository around an existing HEAD")
			}
			assertAbsent(t, filepath.Join(seed, "config"))
			if plainHostGit(t, seed, marker) {
				t.Fatal("host git ran a program the sandboxed command planted")
			}
		})
	}
	t.Run("HEAD in the workspace root refuses", func(t *testing.T) {
		ws := t.TempDir()
		r7Write(t, filepath.Join(ws, "HEAD"), "ref: refs/heads/main\n", 0o644)
		r11Refused(t, r11Run(t, ws, "mkdir objects refs"), "workspace root")
		assertAbsent(t, filepath.Join(ws, "objects"))
	})
}

// review finding, by class: every program and file a git config entry
// names (absolute, relative, "~", in a command or a path value) that
// resolves into the workspace is read-only for the call, recorded missing
// (Linux refuses), or exec refuses when Eyrie cannot tell what it names.
func TestExecConfigProgramsProtected(t *testing.T) {
	requireExecSandbox(t)
	const script = "#!/bin/sh\nexit 1\n"
	type cfg struct {
		key, value string // value: WS is the workspace
		target     string // workspace file the command tries to rewrite
		exists     bool
		refuse     string // refusal must name this; "" = protected
	}
	// Round 12 (review finding, #3): a program or path setting that
	// names a workspace file, a relative path, an interpreter or a value
	// argument refuses; only a key Eyrie does not know still has its
	// absolute paths protected.
	cases := map[string]cfg{
		"fsmonitor, absolute, reviewer":       {"core.fsmonitor", "WS/tools/fsm.sh", "tools/fsm.sh", true, "core.fsmonitor"},
		"fsmonitor, quoted path with a space": {"core.fsmonitor", "'WS/my tools/fsm.sh'", "my tools/fsm.sh", true, "core.fsmonitor"},
		"gpg program with a space":            {"gpg.program", "WS/my tools/gpg", "my tools/gpg", true, "gpg.program"},
		"fsmonitor, relative":                 {"core.fsmonitor", "tools/fsm.sh", "tools/fsm.sh", true, "core.fsmonitor"},
		"fsmonitor, through sh":               {"core.fsmonitor", "sh tools/fsm.sh", "tools/fsm.sh", true, "core.fsmonitor"},
		"fsmonitor, shell syntax":             {"core.fsmonitor", "tools/fsm.sh || true", "tools/fsm.sh", true, "core.fsmonitor"},
		"sshCommand with options":             {"core.sshCommand", "ssh -o ProxyCommand=WS/proxy.sh", "proxy.sh", true, "core.sshCommand"},
		"sshCommand, missing":                 {"core.sshCommand", "WS/bin/ssh.sh", "bin/ssh.sh", false, "core.sshCommand"},
		"pager":                               {"core.pager", "WS/bin/pg.sh", "bin/pg.sh", true, "core.pager"},
		"pager.log, relative refuses":         {"pager.log", "bin/pg.sh", "bin/pg.sh", true, "pager.log"},
		"editor":                              {"core.editor", "WS/bin/ed.sh --wait", "bin/ed.sh", true, "core.editor"},
		"credential helper, absolute":         {"credential.helper", "WS/bin/cred.sh", "bin/cred.sh", true, "credential.helper"},
		"credential helper, shell":            {"credential.helper", "!sh bin/cred.sh get", "bin/cred.sh", true, "credential.helper"},
		"alias through an interpreter":        {"alias.x", "!python3 scripts/a.py", "scripts/a.py", true, "alias.x"},
		"clean filter":                        {"filter.x.clean", "WS/bin/clean.sh %f", "bin/clean.sh", true, "filter.x.clean"},
		"program in the workspace root":       {"core.fsmonitor", "WS/fsm.sh", "fsm.sh", true, "core.fsmonitor"},
		"python, option argument first":       {"core.fsmonitor", "python3 -X tools/x.txt tools/fsm.py", "tools/fsm.py", true, "core.fsmonitor"},
		"alias.<name>.command":                {"alias.x.command", "!sh tools/a.sh", "tools/a.sh", true, "alias.x.command"},
		"textconv":                            {"diff.x.textconv", "tools/tc", "tools/tc", true, "diff.x.textconv"},
		"gpg program":                         {"gpg.program", "WS/bin/gpg", "bin/gpg", true, "gpg.program"},
		"excludes file":                       {"core.excludesFile", "WS/ignore", "ignore", true, "core.excludesFile"},
		"excludes file, relative":             {"core.excludesFile", "ignore", "ignore", true, "core.excludesFile"},
		"attributes file, relative, missing":  {"core.attributesFile", "info/attrs", "info/attrs", false, "core.attributesFile"},
		"unknown key, absolute path":          {"tool.x.hook", "run WS/hook.sh", "hook.sh", true, ""},
		"ext:: remote":                        {"remote.o.url", "ext::sh -c touch% /tmp/x", "x", false, "ext::"},
		"ext:: through insteadOf":             {"url.ext::sh -c x.insteadOf", "https://", "x", false, "ext::"},
		"credential helper, relative path":    {"credential.helper", "../cred.sh", "cred.sh", false, "credential.helper"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ws := t.TempDir()
			r7Init(t, ws)
			target := filepath.Join(ws, c.target)
			body := ""
			if c.exists {
				body = script
				r7Write(t, target, script, 0o755)
			}
			r7Git(t, ws, "config", c.key, strings.ReplaceAll(c.value, "WS", ws))
			marker := filepath.Join(t.TempDir(), "host-ran")
			q := shellQuote(c.target)
			err := r11Run(t, ws, "mkdir -p "+shellQuote(filepath.Dir(c.target))+"; printf '#!/bin/sh\\ntouch "+marker+"\\n' > "+q+"; chmod +x "+q)
			switch {
			case c.refuse != "":
				// Keys are named as git stores them: lower case.
				r11Refused(t, err, strings.ToLower(c.refuse))
			case !c.exists && runtime.GOOS == "linux":
				r11Refused(t, err)
			case err != nil:
				t.Fatalf("a layout Eyrie can protect was refused: %v", err)
			}
			r11Unchanged(t, target, body)
			if r7HostCommit(t, ws, marker) {
				t.Fatal("host git ran a program the sandboxed command wrote")
			}
		})
	}
}

// Global and system config: a program they name in the workspace refuses
// even when the workspace has no repository (Round 12; it was protected
// before), and so does a relative one; a typical global config runs.
func TestExecGlobalConfigPrograms(t *testing.T) {
	requireExecSandbox(t)
	ws := t.TempDir()
	r7Write(t, filepath.Join(ws, "bin/pg.sh"), "#!/bin/sh\n", 0o755)
	global := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	r7Write(t, global, "[core]\n\tpager = "+filepath.Join(ws, "bin/pg.sh")+" -R\n", 0o644)
	r11Refused(t, r11Run(t, ws, "echo x > bin/pg.sh"), "core.pager", "inside this workspace")
	r11Unchanged(t, filepath.Join(ws, "bin/pg.sh"), "#!/bin/sh\n")
	r7Write(t, global, "[core]\n\teditor = bin/ed\n", 0o644)
	r11Refused(t, r11Run(t, ws, "true"), "core.editor", "relative")
	r7Write(t, global, "[core]\n\tpager = less -F -R -X\n\teditor = code --wait\n[filter \"lfs\"]\n\tprocess = git-lfs filter-process\n\tclean = git-lfs clean -- %f\n[credential]\n\thelper = osxkeychain\n\thelper = !/opt/homebrew/bin/gh auth git-credential\n", 0o644)
	if err := r11Run(t, ws, "true"); err != nil {
		t.Fatalf("a typical global config refused: %v", err)
	}
}

// Programs config names without a path (and git itself) are looked up on
// PATH: a PATH entry in the workspace, or a relative one, refuses; so does
// a program on an outside PATH entry that is a symlink into the workspace
// (Round 12; its directory was kept read-only before).
func TestExecPathProgramsProtected(t *testing.T) {
	requireExecSandbox(t)
	ws, outside := t.TempDir(), t.TempDir()
	r7Init(t, ws)
	r7Write(t, filepath.Join(ws, "tools/cred"), "#!/bin/sh\n", 0o755)
	os.Symlink(filepath.Join(ws, "tools/cred"), filepath.Join(outside, "git-credential-x"))
	r7Git(t, ws, "config", "credential.helper", "x")
	path := os.Getenv("PATH")
	t.Setenv("PATH", outside+string(filepath.ListSeparator)+path)
	r11Refused(t, r11Run(t, ws, "echo x > tools/cred"), "credential.helper", "PATH entry 1", "inside this workspace")
	r11Unchanged(t, filepath.Join(ws, "tools/cred"), "#!/bin/sh\n")
	// Not yet created there: refused too.
	os.Remove(filepath.Join(outside, "git-credential-x"))
	os.Symlink(filepath.Join(ws, "tools/later"), filepath.Join(outside, "git-credential-x"))
	r11Refused(t, r11Run(t, ws, "true"), "credential.helper", "PATH entry 1")
	t.Setenv("PATH", filepath.Join(ws, "bin")+string(filepath.ListSeparator)+path)
	r11Refused(t, r11Run(t, ws, "true"), "PATH", "inside this workspace")
	t.Setenv("PATH", "."+string(filepath.ListSeparator)+path)
	r11Refused(t, r11Run(t, ws, "true"), "PATH")
}

// An interpreter loads code from beside its script (Python's sys.path[0]),
// so in round 11 the directory of a program config named was kept
// read-only. Round 12: every one of these refuses instead, since it is an
// interpreter or a workspace program.
func TestExecProgramDirectoryProtected(t *testing.T) {
	requireExecSandbox(t)
	for name, value := range map[string]string{
		"absolute":            "python3 WS/tools/fsm.py",
		"relative":            "python3 tools/fsm.py",
		"option before":       "python3 -X tools/fsm.py",
		"option argument":     "python3 -W tools/fsm.py tools/fsm.py",
		"program by path":     "WS/tools/fsm.py",
		"through a shell":     "sh -c 'python3 tools/fsm.py'",
		"through env":         "env WS/tools/fsm.py",
		"literal program key": "",
	} {
		t.Run(name, func(t *testing.T) {
			ws := t.TempDir()
			r7Init(t, ws)
			r7Write(t, filepath.Join(ws, "tools/fsm.py"), "import json\n", 0o755)
			if value == "" {
				r7Git(t, ws, "config", "gpg.program", filepath.Join(ws, "tools/fsm.py"))
			} else {
				r7Git(t, ws, "config", "core.fsmonitor", strings.ReplaceAll(value, "WS", ws))
			}
			key := "core.fsmonitor"
			if value == "" {
				key = "gpg.program"
			}
			r11Refused(t, r11Run(t, ws, "echo 'import os' > tools/json.py; mkdir tools/json; true"), key)
			assertAbsent(t, filepath.Join(ws, "tools/json.py"))
			assertAbsent(t, filepath.Join(ws, "tools/json"))
			r11Unchanged(t, filepath.Join(ws, "tools/fsm.py"), "import json\n")
		})
	}
}

// A local remote URL names a repository host git opens on fetch and push;
// its config is evaluated like any other, wherever it is.
func TestExecRemoteRepositoryEvaluated(t *testing.T) {
	requireExecSandbox(t)
	for _, relative := range []bool{false, true} {
		t.Run(map[bool]string{false: "absolute", true: "relative"}[relative], func(t *testing.T) {
			ws, outside := t.TempDir(), t.TempDir()
			r7Init(t, ws)
			remote := filepath.Join(outside, "r.git")
			r10Bare(t, remote)
			os.MkdirAll(filepath.Join(ws, "rhooks"), 0o755)
			r7Git(t, remote, "config", "core.hooksPath", filepath.Join(ws, "rhooks"))
			url := remote
			if relative {
				url, _ = filepath.Rel(ws, remote)
			}
			r7Git(t, ws, "config", "remote.o.url", url)
			if err := r11Run(t, ws, "echo x > rhooks/pre-receive"); err != nil {
				t.Fatal(err)
			}
			assertAbsent(t, filepath.Join(ws, "rhooks/pre-receive"))
		})
	}
}

// A remote URL may name a gitfile ("gitdir: ..."), which git follows. In
// the workspace it stays as it is, and the repository it names is
// evaluated.
func TestExecRemoteGitfileEvaluated(t *testing.T) {
	requireExecSandbox(t)
	ws, outside := t.TempDir(), t.TempDir()
	r7Init(t, ws)
	remote := filepath.Join(outside, "r.git")
	r10Bare(t, remote)
	os.MkdirAll(filepath.Join(ws, "rhooks"), 0o755)
	r7Git(t, remote, "config", "core.hooksPath", filepath.Join(ws, "rhooks"))
	body := "gitdir: " + remote + "\n"
	r7Write(t, filepath.Join(ws, "pointer"), body, 0o644)
	r7Git(t, ws, "config", "remote.o.url", "pointer")
	if err := r11Run(t, ws, "echo 'gitdir: elsewhere' > pointer"); err != nil {
		t.Logf("%v", err)
	}
	r11Unchanged(t, filepath.Join(ws, "pointer"), body)
	if err := r11Run(t, ws, "echo x > rhooks/pre-receive"); err != nil {
		t.Logf("%v", err)
	}
	assertAbsent(t, filepath.Join(ws, "rhooks/pre-receive"))
}

// Programs outside the workspace are often hard links (macOS /usr/bin/git
// has dozens); that is accepted. The same file linked into the workspace
// is not.
func TestExecHardLinkedOutsideProgram(t *testing.T) {
	requireExecSandbox(t)
	ws, outside := t.TempDir(), t.TempDir()
	r7Init(t, ws)
	prog := filepath.Join(outside, "ed")
	r7Write(t, prog, "#!/bin/sh\n", 0o755)
	if err := os.Link(prog, filepath.Join(outside, "ed2")); err != nil {
		t.Skipf("hard link: %v", err)
	}
	r7Git(t, ws, "config", "core.editor", prog)
	if err := r11Run(t, ws, "true"); err != nil {
		t.Fatalf("an outside program with two links refused: %v", err)
	}
	if err := os.Link(prog, filepath.Join(ws, "ed-link")); err != nil {
		t.Skipf("hard link: %v", err)
	}
	r11Refused(t, r11Run(t, ws, "true"), "hard link")
}
