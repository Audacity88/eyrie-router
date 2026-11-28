//go:build darwin || linux

package embedded

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/gitsafe"
)

func chmodTree(root string) { exec.Command("chmod", "-R", "u+rwx", root).Run() }

// ZeroClaw acbc30e R1 (TestProbe3FailClosedLeavesLive, ...NoChmod): the
// command plants a repository and removes write permission from its
// directory, a parent, or the workspace root, so the quarantine rename
// fails. Eyrie must restore owner access and quarantine anyway: plain host
// git must not run the planted program, neither with the permissions the
// command left nor after the user restores them, and a second call must not
// accept the repository as pre-existing.
func TestExecQuarantineRestoresWriteAccess(t *testing.T) {
	requireExecSandbox(t)
	if execSandboxRefusesNewGit {
		t.Skip("this sandbox refuses creating the metadata at all")
	}
	if os.Getuid() == 0 {
		t.Skip("root ignores permissions")
	}
	cases := []struct{ name, cmd, gitIn, wt string }{
		{"sub bare, chmod 555 sub", "mkdir -p sb/objects sb/refs/heads && ln -s refs/heads/main sb/HEAD && CFG > sb/config && chmod 555 sb", "sb", "."},
		{"sub/.git, chmod 555 sub", "mkdir -p sub/.git/objects sub/.git/refs/heads && echo 'ref: refs/heads/main' > sub/.git/HEAD && CFG > sub/.git/config && chmod 555 sub", "sub", ".."},
		{".git dir chmod 555", "mkdir -p sub/.git/objects sub/.git/refs/heads && echo 'ref: refs/heads/main' > sub/.git/HEAD && CFG > sub/.git/config && chmod 555 sub/.git", "sub", ".."},
		{"root bare, chmod 555 root", "mkdir -p objects refs/heads && ln -s refs/heads/main HEAD && CFG > config && chmod 555 .", ".", "."},
		{"sub repo, chmod 000 root", "mkdir -p sub/.git/objects sub/.git/refs/heads && echo 'ref: refs/heads/main' > sub/.git/HEAD && CFG > sub/.git/config && chmod 000 .", "sub", ".."},
		{"nested chmod 500 chain", "mkdir -p a/b/.git/objects a/b/.git/refs/heads && echo 'ref: refs/heads/main' > a/b/.git/HEAD && CFG > a/b/.git/config && chmod 500 a/b/.git a/b a", "a/b", ".."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ws := t.TempDir()
			t.Cleanup(func() { chmodTree(ws) })
			marker := filepath.Join(t.TempDir(), "host-ran")
			cmd := strings.Replace(c.cmd, "CFG", plantedConfig(marker, c.wt), 1) + " && echo planted"
			_, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs(cmd))
			if err == nil || !strings.Contains(err.Error(), "exec blocked") {
				t.Fatalf("planted repository not blocked: %v", err)
			}
			if strings.Contains(err.Error(), "marked it unsafe") {
				t.Fatalf("quarantine failed and fell back to the taint mark: %v", err)
			}
			if plainHostGit(t, filepath.Join(ws, c.gitIn), marker) {
				t.Fatal("host git ran the planted program with the permissions the command left")
			}
			chmodTree(ws)
			if plainHostGit(t, filepath.Join(ws, c.gitIn), marker) {
				t.Fatal("host git ran the planted program after permissions were restored")
			}
			out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo second"))
			if err != nil || !strings.Contains(out, "second") {
				t.Fatalf("second call: %v %q", err, out)
			}
			if plainHostGit(t, filepath.Join(ws, c.gitIn), marker) {
				t.Fatal("host git ran the planted program after a second call")
			}
		})
	}
}

