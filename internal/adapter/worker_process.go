package adapter

import (
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

const workerRunEnv = "EYRIE_CODEX_WORKER_RUN_ID"
const workerContained = "contained"
const workerEscapeSuspected = "escape suspected"
const workerCleanupTimeout = 2 * time.Second

type workerExit struct{ Success, Killed, Stopped, StopKnown bool }

// ConfirmExit runs only after Wait has reaped the command. It owns cleanup
// of descendants independently of their stdout and of the root's exit code.
type workerOwner interface {
	Stop() error
	ConfirmExit() (workerExit, string)
	Close()
}

// Capture the original kernel identity before any waiter can reap the leader.
type workerStarter interface{ Started() }

type workerProcess struct {
	PID, PPID, PGID        int
	Identity, RunID        string
	Zombie, Tagged, Writer bool
	// IdentityDisproved marks a record kept only for ancestry; never signalable.
	IdentityDisproved bool
}

// Every signal to a census-derived PID requires two eligible observations of
// the same kernel identity. An ancestry-only record cannot authorize a signal.
func workerSignalable(before, after workerProcess) bool {
	return before.PID > 0 && before.PID == after.PID &&
		before.Identity != "" && before.Identity == after.Identity &&
		!before.IdentityDisproved && !after.IdentityDisproved &&
		!before.Zombie && !after.Zombie
}

// An incomplete inventory can retain positive ownership evidence, but can
// never prove absence. Retry it within cleanup's deadline, unlike a failed
// kill or an unavailable original leader identity.
type workerInventoryError struct{ err error }

func (e *workerInventoryError) Error() string { return e.err.Error() }
func (e *workerInventoryError) Unwrap() error { return e.err }

// A tree keeps process identities, not bare PIDs, across inventory scans.
// The tag finds descendants that reparent before the first scan on macOS.
type workerProcessTree struct {
	cmd   *exec.Cmd
	runID string
	// Even with an inspection error, census records retain positive ownership
	// evidence. Disproved identities retain ancestry only; only an error-free
	// census can establish absence.
	snapshot          func(string) ([]workerProcess, error)
	signal            func(int, syscall.Signal) error
	identify          func(int) (string, error)
	mu                sync.Mutex
	known             map[int]string
	uncertain         bool
	groupRetired      bool
	exitConfirmed     bool
	identityUncertain bool
	// Reaper trees log new owned identities in every discovery pass, under mu.
	discovered func(int)
}

func (t *workerProcessTree) Started() {
	t.mu.Lock()
	defer t.mu.Unlock()
	identity, err := t.identify(t.cmd.Process.Pid)
	if err != nil || identity == "" {
		t.uncertain = true
		t.identityUncertain = true
		return
	}
	t.known[t.cmd.Process.Pid] = identity
}

// An inherited marker, pipe or remembered identity cannot authorize killing
// the backend or its ancestors. Keep this boundary in the shared tree so it
// applies to both foreground cleanup and the leftover reaper, on every scan.
func workerBackendAncestors(processes []workerProcess) map[int]bool {
	parents := make(map[int]int, len(processes))
	for _, p := range processes {
		parents[p.PID] = p.PPID
	}
	protected := map[int]bool{os.Getpid(): true}
	// The kernel parent remains protected even if an incomplete census omits
	// the backend itself. Follow its ancestry without looping on corrupt data.
	for pid := os.Getppid(); pid > 0 && !protected[pid]; pid = parents[pid] {
		protected[pid] = true
	}
	return protected
}

func (t *workerProcessTree) discover(processes []workerProcess) map[int]bool {
	protected := workerBackendAncestors(processes)
	groupID := 0
	if t.cmd != nil && t.cmd.Process != nil && !t.groupRetired {
		groupID = t.cmd.Process.Pid
		if original := t.known[groupID]; original != "" {
			for _, p := range processes {
				// ErrProcessDone can precede Wait4 and the census can be
				// stale. Only a different kernel identity proves PID reuse.
				if p.PID == groupID && p.Identity != original {
					t.groupRetired = true
					groupID = 0
					break
				}
			}
		}
	}
	owned := map[int]bool{}
	for _, p := range processes {
		// A session/group survives its leader's exit while any member lives.
		// Keep that ownership even if a child scrubs its environment and is
		// reparented before our first scan. Refresh each identity before kill.
		inGroup := groupID > 0 && p.PGID == groupID
		if inGroup || p.Tagged || p.Writer || t.known[p.PID] != "" && t.known[p.PID] == p.Identity {
			owned[p.PID] = true
		}
	}
	// Root may have exited before our first census. Group membership and tags
	// find reparented children without treating a reused root PID as owned.
	for changed := true; changed; {
		changed = false
		for _, p := range processes {
			if !owned[p.PID] && owned[p.PPID] && !protected[p.PID] && !protected[p.PPID] {
				owned[p.PID], changed = true, true
			}
		}
	}
	for _, p := range processes {
		if owned[p.PID] && !protected[p.PID] {
			// Discovery is positive evidence even if the refresh fails or
			// the child subsequently scrubs its tag and redirects output.
			if t.known[p.PID] != p.Identity && t.discovered != nil {
				t.discovered(p.PID)
			}
			t.known[p.PID] = p.Identity
		}
	}
	return owned
}

func (t *workerProcessTree) sweep() (bool, error) {
	processes, inventoryErr := t.snapshot(t.runID)
	owned := t.discover(processes)
	current, refreshErr := t.snapshot(t.runID)
	currentOwned := t.discover(current)
	protected := workerBackendAncestors(processes)
	for pid := range workerBackendAncestors(current) {
		protected[pid] = true
	}
	live := false
	var signalErr error
	for _, p := range current {
		if currentOwned[p.PID] && !p.IdentityDisproved {
			live = true
		}
	}
	for _, p := range processes {
		if !owned[p.PID] || p.IdentityDisproved {
			continue
		}
		live = true
		if protected[p.PID] {
			// This apparent worker is unsafe to signal. Its presence still
			// prevents exit confirmation and keeps admission held, rather
			// than silently discarding it and reporting containment.
			continue
		}
		if p.Zombie {
			// Non-executable is not reaped. Keep admission until its kernel
			// identity disappears, including after adoption by init.
			continue
		}
		// Refresh identity immediately before signalling to avoid a reused PID.
		for _, now := range current {
			if workerSignalable(p, now) {
				if err := t.signal(p.PID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
					signalErr = errors.Join(signalErr, err)
				}
				break
			}
		}
	}
	if err := errors.Join(inventoryErr, refreshErr); err != nil {
		return false, errors.Join(&workerInventoryError{err}, signalErr)
	}
	return !live, signalErr
}

func (t *workerProcessTree) Stop() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Stop the original leader through its unreaped Process handle. On Darwin,
	// a group signal can return EPERM when its last live member exits between
	// SIGSTOP and SIGKILL. That is not evidence of a surviving worker. Census
	// cleanup below owns descendants by group, tag, pipe, and kernel identity.
	if t.cmd.Process != nil && t.cmd.Process.Signal(syscall.Signal(0)) == nil {
		// Freeze the leader so it cannot fork before the identity-checked census.
		if err := t.cmd.Process.Signal(syscall.SIGSTOP); err == nil {
			if err := t.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
				t.uncertain = true
				_ = t.cmd.Process.Kill()
				_, sweepErr := t.sweep()
				return errors.Join(err, sweepErr)
			}
		} else if !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
			t.uncertain = true
			_, sweepErr := t.sweep()
			return errors.Join(err, sweepErr)
		}
	}
	_, err := t.sweep()
	var inventoryErr *workerInventoryError
	if err != nil && !errors.As(err, &inventoryErr) {
		t.uncertain = true
	}
	return err
}

