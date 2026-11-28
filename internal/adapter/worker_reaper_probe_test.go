package adapter

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/google/uuid"
)

func TestS203FProbeReaperNeverSignalsBackendsOwnMarkedChildren(t *testing.T) {
	for _, route := range []string{"os.Environ terminal", "EnrichedEnv app-server and daemon"} {
		t.Run(route, func(t *testing.T) {
			id := "v1/987654/gone/" + uuid.NewString()
			t.Setenv(workerRunEnv, id)
			if err := ClearInheritedWorkerRunMarker(); err != nil {
				t.Fatal(err)
			}
			env := os.Environ()
			if strings.HasPrefix(route, "EnrichedEnv") {
				env = config.EnrichedEnv()
			}
			childTag := ""
			for _, value := range env {
				if strings.HasPrefix(value, workerRunEnv+"=") {
					childTag = strings.TrimPrefix(value, workerRunEnv+"=")
				}
			}
			// The backend's original kernel environment can remain visible after
			// Unsetenv. Its ordinary children inherit the current environment.
			processes := []workerProcess{
				{PID: os.Getpid(), PPID: os.Getppid(), Identity: "backend", RunID: id, Tagged: true},
				{PID: 987651, PPID: os.Getpid(), Identity: "ordinary child", RunID: childTag, Tagged: childTag != ""},
				{PID: 987650, PPID: 987651, Identity: "ordinary grandchild", RunID: childTag, Tagged: childTag != ""},
				{PID: 987649, PPID: 1, Identity: "real leftover", RunID: id, Tagged: true},
			}
			kills := map[int]bool{}
			r := &workerReaper{active: map[string]bool{}, pending: map[string]*workerProcessTree{},
				snapshot: func(string) ([]workerProcess, error) {
					var live []workerProcess
					for _, p := range processes {
						if !kills[p.PID] {
							live = append(live, p)
						}
					}
					return live, nil
				}, signal: func(pid int, _ syscall.Signal) error { kills[pid] = true; return nil },
				log: func(string, int) {},
			}
			err := r.admit(uuid.NewString())
			if kills[987651] || kills[987650] || kills[os.Getpid()] {
				t.Fatalf("reaper signalled backend's ordinary children: %v", kills)
			}
			if !kills[987649] || !errors.Is(err, ErrCodexWorkerEscapeSuspected) || len(r.active) != 0 || r.pending[id] == nil {
				t.Fatalf("cleanup boundary lost: err=%v kills=%v active=%v pending=%v", err, kills, r.active, r.pending)
			}
		})
	}
}

// Nested Eyrie may inherit a stale marker, or descend through an untagged
// process from its former worker. A dead marker owner does not make the
// backend or its ancestors safe cleanup targets.
func TestS203ProbeReaperNeverSignalsOwnBackend(t *testing.T) {
	for _, taggedBackend := range []bool{true, false} {
		name := "untagged backend below leftover"
		if taggedBackend {
			name = "backend inherits stale marker"
		}
		t.Run(name, func(t *testing.T) {
			id := "v1/987654/gone/" + uuid.NewString()
			backend := workerProcess{PID: os.Getpid(), PPID: os.Getppid(), Identity: "backend"}
			processes := []workerProcess{backend}
			if taggedBackend {
				processes[0].RunID, processes[0].Tagged = id, true
			} else {
				processes = append(processes, workerProcess{PID: os.Getppid(), PPID: 1, Identity: "ancestor", RunID: id, Tagged: true})
			}
			kills := map[int]bool{}
			r := &workerReaper{active: map[string]bool{}, pending: map[string]*workerProcessTree{},
				snapshot: func(string) ([]workerProcess, error) {
					var live []workerProcess
					for _, p := range processes {
						if !kills[p.PID] {
							live = append(live, p)
						}
					}
					return live, nil
				}, signal: func(pid int, sig syscall.Signal) error {
					kills[pid] = true // Record only; never signal the real backend.
					return nil
				}, log: func(string, int) {},
			}
			err := r.admit(uuid.NewString())
			if len(kills) != 0 {
				t.Fatalf("reaper signalled its backend/ancestor: %v", kills)
			}
			if !errors.Is(err, ErrCodexWorkerEscapeSuspected) || len(r.active) != 0 || r.pending[id] == nil {
				t.Fatalf("unsafe leftover released admission: err=%v active=%v pending=%v", err, r.active, r.pending)
			}
		})
	}
}

