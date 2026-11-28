//go:build !darwin && !linux

package embedded

import (
	"context"
	"os/exec"
)

const sandboxPath = execPath

func sandboxCommand(context.Context, execSpec) (*exec.Cmd, error) {
	return nil, errorf("exec refused: OS sandbox unavailable on this platform")
}

func runSandbox(context.Context, *exec.Cmd, *execMark) (string, error) {
	return "", errorf("exec refused: OS sandbox unavailable on this platform")
}

type gitProtection struct{ seen map[string]bool }
type execMark struct{}

func protectGit(string) (*gitProtection, error)          { return &gitProtection{}, nil }
func gitChanges(string, map[string]bool) (string, error) { return "", nil }
func newExecMark() (*execMark, error)                    { return &execMark{}, nil }
func refuseStateOverlap(string) error                    { return nil }
func (*execMark) close()                                 {}

// execSandboxRefusesNewGit: there is no sandbox here; exec is refused.
const execSandboxRefusesNewGit = false
