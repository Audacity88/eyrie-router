//go:build darwin || linux

package embedded

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Astra 9168858 #1 and the Round 12 audit of its class: a refusal never
// carries a config value, file contents, a symlink target or an
// environment value. Each case plants the marker in exactly the place one
// refusal path reads, runs exec through AgentLoop, and checks the error,
// the tool result the model receives, the agent log and slog.
const r12Secret = "EYRIE-R12-SECRET-7f3a"

type r12LeakCase struct {
	name string
	// setup prepares ws (a repository unless bare is set) and returns
	// words the refusal must name (the key, the file, a label).
	setup func(t *testing.T, ws string) []string
	bare  bool
	// linuxOnly: only the Linux sandbox refuses (missing paths).
	linuxOnly bool
	// workspace, when set, makes the workspace (and may plant files around
	// it) instead of a fresh temp directory.
	workspace func(t *testing.T) string
}

func r12AppendConfig(t *testing.T, ws, body string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(ws, ".git/config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(body); err != nil {
		t.Fatal(err)
	}
}

func r12LeakCases() []r12LeakCase {
	S := r12Secret
	cases := []r12LeakCase{
		{name: "credential helper with a password", setup: func(t *testing.T, ws string) []string {
			r12AppendConfig(t, ws, "[credential]\n\thelper = \"!f() { echo password="+S+"; }; f\"\n")
			return []string{"credential.helper", `config of the git directory workspace path ".git"`}
		}},
		{name: "credential helper with a token argument", setup: func(t *testing.T, ws string) []string {
			r12AppendConfig(t, ws, "[credential]\n\thelper = store --token="+S+"\n")
			return []string{"credential.helper"}
		}},
		{name: "token in a credential URL subsection", setup: func(t *testing.T, ws string) []string {
			r12AppendConfig(t, ws, "[credential \"https://bot:"+S+"@example.invalid\"]\n\thelper = \"!echo x\"\n")
			return []string{"credential.<subsection>.helper"}
		}},
		{name: "secret in an insteadOf rewrite target", setup: func(t *testing.T, ws string) []string {
			r12AppendConfig(t, ws, "[url \"ext::sh -c "+S+"\"]\n\tinsteadOf = https://example.invalid/\n")
			return []string{"url.<subsection>.insteadof"}
		}},
		{name: "secret in an ssh command", setup: func(t *testing.T, ws string) []string {
			r12AppendConfig(t, ws, "[core]\n\tsshCommand = ssh -o ProxyCommand="+S+"\n")
			return []string{"core.sshcommand"}
		}},
		{name: "secret in a pager", setup: func(t *testing.T, ws string) []string {
			r12AppendConfig(t, ws, "[core]\n\tpager = sh -c '"+S+"'\n")
			return []string{"core.pager"}
		}},
		{name: "secret in an alias", setup: func(t *testing.T, ws string) []string {
			r12AppendConfig(t, ws, "[alias]\n\tpush2 = \"!curl -u "+S+" x\"\n")
			return []string{"alias.push2"}
		}},
		{name: "unknown ~user", setup: func(t *testing.T, ws string) []string {
			r12AppendConfig(t, ws, "[core]\n\thooksPath = ~"+S+"/hooks\n")
			return []string{"core.hookspath", "~user"}
		}},
		{name: "%(prefix) path", setup: func(t *testing.T, ws string) []string {
			r12AppendConfig(t, ws, "[include]\n\tpath = %(prefix)/"+S+"\n")
			return []string{"include.path"}
		}},
		{name: "relative path in a global config", setup: func(t *testing.T, ws string) []string {
			global := filepath.Join(t.TempDir(), "global")
			r7Write(t, global, "[core]\n\tfsmonitor = "+S+"/mon\n", 0o644)
			t.Setenv("GIT_CONFIG_GLOBAL", global)
			return []string{"core.fsmonitor", "GIT_CONFIG_GLOBAL"}
		}},
		{name: "relative signing key", setup: func(t *testing.T, ws string) []string {
			r12AppendConfig(t, ws, "[gpg]\n\tformat = ssh\n[user]\n\tsigningKey = keys/"+S+"\n")
			return []string{"user.signingkey"}
		}},
		{name: "gitdir pointer with an extra space", bare: true, setup: func(t *testing.T, ws string) []string {
			r7Write(t, filepath.Join(ws, "sub/.git"), "gitdir:  /"+S+"\n", 0o644)
			return []string{`workspace path "sub/.git"`}
		}},
		{name: "gitdir pointer to a missing workspace directory", bare: true, setup: func(t *testing.T, ws string) []string {
			r7Write(t, filepath.Join(ws, "sub/.git"), "gitdir: ../"+S+"/admin\n", 0o644)
			return []string{`workspace path "sub/.git"`}
		}},
		{name: "gitdir pointer through a workspace symlink", bare: true, setup: func(t *testing.T, ws string) []string {
			os.MkdirAll(filepath.Join(ws, "real"), 0o755)
			r7Symlink(t, "real", filepath.Join(ws, "lnk"))
			r7Write(t, filepath.Join(ws, "sub/.git"), "gitdir: "+filepath.Join(ws, "lnk", S)+"\n", 0o644)
			return []string{`workspace path "sub/.git"`, `workspace path "lnk"`}
		}},
		{name: "alternates entry with whitespace", setup: func(t *testing.T, ws string) []string {
			r7Write(t, filepath.Join(ws, ".git/objects/info/alternates"), "/tmp/"+S+" \n", 0o644)
			return []string{"alternates"}
		}},
		{name: "alternates entry through a workspace symlink", setup: func(t *testing.T, ws string) []string {
			os.MkdirAll(filepath.Join(ws, "real"), 0o755)
			r7Symlink(t, "real", filepath.Join(ws, "lnk"))
			r7Write(t, filepath.Join(ws, ".git/objects/info/alternates"), filepath.Join(ws, "lnk", S)+"\n", 0o644)
			return []string{"alternates"}
		}},
		{name: "relative PATH entry", setup: func(t *testing.T, ws string) []string {
			r12AppendConfig(t, ws, "[core]\n\tpager = less\n")
			t.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+S+"/bin")
			return []string{"PATH entry"}
		}},
		{name: "workspace PATH entry", setup: func(t *testing.T, ws string) []string {
			os.MkdirAll(filepath.Join(ws, S), 0o755)
			t.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+filepath.Join(ws, S))
			return []string{"PATH entry"}
		}},
		{name: "include through a workspace symlink", setup: func(t *testing.T, ws string) []string {
			os.MkdirAll(filepath.Join(ws, "real"), 0o755)
			r7Symlink(t, "real", filepath.Join(ws, "lnk"))
			r12AppendConfig(t, ws, "[include]\n\tpath = "+filepath.Join(ws, "lnk", S+".cfg")+"\n")
			return []string{"include.path"}
		}},
		{name: "include hard-linked into the workspace", setup: func(t *testing.T, ws string) []string {
			inc := filepath.Join(t.TempDir(), S+".cfg")
			r7Write(t, inc, "", 0o644)
			if err := os.Link(inc, filepath.Join(ws, "alias")); err != nil {
				t.Skip(err)
			}
			r12AppendConfig(t, ws, "[include]\n\tpath = "+inc+"\n")
			return []string{"hard links", `workspace path "alias"`}
		}},
		{name: "hook path in a missing workspace directory", linuxOnly: true, setup: func(t *testing.T, ws string) []string {
			r12AppendConfig(t, ws, "[core]\n\thooksPath = "+filepath.Join(ws, S)+"\n")
			return []string{"does not exist"}
		}},
		{name: "outside symlink target text", setup: func(t *testing.T, ws string) []string {
			outside := t.TempDir()
			target := filepath.Join(outside, S)
			r7Write(t, target, "", 0o644)
			r7Symlink(t, target, filepath.Join(outside, "via"))
			if err := os.Link(target, filepath.Join(ws, "alias")); err != nil {
				t.Skip(err)
			}
			r12AppendConfig(t, ws, "[include]\n\tpath = "+filepath.Join(outside, "via")+"\n")
			return []string{"hard links"}
		}},
	}
	return append(cases, r13WalkerLeakCases()...)
}

