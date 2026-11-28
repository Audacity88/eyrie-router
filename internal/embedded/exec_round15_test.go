//go:build darwin || linux

package embedded

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/gitsafe"
)

// Round 15 (ZeroClaw TS-1, by class): exec refuses every workspace whose
// tree holds the exec taint directory or Eyrie's state directory (HOME, a
// folder above it, any spelling of them), and every workspace inside the
// taint directory, so no sandboxed command can delete or forge taint
// records or rewrite Eyrie's keys and config.

// r15Home makes a fake HOME with ~/.eyrie/exec-taint as the live taint
// directory (the default layout) and returns its resolved path.
func r15Home(t *testing.T) (home, store string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	store = filepath.Join(home, ".eyrie", "exec-taint")
	t.Cleanup(gitsafe.SetTaintDirForTesting(store))
	return home, store
}

// r15Exec runs command in ws and reports whether it ran (it creates ran
// in its working directory, which is the workspace).
func r15Exec(t *testing.T, ws, command string) (ran bool, err error) {
	t.Helper()
	marker := filepath.Join(ws, ".r15-ran")
	os.Remove(marker)
	tool := builtinExecWithSandbox(ws, allowExec, sandboxCommand)
	_, err = tool.Execute(context.Background(), execArgs("touch .r15-ran; "+command))
	_, statErr := os.Lstat(marker)
	os.Remove(marker)
	return statErr == nil, err
}

func r15WantRefused(t *testing.T, ws, what string) {
	t.Helper()
	ran, err := r15Exec(t, ws, "true")
	if ran || err == nil || !strings.Contains(err.Error(), what) {
		t.Fatalf("exec in %s: ran=%v err=%v; want refused with %q", ws, ran, err, what)
	}
	if _, perr := protectGit(ws); perr == nil {
		t.Fatalf("protectGit(%s) accepted a workspace that overlaps Eyrie's state", ws)
	}
}

const r15Contains = "the workspace contains Eyrie's"

// TS-1 as ZeroClaw reproduced it: workspace = HOME deletes another
// workspace's record, which then stops refusing after a restart.
func TestRound15HomeWorkspaceCannotTouchTaintRecords(t *testing.T) {
	requireExecSandbox(t)
	home, store := r15Home(t)
	victim := t.TempDir()
	if _, err := gitsafe.MarkTainted(victim, "test: simulated failed quarantine"); err != nil {
		t.Fatal(err)
	}
	ran, err := r15Exec(t, home, "rm -f .eyrie/exec-taint/*.json")
	if ran || err == nil || !strings.Contains(err.Error(), r15Contains) {
		t.Fatalf("exec with workspace = HOME: ran=%v err=%v", ran, err)
	}
	if ran, _ := r15Exec(t, home, "printf garbage > .eyrie/exec-taint/000000000000000000000000.json"); ran {
		t.Fatal("exec with workspace = HOME ran")
	}
	entries, _ := os.ReadDir(store)
	if len(entries) != 1 {
		t.Fatalf("taint directory changed: %d entries", len(entries))
	}
	// A restart: only the records on disk count.
	t.Cleanup(gitsafe.SetTaintDirForTesting(store))
	if err := gitsafe.CheckTainted(victim); err == nil {
		t.Fatal("victim no longer refused after a restart")
	}
}

