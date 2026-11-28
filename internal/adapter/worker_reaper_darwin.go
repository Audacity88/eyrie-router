package adapter

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func workerProcessIdentity(pid int) (string, error) {
	p, err := workerProcessInfo(pid)
	return p.Identity, err
}

func workerProcessInfo(pid int) (workerProcess, error) {
	// The single-record wrapper reports EIO for Darwin's zero-byte response
	// when a PID is gone. The slice wrapper distinguishes absence from an
	// inspection failure without treating a generic EIO as proof of exit.
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return workerProcess{}, err
	}
	if len(processes) == 0 {
		return workerProcess{}, syscall.ESRCH
	}
	if len(processes) != 1 || int(processes[0].Proc.P_pid) != pid {
		return workerProcess{}, syscall.EIO
	}
	p := processes[0]
	return workerProcess{PID: pid, PPID: int(p.Eproc.Ppid),
		Identity: darwinProcessIdentity(p), Zombie: p.Proc.P_stat == 5}, nil
}