func (t *workerProcessTree) ConfirmExit() (workerExit, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	exit := workerExit{}
	if t.cmd.ProcessState != nil {
		exit.Success = t.cmd.ProcessState.Success()
		if status, ok := t.cmd.ProcessState.Sys().(syscall.WaitStatus); ok {
			exit.Killed = status.Signaled() && status.Signal() == syscall.SIGKILL
		}
	}
	if t.cmd.Process == nil || t.cmd.ProcessState == nil {
		return exit, workerEscapeSuspected
	}

	contained := t.confirmRemaining()
	if contained && !t.uncertain {
		return exit, workerContained
	}
	return exit, workerEscapeSuspected
}

// The bounded foreground pass and the periodic reaper use the same proof.
// A signal result (including ESRCH/EPERM) never substitutes for an inventory.
func (t *workerProcessTree) confirmRemaining() bool {
	return t.confirmRemainingUntil(time.Now().Add(workerCleanupTimeout))
}

func (t *workerProcessTree) confirmRemainingUntil(deadline time.Time) bool {
	t.exitConfirmed = false
	emptyScans := 0
	var lastErr error
	for {
		empty, err := t.sweep()
		lastErr = err
		if err != nil {
			var inventoryErr *workerInventoryError
			if !errors.As(err, &inventoryErr) {
				t.uncertain = true
			}
		}
		if empty && err == nil {
			emptyScans++
		} else {
			emptyScans = 0
		}
		if emptyScans == 2 {
			t.exitConfirmed = true
			return true
		}
		if !time.Now().Before(deadline) {
			// sweep signals every refreshed owned identity with SIGKILL on
			// every pass. Make one final escalation/recheck at the deadline.
			_, _ = t.sweep()
			slog.Warn("codex worker escape suspected; reaper retains ownership", "run_id", t.runID, "tracked_pids", len(t.known), "inventory_error", lastErr)
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (t *workerProcessTree) ExitConfirmed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.exitConfirmed && !t.identityUncertain
}
func (t *workerProcessTree) Close() {}
