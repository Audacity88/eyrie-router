package adapter

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/google/uuid"
)

func TestProbeS203FOverflowOwnerPidBlocksStartup(t *testing.T) {
	t.Setenv(workerRunEnv, "v1/4294967297/owner/"+uuid.NewString())
	if err := ClearInheritedWorkerRunMarker(); err != nil {
		t.Fatalf("invalid owner pid blocked startup: %v", err)
	}
	if _, present := os.LookupEnv(workerRunEnv); present {
		t.Fatal("invalid owner marker retained")
	}
}

func TestWorkerMarkerOwnerPIDRange(t *testing.T) {
	for _, tc := range []struct {
		pid   string
		valid bool
	}{
		{pid: "1", valid: true},
		{pid: "+1", valid: true},
		{pid: "99999999", valid: true},
		{pid: "2147483647", valid: true},
		{pid: "2147483648"},
		{pid: "4294967297"},
		{pid: "9223372036854775807"},
		{pid: "9223372036854775808"},
		{pid: "0"},
		{pid: "-1"},
	} {
		t.Run(tc.pid, func(t *testing.T) {
			id := "v1/" + tc.pid + "/owner/" + uuid.NewString()
			owner, identity, ok := workerMarkerOwner(id)
			if ok != tc.valid {
				t.Fatalf("owner pid %q valid=%v want %v", tc.pid, ok, tc.valid)
			}
			if tc.valid {
				want, _ := strconv.Atoi(tc.pid)
				if owner != want || identity != "owner" {
					t.Fatalf("owner=%d identity=%q", owner, identity)
				}
				return
			}
			t.Setenv(workerRunEnv, id)
			err := clearInheritedWorkerRunMarker(func(int) (workerProcess, error) {
				t.Fatal("invalid owner pid reached process inspection")
				return workerProcess{}, syscall.EIO
			}, func(string) ([]workerProcess, error) {
				t.Fatal("invalid marker reached legacy census")
				return nil, nil
			})
			if _, present := os.LookupEnv(workerRunEnv); err != nil || present {
				t.Fatalf("invalid marker retained: present=%v err=%v", present, err)
			}
		})
	}
}

// A nested Eyrie must preserve its live outer owner's marker in both child
// environment sources. Once detached and reparented, only that tag identifies
// the child to the outer tree's sweep.
func TestClearInheritedWorkerRunMarkerPreservesLiveOwner(t *testing.T) {
	id := workerRunID()
	if !strings.HasPrefix(id, "v1/") {
		t.Skip("kernel identity unavailable")
	}
	for _, route := range []string{"os.Environ", "EnrichedEnv"} {
		t.Run(route, func(t *testing.T) {
			t.Setenv(workerRunEnv, id)
			if err := ClearInheritedWorkerRunMarker(); err != nil {
				t.Fatal(err)
			}
			env := os.Environ()
			if route == "EnrichedEnv" {
				env = config.EnrichedEnv()
			}
			childTag := ""
			for _, value := range env {
				if strings.HasPrefix(value, workerRunEnv+"=") {
					childTag = strings.TrimPrefix(value, workerRunEnv+"=")
				}
			}
			if childTag != id {
				t.Fatalf("nested Eyrie stripped live owner marker: got %q want %q", childTag, id)
			}
			kills := map[int]bool{}
			tree := &workerProcessTree{runID: id, known: map[int]string{},
				snapshot: func(string) ([]workerProcess, error) {
					return []workerProcess{{PID: 987651, PPID: 1, PGID: 987651,
						Identity: "detached child", RunID: childTag, Tagged: childTag == id}}, nil
				}, signal: func(pid int, _ syscall.Signal) error { kills[pid] = true; return nil },
			}
			if _, err := tree.sweep(); err != nil || !kills[987651] {
				t.Fatalf("outer sweep lost detached child: err=%v kills=%v", err, kills)
			}
		})
	}
}

func TestClearInheritedWorkerRunMarkerOwnerEligibility(t *testing.T) {
	id := "v1/987654/owner/" + uuid.NewString()
	for _, tc := range []struct {
		name       string
		process    workerProcess
		err        error
		keep, fail bool
	}{
		{name: "live owner", process: workerProcess{PID: 987654, Identity: "owner"}, keep: true},
		{name: "reused pid", process: workerProcess{PID: 987654, Identity: "new owner"}},
		{name: "zombie owner", process: workerProcess{PID: 987654, Identity: "owner", Zombie: true}},
		{name: "owner gone", err: syscall.ESRCH},
		{name: "owner file gone", err: os.ErrNotExist},
		{name: "inspection denied", err: syscall.EPERM, keep: true, fail: true},
		{name: "inspection io error", err: syscall.EIO, keep: true, fail: true},
		{name: "unknown identity", process: workerProcess{PID: 987654}, keep: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(workerRunEnv, id)
			err := clearInheritedWorkerRunMarker(func(pid int) (workerProcess, error) {
				if pid != 987654 {
					t.Fatalf("wrong owner pid %d", pid)
				}
				return tc.process, tc.err
			}, func(string) ([]workerProcess, error) { t.Fatal("versioned marker used host census"); return nil, nil })
			_, present := os.LookupEnv(workerRunEnv)
			if present != tc.keep || (err != nil) != tc.fail {
				t.Fatalf("present=%v err=%v want keep=%v fail=%v", present, err, tc.keep, tc.fail)
			}
			if tc.keep && os.Getenv(workerRunEnv) != id {
				t.Fatal("owner marker changed")
			}
		})
	}
}

func TestClearInheritedWorkerRunMarkerLegacyAncestry(t *testing.T) {
	id := uuid.NewString()
	for _, tc := range []struct {
		name       string
		parent     int
		err        error
		keep, fail bool
	}{
		{name: "live foreign ancestry", parent: 987652, keep: true},
		{name: "orphaned ancestry", parent: 1},
		{name: "census denied", err: syscall.EPERM, keep: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(workerRunEnv, id)
			err := clearInheritedWorkerRunMarker(func(int) (workerProcess, error) {
				t.Fatal("legacy marker has no owner pid")
				return workerProcess{}, nil
			},
				func(string) ([]workerProcess, error) {
					return []workerProcess{{PID: 987651, PPID: tc.parent, Identity: "worker", RunID: id},
						{PID: 987652, PPID: 1, Identity: "foreign backend"}}, tc.err
				})
			_, present := os.LookupEnv(workerRunEnv)
			if present != tc.keep || (err != nil) != tc.fail {
				t.Fatalf("present=%v err=%v want keep=%v fail=%v", present, err, tc.keep, tc.fail)
			}
		})
	}
}
