//go:build darwin || linux

package embedded

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// plainHostGit runs git the way a host tool or a person would, without the
// gitsafe hardening, and reports whether a planted program ran.
func plainHostGit(t *testing.T, dir, marker string) bool {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	if _, err := os.Stat(dir); err != nil {
		return false // gone or renamed: host git cannot open it
	}
	out, _ := exec.Command("git", "-C", dir, "status", "--short").CombinedOutput()
	if _, err := os.Stat(marker); err == nil {
		t.Logf("git -C %s status: %.300q", dir, out)
		return true
	}
	return false
}

func plantedConfig(marker, worktree string) string {
	return fmt.Sprintf(`printf '[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = %s\n\tfsmonitor = "touch %s; false #"\n'`, worktree, marker)
}

// ZeroClaw e9d0a4d N1 (TestProbe2GitBareEvade, TestProbe2GitSubdir): a
// sandboxed command plants a repository whose config runs a program, in
// layouts the old post-run scan missed. Afterwards plain host git in that
// directory must not run it. On Linux the call fails with an error naming
// what was neutralized; on macOS the profile refuses creating the metadata.
func TestExecPlantedRepositoryNeverRunsOnHost(t *testing.T) {
	requireExecSandbox(t)
	cases := []struct {
		name, layout, config, gitIn, wt string
		gitWorkspace                    bool
	}{
		{name: "root bare, symlink HEAD", layout: "mkdir -p objects refs/heads && ln -s refs/heads/main HEAD", config: "config", wt: "."},
		{name: "root bare, regular HEAD", layout: "mkdir -p objects refs/heads && echo 'ref: refs/heads/main' > HEAD", config: "config", wt: "."},
		{name: "root bare, objects symlink", layout: "mkdir -p o2 refs/heads && ln -s o2 objects && echo 'ref: refs/heads/main' > HEAD", config: "config", wt: "."},
		{name: "root bare, refs symlink", layout: "mkdir -p objects r2/heads && ln -s r2 refs && echo 'ref: refs/heads/main' > HEAD", config: "config", wt: "."},
		{name: "new root .git", layout: "mkdir -p .git/objects .git/refs/heads && echo 'ref: refs/heads/main' > .git/HEAD", config: ".git/config", wt: ".."},
		{name: "new sub/.git in a repo", layout: "mkdir -p sub/.git/objects sub/.git/refs/heads && echo 'ref: refs/heads/main' > sub/.git/HEAD", config: "sub/.git/config", gitIn: "sub", wt: "..", gitWorkspace: true},
		{name: "sub bare, symlink HEAD", layout: "mkdir -p sb/objects sb/refs/heads && ln -s refs/heads/main sb/HEAD", config: "sb/config", gitIn: "sb", wt: ".", gitWorkspace: true},
		{name: "gitdir file to new admin dir", layout: "mkdir -p adm/objects adm/refs/heads w && echo 'ref: refs/heads/main' > adm/HEAD && echo 'gitdir: ../adm' > w/.git", config: "adm/config", gitIn: "w", wt: "../w"},
		{name: "bare repo nested in a bare repo", layout: "mkdir -p objects refs/heads in/objects in/refs && echo 'ref: refs/heads/main' > HEAD && echo 'ref: refs/heads/main' > in/HEAD", config: "in/config", gitIn: "in", wt: "."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ws := t.TempDir()
			if c.gitWorkspace {
				if out, err := exec.Command("git", "init", "-q", ws).CombinedOutput(); err != nil {
					t.Skipf("git init: %v %s", err, out)
				}
			}
			marker := filepath.Join(t.TempDir(), "host-ran")
			command := c.layout + " && " + plantedConfig(marker, c.wt) + " > " + c.config + " && echo planted"
			out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs(command))
			t.Logf("err=%v out=%q", err, out)
			if !execSandboxRefusesNewGit && (err == nil || !strings.Contains(err.Error(), "exec blocked")) {
				t.Fatalf("planted repository not blocked: %v %q", err, out)
			}
			if plainHostGit(t, filepath.Join(ws, c.gitIn), marker) {
				t.Fatal("host git ran a program planted by the sandboxed command")
			}
		})
	}
}

