package adapter

import (
	"bufio"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Stands in for a nested `eyrie` started by a live outer backend's Codex
// worker: cli.Execute clears the marker, then an ordinary route starts a
// detached child (e.g. manager.runDetached: Setpgid) and the nested CLI exits.
func TestProbeCE61HelperNestedEyrie(t *testing.T) {
	if os.Getenv("PROBE_CE61_HELPER") != "1" {
		t.Skip("helper")
	}
	if err := ClearInheritedWorkerRunMarker(); err != nil {
		t.Fatal(err)
	}
	// Not /bin/sleep: Darwin hides platform binaries' environments.
	c := exec.Command(os.Args[0], "-test.run=^TestProbeCE61HelperSleep$")
	c.Env = append(os.Environ(), "PROBE_CE61_SLEEP=1")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	os.Stdout.WriteString("CHILD_PID=" + strconv.Itoa(c.Process.Pid) + "\n")
	c.Process.Release()
}

func TestProbeCE61HelperSleep(t *testing.T) {
	if os.Getenv("PROBE_CE61_SLEEP") != "1" {
		t.Skip("helper")
	}
	time.Sleep(30 * time.Second)
}

// The outer backend is alive and owns the run. Its tag is the only evidence
// that finds a reparented descendant whose group differs from the worker's.
// Clearing the inherited marker in every nested Eyrie strips that tag, so a
// detached grandchild escapes the LIVE owner's containment sweep.
func TestProbeCE61NestedEyrieDetachedChildEscapesLiveOuterOwner(t *testing.T) {
	outer := workerRunID()
	if !strings.HasPrefix(outer, "v1/") {
		t.Skip("kernel identity unavailable")
	}
	protectFixtureWorkerRun(t, outer)
	cmd := exec.Command(os.Args[0], "-test.run=^TestProbeCE61HelperNestedEyrie$", "-test.v")
	cmd.Env = append(os.Environ(), "PROBE_CE61_HELPER=1", workerRunEnv+"="+outer)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	child := 0
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "CHILD_PID="); ok {
			child, _ = strconv.Atoi(v)
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if child == 0 {
		t.Fatal("helper never reported child pid")
	}
	t.Cleanup(func() { syscall.Kill(child, syscall.SIGKILL) })
	time.Sleep(100 * time.Millisecond)
	snap, err := workerProcessSnapshot(outer)
	if err != nil {
		t.Skipf("host process discovery unavailable: %v", err)
	}
	seen := false
	for _, p := range snap {
		if p.PID == child {
			seen = true
			t.Logf("child pid=%d ppid=%d runID=%q tagged=%v", p.PID, p.PPID, p.RunID, p.Tagged)
		}
	}
	if !seen {
		t.Fatalf("detached child %d not in census", child)
	}
	kills := map[int]bool{}
	tree := &workerProcessTree{runID: outer, known: map[int]string{},
		snapshot: workerProcessSnapshot,
		signal:   func(pid int, _ syscall.Signal) error { kills[pid] = true; return nil },
	}
	tree.sweep()
	if !kills[child] {
		t.Fatalf("live outer owner's sweep cannot find nested Eyrie's detached child %d (marker stripped at nested startup)", child)
	}
	// After proving discovery, exercise actual exit confirmation as well.
	tree.signal = syscall.Kill
	if !tree.confirmRemaining() {
		t.Fatal("outer owner could not confirm detached child's exit")
	}
}