// Round 13 (Astra e9109a9 #3): the walkers that follow config, pointer
// files, enclosing directories and symlinks outside the workspace refuse
// without spelling any path they resolved or derived there. Each case puts
// the secret in an outside directory name the walker reaches and then
// refuses on.
func r13WalkerLeakCases() []r12LeakCase {
	S := r12Secret
	outsideLink := func(t *testing.T, from, to string) {
		t.Helper()
		if err := os.Link(from, to); err != nil {
			t.Skip(err)
		}
	}
	return []r12LeakCase{
		{name: "hooksPath to an outside directory with a hard-linked hook", setup: func(t *testing.T, ws string) []string {
			dir := filepath.Join(t.TempDir(), S, "hooks")
			r7Write(t, filepath.Join(dir, "pre-commit"), "#!/bin/sh\n", 0o755)
			outsideLink(t, filepath.Join(dir, "pre-commit"), filepath.Join(filepath.Dir(dir), "other"))
			r12AppendConfig(t, ws, "[core]\n\thooksPath = "+dir+"\n")
			return []string{"hard links"}
		}},
		{name: "include of an outside file with a second outside link", setup: func(t *testing.T, ws string) []string {
			dir := filepath.Join(t.TempDir(), S)
			r7Write(t, filepath.Join(dir, "inc.cfg"), "", 0o644)
			outsideLink(t, filepath.Join(dir, "inc.cfg"), filepath.Join(dir, "again.cfg"))
			r12AppendConfig(t, ws, "[include]\n\tpath = "+filepath.Join(dir, "inc.cfg")+"\n")
			return []string{"hard links", "include.path"}
		}},
		{name: "include through an outside symlink chain into a secret directory", setup: func(t *testing.T, ws string) []string {
			outside := t.TempDir()
			dir := filepath.Join(outside, S)
			r7Write(t, filepath.Join(dir, "real.cfg"), "", 0o644)
			outsideLink(t, filepath.Join(dir, "real.cfg"), filepath.Join(dir, "again.cfg"))
			r7Symlink(t, filepath.Join(dir, "real.cfg"), filepath.Join(outside, "hop2"))
			r7Symlink(t, filepath.Join(outside, "hop2"), filepath.Join(outside, "hop1"))
			r12AppendConfig(t, ws, "[include]\n\tpath = "+filepath.Join(outside, "hop1")+"\n")
			return []string{"hard links"}
		}},
		{name: "enclosing repository under a secret directory with a hard-linked config", bare: true, workspace: func(t *testing.T) string {
			outer := filepath.Join(t.TempDir(), S)
			os.MkdirAll(outer, 0o755)
			r7Init(t, outer)
			outsideLink(t, filepath.Join(outer, ".git/config"), filepath.Join(outer, "cfg2"))
			ws := filepath.Join(outer, "sub")
			os.MkdirAll(ws, 0o755)
			return ws
		}, setup: func(t *testing.T, ws string) []string {
			return []string{"hard links", "above the workspace"}
		}},
		{name: "separate git dir in a secret directory with a hard-linked HEAD", bare: true, setup: func(t *testing.T, ws string) []string {
			admin := filepath.Join(t.TempDir(), S, "admin")
			os.MkdirAll(filepath.Dir(admin), 0o755)
			r7Git(t, ws, "init", "-q", "--separate-git-dir", admin)
			outsideLink(t, filepath.Join(admin, "HEAD"), filepath.Join(filepath.Dir(admin), "head2"))
			return []string{"hard links"}
		}},
		{name: "commondir into a secret directory with a hard-linked config", bare: true, setup: func(t *testing.T, ws string) []string {
			admin := filepath.Join(t.TempDir(), "admin")
			os.MkdirAll(filepath.Join(admin, "worktrees", "wt"), 0o755)
			common := filepath.Join(t.TempDir(), S, "common.git")
			r10Bare(t, common)
			outsideLink(t, filepath.Join(common, "config"), filepath.Join(filepath.Dir(common), "config2"))
			r7Write(t, filepath.Join(admin, "worktrees", "wt", "HEAD"), "ref: refs/heads/main\n", 0o644)
			r7Write(t, filepath.Join(admin, "worktrees", "wt", "commondir"), common+"\n", 0o644)
			r7Write(t, filepath.Join(ws, ".git"), "gitdir: "+filepath.Join(admin, "worktrees", "wt")+"\n", 0o644)
			return []string{"hard links"}
		}},
		{name: "alternates into a secret directory with a hard-linked file", setup: func(t *testing.T, ws string) []string {
			objs := filepath.Join(t.TempDir(), S, "objects")
			r7Write(t, filepath.Join(objs, "info", "alternates"), "", 0o644)
			outsideLink(t, filepath.Join(objs, "info", "alternates"), filepath.Join(objs, "alt2"))
			r7Write(t, filepath.Join(ws, ".git/objects/info/alternates"), objs+"\n", 0o644)
			return []string{"hard links"}
		}},
	}
}

