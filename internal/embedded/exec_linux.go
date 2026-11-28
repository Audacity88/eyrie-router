package embedded

import (
	"context"

	"os"
	"os/exec"
	"strings"

	"github.com/Audacity88/eyrie-router/internal/gitsafe"
)

// execSandboxRefusesNewGit: bwrap cannot refuse creating a .git or HEAD, so
// gitChanges fails the call and neutralizes any that appear.
const execSandboxRefusesNewGit = false

const sandboxPath = execPath

// linuxSystemRoots are the read-only system program roots bound into the
// sandbox.
var linuxSystemRoots = []string{"/usr/bin", "/usr/sbin", "/usr/lib", "/usr/lib64", "/usr/share", "/bin", "/sbin", "/lib", "/lib64"}

// bwrap exits 1 with a "bwrap:" diagnostic when it cannot build the sandbox.
func sandboxLauncherRefused(code int, output string) bool {
	return code == 1 && strings.HasPrefix(output, "bwrap:")
}

func sandboxCommand(ctx context.Context, spec execSpec) (*exec.Cmd, error) {
	binary, err := sandboxExecutable("/usr/bin/bwrap", "/bin/bwrap")
	if err != nil {
		return nil, err
	}
	// A mount cannot sit on a symlink, so nothing here can stop the command
	// from replacing a .git symlink. Refuse instead of running unprotected.
	if len(spec.Git.links) > 0 {
		return nil, errorf("exec refused: %s is a .git symlink, which the Linux sandbox cannot keep read-only; replace it with a directory or a gitdir: file", gitsafe.InWorkspace(spec.Git.root, spec.Git.links[0]))
	}
	// Nor can it sit on a path that does not exist yet. A repository whose
	// config points at a missing workspace path (core.hooksPath,
	// include.path) would run whatever the command creates there.
	if len(spec.Git.missing) > 0 {
		// The path came from a config value, so it is not shown
		// (exec_errors.go).
		return nil, errorf("exec refused: git config in this workspace (core.hooksPath, include.path or a similar path setting) (or a symlink in git metadata) points to a workspace path that does not exist, and the Linux sandbox cannot keep a missing path from being created; create it (an empty directory or file) or unset the config entry")
	}
	argv, err := limitedShell(spec.Command)
	if err != nil {
		return nil, err
	}
	workspace := spec.Workspace
	// An empty mount namespace hides home and all other host data. A private PID
	// namespace prevents /proc from exposing other processes or their secrets.
	// --unshare-user is required, not best effort: the process limit relies on
	// RLIMIT_NPROC being counted inside a fresh user namespace.
	args := []string{"--unshare-all", "--unshare-user", "--die-with-parent", "--new-session", "--cap-drop", "ALL", "--clearenv",
		"--setenv", "PATH", execPath, "--setenv", "HOME", workspace, "--setenv", "LANG", "C", "--setenv", "TMPDIR", spec.Tmp}
	// System program roots only, each root-owned and writable by nobody else
	// (exec_hostpaths.go); /etc, /home, /usr/local, /opt and /var are never
	// bound.
	for _, path := range linuxSystemRoots {
		if _, err := os.Stat(path); err == nil && rootOwned(path) {
			args = append(args, "--ro-bind", path, path)
		}
	}
	args = append(args, "--proc", "/proc", "--dev", "/dev", "--bind", workspace, workspace)
	// A mount point cannot be renamed or removed (EBUSY), so binding each
	// directory on the way to a repository onto itself pins its name while its
	// contents stay writable. These come first: a later bind of a parent would
	// cover the read-only mounts below it.
	for _, dir := range spec.Git.anchors {
		args = append(args, "--bind", dir, dir)
	}
	// Every repository, gitdir file and gitdir/commondir target, read-only.
	for _, path := range spec.Git.trees {
		args = append(args, "--ro-bind", path, path)
	}
	args = append(args, "--remount-ro", "/proc", "--remount-ro", "/dev", "--remount-ro", "/", "--chdir", workspace, "--")
	return exec.CommandContext(ctx, binary, append(args, argv...)...), nil
}
