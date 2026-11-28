package adapter

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func prepareWorkerCommand(cmd *exec.Cmd, runID string) (workerOwner, error) {
	// Kernel start timestamps have microsecond precision. Capture the lower
	// bound before launch, rounded down so this run's earliest process is
	// never excluded. Older processes cannot be descendants of this run.
	notBefore := time.Now().UnixNano() / 1000 * 1000
	var outputPipe uint64
	if output, ok := cmd.Stdout.(*os.File); ok {
		var err error
		outputPipe, err = darwinPipeWriter(os.Getpid(), int(output.Fd()))
		if err != nil || outputPipe == 0 {
			return nil, errors.New("worker output pipe identity unavailable")
		}
	}
	return &workerProcessTree{
		cmd: cmd, runID: runID,
		snapshot: func(id string) ([]workerProcess, error) {
			return workerProcessSnapshotForPipe(id, notBefore, outputPipe)
		},
		signal: syscall.Kill, known: make(map[int]string),
		identify: func(pid int) (string, error) {
			p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
			if err != nil {
				return "", err
			}
			return darwinProcessIdentity(*p), nil
		},
	}, nil
}

// Darwin can omit environments from kern.procargs2 for protected binaries.
// The private output pipe identifies their surviving writers after reparenting
// or setsid. Where available, inspect only the environment's run marker; never
// retain or report its contents. Start times distinguish process identities.
func workerProcessSnapshot(runID string) ([]workerProcess, error) {
	return workerProcessSnapshotSince(runID, 0)
}

func workerProcessSnapshotSince(runID string, notBefore int64) ([]workerProcess, error) {
	return workerProcessSnapshotForPipe(runID, notBefore, 0)
}

func workerProcessSnapshotForPipe(runID string, notBefore int64, outputPipe uint64) ([]workerProcess, error) {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("list worker processes: %w", err)
	}
	argmax, err := unix.SysctlUint32("kern.argmax")
	if err != nil {
		return nil, fmt.Errorf("worker argument capacity: %w", err)
	}
	return darwinWorkerProcesses(processes, uint32(os.Getuid()), runID, notBefore,
		func(pid int) ([]byte, error) { return darwinWorkerArgs(pid, argmax, darwinReadSysctl) },
		func(pid int) (*unix.KinfoProc, error) {
			p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
			if err != nil && errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
				return nil, nil
			}
			return p, err
		}, func(pid int) (bool, error) { return darwinProcessWritesPipe(pid, outputPipe) })
}

// Public Darwin proc_info ABI: proc_fileinfo (24 bytes), vinfo_stat (136),
// pipe handles/status (24). Inspect handles and flags only, never pipe data.
const darwinPipeFDInfoSize = 184
const darwinPipeHandleOffset = 160

func darwinProcInfo(call, pid, flavor, arg int, data []byte) (int, error) {
	n, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO, uintptr(call), uintptr(pid), uintptr(flavor),
		uintptr(arg), uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil
}

func darwinPipeWriter(pid, fd int) (uint64, error) {
	data := make([]byte, darwinPipeFDInfoSize)
	n, err := darwinProcInfo(3, pid, 6, fd, data) // PIDFDINFO, PROC_PIDFDPIPEINFO
	if err != nil {
		return 0, err
	}
	if n != len(data) {
		return 0, errors.New("invalid worker pipe identity size")
	}
	if binary.NativeEndian.Uint32(data[:4])&2 == 0 { // FWRITE
		return 0, nil
	}
	return binary.NativeEndian.Uint64(data[darwinPipeHandleOffset : darwinPipeHandleOffset+8]), nil
}

func darwinProcessWritesPipe(pid int, pipe uint64) (bool, error) {
	if pipe == 0 {
		return false, nil
	}
	// A full buffer may mean truncation. Refuse it rather than treating an
	// incomplete descriptor census as proof that no output writer exists.
	data := make([]byte, 64<<10)
	n, err := darwinProcInfo(2, pid, 1, 0, data) // PIDINFO, PROC_PIDLISTFDS
	if err != nil {
		return false, err
	}
	if n < 0 || n >= len(data) || n%8 != 0 {
		return false, errors.New("incomplete worker descriptor inventory")
	}
	for entry := data[:n]; len(entry) > 0; entry = entry[8:] {
		if binary.NativeEndian.Uint32(entry[4:8]) != 6 { // PROX_FDTYPE_PIPE
			continue
		}
		fd := int(int32(binary.NativeEndian.Uint32(entry[:4])))
		handle, err := darwinPipeWriter(pid, fd)
		// Descriptor closure or replacement between listing and inspection
		// is normal. Other errors still prevent an absence claim.
		if errors.Is(err, unix.EBADF) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EINVAL) {
			continue
		}
		if err != nil {
			return false, err
		}
		if handle == pipe {
			return true, nil
		}
	}
	return false, nil
}