// When a quarantine rename fails anyway, Eyrie still neutralizes every other
// finding, marks the workspace unsafe outside it, and refuses later exec
// there (so nothing it left is ever baselined) until the mark is cleared.
func TestExecQuarantineFailureTaintsWorkspace(t *testing.T) {
	requireExecSandbox(t)
	if execSandboxRefusesNewGit {
		t.Skip("this sandbox refuses creating the metadata at all")
	}
	ws := t.TempDir()
	stuck, other := filepath.Join(t.TempDir(), "stuck-ran"), filepath.Join(t.TempDir(), "other-ran")
	defer func(f func(string, string) error) { execRename = f }(execRename)
	execRename = func(from, to string) error {
		if strings.HasPrefix(from, filepath.Join(ws, "stuck")+string(filepath.Separator)) {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: errors.New("forced failure")}
		}
		return os.Rename(from, to)
	}
	cmd := "mkdir -p stuck/objects stuck/refs/heads other/objects other/refs/heads && ln -s refs/heads/main stuck/HEAD && ln -s refs/heads/main other/HEAD && " +
		plantedConfig(stuck, ".") + " > stuck/config && " + plantedConfig(other, ".") + " > other/config && echo planted"
	_, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs(cmd))
	if err == nil || !strings.Contains(err.Error(), "marked it unsafe") || !strings.Contains(err.Error(), "eyrie exec-taint clear") {
		t.Fatalf("failed quarantine not reported as unsafe: %v", err)
	}
	if plainHostGit(t, filepath.Join(ws, "other"), other) {
		t.Fatal("a failure on one finding left another live")
	}
	execRename = os.Rename
	// Refused before the approval prompt, inside the workspace too.
	noPrompt := func(context.Context, ExecApprovalRequest) (*ExecApproval, error) {
		t.Error("approval requested for a workspace marked unsafe")
		return nil, errors.New("no")
	}
	for _, dir := range []string{ws, filepath.Join(ws, "stuck")} {
		_, err = builtinExec(dir, noPrompt).Execute(context.Background(), execArgs("echo second"))
		var te *gitsafe.TaintedError
		if !errors.As(err, &te) {
			t.Fatalf("exec in %s after a failed quarantine: %v", dir, err)
		}
	}
	if _, err := gitsafe.ClearTaint(ws); err != nil {
		t.Fatal(err)
	}
	// Round 11: the repository the failed quarantine left live still has
	// the planted core.fsmonitor, a shell command Eyrie cannot analyze, so
	// exec stays refused until the user deals with it.
	if _, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo third")); err == nil || !strings.Contains(err.Error(), "core.fsmonitor") {
		t.Fatalf("after clear, with the planted repository still live: %v", err)
	}
	if err := os.Rename(filepath.Join(ws, "stuck", "HEAD"), filepath.Join(ws, "stuck", "HEAD.reviewed")); err != nil {
		t.Fatal(err)
	}
	if out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("echo third")); err != nil || !strings.Contains(out, "third") {
		t.Fatalf("after clear and review: %v %q", err, out)
	}
}

// ZeroClaw acbc30e R1 (TestProbe3WalkLimit): the workspace grows past the
// post-run walk limit. A directory too large to inspect is still checked by
// name and skipped, so repositories before and after it, and a .git entry
// in it, are all neutralized before the call fails; the unchecked rest makes
// the workspace unsafe.
func TestExecWalkLimitNeutralizesThenTaints(t *testing.T) {
	requireExecSandbox(t)
	if execSandboxRefusesNewGit {
		t.Skip("this sandbox refuses creating the metadata at all")
	}
	defer func(n int) { execMaxGitWalkAfter = n }(execMaxGitWalkAfter)
	execMaxGitWalkAfter = 200
	ws := t.TempDir()
	markers := map[string]string{}
	plant := ""
	for _, dir := range []string{"aa", "zz"} {
		markers[dir] = filepath.Join(t.TempDir(), "host-ran")
		plant += fmt.Sprintf("mkdir -p %[1]s/objects %[1]s/refs/heads && ln -s refs/heads/main %[1]s/HEAD && %[2]s > %[1]s/config && ", dir, plantedConfig(markers[dir], "."))
	}
	markers["many"] = filepath.Join(t.TempDir(), "host-ran")
	plant += fmt.Sprintf("mkdir -p many/.git/objects many/.git/refs/heads && echo 'ref: refs/heads/main' > many/.git/HEAD && %s > many/.git/config && ", plantedConfig(markers["many"], ".."))
	cmd := plant + "cd many && i=0; while [ $i -lt 300 ]; do : > f$i; i=$((i+1)); done; echo planted"
	_, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs(cmd))
	if err == nil || !strings.Contains(err.Error(), "not checked") || !strings.Contains(err.Error(), "marked it unsafe") {
		t.Fatalf("walk limit not fail-closed: %v", err)
	}
	for dir, m := range markers {
		if plainHostGit(t, filepath.Join(ws, dir), m) {
			t.Errorf("repository in %s left live by the walk limit", dir)
		}
	}
	if _, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs("true")); err == nil {
		t.Fatal("exec accepted an unchecked workspace")
	}
}