func TestWorkerTreeNeverSignalsBackendOrAncestors(t *testing.T) {
	for _, route := range []string{"tag", "legacy tag", "group", "writer", "retained identity", "ancestry", "refresh", "missing backend census"} {
		t.Run(route, func(t *testing.T) {
			id := "v1/987654/gone/" + uuid.NewString()
			if route == "legacy tag" {
				id = uuid.NewString()
			}
			backend := workerProcess{PID: os.Getpid(), PPID: os.Getppid(), Identity: "backend"}
			parent := workerProcess{PID: os.Getppid(), PPID: 987653, Identity: "parent"}
			ancestor := workerProcess{PID: 987653, PPID: 1, Identity: "ancestor"}
			leftover := workerProcess{PID: 987652, PPID: 1, Identity: "leftover", RunID: id, Tagged: true}
			backendChild := workerProcess{PID: 987651, PPID: backend.PID, Identity: "unrelated backend child"}
			processes := []workerProcess{backend, parent, ancestor, leftover, backendChild}
			known := map[int]string{}
			for i := 0; i < 3; i++ {
				switch route {
				case "group":
					processes[i].PGID = leftover.PID
				case "writer":
					processes[i].Writer = true
				case "retained identity":
					known[processes[i].PID] = processes[i].Identity
				case "ancestry":
					if i == 2 {
						processes[i].RunID, processes[i].Tagged = id, true
					}
				default:
					processes[i].RunID, processes[i].Tagged = id, true
				}
			}
			if route == "missing backend census" {
				processes = processes[1:]
			}
			kills, logs, scans := map[int]bool{}, map[int]bool{}, 0
			tree := &workerProcessTree{runID: id, known: known,
				snapshot: func(string) ([]workerProcess, error) {
					scans++
					if route == "refresh" && scans == 1 {
						return []workerProcess{leftover}, nil
					}
					return processes, nil
				}, signal: func(pid int, _ syscall.Signal) error { kills[pid] = true; return nil },
				discovered: func(pid int) { logs[pid] = true },
			}
			if route == "group" {
				tree.cmd = &exec.Cmd{Process: &os.Process{Pid: leftover.PID}}
			}
			empty, err := tree.sweep()
			if empty || err != nil || !kills[leftover.PID] || len(kills) != 1 {
				t.Fatalf("unsafe sweep: empty=%v err=%v kills=%v", empty, err, kills)
			}
			for _, p := range []workerProcess{backend, parent, ancestor, backendChild} {
				if logs[p.PID] {
					t.Fatalf("adopted backend/ancestor/child %d", p.PID)
				}
			}
		})
	}
}

// An orphaned legacy (UUID-only) tree whose middle process carries no
// readable tag (Darwin hides procargs2 environments of protected binaries
// such as /bin/sh; any child may also scrub its environment) is still wholly
// orphaned: every ancestor chain ends at the tagged root under PID 1. The
// reaper must reap it, not hold admission forever without killing anything.
func TestProbeWorkerReaperLegacyOrphanWithUntaggedIntermediate(t *testing.T) {
	id := uuid.NewString()
	alive := map[int]bool{91: true, 92: true, 93: true}
	all := []workerProcess{
		{PID: 91, PPID: 1, Identity: "codex", RunID: id, Tagged: true},
		{PID: 92, PPID: 91, Identity: "sh-env-hidden"},
		{PID: 93, PPID: 92, Identity: "tool", RunID: id, Tagged: true},
	}
	kills := map[int]bool{}
	r := &workerReaper{active: map[string]bool{}, pending: map[string]*workerProcessTree{},
		snapshot: func(string) ([]workerProcess, error) {
			var out []workerProcess
			for _, p := range all {
				if alive[p.PID] {
					out = append(out, p)
				}
			}
			return out, nil
		},
		signal: func(pid int, sig syscall.Signal) error {
			kills[pid] = true
			alive[pid] = false
			return nil
		},
		log: func(string, int) {},
	}
	err := r.admit(uuid.NewString())
	if err != nil || !kills[91] || !kills[92] || !kills[93] {
		t.Fatalf("orphaned legacy tree not reaped: err=%v kills=%v pending=%d", err, kills, len(r.pending))
	}
}

