package adapter

import (
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func prepareCopilotWorker(cmd *exec.Cmd, runID string) (workerOwner, error) {
	owner, err := prepareWorkerCommand(cmd, runID)
	if err != nil {
		return nil, err
	}
	tree := owner.(*workerProcessTree)
	return &copilotGraceOwner{workerOwner: owner, cmd: cmd, grace: copilotTermGrace, signal: syscall.Kill,
		group: func() int { return cmd.Process.Pid }, identify: workerProcessIdentity,
		live:     func() bool { return copilotTreeLive(tree) },
		waitExit: func() error { return copilotObserveExit(cmd.Process.Pid) },
	}, nil
}

// Darwin exposes waitid through the syscall ABI. WNOWAIT leaves the direct
// child waitable, reserving its PID/PGID until the phase lock permits Cmd.Wait.
func copilotObserveExit(pid int) error {
	var info [128]byte // siginfo_t; its contents are not needed
	for {
		_, _, err := syscall.Syscall6(syscall.SYS_WAITID, 1 /* P_PID */, uintptr(pid), uintptr(unsafe.Pointer(&info[0])), unix.WEXITED|unix.WNOWAIT, 0, 0)
		if err == syscall.EINTR {
			continue
		}
		if err != 0 {
			return err
		}
		return nil
	}
}
