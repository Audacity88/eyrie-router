package embedded

import (
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// macOS has no PID namespace, and Seatbelt does not stop a command from
// leaving its process group or session, so lineage cannot bound a call: a
// fork, setsid, fork and exit inside one sample leaves an orphan with no
// visible link to it. What a process cannot leave is its sandbox. Each call's
// profile grants metadata access to one per-call marker file and no other
// profile does, so the tracker asks the kernel (sandbox_check) which of the
// user's processes run under this call's sandbox, however they detached.
// Seatbelt refuses setuid and setgid programs, so every such process keeps
// the user's uid and appears in kern.proc.uid.
const (
	ulimitMemory = "" // macOS does not enforce RLIMIT_AS or RLIMIT_DATA.
	sZomb        = 5  // SZOMB in sys/proc.h
)

// /bin/sh on macOS is bash.
func ulimitProcs(n string) string { return "ulimit -u " + n }

type procKey struct {
	pid   int32
	start int64 // microseconds since the epoch; guards against PID reuse
}

type procTracker struct {
	mark  *execMark
	root  procKey
	uid   int
	since int64
	known map[procKey]bool // sandbox membership; fixed for a process's life
}

func startMicros(p *unix.KinfoProc) int64 {
	return p.Proc.P_starttime.Sec*1e6 + int64(p.Proc.P_starttime.Usec)
}

// newProcTracker tracks the processes of mark's sandbox. A nil mark (direct
// runner tests with no sandbox) tracks nothing beyond the process group.
func newProcTracker(root int, mark *execMark) *procTracker {
	t := &procTracker{mark: mark, uid: os.Getuid(), known: map[procKey]bool{}}
	t.since = time.Now().Add(-time.Second).UnixMicro()
	if p, err := unix.SysctlKinfoProc("kern.proc.pid", root); err == nil && p.Proc.P_pid == int32(root) {
		t.root = procKey{p.Proc.P_pid, startMicros(p)}
		t.since = t.root.start
	}
	return t
}

func userProcessCount() (int, error) {
	ps, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Getuid())
	return len(ps), err
}

// members returns the live processes in this call's sandbox.
func (t *procTracker) members() ([]int32, error) {
	if t.mark == nil {
		return nil, nil
	}
	ps, err := unix.SysctlKinfoProcSlice("kern.proc.uid", t.uid)
	if err != nil {
		return nil, err
	}
	var live []int32
	for i := range ps {
		p := &ps[i]
		key := procKey{p.Proc.P_pid, startMicros(p)}
		if key.start < t.since || p.Proc.P_stat == sZomb {
			continue
		}
		member, ok := t.known[key]
		if !ok {
			// The launcher is ours before sandbox-exec applies the profile,
			// so it is never judged (or cached) by the marker.
			member = key == t.root || t.mark.contains(int(key.pid))
			if member || key != t.root {
				t.known[key] = member
			}
		}
		if member {
			live = append(live, key.pid)
		}
	}
	return live, nil
}

func (t *procTracker) watch(stop <-chan struct{}, limit chan<- struct{}) {
	tick := time.NewTicker(execTrackPoll)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
		}
		if live, err := t.members(); err == nil && len(live) > execMaxProcs {
			close(limit)
			return
		}
	}
}

// execKillQuiet is how many consecutive empty scans, execKillGap apart,
// end cleanup; execKillLimit bounds it.
const (
	execKillQuiet = 5
	execKillGap   = 5 * time.Millisecond
	execKillLimit = 5 * time.Second
)

// killAll freezes every process in the sandbox (a stopped process cannot
// fork), rescans to catch children forked meanwhile, then kills them. It
// returns once several consecutive scans, spread over a short window, find
// none.
func (t *procTracker) killAll() error {
	deadline := time.Now().Add(execKillLimit)
	for quiet := 0; quiet < execKillQuiet; {
		if time.Now().After(deadline) {
			return errorf("exec: sandboxed processes still running after kill")
		}
		live, err := t.members()
		if err != nil {
			return causef(err, "exec: cannot verify sandboxed processes stopped")
		}
		if len(live) == 0 {
			quiet++
			time.Sleep(execKillGap)
			continue
		}
		quiet = 0
		for _, pid := range live {
			syscall.Kill(int(pid), syscall.SIGSTOP)
		}
		if more, err := t.members(); err == nil {
			live = more
		}
		for _, pid := range live {
			syscall.Kill(int(pid), syscall.SIGKILL)
		}
		time.Sleep(2 * time.Millisecond)
	}
	return nil
}