func TestWorkerReaperLegacyAncestryThroughUntaggedProcesses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rootPPID  int
		middleTag string
		omitRoot  bool
		cycle     bool
		owned     bool
	}{
		{name: "orphan with several hidden intermediates", rootPPID: 1, owned: true},
		{name: "backend owned with hidden intermediates", rootPPID: os.Getpid(), owned: true},
		{name: "untagged foreign backend above root", rootPPID: 95},
		{name: "different run in intermediate", rootPPID: 1, middleTag: uuid.NewString()},
		{name: "missing tagged ancestor", rootPPID: 1, omitRoot: true},
		{name: "cyclic hidden ancestry", rootPPID: 1, cycle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, next := uuid.NewString(), uuid.NewString()
			processes := []workerProcess{
				{PID: 91, PPID: tc.rootPPID, Identity: "root", RunID: id, Tagged: true},
				{PID: 92, PPID: 91, Identity: "hidden-middle", RunID: tc.middleTag, Tagged: tc.middleTag != ""},
				{PID: 93, PPID: 92, Identity: "scrubbed-middle"},
				{PID: 94, PPID: 93, Identity: "leaf", RunID: id, Tagged: true},
				{PID: 95, PPID: 1, Identity: "foreign-backend"},
			}
			if tc.omitRoot {
				processes = processes[1:]
			}
			if tc.cycle {
				processes[1].PPID = 93
			}
			kills, logs := map[int]bool{}, map[int]int{}
			r := &workerReaper{active: map[string]bool{tc.middleTag: true}, pending: map[string]*workerProcessTree{}}
			r.snapshot = func(string) ([]workerProcess, error) {
				var live []workerProcess
				for _, p := range processes {
					if !kills[p.PID] {
						live = append(live, p)
					}
				}
				return live, nil
			}
			r.signal = func(pid int, sig syscall.Signal) error {
				if !tc.owned || pid == 95 || sig != syscall.SIGKILL || r.active[next] {
					t.Fatalf("unsafe signal pid=%d sig=%v admitted=%t", pid, sig, r.active[next])
				}
				kills[pid] = true
				return nil
			}
			r.log = func(run string, pid int) {
				if run != id {
					t.Fatalf("logged wrong run %q", run)
				}
				logs[pid]++
			}
			err := r.admit(next)
			if tc.owned {
				if err != nil || !r.active[next] || len(r.pending) != 0 || len(kills) != 4 {
					t.Fatalf("err=%v active=%v pending=%v kills=%v", err, r.active, r.pending, kills)
				}
				for pid := range kills {
					if logs[pid] != 1 {
						t.Fatalf("pid=%d logs=%d", pid, logs[pid])
					}
				}
			} else if !errors.Is(err, ErrCodexWorkerEscapeSuspected) || r.active[next] || len(kills) != 0 || len(r.pending) != 0 {
				t.Fatalf("err=%v active=%v pending=%v kills=%v", err, r.active, r.pending, kills)
			}
		})
	}
}

func TestWorkerReaperLegacyHiddenSurvivorHoldsAdmissionUntilReaped(t *testing.T) {
	id, next := uuid.NewString(), uuid.NewString()
	processes := []workerProcess{
		{PID: 91, PPID: 1, Identity: "root", RunID: id, Tagged: true},
		{PID: 92, PPID: 91, Identity: "hidden-middle"},
		{PID: 93, PPID: 92, Identity: "leaf", RunID: id, Tagged: true},
	}
	killed, logs := map[int]bool{}, map[int]int{}
	r := &workerReaper{active: map[string]bool{}, pending: map[string]*workerProcessTree{},
		snapshot: func(string) ([]workerProcess, error) {
			var live []workerProcess
			for _, p := range processes {
				if !killed[p.PID] {
					if killed[p.PPID] {
						p.PPID = 1
					}
					live = append(live, p)
				}
			}
			return live, nil
		},
		signal: func(pid int, sig syscall.Signal) error {
			if sig != syscall.SIGKILL {
				t.Fatalf("unexpected signal %v", sig)
			}
			if pid == 92 {
				return syscall.EPERM
			}
			killed[pid] = true
			return nil
		},
		log: func(run string, pid int) {
			if run != id {
				t.Fatalf("logged wrong run %q", run)
			}
			logs[pid]++
		},
	}
	if err := r.admit(next); !errors.Is(err, ErrCodexWorkerEscapeSuspected) || r.active[next] || r.pending[id] == nil {
		t.Fatalf("survivor released admission: err=%v active=%v pending=%v", err, r.active, r.pending)
	}
	if r.pending[id].known[92] != "hidden-middle" || !killed[91] || !killed[93] {
		t.Fatalf("lost survivor ownership or skipped siblings: known=%v killed=%v", r.pending[id].known, killed)
	}
	// The only remaining process has no tag and has been reparented. Its
	// retained kernel identity must keep admission held until it disappears.
	killed[92] = true
	if err := r.admit(next); err != nil || !r.active[next] || len(r.pending) != 0 {
		t.Fatalf("reaped tree retained admission: err=%v active=%v pending=%v", err, r.active, r.pending)
	}
	for _, p := range processes {
		if logs[p.PID] != 1 {
			t.Fatalf("pid=%d logs=%d", p.PID, logs[p.PID])
		}
	}
}