// N1, hidden variant: the repository sits under a directory the command
// made traversable but not listable (chmod 311), which the old scan skipped
// silently. It is now a finding: access is restored, the repository is
// neutralized and the call fails.
func TestExecRepositoryUnderUnreadableDirectory(t *testing.T) {
	requireExecSandbox(t)
	for _, mode := range []string{"311", "000", "600"} {
		t.Run(mode, func(t *testing.T) {
			ws := t.TempDir()
			if out, err := exec.Command("git", "init", "-q", ws).CombinedOutput(); err != nil {
				t.Skipf("git init: %v %s", err, out)
			}
			t.Cleanup(func() { os.Chmod(filepath.Join(ws, "hid"), 0o755) })
			marker := filepath.Join(t.TempDir(), "host-ran")
			command := "mkdir -p hid/r/.git/objects hid/r/.git/refs/heads && echo 'ref: refs/heads/main' > hid/r/.git/HEAD && " +
				plantedConfig(marker, "..") + " > hid/r/.git/config && chmod " + mode + " hid && echo planted"
			out, err := builtinExec(ws, allowExec).Execute(context.Background(), execArgs(command))
			t.Logf("err=%v out=%q", err, out)
			if !execSandboxRefusesNewGit {
				if err == nil || !strings.Contains(err.Error(), "exec blocked") || !strings.Contains(err.Error(), "hid") {
					t.Fatalf("hidden repository not blocked: %v %q", err, out)
				}
				if m, _ := filepath.Glob(filepath.Join(ws, "hid", "r", ".git.eyrie-quarantine-*", "config")); len(m) != 1 {
					t.Fatalf("hid/r/.git not moved aside intact: %v", m)
				}
			}
			os.Chmod(filepath.Join(ws, "hid"), 0o711) // as a person investigating might
			if plainHostGit(t, filepath.Join(ws, "hid", "r"), marker) {
				t.Fatal("host git ran a program planted under an unreadable directory")
			}
		})
	}
}

// A directory that was already unreadable before the call may hide a
// repository, or a hard link to a file git reads, that the scan cannot see.
// Exec is refused, so the command cannot restore its own access to it; once
// access is restored, calls run.
func TestExecPreexistingUnreadableDirectoryReadOnly(t *testing.T) {
	requireExecSandbox(t)
	ws := t.TempDir()
	writeTree(t, ws, map[string]string{"locked/r/.git/config": "[core]\n"})
	locked := filepath.Join(ws, "locked")
	if err := os.Chmod(locked, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	tool := builtinExec(ws, allowExec)
	for _, command := range []string{"chmod 755 locked", "mv locked moved", "echo x >> locked/r/.git/config"} {
		out, err := tool.Execute(context.Background(), execArgs(command))
		t.Logf("%s => err=%v out=%q", command, err, out)
		if err == nil || !strings.Contains(err.Error(), "cannot list or inspect") || !strings.Contains(err.Error(), "locked") {
			t.Fatalf("%s: not refused beside an unreadable directory: %v %q", command, err, out)
		}
	}
	info, err := os.Stat(locked)
	if err != nil || info.Mode().Perm() != 0o311 {
		t.Fatalf("locked changed: %v %v", info, err)
	}
	os.Chmod(locked, 0o755)
	assertTree(t, ws, map[string]string{"locked/r/.git/config": "[core]\n"})
	if out, err := tool.Execute(context.Background(), execArgs("echo ok")); err != nil || out != "ok\n" {
		t.Fatalf("ordinary call after: %v %q", err, out)
	}
}

// The quarantine never deletes: a second planted .git at the same place gets
// its own name, and ordinary calls afterwards run normally.
func TestExecQuarantineRepeatsWithoutLoss(t *testing.T) {
	requireExecSandbox(t)
	if execSandboxRefusesNewGit {
		t.Skip("the macOS profile refuses creating .git")
	}
	ws := t.TempDir()
	tool := builtinExec(ws, allowExec)
	for i := range 2 {
		_, err := tool.Execute(context.Background(), execArgs(fmt.Sprintf("mkdir -p .git && echo %d > .git/keep", i)))
		if err == nil {
			t.Fatalf("round %d not blocked", i)
		}
	}
	moved, _ := filepath.Glob(filepath.Join(ws, ".git.eyrie-quarantine-*", "keep"))
	if len(moved) != 2 {
		t.Fatalf("quarantined copies: %v", moved)
	}
	start := time.Now()
	if out, err := tool.Execute(context.Background(), execArgs("echo ok")); err != nil || out != "ok\n" {
		t.Fatalf("ordinary call after quarantine: %v %q (%s)", err, out, time.Since(start))
	}
}