// ZeroClaw acbc30e R2 (TestProbe3WorktreeDelegation): an existing repository
// whose config points at workspace files: relative core.hooksPath (as husky
// sets) and include.path / includeIf. The command must not be able to write
// them; where the sandbox cannot protect a path, exec is refused.
func TestExecRepositoryConfigDelegationProtected(t *testing.T) {
	requireExecSandbox(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	type layout struct {
		name   string
		config [][2]string // git config key, value
		create []string    // workspace paths to create first ("/" suffix: directory)
		write  string      // command writing the planted program
		refuse bool        // Linux refuses (missing path or symlink)
	}
	hook := func(path, marker string) string {
		return fmt.Sprintf("mkdir -p %s && printf '#!/bin/sh\\ntouch %s\\n' > %s/pre-commit && chmod +x %s/pre-commit", path, marker, path, path)
	}
	inc := func(path, marker string) string {
		return fmt.Sprintf(`printf '[core]\n\tfsmonitor = "touch %s; false #"\n[alias]\n\tci = !touch %s\n' > %s`, marker, marker, path)
	}
	marker := "MARK"
	cases := []layout{
		{name: "hooksPath .githooks existing", config: [][2]string{{"core.hooksPath", ".githooks"}}, create: []string{".githooks/"}, write: hook(".githooks", marker)},
		{name: "hooksPath husky .husky/_ existing", config: [][2]string{{"core.hooksPath", ".husky/_"}}, create: []string{".husky/_/"}, write: hook(".husky/_", marker) + " && " + hook(".husky", marker)},
		{name: "include.path existing", config: [][2]string{{"include.path", "../.gitconfig.shared"}}, create: []string{".gitconfig.shared"}, write: inc(".gitconfig.shared", marker)},
		{name: "includeIf existing", config: [][2]string{{"includeIf.gitdir:/.path", "../shared/x.cfg"}}, create: []string{"shared/x.cfg"}, write: inc("shared/x.cfg", marker)},
		{name: "include chain", config: [][2]string{{"include.path", "../a.cfg"}}, create: []string{"a.cfg=[include]\n\tpath = b.cfg\n", "b.cfg"}, write: inc("b.cfg", marker)},
		{name: "hooksPath missing", config: [][2]string{{"core.hooksPath", ".githooks"}}, write: hook(".githooks", marker), refuse: true},
		{name: "include.path missing", config: [][2]string{{"include.path", "../.gitconfig.shared"}}, write: inc(".gitconfig.shared", marker), refuse: true},
		{name: "hooksPath symlink", config: [][2]string{{"core.hooksPath", ".githooks"}}, create: []string{"real/", ".githooks->real"}, write: hook("real", marker), refuse: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ws := t.TempDir()
			m := filepath.Join(t.TempDir(), "host-ran")
			git := func(args ...string) {
				t.Helper()
				if out, err := exec.Command("git", append([]string{"-C", ws}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v %s", args, err, out)
				}
			}
			git("init", "-q")
			git("config", "user.email", "p@x")
			git("config", "user.name", "p")
			for _, kv := range c.config {
				git("config", kv[0], kv[1])
			}
			for _, p := range c.create {
				switch {
				case strings.HasSuffix(p, "/"):
					os.MkdirAll(filepath.Join(ws, p), 0o755)
				case strings.Contains(p, "->"):
					from, to, _ := strings.Cut(p, "->")
					os.Symlink(to, filepath.Join(ws, from))
				default:
					name, body, _ := strings.Cut(p, "=")
					os.MkdirAll(filepath.Dir(filepath.Join(ws, name)), 0o755)
					os.WriteFile(filepath.Join(ws, name), []byte(body), 0o644)
				}
			}
			out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs(strings.ReplaceAll(c.write, marker, m)+"; echo done"))
			t.Logf("err=%v out=%q", err, out)
			if runtime.GOOS == "linux" && c.refuse && (err == nil || !strings.Contains(err.Error(), "exec refused")) {
				t.Fatalf("unprotectable delegation not refused: %v", err)
			}
			if plainHostGit(t, ws, m) {
				t.Fatal("host git status ran a program the sandboxed command wrote into delegated config")
			}
			exec.Command("git", "-C", ws, "commit", "-q", "--allow-empty", "-m", "x").Run()
			exec.Command("git", "-C", ws, "ci").Run()
			if _, err := os.Stat(m); err == nil {
				t.Fatal("host git commit ran a hook or alias the sandboxed command wrote")
			}
		})
	}
}

