package adapter

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const copilotSupervisorArg = "--eyrie-private-copilot-supervisor"

type copilotSupervisorNotice struct {
	PID    int
	Exited bool
	Signal int
}

// Reuse the shared report/control transport and containment proof, with a
// Copilot-only supervisor that reserves its root until the parent releases it.
func prepareCopilotWorker(cmd *exec.Cmd, runID string) (workerOwner, error) {
	owner, err := prepareWorkerCommand(cmd, runID)
	if err != nil {
		return nil, err
	}
	base := owner.(*linuxWorkerOwner)
	read, write, err := os.Pipe()
	if err != nil {
		base.Close()
		return nil, err
	}
	cmd.Args[1] = copilotSupervisorArg
	cmd.ExtraFiles = append(cmd.ExtraFiles, write)
	transport := &copilotLinuxTransport{linuxWorkerOwner: base, read: read, write: write,
		started: make(chan int, 1), exited: make(chan struct{}), ack: make(chan int, 1), closed: make(chan struct{})}
	go transport.notices()
	pid := 0
	tree := &workerProcessTree{cmd: cmd, runID: runID, snapshot: func(id string) ([]workerProcess, error) {
		processes, err := workerProcessSnapshot(id)
		var children []workerProcess
		for _, p := range processes {
			if p.PID != cmd.Process.Pid {
				// This dedicated subreaper owns all direct/adopted children,
				// including descendants that scrubbed their run marker.
				p.Tagged = p.Tagged || p.PPID == cmd.Process.Pid
				children = append(children, p)
			}
		}
		return children, err
	}, known: make(map[int]string)}
	grace := &copilotGraceOwner{workerOwner: transport, cmd: cmd, grace: copilotTermGrace,
		group: func() int { return pid }, identify: workerProcessIdentity,
		live:        func() bool { return copilotTreeLive(tree) },
		waitExit:    func() error { <-transport.exited; return nil },
		releaseWait: func() { _ = transport.command('r') },
		signal: func(_ int, sig syscall.Signal) error {
			code := byte('t')
			if sig == syscall.SIGKILL {
				code = 'k'
			}
			if err := transport.command(code); err != nil {
				return err
			}
			select {
			case got := <-transport.ack:
				if got != int(sig) {
					return errors.New("copilot: supervisor signal failed")
				}
				return nil
			case <-transport.closed:
				return errors.New("copilot: supervisor unavailable")
			}
		},
	}
	transport.onStarted = func() { pid = <-transport.started }
	return grace, nil
}

type copilotLinuxTransport struct {
	*linuxWorkerOwner
	read, write *os.File
	started     chan int
	exited      chan struct{}
	ack         chan int
	closed      chan struct{}
	onStarted   func()
}

func (o *copilotLinuxTransport) Started() {
	o.write.Close() // only the supervisor may hold the notification writer
	o.onStarted()
}
func (o *copilotLinuxTransport) notices() {
	decoder := json.NewDecoder(o.read)
	exited := false
	defer close(o.closed)
	defer func() {
		if !exited {
			close(o.exited)
		}
		select {
		case o.started <- 0:
		default:
		}
	}()
	for {
		var n copilotSupervisorNotice
		if decoder.Decode(&n) != nil {
			return
		}
		if n.PID > 0 {
			o.started <- n.PID
		}
		if n.Exited && !exited {
			close(o.exited)
			exited = true
		}
		// Zero is a failed signal acknowledgement. PID and exit notices aren't acks.
		if n.PID == 0 && !n.Exited {
			o.ack <- n.Signal
		}
	}
}
func (o *copilotLinuxTransport) command(code byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.control == nil {
		return io.ErrClosedPipe
	}
	_, err := o.control.Write([]byte{code})
	return err
}
func (o *copilotLinuxTransport) Close() {
	o.linuxWorkerOwner.Close()
	o.read.Close()
	o.write.Close()
}

func init() {
	if len(os.Args) >= 4 && os.Args[1] == copilotSupervisorArg {
		os.Exit(runCopilotSupervisor())
	}
}