func TestExecRefusalsNeverLeakSecrets(t *testing.T) {
	requireExecSandbox(t)
	for _, tc := range r12LeakCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
			ws := t.TempDir()
			if tc.workspace != nil {
				ws = tc.workspace(t)
			}
			if !tc.bare {
				r7Init(t, ws)
			}
			want := tc.setup(t, ws)
			var slogBuf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
			defer slog.SetDefault(prev)
			tools := NewToolRegistry()
			tools.Register(builtinExec(ws, allowExec))
			logs := NewLogBuffer(64)
			loop := NewAgentLoop(&scriptedProvider{tool: "exec", args: execArgs("touch ran")}, tools, DefaultLoopConfig(), logs)
			var result string
			for ev := range loop.Run(context.Background(), "", []Message{{Role: "user", Content: "run it"}}, "m") {
				if ev.Type == "tool_result" {
					result += ev.Output
				}
			}
			// The same call directly, for the error itself.
			_, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("touch ran2"))
			if err == nil {
				if tc.linuxOnly && runtime.GOOS != "linux" {
					return
				}
				t.Fatalf("not refused; result %q", result)
			}
			var logText strings.Builder
			for _, e := range logs.Entries() {
				logText.WriteString(e.Message + "\n")
			}
			for where, text := range map[string]string{"error": err.Error(), "tool result": result, "agent log": logText.String(), "slog": slogBuf.String()} {
				if strings.Contains(text, r12Secret) || strings.Contains(strings.ToLower(text), strings.ToLower(r12Secret)) {
					t.Fatalf("%s leaks the planted secret: %q", where, text)
				}
			}
			t.Logf("refusal: %v", err)
			if !strings.Contains(result, "exec refused") {
				t.Fatalf("tool result is not the refusal: %q", result)
			}
			for _, w := range want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("refusal does not name %q: %v", w, err)
				}
			}
			assertAbsent(t, filepath.Join(ws, "ran"))
		})
	}
}