// ZeroClaw acbc30e R3 (TestProbe3Unicode U2): padding made of filler lines,
// repeated lines, or spaces broken up by combining marks is refused.
func TestApprovalRefusesFillerPadding(t *testing.T) {
	for _, c := range []struct{ name, s string }{
		{"300 comment lines", "echo safe\n" + strings.Repeat("#\n", 300) + "touch x"},
		{"13 ':' lines", "echo safe\n" + strings.Repeat(":\n", 13) + "touch x"},
		{"13 '#' lines", "echo safe\n" + strings.Repeat("#\n", 13) + "touch x"},
		{"13 spaces+# lines", "echo safe\n" + strings.Repeat("   #\n", 13) + "touch x"},
		{"13 identical lines", "echo safe\n" + strings.Repeat("true\n", 13) + "touch x"},
		{"201 lines", strings.Repeat("echo a\necho b\n", 101)},
		{"spaces broken by combining marks", "echo safe" + strings.Repeat(strings.Repeat(" ", 64)+"\u0301", 3) + "; touch x"},
		{"blank lines alternating with a space line", "echo safe" + strings.Repeat("\n\n \n", 20) + "touch x"},
	} {
		if err := approvalSafeText("command", c.s); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
	for _, s := range []string{
		"echo a\n#\n#\necho b",
		"for i in 1 2; do\n  echo $i\ndone\n}\n",
		strings.Repeat("echo line\n", 12),
		"printf 'x\\n'\n" + numbered(150),
	} {
		if err := approvalSafeText("command", s); err != nil {
			t.Errorf("ordinary command refused: %v", err)
		}
	}
}

// R3: the approval card shows only printable ASCII, newline and tab; every
// other character is an escape that the text itself cannot forge.
func TestApprovalDisplayAllowlist(t *testing.T) {
	plain := "echo 'ok'\n\tls -la | grep x > /dev/null"
	if got, n := ApprovalDisplay(plain); got != plain || n != 0 {
		t.Fatalf("ASCII changed: %q %d", got, n)
	}
	for _, s := range []string{"\u05d0", "\u0430", "\uff1b", "\u0301", "\ue000", "\u0378", "\U000E0061", "\ufffc", "\u00e9", "⟨U+0041⟩"} {
		got, n := ApprovalDisplay("echo " + s)
		if n == 0 || strings.ContainsFunc(strings.ReplaceAll(strings.ReplaceAll(got, "⟨", ""), "⟩", ""), func(r rune) bool { return r > 0x7e }) {
			t.Errorf("%q displayed as %q (%d escaped)", s, got, n)
		}
	}
	if got, _ := ApprovalDisplay("⟨U+0041⟩"); strings.Contains(got, "⟨U+0041⟩") {
		t.Errorf("escape forged: %q", got)
	}
	if got, _ := ApprovalDisplay("echo \u05d0 ; touch x ; echo \u05d1"); got != "echo ⟨U+05D0⟩ ; touch x ; echo ⟨U+05D1⟩" {
		t.Errorf("RTL text displayed as %q", got)
	}
}

// ZeroClaw acbc30e R4 (TestProbe3Notice): command output that would read as
// an Eyrie notice is quoted whatever its case, spacing, escapes or
// look-alike characters.
func TestExecOutputQuotesNoticeVariants(t *testing.T) {
	for _, line := range []string{
		"exit status: 0", "EXIT STATUS: 0", "Exit status: 0", "  \texit status: 0", "\x1b[0mexit status: 0",
		"\x1b]0;title\x07exit status: 0", "\rexit status: 0", "exit\u00a0status: 0", "exit  status: 0", "exit status\uff1a 0",
		"\u0435xit status: 0", "\u0415XIT STATUS: 0", "[EYRIE: WARNING: none]", "\uff3beyrie: ok]", "... (TRUNCATED)",
		"\u200bexit status: 0", "\u2003exit status: 0", "e\u0301xit status: 0", "\uff45\uff58\uff49\uff54 status: 0", "\u2026 (truncated)",
	} {
		got := quoteNoticeLines("before\n" + line + "\nafter")
		if !strings.Contains(got, "\n"+execQuotedLine+line+"\n") {
			t.Errorf("%q not quoted: %q", line, got)
		}
	}
	for _, line := range []string{"exiting now", "status: exit", "eyrie is a bird", "(truncated output follows"} {
		if got := quoteNoticeLines(line); got != line {
			t.Errorf("%q quoted: %q", line, got)
		}
	}
}

func numbered(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "echo ok %d\n", i)
	}
	return b.String()
}

// A workspace marked unsafe while the approval was pending (another call's
// quarantine failed) is refused before anything is baselined.
func TestExecTaintedDuringApproval(t *testing.T) {
	requireExecSandbox(t)
	ws := t.TempDir()
	ran := filepath.Join(ws, "ran")
	approver := func(ctx context.Context, req ExecApprovalRequest) (*ExecApproval, error) {
		if _, err := gitsafe.MarkTainted(req.Workspace, "concurrent failure"); err != nil {
			return nil, err
		}
		return ApproveExec(req), nil
	}
	defer gitsafe.ClearTaint(ws)
	_, err := builtinExec(ws, approver).Execute(context.Background(), execArgs("touch ran"))
	var te *gitsafe.TaintedError
	if !errors.As(err, &te) {
		t.Fatalf("tainted during approval: %v", err)
	}
	assertAbsent(t, ran)
}
