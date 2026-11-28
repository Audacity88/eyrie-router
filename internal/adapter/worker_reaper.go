package adapter

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
)

const workerReapInterval = time.Second

// ClearInheritedWorkerRunMarker runs at backend startup, before any ordinary
// child or reaper can start. Nested Eyrie and its ordinary children remain in
// a live outer worker's tree. Clear only stale markers, so detached children
// retain the ownership evidence the outer backend needs after reparenting.
func ClearInheritedWorkerRunMarker() error {
	return clearInheritedWorkerRunMarker(workerProcessInfo, workerProcessSnapshot)
}

func clearInheritedWorkerRunMarker(info func(int) (workerProcess, error), snapshot func(string) ([]workerProcess, error)) error {
	id := os.Getenv(workerRunEnv)
	if owner, identity, ok := workerMarkerOwner(id); ok {
		p, err := info(owner)
		if err != nil && !errors.Is(err, syscall.ESRCH) && !os.IsNotExist(err) {
			// Failure to inspect an owner is not evidence that it exited.
			// Refuse dispatch without stripping a possibly live tree's tag.
			return err
		}
		if err == nil && p.Identity == "" {
			return errors.New("worker marker owner identity unavailable")
		}
		if err == nil && p.Identity == identity && !p.Zombie {
			return nil
		}
	} else if _, err := uuid.Parse(id); err == nil {
		// Legacy markers have no owner identity. As in the reaper, a foreign
		// or ambiguous ancestry cannot establish that the former owner died.
		processes, err := snapshot("")
		if err != nil {
			return err
		}
		if !legacyWorkerOwned(id, processes) {
			return nil
		}
	}
	return os.Unsetenv(workerRunEnv)
}

func workerMarkerOwner(id string) (int, string, bool) {
	parts := strings.Split(id, "/")
	if len(parts) != 4 || parts[0] != "v1" || parts[2] == "" {
		return 0, "", false
	}
	// pid_t is signed 32-bit on Darwin and Linux. Reject values that would
	// truncate in a kernel lookup before treating the marker as ownership.
	owner, err := strconv.ParseInt(parts[1], 10, 32)
	if err != nil || owner <= 0 {
		return 0, "", false
	}
	if _, err := uuid.Parse(parts[3]); err != nil {
		return 0, "", false
	}
	return int(owner), parts[2], true
}

// A marker includes the backend's kernel identity so another live backend's
// work cannot be mistaken for a leftover. Legacy UUID markers require
// orphaned or backend-owned ancestry; ambiguous ownership holds admission.
func workerRunID() string {
	identity, err := workerProcessIdentity(os.Getpid())
	if err != nil || identity == "" {
		return uuid.NewString()
	}
	return "v1/" + strconv.Itoa(os.Getpid()) + "/" + identity + "/" + uuid.NewString()
}

type workerReaper struct {
	mu       sync.Mutex
	active   map[string]bool
	pending  map[string]*workerProcessTree
	snapshot func(string) ([]workerProcess, error)
	signal   func(int, syscall.Signal) error
	log      func(string, int)
}

var codexWorkerReaper = &workerReaper{
	active: make(map[string]bool), pending: make(map[string]*workerProcessTree),
	snapshot: workerProcessSnapshot, signal: syscall.Kill,
	log: func(id string, pid int) { slog.Warn("reaping leftover codex worker", "run_id", id, "pid", pid) },
}
var workerReaperOnce sync.Once

func (r *workerReaper) admit(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.reap(); err != nil {
		return err
	}
	r.active[id] = true
	return nil
}
func (r *workerReaper) release(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.active, id)
}

