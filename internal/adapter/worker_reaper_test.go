package adapter

import (
	"context"
	"errors"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Fixture-owned runs must stay active until their process cleanup completes,
// even when an earlier test has started the shared background reaper.
func protectFixtureWorkerRun(t *testing.T, id string) {
	t.Helper()
	codexWorkerReaper.mu.Lock()
	codexWorkerReaper.active[id] = true
	codexWorkerReaper.mu.Unlock()
	// Register first so later process cleanup runs before release.
	t.Cleanup(func() { codexWorkerReaper.release(id) })
}

func TestWorkerReaperProtectsActiveAndForeignOwners(t *testing.T) {
	active, old := uuid.NewString(), uuid.NewString()
	processes := []workerProcess{
		{PID: 91, Identity: "active", RunID: active, Tagged: true},
		{PID: 92, PPID: 1, Identity: "old", RunID: old, Tagged: true},
		{PID: 93, Identity: "foreign", RunID: "v1/94/owner/" + uuid.NewString(), Tagged: true},
		{PID: 94, Identity: "owner"},
		{PID: 95, Identity: "untrusted", RunID: "arbitrary", Tagged: true},
		{PID: 96, Identity: "invalid-v1", RunID: "v1/0/x/not-a-run", Tagged: true},
		{PID: 97, Identity: "invalid-uuid", RunID: "v1/98/x/not-a-run", Tagged: true},
		{PID: 98, Identity: "invalid-owner", RunID: "v1/-1/x/" + uuid.NewString(), Tagged: true},
		{PID: 99, Identity: "overflow-owner", RunID: "v1/2147483648/x/" + uuid.NewString(), Tagged: true},
		{PID: 100, Identity: "wrapped-owner", RunID: "v1/4294967297/x/" + uuid.NewString(), Tagged: true},
	}
	logs, kills := 0, 0
	r := &workerReaper{active: map[string]bool{active: true}, pending: map[string]*workerProcessTree{},
		snapshot: func(string) ([]workerProcess, error) { return append([]workerProcess(nil), processes...), nil },
		signal: func(pid int, sig syscall.Signal) error {
			if pid != 92 || sig != syscall.SIGKILL {
				t.Fatalf("unexpected kill %d %v", pid, sig)
			}
			kills++
			processes = append(processes[:1], processes[2:]...)
			return nil
		}, log: func(id string, pid int) {
			if id != old || pid != 92 {
				t.Fatal("unexpected log")
			}
			logs++
		},
	}
	if err := r.admit(uuid.NewString()); err != nil || kills != 1 || logs != 1 || len(r.pending) != 0 {
		t.Fatalf("err=%v kills=%d logs=%d pending=%d", err, kills, logs, len(r.pending))
	}
}

func TestWorkerReaperRetainsSurvivorAndRetriesPeriodically(t *testing.T) {
	id := uuid.NewString()
	child := workerProcess{PID: 91, PPID: 1, Identity: "old", RunID: id, Tagged: true}
	live, logs := true, 0
	var mu sync.Mutex
	r := &workerReaper{active: map[string]bool{}, pending: map[string]*workerProcessTree{},
		snapshot: func(string) ([]workerProcess, error) {
			mu.Lock()
			defer mu.Unlock()
			if live {
				return []workerProcess{child}, nil
			}
			return nil, nil
		},
		signal: func(int, syscall.Signal) error { return syscall.EPERM },
		log:    func(string, int) { logs++ },
	}
	if err := r.admit(uuid.NewString()); !errors.Is(err, ErrCodexWorkerEscapeSuspected) || len(r.active) != 0 || logs != 1 {
		t.Fatalf("err=%v active=%v logs=%d", err, r.active, logs)
	}
	mu.Lock()
	live = false
	mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	go func() { r.run(ctx); close(stopped) }()
	deadline := time.Now().Add(2 * workerReapInterval)
	for {
		r.mu.Lock()
		pending := len(r.pending)
		r.mu.Unlock()
		if pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("periodic reaper retained exited identity")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-stopped
	if logs != 1 {
		t.Fatalf("duplicate leftover logs=%d", logs)
	}
	if err := r.admit(uuid.NewString()); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerReaperDisprovedOwnerDoesNotHoldAdmission(t *testing.T) {
	id := "v1/987650/owner/" + uuid.NewString()
	owner := workerProcess{PID: 987650, PPID: 1, Identity: "owner", IdentityDisproved: true}
	child := workerProcess{PID: 987651, PPID: owner.PID, Identity: "child", RunID: id, Tagged: true}
	kills := 0
	r := &workerReaper{active: map[string]bool{}, pending: map[string]*workerProcessTree{},
		snapshot: func(string) ([]workerProcess, error) {
			if kills == 0 {
				return []workerProcess{owner, child}, nil
			}
			return []workerProcess{owner}, nil
		}, signal: func(pid int, sig syscall.Signal) error {
			if pid != child.PID || sig != syscall.SIGKILL {
				t.Fatalf("unexpected signal %d %v", pid, sig)
			}
			kills++
			return nil
		}, log: func(string, int) {},
	}
	if err := r.admit("next"); err != nil || !r.active["next"] || len(r.pending) != 0 || kills != 1 {
		t.Fatalf("disproved owner held admission: err=%v active=%v pending=%v kills=%d", err, r.active, r.pending, kills)
	}
}

func TestWorkerReaperDoesNotAdmitOnIncompleteCensus(t *testing.T) {
	r := &workerReaper{active: map[string]bool{}, pending: map[string]*workerProcessTree{},
		snapshot: func(string) ([]workerProcess, error) {
			return []workerProcess{{PID: 91, Identity: "foreign-worker", RunID: "v1/92/foreign-backend/" + uuid.NewString(), Tagged: true}}, syscall.EPERM
		},
		signal: func(int, syscall.Signal) error { t.Fatal("partial census acquired foreign ownership"); return nil },
		log:    func(string, int) { t.Fatal("partial census classified a new leftover") },
	}
	if err := r.admit(uuid.NewString()); !errors.Is(err, syscall.EPERM) || len(r.active) != 0 {
		t.Fatalf("err=%v active=%v", err, r.active)
	}
}

func TestWorkerReaperRetainsInitialUntaggedDescendants(t *testing.T) {
	id := uuid.NewString()
	parent := workerProcess{PID: 91, PPID: 1, Identity: "parent", RunID: id, Tagged: true}
	child := workerProcess{PID: 92, PPID: 91, Identity: "cleared-environment"}
	grandchild := workerProcess{PID: 93, PPID: 92, Identity: "detached", PGID: 93}
	scans, kills := 0, map[int]bool{}
	logs := map[int]int{}
	r := &workerReaper{active: map[string]bool{}, pending: map[string]*workerProcessTree{},
		snapshot: func(string) ([]workerProcess, error) {
			scans++
			if scans == 1 {
				return []workerProcess{parent, child, grandchild}, nil
			}
			// The tagged parent exits before the first refresh. Both surviving
			// children clear their environment and become detached orphans.
			child.PPID, grandchild.PPID = 1, 1
			var processes []workerProcess
			for _, p := range []workerProcess{child, grandchild} {
				if !kills[p.PID] {
					processes = append(processes, p)
				}
			}
			return processes, nil
		}, signal: func(pid int, sig syscall.Signal) error {
			if (pid != child.PID && pid != grandchild.PID) || sig != syscall.SIGKILL {
				t.Fatalf("unexpected signal %d %v", pid, sig)
			}
			kills[pid] = true
			return nil
		}, log: func(runID string, pid int) {
			if runID != id {
				t.Fatalf("wrong owner %q", runID)
			}
			logs[pid]++
		},
	}
	if err := r.admit(uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if !kills[child.PID] || !kills[grandchild.PID] || len(r.pending) != 0 {
		t.Fatalf("admitted before descendants reaped: kills=%v pending=%v", kills, r.pending)
	}
	for _, p := range []workerProcess{parent, child, grandchild} {
		if logs[p.PID] != 1 {
			t.Fatalf("leftover %d logs=%d", p.PID, logs[p.PID])
		}
	}
}

func TestWorkerRunIDContainsBackendKernelIdentity(t *testing.T) {
	id := workerRunID()
	identity, err := workerProcessIdentity(os.Getpid())
	if err != nil || identity == "" {
		t.Skip("backend identity unavailable")
	}
	if id == workerRunID() {
		t.Fatal("run identity reused")
	}
}

func TestWorkerReaperLogsDescendantsDiscoveredDuringConfirmation(t *testing.T) {
	id := uuid.NewString()
	root := workerProcess{PID: 91, PPID: 1, Identity: "root", RunID: id, Tagged: true}
	child := workerProcess{PID: 92, PPID: 91, Identity: "refresh-child"}
	grandchild := workerProcess{PID: 93, PPID: 92, Identity: "later-child"}
	foreign := workerProcess{PID: 94, PPID: 1, Identity: "foreign", RunID: "untrusted", Tagged: true}
	scans := 0
	killed := map[int]bool{}
	logs := map[int]int{}
	allowKill := false
	r := &workerReaper{active: map[string]bool{}, pending: map[string]*workerProcessTree{},
		snapshot: func(string) ([]workerProcess, error) {
			scans++
			processes := []workerProcess{foreign}
			if !killed[root.PID] {
				processes = append(processes, root)
			}
			// The first child appears only in sweep's identity refresh. The
			// second appears in the next sweep, after the tagged root exits.
			if scans >= 3 && !killed[child.PID] {
				if killed[root.PID] {
					child.PPID = 1
				}
				processes = append(processes, child)
			}
			if scans >= 4 && !killed[grandchild.PID] {
				processes = append(processes, grandchild)
			}
			return processes, nil
		}, signal: func(pid int, sig syscall.Signal) error {
			if pid == foreign.PID || sig != syscall.SIGKILL {
				t.Fatalf("unexpected signal %d %v", pid, sig)
			}
			if pid != root.PID && !allowKill {
				return syscall.EPERM
			}
			killed[pid] = true
			return nil
		}, log: func(runID string, pid int) {
			if runID != id || pid == foreign.PID {
				t.Fatalf("unexpected discovery %q %d", runID, pid)
			}
			logs[pid]++
		},
	}
	if err := r.admit(uuid.NewString()); !errors.Is(err, ErrCodexWorkerEscapeSuspected) || len(r.active) != 0 || len(r.pending) != 1 {
		t.Fatalf("err=%v active=%v pending=%v", err, r.active, r.pending)
	}
	for _, p := range []workerProcess{root, child, grandchild} {
		if logs[p.PID] != 1 {
			t.Fatalf("leftover %d logs=%d after repeated confirmation sweeps", p.PID, logs[p.PID])
		}
	}
	allowKill = true
	if err := r.admit(uuid.NewString()); err != nil || len(r.pending) != 0 {
		t.Fatalf("retry err=%v pending=%v", err, r.pending)
	}
	for _, p := range []workerProcess{root, child, grandchild} {
		if !killed[p.PID] || logs[p.PID] != 1 {
			t.Fatalf("leftover %d killed=%v logs=%d after retry", p.PID, killed[p.PID], logs[p.PID])
		}
	}
}

func TestWorkerReaperCannotKillLiveLegacyForeignWorker(t *testing.T) {
	id := uuid.NewString()
	processes := []workerProcess{
		{PID: 91, PPID: 92, Identity: "foreign-root", RunID: id, Tagged: true},
		{PID: 92, PPID: 1, Identity: "foreign-backend"},
		{PID: 93, PPID: 1, Identity: "foreign-detached", RunID: id, Tagged: true},
	}
	r := &workerReaper{active: map[string]bool{}, pending: map[string]*workerProcessTree{},
		snapshot: func(string) ([]workerProcess, error) { return append([]workerProcess(nil), processes...), nil },
		signal:   func(int, syscall.Signal) error { t.Fatal("killed foreign legacy worker"); return nil },
		log:      func(string, int) { t.Fatal("reported foreign worker as leftover") },
	}
	if err := r.admit(uuid.NewString()); !errors.Is(err, ErrCodexWorkerEscapeSuspected) || len(r.active) != 0 {
		t.Fatalf("err=%v active=%v", err, r.active)
	}
}