// KERN_PROCARGS2 needs an ARG_MAX-sized destination. Unlike ordinary sysctls,
// its size-only request is not a reliable sizing protocol. Read once into the
// bounded kernel argument capacity, and honor the actual returned byte count.
func darwinWorkerArgs(pid int, argmax uint32, read func([]int32, []byte, *uintptr) error) ([]byte, error) {
	if argmax == 0 || argmax > 1<<20 {
		return nil, errors.New("unsupported worker argument capacity")
	}
	data := make([]byte, argmax)
	size := uintptr(len(data))
	if err := read([]int32{1, 49, int32(pid)}, data, &size); err != nil { // CTL_KERN, KERN_PROCARGS2
		return nil, err
	}
	if size > uintptr(len(data)) {
		return nil, errors.New("invalid worker argument size")
	}
	return data[:size], nil
}

func darwinReadSysctl(mib []int32, data []byte, size *uintptr) error {
	_, _, errno := syscall.Syscall6(syscall.SYS___SYSCTL,
		uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
		uintptr(unsafe.Pointer(&data[0])), uintptr(unsafe.Pointer(size)), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func darwinProcessIdentity(p unix.KinfoProc) string {
	return fmt.Sprintf("%d:%d", p.Proc.P_starttime.Sec, p.Proc.P_starttime.Usec)
}

// P_WEXIT from Darwin's sys/proc.h is not exposed by x/sys/unix.
const darwinProcessExitingFlag = 0x2000

const darwinCensusRetryDelay = 10 * time.Millisecond

// Share 100 ms across the entire census so many unreadable processes cannot
// each add 40 ms to cleanup or admission. The bounded sleep runs under the
// caller's workerProcessTree.mu or workerReaper.mu; keep their ownership gates.
const darwinCensusRetryBudget = 100 * time.Millisecond

func darwinProcessIdentityGone(p *unix.KinfoProc, identity string) bool {
	return p == nil || darwinProcessIdentity(*p) != identity
}

func darwinProcessExiting(p *unix.KinfoProc) bool {
	return p.Proc.P_stat == 5 || p.Proc.P_flag&darwinProcessExitingFlag != 0
}

func darwinTransientInspectionError(err error) bool {
	return !errors.Is(err, unix.EPERM) &&
		(errors.Is(err, unix.EIO) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ESRCH))
}

func darwinWorkerProcesses(processes []unix.KinfoProc, uid uint32, runID string, notBefore int64,
	readArgs func(int) ([]byte, error), readProc func(int) (*unix.KinfoProc, error),
	writesPipe ...func(int) (bool, error),
) ([]workerProcess, error) {
	return darwinWorkerProcessesWithClock(processes, uid, runID, notBefore, readArgs, readProc, time.Now, time.Sleep, writesPipe...)
}

func darwinWorkerProcessesWithClock(processes []unix.KinfoProc, uid uint32, runID string, notBefore int64,
	readArgs func(int) ([]byte, error), readProc func(int) (*unix.KinfoProc, error),
	now func() time.Time, sleep func(time.Duration), writesPipe ...func(int) (bool, error),
) ([]workerProcess, error) {
	result := make([]workerProcess, 0, len(processes))
	var inspectionErr error
	retryUntil := now().Add(darwinCensusRetryBudget)
	sleepBudget := darwinCensusRetryBudget
	for _, p := range processes {
		pid := int(p.Proc.P_pid)
		if pid <= 0 {
			continue
		}
		process := workerProcess{
			PID: pid, PPID: int(p.Eproc.Ppid), PGID: int(p.Eproc.Pgid),
			Identity: darwinProcessIdentity(p), Zombie: p.Proc.P_stat == 5, // SZOMB
		}
		started := p.Proc.P_starttime.Sec*int64(time.Second) + int64(p.Proc.P_starttime.Usec)*1000
		if !process.Zombie && p.Eproc.Ucred.Uid == uid && (started <= 0 || started >= notBefore) {
			var err error
			// Args and proc_info can briefly fail during exec or exit. They
			// share five attempts, retaining positive ownership from any read.
			// Exiting processes and zombies retain their listed identity,
			// ancestry and ownership while listed. Only their
			// inspection error is suppressed, including leftover discovery.
			for attempt := 1; ; attempt++ {
				args, argsErr := readArgs(pid)
				if argsErr == nil {
					var id string
					id, argsErr = darwinArgsWorkerRunID(args)
					if id != "" && !process.Tagged {
						process.RunID = id
						process.Tagged = runID == "" || id == runID
					}
				}
				var pipeErr error
				if len(writesPipe) > 0 {
					// Pipe ownership is independent of readable argument data.
					var writer bool
					writer, pipeErr = writesPipe[0](pid)
					process.Writer = process.Writer || writer
				}
				err = errors.Join(argsErr, pipeErr)
				if err == nil {
					break
				}
				if p.Proc.P_flag&darwinProcessExitingFlag != 0 {
					err = nil
					break
				}
				// An EPERM or other non-transient error from either source
				// must fail closed immediately, even if the other is transient.
				if attempt >= 5 || (argsErr != nil && !darwinTransientInspectionError(argsErr)) ||
					(pipeErr != nil && !darwinTransientInspectionError(pipeErr)) {
					break
				}
				if sleepBudget < darwinCensusRetryDelay || now().Add(darwinCensusRetryDelay).After(retryUntil) {
					break
				}
				sleepBudget -= darwinCensusRetryDelay
				sleep(darwinCensusRetryDelay)
				current, lookupErr := readProc(pid)
				if lookupErr != nil {
					break
				}
				if darwinProcessIdentityGone(current, process.Identity) {
					// Keep the listing's ancestry for children discovered in this
					// census. Never substitute the replacement's identity.
					process.IdentityDisproved = true
					err = nil
					break
				}
				if darwinProcessExiting(current) {
					process.Zombie = current.Proc.P_stat == 5
					err = nil
					break
				}
			}
			if err != nil {
				// Recheck even after a non-transient error or budget exhaustion.
				// P_WEXIT and SZOMB still exist in the kernel census and cannot
				// prove absence. Gone or reused identities still connect listed
				// children to their original parent, without an inspection error.
				current, lookupErr := readProc(pid)
				if lookupErr == nil {
					if darwinProcessIdentityGone(current, process.Identity) {
						process.IdentityDisproved = true
						err = nil
					} else if darwinProcessExiting(current) {
						process.Zombie = current.Proc.P_stat == 5
						err = nil
					}
				}
				// Preserve the census identity/group and any positive tag or
				// writer match. Cleanup can kill confirmed members before
				// retrying; this incomplete scan never proves their absence.
				// Leftover discovery uses positive markers only; unreadable
				// unrelated environments cannot erase known kernel identities.
				if err != nil && runID != "" && inspectionErr == nil {
					inspectionErr = fmt.Errorf("cannot inspect worker process %d: %w", pid, err)
				}
			}
		}
		result = append(result, process)
	}
	return result, inspectionErr
}

func darwinArgsHaveWorkerTag(data []byte, runID string) (bool, error) {
	id, err := darwinArgsWorkerRunID(data)
	return runID != "" && id == runID, err
}

func darwinArgsWorkerRunID(data []byte) (string, error) {
	invalid := errors.New("invalid process argument layout")
	if len(data) < 4 {
		return "", invalid
	}
	argc := int(int32(binary.NativeEndian.Uint32(data[:4])))
	if argc < 0 || argc > len(data)-4 {
		return "", invalid
	}
	data = data[4:]
	// Executable path, followed by alignment padding, then exactly argc
	// argument strings. A marker in an argument is never an environment tag.
	end := bytes.IndexByte(data, 0)
	if end < 0 {
		return "", invalid
	}
	data = data[end+1:]
	for len(data) > 0 && data[0] == 0 {
		data = data[1:]
	}
	for i := 0; i < argc; i++ {
		end = bytes.IndexByte(data, 0)
		if end < 0 {
			return "", invalid
		}
		data = data[end+1:]
	}
	marker := []byte(workerRunEnv + "=")
	runID := ""
	for len(data) > 0 {
		end = bytes.IndexByte(data, 0)
		if end < 0 {
			// The kernel copies the stack string area, not an env-only
			// encoding. An unterminated trailer is not an environment tag.
			break
		}
		if bytes.HasPrefix(data[:end], marker) {
			runID = string(data[len(marker):end])
		}
		data = data[end+1:]
	}
	return runID, nil
}
