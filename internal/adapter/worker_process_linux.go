//go:build linux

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
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const workerSupervisorArg = "--eyrie-private-worker-supervisor"

type linuxWorkerReport struct {
	Success     bool   `json:"success"`
	Killed      bool   `json:"killed"`
	Stopped     bool   `json:"stopped"`
	Containment string `json:"containment"`
}

type linuxWorkerOwner struct {
	mu           sync.Mutex
	control      *os.File
	report       *os.File
	childReport  *os.File
	childControl *os.File
	confirmOnce  sync.Once
	exit         workerExit
	containment  string
}

// Reexec confines subreaper adoption to this job. Making the long-lived server
// a subreaper would conflate unrelated workers and services with this tree.
func prepareWorkerCommand(cmd *exec.Cmd, _ string) (workerOwner, error) {
	if len(cmd.ExtraFiles) != 0 {
		return nil, errors.New("worker inherited descriptors are unsupported")
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	reportRead, reportWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	controlRead, controlWrite, err := os.Pipe()
	if err != nil {
		reportRead.Close()
		reportWrite.Close()
		return nil, err
	}
	owner := &linuxWorkerOwner{control: controlWrite, report: reportRead, childReport: reportWrite, childControl: controlRead}
	cmd.Args = append([]string{executable, workerSupervisorArg, cmd.Path}, cmd.Args...)
	cmd.Path = executable
	cmd.ExtraFiles = []*os.File{reportWrite, controlRead}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Plain exec.Command rejects any non-nil Cancel. Replace the context
	// command's cancellation hook only when it already has one.
	if cmd.Cancel != nil {
		cmd.Cancel = owner.Stop
	}
	// WaitDelay kills cmd.Process after cancellation. Here that process is
	// the owner, which must finish reaping rather than be killed by os/exec.
	cmd.WaitDelay = 0
	return owner, nil
}

func (o *linuxWorkerOwner) Stop() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.control != nil {
		err := o.control.Close()
		o.control = nil
		return err
	}
	return nil
}

func (o *linuxWorkerOwner) ConfirmExit() (workerExit, string) {
	// The supervisor emits one report after reaping its entire tree. EOF
	// draining can finish later, so repeated confirmation must retain that
	// proof rather than interpreting the consumed report's EOF as an escape.
	o.confirmOnce.Do(func() {
		// These parent copies must not hold the helper's report pipe open.
		o.childReport.Close()
		o.childControl.Close()
		o.containment = workerEscapeSuspected
		var report linuxWorkerReport
		if json.NewDecoder(io.LimitReader(o.report, 1024)).Decode(&report) != nil || report.Containment != workerContained {
			return
		}
		o.exit = workerExit{Success: report.Success, Killed: report.Killed, Stopped: report.Stopped, StopKnown: true}
		o.containment = workerContained
	})
	return o.exit, o.containment
}

func (o *linuxWorkerOwner) Close() {
	o.Stop()
	o.report.Close()
	o.childReport.Close()
	o.childControl.Close()
}

func init() {
	if len(os.Args) >= 4 && os.Args[1] == workerSupervisorArg {
		os.Exit(runWorkerSupervisor())
	}
}

func runWorkerSupervisor() int {
	reportFile := os.NewFile(3, "worker-report")
	controlFile := os.NewFile(4, "worker-control")
	if reportFile == nil || controlFile == nil {
		return 125
	}
	report := linuxWorkerReport{Containment: workerEscapeSuspected}
	defer func() { json.NewEncoder(reportFile).Encode(report) }()
	if unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) != nil {
		return 125
	}
	// Do not leak the reporting/control channels into the worker.
	unix.CloseOnExec(3)
	unix.CloseOnExec(4)
	root, err := os.StartProcess(os.Args[2], os.Args[3:], &os.ProcAttr{
		Env: os.Environ(), Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
		Sys: &syscall.SysProcAttr{Setsid: true},
	})
	if err != nil {
		report.Containment = workerContained
		return 125
	}
	defer root.Release()
	cancelled := make(chan struct{})
	go func() {
		var b [1]byte
		controlFile.Read(b[:]) // A write or parent disappearance requests cleanup.
		close(cancelled)
	}()
	rootExited := false
	var cleanupAt time.Time
	for {
		for {
			var status unix.WaitStatus
			pid, err := unix.Wait4(-1, &status, unix.WNOHANG, nil)
			if err == unix.EINTR {
				continue
			}
			if err == unix.ECHILD {
				if rootExited {
					report.Containment = workerContained
					return 0
				}
				return 125
			}
			if err != nil {
				return 125
			}
			if pid == 0 {
				break
			}
			if pid == root.Pid {
				rootExited = true
				report.Success = status.Exited() && status.ExitStatus() == 0
				report.Killed = status.Signaled() && status.Signal() == unix.SIGKILL
			}
		}
		select {
		case <-cancelled:
			if !rootExited {
				report.Stopped = true
			}
			if cleanupAt.IsZero() {
				cleanupAt = time.Now()
			}
		default:
		}
		if rootExited && cleanupAt.IsZero() {
			cleanupAt = time.Now()
		}
		if !cleanupAt.IsZero() {
			// ESRCH is only a kill observation; ECHILD above is the exit proof.
			// After reaping the root its group ID could be reused; adopted
			// children remain owned directly and do not need that group ID.
			if !rootExited {
				unix.Kill(-root.Pid, unix.SIGKILL)
			}
			killSupervisorChildren()
			if time.Since(cleanupAt) >= workerCleanupTimeout {
				return 125
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Reparented and session-escaped children are adopted by this helper. Scan all
// helper threads because the runtime may have started the root on any thread.
func killSupervisorChildren() {
	paths, _ := filepath.Glob("/proc/self/task/*/children")
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, field := range strings.Fields(string(data)) {
			pid, err := strconv.Atoi(field)
			if err == nil && pid > 0 {
				before, err := linuxWorkerProcess(pid)
				if err != nil || before.PPID != os.Getpid() {
					continue
				}
				after, err := linuxWorkerProcess(pid)
				// No Wait4 runs during this scan: adopted children cannot be
				// reaped and their PIDs reused between the refresh and signal.
				if err == nil && after.PPID == os.Getpid() && workerSignalable(before, after) {
					unix.Kill(pid, unix.SIGKILL)
				}
			}
		}
	}
}