func runCopilotSupervisor() int {
	reportFile, controlFile, noticeFile := os.NewFile(3, "worker-report"), os.NewFile(4, "worker-control"), os.NewFile(5, "copilot-phase")
	report := linuxWorkerReport{Containment: workerEscapeSuspected}
	defer func() { _ = json.NewEncoder(reportFile).Encode(report) }()
	if unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) != nil {
		return 125
	}
	for _, fd := range []int{3, 4, 5} {
		unix.CloseOnExec(fd)
	}
	root, err := os.StartProcess(os.Args[2], os.Args[3:], &os.ProcAttr{Env: os.Environ(), Files: []*os.File{os.Stdin, os.Stdout, os.Stderr}, Sys: &syscall.SysProcAttr{Setpgid: true}})
	if err != nil {
		report.Containment = workerContained
		return 125
	}
	defer root.Release()
	notices := json.NewEncoder(noticeFile)
	_ = notices.Encode(copilotSupervisorNotice{PID: root.Pid})
	identity, err := workerProcessIdentity(root.Pid)
	if err != nil {
		_ = root.Kill()
		return copilotReapSupervisor(root.Pid, &report)
	}
	exited := make(chan struct{})
	go func() {
		var info unix.Siginfo
		for {
			err := unix.Waitid(unix.P_PID, root.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
			if err != unix.EINTR {
				break
			}
		}
		close(exited)
	}()
	commands := make(chan byte)
	go func() {
		defer close(commands)
		var b [1]byte
		for {
			if _, err := controlFile.Read(b[:]); err != nil {
				return
			}
			commands <- b[0]
		}
	}()
	// No Wait4 occurs until all group signals are finished. Even a zombie root
	// reserves the PGID. The signal and reaper run on this one supervisor loop.
	signalGroup := func(sig syscall.Signal) bool {
		now, err := workerProcessIdentity(root.Pid)
		if err != nil || now != identity {
			return false
		}
		err = syscall.Kill(-root.Pid, sig)
		return err == nil || errors.Is(err, syscall.ESRCH)
	}
	rootExited := false
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			copilotReapExitedChildren(root.Pid)
		case <-exited:
			rootExited = true
			_ = notices.Encode(copilotSupervisorNotice{Exited: true})
			exited = nil
		case code, ok := <-commands:
			if !ok || code == 'r' {
				report.Stopped = !rootExited
				if !rootExited {
					_ = signalGroup(syscall.SIGKILL)
				}
				return copilotReapSupervisor(root.Pid, &report)
			}
			sig := syscall.SIGTERM
			if code == 'k' {
				sig = syscall.SIGKILL
			}
			acknowledged := 0
			if signalGroup(sig) {
				acknowledged = int(sig)
			}
			_ = notices.Encode(copilotSupervisorNotice{Signal: acknowledged})
		}
	}
}

func copilotReapSupervisor(root int, report *linuxWorkerReport) int {
	deadline := time.Now().Add(workerCleanupTimeout)
	for {
		for {
			var status unix.WaitStatus
			pid, err := unix.Wait4(-1, &status, unix.WNOHANG, nil)
			if err == unix.EINTR {
				continue
			}
			if err == unix.ECHILD {
				report.Containment = workerContained
				return 0
			}
			if err != nil {
				return 125
			}
			if pid == 0 {
				break
			}
			if pid == root {
				report.Success = status.Exited() && status.ExitStatus() == 0
				report.Killed = status.Signaled() && status.Signal() == unix.SIGKILL
			}
		}
		killSupervisorChildren()
		if time.Now().After(deadline) {
			return 125
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Reap TERM-cooperative adopted children during grace, while keeping the root
// waitable as the group anchor. Never signal here and never use Wait4(-1).
func copilotReapExitedChildren(root int) {
	paths, _ := filepath.Glob("/proc/self/task/*/children")
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, field := range strings.Fields(string(data)) {
			pid, err := strconv.Atoi(field)
			if err == nil && pid > 0 && pid != root {
				var status unix.WaitStatus
				_, _ = unix.Wait4(pid, &status, unix.WNOHANG, nil)
			}
		}
	}
}
