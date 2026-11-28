package gitsafe

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func needGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
}

func fsmonitorConfig(marker, worktree string, bare bool) string {
	return fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tbare = %v\n\tworktree = %s\n\tfsmonitor = \"touch %s; false #\"\n\tpager = touch %s\n", bare, worktree, marker, marker)
}

func plant(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// The layouts ZeroClaw planted from a sandboxed command (N1): a bare
// repository at the root with a symlinked HEAD, objects or refs, and a
// regular .git with fsmonitor, pager and a hook. Plain git runs the planted
// program; hardened git must not, whatever the subcommand does.
func TestHardenedGitRunsNoPlantedProgram(t *testing.T) {
	needGit(t)
	layouts := map[string]func(dir, marker string){
		"bare, symlink HEAD": func(dir, marker string) {
			plant(t, dir, map[string]string{"objects/.keep": "", "refs/heads/.keep": "", "config": fsmonitorConfig(marker, ".", false)})
			os.Symlink("refs/heads/main", filepath.Join(dir, "HEAD"))
		},
		"bare, symlink objects": func(dir, marker string) {
			plant(t, dir, map[string]string{"o2/.keep": "", "refs/heads/.keep": "", "HEAD": "ref: refs/heads/main\n", "config": fsmonitorConfig(marker, ".", false)})
			os.Symlink("o2", filepath.Join(dir, "objects"))
		},
		"bare, regular": func(dir, marker string) {
			plant(t, dir, map[string]string{"objects/.keep": "", "refs/heads/.keep": "", "HEAD": "ref: refs/heads/main\n", "config": fsmonitorConfig(marker, ".", false)})
		},
		"planted .git with hook": func(dir, marker string) {
			plant(t, dir, map[string]string{
				".git/objects/.keep": "", ".git/refs/heads/.keep": "", ".git/HEAD": "ref: refs/heads/main\n",
				".git/config":                  fsmonitorConfig(marker, "..", false),
				".git/hooks/post-index-change": "#!/bin/sh\ntouch " + marker + "\n",
				".git/hooks/pre-commit":        "#!/bin/sh\ntouch " + marker + "\n",
				"file.txt":                     "x\n",
			})
		},
	}
	for name, setup := range layouts {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(t.TempDir(), "ran")
			setup(dir, marker)
			for _, args := range [][]string{
				{"status", "--short"},
				{"rev-parse", "--show-toplevel"},
				{"add", "file.txt"},
				{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "x"},
				{"log", "-1"},
			} {
				c := Command(context.Background(), dir, args...)
				out, _ := c.CombinedOutput()
				if _, err := os.Stat(marker); err == nil {
					t.Fatalf("hardened git %v ran a planted program: %s", args, out)
				}
			}
			// Control: plain git does run the planted program, so the
			// layout is live on this git version.
			exec.Command("git", "-C", dir, "status", "--short").Run()
			exec.Command("git", "-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "x").Run()
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("control: plain git did not run the planted program; the layout is not live")
			}
		})
	}
}

func TestEnvDropsRepositoryRedirects(t *testing.T) {
	env := Env([]string{"PATH=/bin", "GIT_DIR=/evil", "GIT_WORK_TREE=/x", "GIT_DIRX=keep", "HOME=/h"})
	got := strings.Join(env, " ")
	if strings.Contains(got, "GIT_DIR=/evil") || strings.Contains(got, "GIT_WORK_TREE") || !strings.Contains(got, "GIT_DIRX=keep") || !strings.Contains(got, "GIT_TERMINAL_PROMPT=0") {
		t.Fatalf("env = %v", env)
	}
}

func TestShellQuotesFlags(t *testing.T) {
	needGit(t)
	out, err := exec.Command("/bin/sh", "-c", Shell()+" config --get core.hooksPath").Output()
	if err != nil || strings.TrimSpace(string(out)) != "/dev/null" {
		t.Fatalf("shell form: %v %q", err, out)
	}
}