func TestRound15StateOverlapRefused(t *testing.T) {
	requireExecSandbox(t)
	t.Run("HOME itself", func(t *testing.T) {
		home, _ := r15Home(t)
		r15WantRefused(t, home, r15Contains)
	})
	t.Run("a folder above HOME", func(t *testing.T) {
		home, _ := r15Home(t)
		r15WantRefused(t, filepath.Dir(home), r15Contains)
	})
	t.Run("the state directory itself", func(t *testing.T) {
		home, store := r15Home(t)
		os.MkdirAll(store, 0o700)
		r15WantRefused(t, filepath.Join(home, ".eyrie"), r15Contains)
	})
	t.Run("HOME through a symlink", func(t *testing.T) {
		home, _ := r15Home(t)
		link := filepath.Join(t.TempDir(), "home-link")
		if err := os.Symlink(home, link); err != nil {
			t.Fatal(err)
		}
		r15WantRefused(t, link, r15Contains)
	})
	t.Run("HOME reached through a symlinked parent", func(t *testing.T) {
		home, _ := r15Home(t)
		link := filepath.Join(t.TempDir(), "up")
		if err := os.Symlink(filepath.Dir(home), link); err != nil {
			t.Fatal(err)
		}
		r15WantRefused(t, filepath.Join(link, filepath.Base(home)), r15Contains)
	})
	t.Run("~/.eyrie is a symlink into another folder", func(t *testing.T) {
		// The state lives in elsewhere/state; elsewhere is the workspace.
		home, _ := r15Home(t)
		elsewhere, _ := filepath.EvalSymlinks(t.TempDir())
		os.MkdirAll(filepath.Join(elsewhere, "state", "exec-taint"), 0o700)
		if err := os.Symlink(filepath.Join(elsewhere, "state"), filepath.Join(home, ".eyrie")); err != nil {
			t.Fatal(err)
		}
		r15WantRefused(t, elsewhere, r15Contains)
	})
	t.Run("state directory not created yet", func(t *testing.T) {
		home, store := r15Home(t)
		if _, err := os.Lstat(filepath.Join(home, ".eyrie")); err == nil {
			t.Fatal("setup: state directory exists")
		}
		_ = store
		r15WantRefused(t, home, r15Contains)
	})
	t.Run("~/.eyrie is a dangling symlink", func(t *testing.T) {
		home, _ := r15Home(t)
		ws := t.TempDir()
		if err := os.Symlink(filepath.Join(ws, "not-yet"), filepath.Join(home, ".eyrie")); err != nil {
			t.Fatal(err)
		}
		r15WantRefused(t, ws, "cannot resolve")
	})
	t.Run("taint directory configured elsewhere: containing it", func(t *testing.T) {
		r15Home(t)
		other, _ := filepath.EvalSymlinks(t.TempDir())
		store := filepath.Join(other, "cfg", "taint")
		os.MkdirAll(store, 0o700)
		t.Cleanup(gitsafe.SetTaintDirForTesting(store))
		r15WantRefused(t, other, "the workspace contains Eyrie's exec taint directory")
		r15WantRefused(t, store, "the workspace contains Eyrie's exec taint directory")
	})
	t.Run("HOME, with the taint directory configured elsewhere", func(t *testing.T) {
		// ~/.eyrie (keys, tokens, config) is guarded on its own.
		home, _ := r15Home(t)
		os.MkdirAll(filepath.Join(home, ".eyrie"), 0o700)
		t.Cleanup(gitsafe.SetTaintDirForTesting(filepath.Join(t.TempDir(), "taint")))
		r15WantRefused(t, home, "the workspace contains Eyrie's state directory (~/.eyrie)")
	})
	t.Run("workspace inside the taint directory", func(t *testing.T) {
		_, store := r15Home(t)
		ws := filepath.Join(store, "sub")
		os.MkdirAll(ws, 0o700)
		r15WantRefused(t, ws, "the workspace is inside Eyrie's exec taint directory")
	})
	t.Run("workspace inside the taint directory through a symlink", func(t *testing.T) {
		_, store := r15Home(t)
		os.MkdirAll(filepath.Join(store, "sub"), 0o700)
		link := filepath.Join(t.TempDir(), "in")
		if err := os.Symlink(filepath.Join(store, "sub"), link); err != nil {
			t.Fatal(err)
		}
		r15WantRefused(t, link, "the workspace is inside Eyrie's exec taint directory")
	})
	t.Run("HOME spelled in another letter case", func(t *testing.T) {
		home, _ := r15Home(t)
		alt := filepath.Join(filepath.Dir(home), strings.ToUpper(filepath.Base(home)))
		a, aerr := os.Stat(alt)
		h, _ := os.Stat(home)
		if aerr != nil || alt == home || !os.SameFile(a, h) {
			t.Skip("volume is case-sensitive")
		}
		r15WantRefused(t, alt, r15Contains)
	})
}

// What stays allowed: an instance workspace under ~/.eyrie/instances (the
// default for embedded agents), a sibling of HOME's state, and an ordinary
// project directory.
func TestRound15OrdinaryWorkspacesStillRun(t *testing.T) {
	requireExecSandbox(t)
	home, store := r15Home(t)
	os.MkdirAll(store, 0o700)
	inst := filepath.Join(home, ".eyrie", "instances", "a1", "workspace")
	proj := filepath.Join(home, "src", "proj")
	for _, ws := range []string{inst, proj, t.TempDir()} {
		os.MkdirAll(ws, 0o755)
		if ran, err := r15Exec(t, ws, "true"); !ran || err != nil {
			t.Errorf("exec in %s: ran=%v err=%v", ws, ran, err)
		}
	}
}

// The refusal names the directory by role, never its path (HOME is an
// environment value under the error policy).
func TestRound15RefusalDoesNotSpellPaths(t *testing.T) {
	requireExecSandbox(t)
	home, _ := r15Home(t)
	_, err := r15Exec(t, filepath.Dir(home), "true")
	if err == nil {
		t.Fatal("not refused")
	}
	if strings.Contains(err.Error(), filepath.Base(home)) {
		t.Fatalf("refusal spells the home path: %v", err)
	}
}

// A bind mount of HOME is the same directory by identity. Mounting needs a
// mount namespace, so this runs only when a wrapper prepared one:
//
//	unshare -rm sh -c 'mount --bind "$H" "$B" && R15_HOME="$H" R15_BIND="$B" ./embedded.test -test.run TestRound15BindMount'
func TestRound15BindMount(t *testing.T) {
	home, bind := os.Getenv("R15_HOME"), os.Getenv("R15_BIND")
	if home == "" || bind == "" {
		t.Skip("needs R15_HOME and R15_BIND from a mount-namespace wrapper")
	}
	t.Setenv("HOME", home)
	t.Cleanup(gitsafe.SetTaintDirForTesting(filepath.Join(home, ".eyrie", "exec-taint")))
	if err := refuseStateOverlap(bind); err == nil || !strings.Contains(err.Error(), r15Contains) {
		t.Fatalf("bind mount of HOME accepted: %v", err)
	}
	if err := refuseStateOverlap(filepath.Dir(bind)); err != nil {
		t.Fatalf("the bind mount's parent (not above HOME) refused: %v", err)
	}
}

// The refusal comes before the approval: the user is never asked to
// approve a command in such a workspace.
func TestRound15RefusedBeforeApproval(t *testing.T) {
	requireExecSandbox(t)
	home, _ := r15Home(t)
	asked := false
	approver := func(ctx context.Context, req ExecApprovalRequest) (*ExecApproval, error) {
		asked = true
		return ApproveExec(req), nil
	}
	tool := builtinExecWithSandbox(home, approver, sandboxCommand)
	_, err := tool.Execute(context.Background(), execArgs("true"))
	if err == nil || !strings.Contains(err.Error(), r15Contains) || asked {
		t.Fatalf("asked=%v err=%v; want refused before the approval", asked, err)
	}
}