// reap holds mu: launch registration and leftover eligibility cannot race.
// Incomplete discovery retains positive ownership and fails admission closed.
func (r *workerReaper) reap() error {
	deadline := time.Now().Add(workerCleanupTimeout)
	processes, inventoryErr := r.snapshot("")
	var cleanupErr error
	for _, p := range processes {
		if !p.Tagged || p.RunID == "" || r.active[p.RunID] {
			continue
		}
		if inventoryErr != nil && r.pending[p.RunID] == nil {
			// A partial census cannot establish that a foreign backend is
			// gone. Keep supervising previously owned trees, but acquire
			// no new ownership until the backend census is complete.
			continue
		}
		if owner, identity, ok := workerMarkerOwner(p.RunID); ok {
			liveOwner := false
			for _, current := range processes {
				if current.PID == owner && current.Identity == identity && !current.Zombie && !current.IdentityDisproved && owner != os.Getpid() {
					liveOwner = true
				}
			}
			if liveOwner {
				continue
			}
		} else {
			if _, err := uuid.Parse(p.RunID); err != nil {
				// Never turn an arbitrary user environment value into a kill.
				continue
			}
			if !legacyWorkerOwned(p.RunID, processes) {
				slog.Warn("legacy codex worker ownership unconfirmed", "run_id", p.RunID, "pid", p.PID)
				cleanupErr = ErrCodexWorkerEscapeSuspected
				continue
			}
		}
		tree := r.pending[p.RunID]
		if tree == nil {
			tree = &workerProcessTree{runID: p.RunID, known: make(map[int]string), snapshot: func(id string) ([]workerProcess, error) {
				processes, err := r.snapshot("")
				return workerProcessesForRun(processes, id), err
			}, signal: r.signal, discovered: func(pid int) { r.log(p.RunID, pid) }}
			r.pending[p.RunID] = tree
		}
	}
	for id, tree := range r.pending {
		// Identity/ancestry retention also catches descendants that scrub
		// their marker after this reaper first discovers them.
		tree.mu.Lock()
		// Preserve the initial census before refreshing it: a tagged parent
		// can disappear and reparent an untagged child between the two scans.
		initial := workerProcessesForRun(processes, id)
		tree.discover(initial)
		empty := tree.confirmRemainingUntil(deadline)
		tree.mu.Unlock()
		if empty {
			delete(r.pending, id)
		} else {
			cleanupErr = ErrCodexWorkerEscapeSuspected
		}
	}
	return errors.Join(inventoryErr, cleanupErr)
}

func workerProcessesForRun(processes []workerProcess, id string) []workerProcess {
	processes = append([]workerProcess(nil), processes...)
	for i := range processes {
		processes[i].Tagged = processes[i].RunID == id
	}
	return processes
}

// A UUID-only live worker can belong to an older backend. Do not signal
// any member while another member still has a foreign or unknown parent.
// Untagged intermediates are owned only when a same-run tagged ancestor
// closes the gap; an untagged ancestor above the tagged root is ambiguous.
func legacyWorkerOwned(id string, processes []workerProcess) bool {
	byPID := make(map[int]workerProcess, len(processes))
	for _, p := range processes {
		byPID[p.PID] = p
	}
	for _, p := range processes {
		if p.RunID != id {
			continue
		}
		seen := map[int]bool{}
		for p.PPID != 1 && p.PPID != os.Getpid() {
			if seen[p.PID] {
				return false
			}
			seen[p.PID] = true
			parent, ok := byPID[p.PPID]
			if !ok || parent.RunID != "" && parent.RunID != id {
				return false
			}
			p = parent
		}
		if p.RunID != id {
			return false
		}
	}
	return true
}

func startWorkerReaper() {
	workerReaperOnce.Do(func() { go codexWorkerReaper.run(context.Background()) })
}

func (r *workerReaper) run(ctx context.Context) {
	ticker := time.NewTicker(workerReapInterval)
	defer ticker.Stop()
	lastError := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.mu.Lock()
			err := r.reap()
			r.mu.Unlock()
			if err == nil {
				lastError = ""
			} else if err.Error() != lastError {
				slog.Warn("codex worker leftover inventory incomplete", "error", err)
				lastError = err.Error()
			}
		}
	}
}

func (r *workerReaper) waitForExit(ctx context.Context) error {
	ticker := time.NewTicker(workerReapInterval)
	defer ticker.Stop()
	for {
		r.mu.Lock()
		err := r.reap()
		r.mu.Unlock()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
