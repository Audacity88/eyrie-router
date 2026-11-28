package adapter

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"

	"golang.org/x/sys/unix"
)

func TestDarwinProcessInventoryCapability(t *testing.T) {
	owner, err := prepareWorkerCommand(exec.Command("/unused"), "test-inventory-capability")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	processes, err := owner.(*workerProcessTree).snapshot("test-inventory-capability")
	if err != nil {
		t.Skipf("process inventory requires unrestricted sysctl access: %v", err)
	}
	for _, p := range processes {
		if p.PID == os.Getpid() && p.Identity != "" {
			return
		}
	}
	t.Fatal("process inventory did not include the test process")
}

func TestDarwinDetachedWriterFoundWithoutRunTag(t *testing.T) {
	stdout, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	defer output.Close()
	pipe, err := darwinPipeWriter(os.Getpid(), int(output.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if reader, err := darwinPipeWriter(os.Getpid(), int(stdout.Fd())); err != nil || reader != 0 {
		t.Fatalf("read endpoint claimed as writer: error=%v", err)
	}
	for _, stdoutFD := range []bool{true, false} {
		cmd := exec.Command("/bin/sleep", "30")
		cmd.Env = []string{workerRunEnv + "=fixture-detached"}
		if stdoutFD {
			cmd.Stdout = output
		} else {
			// The output can survive in a descriptor other than stdout.
			cmd.ExtraFiles = []*os.File{output}
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		waited := make(chan struct{})
		var waitErr error
		go func() { waitErr = cmd.Wait(); close(waited) }()
		defer func() { _ = cmd.Process.Kill(); <-waited }()
		writer, err := darwinProcessWritesPipe(cmd.Process.Pid, pipe)
		if err != nil || !writer {
			t.Fatalf("detached pipe writer=%v error=%v", writer, err)
		}
		// Protected Darwin binaries can omit environment data in procargs2.
		// Simulate that kernel view and a reparented child in another session.
		p := darwinTestProcess(int32(cmd.Process.Pid), 1)
		p.Eproc.Pgid = p.Proc.P_pid
		got, err := darwinWorkerProcesses([]unix.KinfoProc{p}, 501, "fixture-detached", 0,
			func(int) ([]byte, error) { return darwinTestArgs([]string{"sleep", "30"}, nil), nil },
			func(int) (*unix.KinfoProc, error) { return &p, nil },
			func(pid int) (bool, error) { return darwinProcessWritesPipe(pid, pipe) })
		if err != nil || len(got) != 1 || got[0].Tagged || !got[0].Writer {
			t.Fatalf("detached writer inventory=%+v error=%v", got, err)
		}
		// Exercise cleanup against real kernel process/descriptor metadata.
		// This fixture inventory is deliberately limited to our own child;
		// the full kern.proc.all acceptance gate remains a separate check.
		tree := &workerProcessTree{cmd: reapedWorkerCommand(t), known: map[int]string{}, signal: syscall.Kill,
			snapshot: func(string) ([]workerProcess, error) {
				p, err := unix.SysctlKinfoProc("kern.proc.pid", cmd.Process.Pid)
				if errors.Is(syscall.Kill(cmd.Process.Pid, 0), syscall.ESRCH) {
					return nil, nil
				}
				if err != nil {
					return nil, err
				}
				return darwinWorkerProcesses([]unix.KinfoProc{*p}, uint32(os.Getuid()), "fixture-detached", 0,
					func(int) ([]byte, error) { return darwinTestArgs([]string{"sleep", "30"}, nil), nil },
					func(int) (*unix.KinfoProc, error) { return p, nil },
					func(pid int) (bool, error) { return darwinProcessWritesPipe(pid, pipe) })
			},
		}
		if _, containment := tree.ConfirmExit(); containment != workerContained {
			t.Fatalf("real detached writer cleanup=%s", containment)
		}
		<-waited
		if waitErr == nil {
			t.Fatal("detached writer was not killed")
		}
	}
}

func TestDarwinWorkerCapturesLeaderBeforeWait(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	owner, err := prepareWorkerCommand(cmd, "fixture-leader")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tree := owner.(*workerProcessTree)
	tree.Started()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if tree.uncertain || tree.known[cmd.Process.Pid] == "" {
		t.Fatal("original leader identity not captured before Wait")
	}
}

func TestDarwinUnreadableGroupChildCanBeTerminated(t *testing.T) {
	// This is the cleared-environment, redirected-stdout acceptance case.
	// No tag or surviving output writer can supply ownership after reparenting.
	cmd := exec.Command("/bin/sh", "-c", "env -i /bin/sleep 30 >/dev/null & printf '%s\\n' \"$!\"")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var output strings.Builder
	cmd.Stdout = &output
	owner, err := prepareWorkerCommand(cmd, "fixture-unreadable-group")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tree := owner.(*workerProcessTree)
	tree.Started()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(output.String()))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid fixture child PID: %v", err)
	}
	child, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || child.Eproc.Pgid != int32(cmd.Process.Pid) {
		t.Fatalf("fixture child group mismatch: %v", err)
	}
	identity := darwinProcessIdentity(*child)
	t.Cleanup(func() {
		p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err == nil && p.Proc.P_pid > 0 && darwinProcessIdentity(*p) == identity {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	inspections, kills := 0, 0
	tree.snapshot = func(string) ([]workerProcess, error) {
		p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil {
			if errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
				return nil, nil
			}
			return nil, err
		}
		// Per-fixture kernel census avoids the sandbox's kern.proc.all denial.
		// Protected/transitioning processes may deny argument inspection even
		// though their PGID and birth identity remain available.
		return darwinWorkerProcesses([]unix.KinfoProc{*p}, uint32(os.Getuid()), "fixture-unreadable-group", 0,
			func(int) ([]byte, error) { inspections++; return nil, unix.EPERM },
			func(int) (*unix.KinfoProc, error) { return unix.SysctlKinfoProc("kern.proc.pid", pid) })
	}
	tree.signal = func(target int, sig syscall.Signal) error {
		if target != pid || sig != syscall.SIGKILL {
			t.Fatalf("unexpected signal %d %v", target, sig)
		}
		kills++
		return syscall.Kill(target, sig)
	}
	// Stop must reach the surviving child through its kernel identity even
	// when the leader has exited and argument inspection is incomplete.
	var inventoryErr *workerInventoryError
	if err := tree.Stop(); err != nil && !errors.As(err, &inventoryErr) {
		t.Fatal(err)
	}
	if kills == 0 {
		t.Fatal("Stop did not terminate the surviving group child")
	}
	exit, containment := tree.ConfirmExit()
	if !exit.Success || containment != workerContained || inspections == 0 || kills == 0 {
		t.Fatalf("exit=%+v containment=%s inspections=%d kills=%d", exit, containment, inspections, kills)
	}
}

func darwinTestArgs(args, env []string) []byte {
	data := make([]byte, 4)
	binary.NativeEndian.PutUint32(data, uint32(len(args)))
	data = append(data, []byte("/worker\x00\x00\x00")...)
	for _, values := range [][]string{args, env} {
		for _, value := range values {
			data = append(data, []byte(value)...)
			data = append(data, 0)
		}
	}
	return append(data, 0)
}

func TestDarwinWorkerTagOnlyMatchesEnvironment(t *testing.T) {
	marker := "EYRIE_CODEX_WORKER_RUN_ID=run-1"
	for _, tc := range []struct {
		name      string
		args, env []string
		want      bool
	}{
		{"environment", []string{"worker", ""}, []string{"OTHER=value", marker}, true},
		{"empty_environment_entry", []string{"worker"}, []string{"", marker}, true},
		{"argument", []string{"worker", marker}, []string{"OTHER=value"}, false},
		{"prefix", []string{"worker"}, []string{marker + "-other"}, false},
		{"value", []string{"worker"}, []string{"OTHER=" + marker}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := darwinArgsHaveWorkerTag(darwinTestArgs(tc.args, tc.env), "run-1")
			if err != nil || got != tc.want {
				t.Fatalf("tagged = %v, error = %v; want %v", got, err, tc.want)
			}
		})
	}
	for _, data := range [][]byte{nil, {1, 0, 0, 0}, {255, 255, 255, 255, 0}} {
		if _, err := darwinArgsHaveWorkerTag(data, "run-1"); err == nil {
			t.Fatal("accepted malformed process arguments")
		}
	}
}

func TestDarwinWorkerTagIgnoresStackTrailer(t *testing.T) {
	// kern.procargs2 copies the string area of the user stack, including
	// trailing bytes that are not NUL-terminated environment entries.
	for _, tagged := range []bool{false, true} {
		env := []string{"OTHER=value"}
		if tagged {
			env = append(env, "EYRIE_CODEX_WORKER_RUN_ID=run-1")
		}
		data := append(darwinTestArgs([]string{"worker"}, env), []byte("stack trailer without a NUL")...)
		got, err := darwinArgsHaveWorkerTag(data, "run-1")
		if err != nil || got != tagged {
			t.Fatalf("tagged=%v error=%v; want %v", got, err, tagged)
		}
	}
	data := append(darwinTestArgs([]string{"worker"}, []string{"OTHER=value"}), []byte("EYRIE_CODEX_WORKER_RUN_ID=run-1")...)
	if got, err := darwinArgsHaveWorkerTag(data, "run-1"); err != nil || got {
		t.Fatalf("accepted marker outside environment: tagged=%v error=%v", got, err)
	}
}

func TestDarwinWorkerArgsUsesSizedRequest(t *testing.T) {
	fixture := darwinTestArgs([]string{"worker"}, []string{"EYRIE_CODEX_WORKER_RUN_ID=run-1"})
	calls := 0
	data, err := darwinWorkerArgs(90, 4096, func(mib []int32, data []byte, size *uintptr) error {
		calls++
		if len(mib) != 3 || mib[0] != 1 || mib[1] != 49 || mib[2] != 90 || len(data) != 4096 || *size != 4096 {
			t.Fatal("KERN_PROCARGS2 request did not supply the kernel argument capacity")
		}
		copy(data, fixture)
		*size = uintptr(len(fixture))
		return nil
	})
	if err != nil || calls != 1 || len(data) != len(fixture) {
		t.Fatalf("read length=%d calls=%d error=%v", len(data), calls, err)
	}
	if tagged, err := darwinArgsHaveWorkerTag(data, "run-1"); err != nil || !tagged {
		t.Fatalf("tagged=%v error=%v", tagged, err)
	}
	for _, size := range []uint32{0, (1 << 20) + 1} {
		if _, err := darwinWorkerArgs(90, size, func([]int32, []byte, *uintptr) error {
			t.Fatal("queried unsupported capacity")
			return nil
		}); err == nil {
			t.Fatal("accepted unsupported capacity")
		}
	}
	if _, err := darwinWorkerArgs(90, 4096, func(_ []int32, _ []byte, size *uintptr) error {
		*size = 4097
		return nil
	}); err == nil {
		t.Fatal("accepted oversized kernel result")
	}
}

func darwinTestProcess(pid, ppid int32) unix.KinfoProc {
	var p unix.KinfoProc
	p.Proc.P_pid = pid
	p.Proc.P_stat = 2
	p.Proc.P_starttime.Sec = 100
	p.Proc.P_starttime.Usec = int32(pid)
	p.Eproc.Ppid = ppid
	p.Eproc.Pgid = 80
	p.Eproc.Ucred.Uid = 501
	return p
}

func TestDarwinSnapshotFindsChildReparentedBeforeFirstScan(t *testing.T) {
	child := darwinTestProcess(90, 1)
	got, err := darwinWorkerProcesses([]unix.KinfoProc{child}, 501, "run-1", 100_000_000_000,
		func(int) ([]byte, error) {
			return darwinTestArgs([]string{"worker"}, []string{"EYRIE_CODEX_WORKER_RUN_ID=run-1"}), nil
		},
		func(int) (*unix.KinfoProc, error) { t.Fatal("unexpected process recheck"); return nil, nil })
	if err != nil || len(got) != 1 || !got[0].Tagged || got[0].PPID != 1 || got[0].Identity != "100:90" {
		t.Fatalf("reparented child inventory = %#v, error = %v", got, err)
	}
}

func TestDarwinSnapshotFailsClosedOnUnreadableLiveEnvironment(t *testing.T) {
	p := darwinTestProcess(90, 1)
	reads := 0
	_, err := darwinWorkerProcesses([]unix.KinfoProc{p}, 501, "run-1", 100_000_000_000,
		func(int) ([]byte, error) { reads++; return nil, unix.EPERM },
		func(int) (*unix.KinfoProc, error) { return &p, nil })
	if !errors.Is(err, unix.EPERM) || reads != 1 {
		t.Fatalf("unreadable live environment error = %v, reads = %d", err, reads)
	}
	got, err := darwinWorkerProcesses([]unix.KinfoProc{p}, 501, "run-1", 100_000_000_000,
		func(int) ([]byte, error) { return nil, unix.ESRCH },
		func(int) (*unix.KinfoProc, error) { return nil, nil })
	if err != nil || len(got) != 1 || got[0].Identity != darwinProcessIdentity(p) {
		t.Fatalf("exited process inventory = %#v, error = %v", got, err)
	}
}

func TestDarwinSnapshotRetriesTransientArgsEIO(t *testing.T) {
	p := darwinTestProcess(90, 1)
	zombie, reused := p, p
	zombie.Proc.P_stat = 5
	reused.Proc.P_starttime.Usec++
	for _, tc := range []struct {
		name          string
		failures      int
		current       *unix.KinfoProc
		lookupErr     error
		wantReads     int
		wantProcesses int
		wantErr       error
	}{
		{name: "transient", failures: 1, current: &p, wantReads: 2, wantProcesses: 1},
		{name: "last_attempt", failures: 4, current: &p, wantReads: 5, wantProcesses: 1},
		{name: "persistent", failures: 5, current: &p, wantReads: 5, wantProcesses: 1, wantErr: unix.EIO},
		{name: "exited", failures: 1, wantReads: 1, wantProcesses: 1},
		{name: "zombie", failures: 1, current: &zombie, wantReads: 1, wantProcesses: 1},
		{name: "reused_pid", failures: 1, current: &reused, wantReads: 1, wantProcesses: 1},
		{name: "unreadable_identity", failures: 1, lookupErr: unix.EPERM, wantReads: 1, wantProcesses: 1, wantErr: unix.EIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads, rechecks := 0, 0
			got, err := darwinWorkerProcesses([]unix.KinfoProc{p}, 501, "run-1", 100_000_000_000,
				func(int) ([]byte, error) {
					reads++
					if rechecks < reads-1 {
						t.Fatal("retried argument read without rechecking process identity")
					}
					if reads <= tc.failures {
						return nil, unix.EIO
					}
					return darwinTestArgs([]string{"worker"}, []string{workerRunEnv + "=run-1"}), nil
				},
				func(int) (*unix.KinfoProc, error) {
					rechecks++
					return tc.current, tc.lookupErr
				})
			if !errors.Is(err, tc.wantErr) || reads != tc.wantReads || len(got) != tc.wantProcesses {
				t.Fatalf("inventory=%+v error=%v reads=%d; want processes=%d error=%v reads=%d",
					got, err, reads, tc.wantProcesses, tc.wantErr, tc.wantReads)
			}
			if len(got) > 0 && (got[0].Identity != darwinProcessIdentity(p) || got[0].PPID != int(p.Eproc.Ppid) || got[0].PGID != int(p.Eproc.Pgid) ||
				got[0].Zombie != (tc.current == &zombie) || got[0].Tagged != (reads > tc.failures) ||
				got[0].IdentityDisproved != (tc.name == "exited" || tc.name == "reused_pid")) {
				t.Fatalf("incorrect ownership after argument inspection: %+v", got[0])
			}
		})
	}
}

// Each census gets its own clock; no package globals or real sleeps are needed.
func darwinTestCensusClock() (func() time.Time, func(time.Duration), *time.Duration) {
	now := time.Unix(100, 0)
	var slept time.Duration
	return func() time.Time { return now }, func(delay time.Duration) {
		slept += delay
		now = now.Add(delay)
	}, &slept
}

func TestDarwinCensusExitingWorkerCannotConfirmExit(t *testing.T) {
	for _, zombie := range []bool{false, true} {
		t.Run("zombie="+strconv.FormatBool(zombie), func(t *testing.T) {
			p := darwinTestProcess(987650, 1)
			exiting := p
			exiting.Proc.P_flag |= darwinProcessExitingFlag
			if zombie {
				exiting.Proc.P_stat = 5
			}
			gone, scans, checks := false, 0, 0
			tree := &workerProcessTree{runID: "run-1", known: map[int]string{int(p.Proc.P_pid): darwinProcessIdentity(p)},
				snapshot: func(id string) ([]workerProcess, error) {
					scans++
					// A later listing must omit the exited process. A recheck
					// alone cannot discard the current listing's ancestry.
					var listed []unix.KinfoProc
					if !gone {
						listed = []unix.KinfoProc{p}
					}
					now, sleep, _ := darwinTestCensusClock()
					return darwinWorkerProcessesWithClock(listed, 501, id, 0,
						func(int) ([]byte, error) { return nil, unix.EIO },
						func(int) (*unix.KinfoProc, error) {
							checks++
							return &exiting, nil
						}, now, sleep)
				}, signal: func(pid int, sig syscall.Signal) error {
					if zombie || pid != int(p.Proc.P_pid) || sig != syscall.SIGKILL {
						t.Fatalf("unexpected signal %d %v", pid, sig)
					}
					// Even ESRCH from kill cannot establish disappearance.
					return syscall.ESRCH
				},
			}
			if tree.confirmRemainingUntil(time.Now().Add(100*time.Millisecond)) || tree.ExitConfirmed() || scans < 4 || checks < 4 {
				t.Fatalf("confirmed existing identity: confirmed=%v scans=%d checks=%d", tree.ExitConfirmed(), scans, checks)
			}
			gone = true
			before := scans
			if !tree.confirmRemainingUntil(time.Now().Add(time.Second)) || !tree.ExitConfirmed() || scans-before < 4 {
				t.Fatalf("did not confirm disappearance: confirmed=%v scans=%d", tree.ExitConfirmed(), scans-before)
			}
		})
	}
}

func TestDarwinCensusExitingWorkerRetainsReaperAdmission(t *testing.T) {
	p := darwinTestProcess(987650, 1)
	exiting := p
	exiting.Proc.P_flag |= darwinProcessExitingFlag
	gone, checks := false, 0
	snapshot := func(id string) ([]workerProcess, error) {
		var listed []unix.KinfoProc
		if !gone {
			listed = []unix.KinfoProc{p}
		}
		now, sleep, _ := darwinTestCensusClock()
		return darwinWorkerProcessesWithClock(listed, 501, id, 0,
			func(int) ([]byte, error) { return nil, unix.EIO },
			func(int) (*unix.KinfoProc, error) {
				checks++
				return &exiting, nil
			}, now, sleep)
	}
	// A previously discovered worker may have scrubbed its marker. Reaping
	// still consumes the Darwin census, including leftover discovery's id="".
	tree := &workerProcessTree{runID: "run-1", known: map[int]string{int(p.Proc.P_pid): darwinProcessIdentity(p)},
		snapshot: func(id string) ([]workerProcess, error) {
			processes, err := snapshot("")
			return workerProcessesForRun(processes, id), err
		}, signal: func(pid int, sig syscall.Signal) error {
			if pid != int(p.Proc.P_pid) || sig != syscall.SIGKILL {
				t.Fatalf("unexpected signal %d %v", pid, sig)
			}
			return syscall.ESRCH
		},
	}
	r := &workerReaper{active: map[string]bool{}, pending: map[string]*workerProcessTree{tree.runID: tree}, snapshot: snapshot}
	if err := r.admit("next"); !errors.Is(err, ErrCodexWorkerEscapeSuspected) ||
		r.active["next"] || r.pending[tree.runID] != tree || tree.ExitConfirmed() || checks < 5 {
		t.Fatalf("released existing worker: err=%v active=%v pending=%v confirmed=%v checks=%d",
			err, r.active, r.pending, tree.ExitConfirmed(), checks)
	}
	gone = true
	if err := r.admit("next"); err != nil || !r.active["next"] || len(r.pending) != 0 || !tree.ExitConfirmed() {
		t.Fatalf("did not release disappeared worker: err=%v active=%v pending=%v confirmed=%v", err, r.active, r.pending, tree.ExitConfirmed())
	}
}

func TestDarwinCensusExitingParentRetainsUntaggedChild(t *testing.T) {
	parent := darwinTestProcess(987650, 1)
	parent.Proc.P_flag |= darwinProcessExitingFlag
	child := darwinTestProcess(987651, parent.Proc.P_pid)
	processes := []unix.KinfoProc{parent, child}
	kills := map[int]bool{}
	tree := &workerProcessTree{runID: "run-1", known: map[int]string{},
		snapshot: func(id string) ([]workerProcess, error) {
			now, sleep, _ := darwinTestCensusClock()
			return darwinWorkerProcessesWithClock(processes, 501, id, 0,
				func(pid int) ([]byte, error) {
					var env []string
					if pid == int(parent.Proc.P_pid) {
						env = []string{workerRunEnv + "=run-1"}
					}
					return darwinTestArgs([]string{"worker"}, env), nil
				},
				func(int) (*unix.KinfoProc, error) { t.Fatal("unexpected recheck"); return nil, nil }, now, sleep,
				func(pid int) (bool, error) {
					if pid == int(parent.Proc.P_pid) {
						return false, unix.EPERM
					}
					return false, nil
				})
		}, signal: func(pid int, _ syscall.Signal) error { kills[pid] = true; return nil },
	}
	if empty, err := tree.sweep(); empty || err != nil || !kills[int(child.Proc.P_pid)] ||
		tree.known[int(child.Proc.P_pid)] != darwinProcessIdentity(child) {
		t.Fatalf("lost exiting parent's child: empty=%v err=%v kills=%v known=%v", empty, err, kills, tree.known)
	}
}

func TestDarwinCensusDisappearedParentRetainsUntaggedChild(t *testing.T) {
	for _, consumer := range []string{"tree", "reaper"} {
		for _, errno := range []error{unix.EPERM, unix.EIO} {
			for _, reused := range []bool{false, true} {
				t.Run(consumer+"/"+errno.Error()+"/reused="+strconv.FormatBool(reused), func(t *testing.T) {
					parent := darwinTestProcess(987650, 1)
					child := darwinTestProcess(987651, parent.Proc.P_pid)
					child.Eproc.Pgid = child.Proc.P_pid // No inherited group ownership.
					pid, childPID := int(parent.Proc.P_pid), int(child.Proc.P_pid)
					replacement := parent
					replacement.Proc.P_starttime.Usec++
					replacement.Eproc.Ppid, replacement.Eproc.Pgid = 1, replacement.Proc.P_pid
					scans, reads, checks, signals := 0, 0, 0, 0
					childGone := false
					census := func(id string) ([]workerProcess, error) {
						scans++
						var listed []unix.KinfoProc
						if scans == 1 {
							// Only this listing connects the untagged child to its
							// known parent. Inspection then races with exit or reuse.
							listed = append(listed, parent)
						} else if reused {
							listed = append(listed, replacement)
						}
						if !childGone {
							if scans > 1 {
								child.Eproc.Ppid = 1
							}
							listed = append(listed, child)
						}
						now, sleep, slept := darwinTestCensusClock()
						processes, err := darwinWorkerProcessesWithClock(listed, 501, id, 0,
							func(target int) ([]byte, error) {
								if scans == 1 && target == pid {
									reads++
									return nil, errno
								}
								return darwinTestArgs([]string{"worker"}, nil), nil
							}, func(target int) (*unix.KinfoProc, error) {
								checks++
								if target != pid || scans != 1 {
									t.Fatalf("unexpected identity recheck: pid=%d scan=%d", target, scans)
								}
								if reused {
									return &replacement, nil
								}
								return nil, nil
							}, now, sleep)
						if err != nil || (errno == unix.EPERM && *slept != 0) {
							t.Fatalf("census error=%v slept=%v", err, *slept)
						}
						return processes, err
					}
					logs := 0
					tree := &workerProcessTree{runID: "run-1", known: map[int]string{pid: darwinProcessIdentity(parent)},
						snapshot: census, signal: func(target int, sig syscall.Signal) error {
							if target != childPID || sig != syscall.SIGKILL {
								t.Fatalf("signalled disappeared parent or replacement: %d %v", target, sig)
							}
							signals++
							// A signal result does not prove that the child is gone.
							return syscall.ESRCH
						}, discovered: func(target int) {
							if target != childPID {
								t.Fatalf("acquired replacement identity: %d", target)
							}
							logs++
						},
					}
					var reaper *workerReaper
					if consumer == "reaper" {
						tree.snapshot = func(id string) ([]workerProcess, error) {
							processes, err := census("")
							return workerProcessesForRun(processes, id), err
						}
						reaper = &workerReaper{active: map[string]bool{}, pending: map[string]*workerProcessTree{tree.runID: tree}, snapshot: census}
						if err := reaper.admit("next"); !errors.Is(err, ErrCodexWorkerEscapeSuspected) ||
							reaper.active["next"] || reaper.pending[tree.runID] != tree {
							t.Fatalf("released admission with surviving child: err=%v active=%v pending=%v", err, reaper.active, reaper.pending)
						}
					} else if tree.confirmRemainingUntil(time.Now().Add(100 * time.Millisecond)) {
						t.Fatal("confirmed exit with surviving child")
					}
					if tree.ExitConfirmed() || tree.known[childPID] != darwinProcessIdentity(child) ||
						tree.known[pid] != darwinProcessIdentity(parent) || signals == 0 || logs != 1 || reads != 1 || checks != 1 {
						t.Fatalf("lost ancestry: confirmed=%v known=%v signals=%d logs=%d reads=%d checks=%d",
							tree.ExitConfirmed(), tree.known, signals, logs, reads, checks)
					}
					childGone = true
					before := scans
					if reaper != nil {
						if err := reaper.admit("next"); err != nil || !reaper.active["next"] || len(reaper.pending) != 0 {
							t.Fatalf("held admission after child disappeared: err=%v active=%v pending=%v", err, reaper.active, reaper.pending)
						}
					} else if !tree.confirmRemainingUntil(time.Now().Add(time.Second)) {
						t.Fatal("did not confirm exit after child disappeared")
					}
					if !tree.ExitConfirmed() || scans-before < 4 {
						t.Fatalf("did not confirm two empty sweeps: confirmed=%v scans=%d", tree.ExitConfirmed(), scans-before)
					}
				})
			}
		}
	}
}

func TestDarwinCensusSecondSnapshotDisprovesIdentity(t *testing.T) {
	testDarwinCensusSecondSnapshotDisprovesIdentity(t, false)
}

func TestDarwinCensusDisprovedParentRetainsChild(t *testing.T) {
	testDarwinCensusSecondSnapshotDisprovesIdentity(t, true)
}

func testDarwinCensusSecondSnapshotDisprovesIdentity(t *testing.T, withChild bool) {
	t.Helper()
	for _, consumer := range []string{"tree", "reaper"} {
		for _, errno := range []error{unix.EIO, unix.EPERM} {
			for _, reused := range []bool{false, true} {
				t.Run(consumer+"/"+errno.Error()+"/reused="+strconv.FormatBool(reused), func(t *testing.T) {
					parent := darwinTestProcess(987650, 1)
					child := darwinTestProcess(987651, parent.Proc.P_pid)
					child.Eproc.Pgid = child.Proc.P_pid
					pid, childPID := int(parent.Proc.P_pid), int(child.Proc.P_pid)
					identity := darwinProcessIdentity(parent)
					replacement := parent
					replacement.Proc.P_starttime.Usec++
					replacement.Eproc.Ppid, replacement.Eproc.Pgid = 1, replacement.Proc.P_pid
					scans, reads, checks, signals := 0, 0, 0, 0
					childGone := false
					tree := &workerProcessTree{runID: "run-1", known: map[int]string{pid: identity}}
					tree.snapshot = func(id string) ([]workerProcess, error) {
						scans++
						// The refresh still lists the original parent. Only its
						// inspection recheck proves that identity no longer exists.
						// Keep returning this stale listing to test that ancestry
						// alone cannot keep confirmation pending.
						listed := []unix.KinfoProc{parent}
						if withChild && scans >= 2 && !childGone {
							listed = append(listed, child)
							if scans > 2 {
								listed[1].Eproc.Ppid = 1
							}
						}
						censusID := id
						if consumer == "reaper" {
							censusID = ""
						}
						now, sleep, slept := darwinTestCensusClock()
						processes, err := darwinWorkerProcessesWithClock(listed, 501, censusID, 0,
							func(target int) ([]byte, error) {
								if scans >= 2 && target == pid {
									reads++
									return nil, errno
								}
								return darwinTestArgs([]string{"worker"}, nil), nil
							}, func(target int) (*unix.KinfoProc, error) {
								checks++
								if target != pid || scans < 2 {
									t.Fatalf("unexpected recheck: pid=%d scan=%d", target, scans)
								}
								if reused {
									return &replacement, nil
								}
								return nil, nil
							}, now, sleep)
						wantSleep := time.Duration(0)
						if scans >= 2 && errno == unix.EIO {
							wantSleep = darwinCensusRetryDelay
						}
						if err != nil || *slept != wantSleep {
							t.Fatalf("census error=%v slept=%v; want %v", err, *slept, wantSleep)
						}
						if processes[0].Identity != identity || processes[0].PID != pid ||
							processes[0].PPID != int(parent.Eproc.Ppid) || processes[0].PGID != int(parent.Eproc.Pgid) ||
							processes[0].IdentityDisproved != (scans >= 2) {
							t.Fatalf("lost original ancestry: %+v", processes[0])
						}
						if consumer == "reaper" {
							processes = workerProcessesForRun(processes, id)
						}
						return processes, err
					}
					tree.signal = func(target int, sig syscall.Signal) error {
						if !withChild || target != childPID || sig != syscall.SIGKILL {
							t.Fatalf("signalled disproved identity: pid=%d signal=%v scans=%d", target, sig, scans)
						}
						signals++
						return syscall.ESRCH // A signal result is not proof of exit.
					}
					if empty, err := tree.sweep(); empty || err != nil || scans != 2 || reads != 1 || checks != 1 {
						t.Fatalf("second census: empty=%v err=%v scans=%d reads=%d checks=%d", empty, err, scans, reads, checks)
					}
					if tree.known[pid] != identity || withChild && tree.known[childPID] != darwinProcessIdentity(child) {
						t.Fatalf("lost ownership or acquired replacement: %v", tree.known)
					}
					if withChild {
						if tree.confirmRemainingUntil(time.Now()) || tree.ExitConfirmed() || signals == 0 {
							t.Fatalf("released surviving child: confirmed=%v signals=%d", tree.ExitConfirmed(), signals)
						}
						childGone = true
					}
					before := scans
					if !tree.confirmRemainingUntil(time.Now().Add(time.Second)) || !tree.ExitConfirmed() || scans-before != 4 {
						t.Fatalf("ancestry held confirmation: confirmed=%v scans=%d", tree.ExitConfirmed(), scans-before)
					}
				})
			}
		}
	}
}

func TestDarwinSnapshotRetriesTransientInspectionErrors(t *testing.T) {
	p := darwinTestProcess(90, 1)
	for _, errno := range []error{unix.EIO, unix.EINVAL, unix.ESRCH} {
		for _, source := range []string{"args", "pipe", "both"} {
			for _, persistent := range []bool{false, true} {
				name := errno.Error() + "/" + source + "/persistent=" + strconv.FormatBool(persistent)
				t.Run(name, func(t *testing.T) {
					now, sleep, slept := darwinTestCensusClock()
					reads, pipes, rechecks := 0, 0, 0
					got, err := darwinWorkerProcessesWithClock([]unix.KinfoProc{p}, 501, "run-1", 0,
						func(int) ([]byte, error) {
							reads++
							if rechecks < reads-1 {
								t.Fatal("retried without rechecking identity")
							}
							if source != "pipe" && (persistent || reads == 1) {
								return nil, errno
							}
							return darwinTestArgs([]string{"worker"}, []string{workerRunEnv + "=run-1"}), nil
						},
						func(int) (*unix.KinfoProc, error) { rechecks++; return &p, nil }, now, sleep,
						func(int) (bool, error) {
							pipes++
							if source != "args" && (persistent || pipes == 1) {
								return false, errno
							}
							return true, nil
						})
					wantReads := 2
					var wantErr error
					if persistent {
						wantReads, wantErr = 5, errno
					}
					if !errors.Is(err, wantErr) || len(got) != 1 || reads != wantReads || pipes != wantReads || *slept != time.Duration(wantReads-1)*darwinCensusRetryDelay {
						t.Fatalf("inventory=%+v error=%v reads=%d pipes=%d slept=%v", got, err, reads, pipes, *slept)
					}
					if got[0].Identity != darwinProcessIdentity(p) || got[0].PGID != int(p.Eproc.Pgid) ||
						got[0].Tagged != (!persistent || source == "pipe") || got[0].Writer != (!persistent || source == "args") {
						t.Fatalf("incorrect ownership: %+v", got[0])
					}
				})
			}
		}
	}
}

func TestDarwinSnapshotRetainsExitingDuringInspection(t *testing.T) {
	p := darwinTestProcess(90, 81)
	exiting, zombie, reused := p, p, p
	exiting.Proc.P_flag |= darwinProcessExitingFlag
	zombie.Proc.P_stat = 5
	reused.Proc.P_starttime.Usec++
	// Rechecks may report new ancestry. Keep the listing's ancestry so a
	// concurrent reparent cannot hide an untagged descendant from discovery.
	exiting.Eproc.Ppid, exiting.Eproc.Pgid = 1, 99
	zombie.Eproc.Ppid, zombie.Eproc.Pgid = 1, 99
	for _, runID := range []string{"run-1", ""} {
		for _, tc := range []struct {
			name       string
			listed     unix.KinfoProc
			current    *unix.KinfoProc
			finalOnly  bool
			permission bool
			wantChecks int
			wantReads  int
			wantKeep   bool
			wantZombie bool
		}{
			{name: "listed_exiting", listed: exiting, wantReads: 1, wantKeep: true},
			{name: "listed_zombie", listed: zombie, wantKeep: true, wantZombie: true},
			{name: "exiting", listed: p, current: &exiting, wantChecks: 1, wantReads: 1, wantKeep: true},
			{name: "gone", listed: p, wantChecks: 1, wantReads: 1, wantKeep: true},
			{name: "zombie", listed: p, current: &zombie, wantChecks: 1, wantReads: 1, wantKeep: true, wantZombie: true},
			{name: "reused", listed: p, current: &reused, wantChecks: 1, wantReads: 1, wantKeep: true},
			{name: "final_exiting", listed: p, current: &exiting, finalOnly: true, wantChecks: 5, wantReads: 5, wantKeep: true},
			{name: "final_zombie", listed: p, current: &zombie, finalOnly: true, wantChecks: 5, wantReads: 5, wantKeep: true, wantZombie: true},
			{name: "final_gone", listed: p, finalOnly: true, wantChecks: 5, wantReads: 5, wantKeep: true},
			{name: "final_reused", listed: p, current: &reused, finalOnly: true, wantChecks: 5, wantReads: 5, wantKeep: true},
			{name: "permission_exiting", listed: p, current: &exiting, permission: true, wantChecks: 1, wantReads: 1, wantKeep: true},
			{name: "permission_zombie", listed: p, current: &zombie, permission: true, wantChecks: 1, wantReads: 1, wantKeep: true, wantZombie: true},
			{name: "permission_gone", listed: p, permission: true, wantChecks: 1, wantReads: 1, wantKeep: true},
			{name: "permission_reused", listed: p, current: &reused, permission: true, wantChecks: 1, wantReads: 1, wantKeep: true},
		} {
			t.Run(runID+"/"+tc.name, func(t *testing.T) {
				now, sleep, slept := darwinTestCensusClock()
				reads, checks := 0, 0
				got, err := darwinWorkerProcessesWithClock([]unix.KinfoProc{tc.listed}, 501, runID, 0,
					func(int) ([]byte, error) {
						reads++
						if reads == 1 {
							return darwinTestArgs([]string{"worker"}, []string{workerRunEnv + "=run-1"}), nil
						}
						return nil, unix.EINVAL
					},
					func(int) (*unix.KinfoProc, error) {
						checks++
						if tc.finalOnly && checks < tc.wantChecks {
							return &p, nil
						}
						return tc.current, nil
					}, now, sleep,
					func(int) (bool, error) {
						if tc.permission {
							return true, unix.EPERM
						}
						return reads == 1, unix.EINVAL
					})
				wantCount := 0
				if tc.wantKeep {
					wantCount = 1
				}
				if err != nil || len(got) != wantCount || checks != tc.wantChecks || reads != tc.wantReads {
					t.Fatalf("inventory=%+v error=%v reads=%d checks=%d", got, err, reads, checks)
				}
				if tc.wantKeep {
					want := workerProcess{PID: int(p.Proc.P_pid), PPID: int(tc.listed.Eproc.Ppid), PGID: int(tc.listed.Eproc.Pgid),
						Identity: darwinProcessIdentity(p), Zombie: tc.wantZombie,
						IdentityDisproved: checks > 0 && (tc.current == nil || tc.current == &reused)}
					if reads > 0 {
						want.Tagged, want.Writer, want.RunID = true, true, "run-1"
					}
					if got[0] != want {
						t.Fatalf("lost census identity or positive ownership: got=%+v want=%+v", got[0], want)
					}
				}
				if (tc.name == "listed_exiting" || tc.permission) && *slept != 0 {
					t.Fatalf("retried exiting or permission-denied process: slept=%v", *slept)
				}
			})
		}
	}
}

func TestDarwinSnapshotDoesNotRetryPermissionErrors(t *testing.T) {
	p := darwinTestProcess(90, 1)
	for _, argsErr := range []error{unix.EPERM, errors.Join(unix.EPERM, unix.EIO), unix.EIO} {
		for _, pipeErr := range []error{unix.EPERM, unix.ESRCH} {
			if !errors.Is(argsErr, unix.EPERM) && pipeErr != unix.EPERM {
				continue
			}
			t.Run(argsErr.Error()+"/"+pipeErr.Error(), func(t *testing.T) {
				now, sleep, slept := darwinTestCensusClock()
				reads, pipes := 0, 0
				got, err := darwinWorkerProcessesWithClock([]unix.KinfoProc{p}, 501, "run-1", 0,
					func(int) ([]byte, error) { reads++; return nil, argsErr },
					func(int) (*unix.KinfoProc, error) { return &p, nil }, now, sleep,
					func(int) (bool, error) { pipes++; return false, pipeErr })
				if !errors.Is(err, unix.EPERM) || len(got) != 1 || reads != 1 || pipes != 1 || *slept != 0 {
					t.Fatalf("inventory=%+v error=%v reads=%d pipes=%d slept=%v", got, err, reads, pipes, *slept)
				}
			})
		}
	}
}

func TestDarwinSnapshotRetainsOwnershipAcrossRetries(t *testing.T) {
	p := darwinTestProcess(90, 1)
	now, sleep, slept := darwinTestCensusClock()
	reads := 0
	got, err := darwinWorkerProcessesWithClock([]unix.KinfoProc{p}, 501, "run-1", 0,
		func(int) ([]byte, error) {
			reads++
			if reads == 1 {
				return darwinTestArgs([]string{"worker"}, []string{workerRunEnv + "=run-1"}), nil
			}
			return nil, unix.EPERM
		},
		func(int) (*unix.KinfoProc, error) { return &p, nil }, now, sleep,
		func(int) (bool, error) {
			if reads == 1 {
				return true, unix.ESRCH
			}
			return false, nil
		})
	if !errors.Is(err, unix.EPERM) || len(got) != 1 || reads != 2 || *slept != darwinCensusRetryDelay {
		t.Fatalf("inventory=%+v error=%v reads=%d slept=%v", got, err, reads, *slept)
	}
	if !got[0].Tagged || got[0].RunID != "run-1" || !got[0].Writer || got[0].Identity != darwinProcessIdentity(p) || got[0].PGID != int(p.Eproc.Pgid) {
		t.Fatalf("retry lost positive ownership: %+v", got[0])
	}
}

func TestDarwinSnapshotBoundsCensusRetryBudget(t *testing.T) {
	processes := make([]unix.KinfoProc, 50)
	for i := range processes {
		processes[i] = darwinTestProcess(int32(90+i), 1)
	}
	now, sleep, slept := darwinTestCensusClock()
	reads := make(map[int]int)
	checks := make(map[int]int)
	got, err := darwinWorkerProcessesWithClock(processes, 501, "run-1", 0,
		func(pid int) ([]byte, error) { reads[pid]++; return nil, unix.EIO },
		func(pid int) (*unix.KinfoProc, error) { checks[pid]++; return &processes[pid-90], nil }, now, sleep)
	if !errors.Is(err, unix.EIO) || len(got) != len(processes) || *slept != darwinCensusRetryBudget {
		t.Fatalf("processes=%d error=%v slept=%v", len(got), err, *slept)
	}
	totalRetries := 0
	for _, p := range got {
		if p.Identity != darwinProcessIdentity(processes[p.PID-90]) || p.Tagged || p.Writer || checks[p.PID] != reads[p.PID] {
			t.Fatalf("lost fail-closed identity/recheck: %+v reads=%d checks=%d", p, reads[p.PID], checks[p.PID])
		}
		totalRetries += reads[p.PID] - 1
	}
	if totalRetries != int(darwinCensusRetryBudget/darwinCensusRetryDelay) || reads[139] != 1 {
		t.Fatalf("retry budget not shared: retries=%d last PID reads=%d", totalRetries, reads[139])
	}
}

func TestDarwinSnapshotBudgetDeadlineStillRechecksIdentity(t *testing.T) {
	p := darwinTestProcess(90, 1)
	exiting := p
	exiting.Proc.P_flag |= darwinProcessExitingFlag
	for _, isExiting := range []bool{false, true} {
		t.Run(strconv.FormatBool(isExiting), func(t *testing.T) {
			now, advance, slept := darwinTestCensusClock()
			reads, checks := 0, 0
			got, err := darwinWorkerProcessesWithClock([]unix.KinfoProc{p}, 501, "run-1", 0,
				func(int) ([]byte, error) {
					reads++
					// Inspection itself used up the wall-clock budget.
					advance(darwinCensusRetryBudget)
					return nil, unix.EINVAL
				},
				func(int) (*unix.KinfoProc, error) {
					checks++
					if isExiting {
						return &exiting, nil
					}
					return &p, nil
				}, now, func(time.Duration) { t.Fatal("slept after census deadline") })
			if reads != 1 || checks != 1 || *slept != darwinCensusRetryBudget {
				t.Fatalf("reads=%d checks=%d elapsed=%v", reads, checks, *slept)
			}
			if isExiting {
				if err != nil || len(got) != 1 || got[0].Identity != darwinProcessIdentity(p) ||
					got[0].PPID != int(p.Eproc.Ppid) || got[0].PGID != int(p.Eproc.Pgid) {
					t.Fatalf("exiting inventory=%+v error=%v", got, err)
				}
			} else if !errors.Is(err, unix.EINVAL) || len(got) != 1 {
				t.Fatalf("live inventory=%+v error=%v", got, err)
			}
		})
	}
}

func TestDarwinSnapshotRetainsOwnershipWhenInspectionFails(t *testing.T) {
	processes := []unix.KinfoProc{darwinTestProcess(90, 1), darwinTestProcess(91, 1), darwinTestProcess(92, 1)}
	got, err := darwinWorkerProcesses(processes, 501, "run-1", 0,
		func(pid int) ([]byte, error) {
			if pid != 91 {
				return nil, unix.EPERM
			}
			return darwinTestArgs([]string{"worker"}, []string{workerRunEnv + "=run-1"}), nil
		},
		func(pid int) (*unix.KinfoProc, error) { return &processes[pid-90], nil },
		func(pid int) (bool, error) {
			if pid == 91 {
				return false, unix.EPERM
			}
			return pid == 92, nil
		})
	if !errors.Is(err, unix.EPERM) || len(got) != 3 || got[0].PGID != 80 || got[0].Identity != "100:90" || !got[1].Tagged || !got[2].Writer {
		t.Fatalf("incomplete census lost positive ownership: processes=%+v error=%v", got, err)
	}
}

func TestDarwinSnapshotKeepsOtherUserAncestryWithoutReadingEnvironment(t *testing.T) {
	p := darwinTestProcess(90, 1)
	p.Eproc.Ucred.Uid = 502
	got, err := darwinWorkerProcesses([]unix.KinfoProc{p}, 501, "run-1", 100_000_000_000,
		func(int) ([]byte, error) { t.Fatal("read another user's environment"); return nil, nil },
		func(int) (*unix.KinfoProc, error) { t.Fatal("unexpected process recheck"); return nil, nil })
	if err != nil || len(got) != 1 || got[0].Tagged {
		t.Fatalf("other-user ancestry = %#v, error = %v", got, err)
	}
}

func TestDarwinSnapshotSkipsOlderUnreadableEnvironment(t *testing.T) {
	p := darwinTestProcess(90, 1)
	got, err := darwinWorkerProcesses([]unix.KinfoProc{p}, 501, "run-1", 101_000_000_000,
		func(int) ([]byte, error) {
			t.Fatal("read environment of process predating admission")
			return nil, unix.EPERM
		},
		func(int) (*unix.KinfoProc, error) { t.Fatal("unexpected process recheck"); return nil, nil })
	if err != nil || len(got) != 1 || got[0].Tagged || got[0].PPID != 1 {
		t.Fatalf("older process ancestry = %#v, error = %v", got, err)
	}
}

func requireWorkerContainment(t *testing.T) {
	t.Helper()
	owner, err := prepareWorkerCommand(exec.Command("/unused"), "containment-test-capability")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if _, err := owner.(*workerProcessTree).snapshot("containment-test-capability"); err != nil {
		t.Skipf("macOS process containment unavailable in this environment: %v", err)
	}
}

func TestDarwinReaperRemovesPlantedPriorAttempt(t *testing.T) {
	id := workerRunID()
	// Only this fixture's private reaper should collect the planted leftover.
	protectFixtureWorkerRun(t, id)
	cmd := exec.Command("/bin/sleep", "30")
	cmd.Env = []string{workerRunEnv + "=" + id}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	logs := 0
	r := &workerReaper{active: map[string]bool{}, pending: map[string]*workerProcessTree{}, signal: syscall.Kill,
		snapshot: func(string) ([]workerProcess, error) {
			p, err := unix.SysctlKinfoProc("kern.proc.pid", cmd.Process.Pid)
			if errors.Is(syscall.Kill(cmd.Process.Pid, 0), syscall.ESRCH) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			// The only possible marker owner in this fixture is our planted
			// process. Inspect its real identity; avoid the global sandbox gate.
			return []workerProcess{{PID: cmd.Process.Pid, Identity: darwinProcessIdentity(*p), RunID: id, Tagged: true, Zombie: p.Proc.P_stat == 5}}, nil
		}, log: func(run string, pid int) {
			if run != id || pid != cmd.Process.Pid {
				t.Fatal("wrong leftover logged")
			}
			logs++
		},
	}
	if err := r.admit(workerRunID()); err != nil {
		t.Fatal(err)
	}
	if err := <-waited; err == nil {
		t.Fatal("planted leftover not killed")
	}
	if logs != 1 || !errors.Is(syscall.Kill(cmd.Process.Pid, 0), syscall.ESRCH) {
		t.Fatalf("logs=%d leftover still exists", logs)
	}
}

// This shell uses printf only, so its root is the entire process tree. Exercise
// production ownership and decoding with a per-fixture kernel census; the full
// host-census CLI acceptance tests remain a separate unrestricted check.
func TestDarwinClaudeRejectionsConfirmRealRootExit(t *testing.T) {
	const model = "claude-sonnet-4-20250514"
	const init = `{"type":"system","subtype":"init","session_id":"fixture-session","model":"claude-sonnet-4-20250514","tools":[],"mcp_servers":[]}`
	for _, tc := range []struct{ name, event string }{
		{"failure", `{"type":"result","subtype":"error_during_execution","session_id":"fixture-session","is_error":true}`},
		{"model mismatch", `{"type":"assistant","session_id":"fixture-session","message":{"model":"claude-opus-4-20250514"}}`},
		{"fallback", `{"type":"result","subtype":"success","session_id":"fixture-session","modelUsage":{"claude-opus-4-20250514":{}}}`},
		{"tool evidence", `{"type":"assistant","session_id":"fixture-session","message":{"content":[{"type":"server_tool_use"}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 20; i++ {
				h := &claudeExecHandle{codexExecHandle: codexExecHandle{done: make(chan struct{}), events: make(chan harness.Event, 8), requestedModel: model}}
				cmd := exec.Command("/bin/sh", "-c", `printf '%s\n' "$@"`, "fixture", init, tc.event)
				cmd.Env = []string{"PATH=/usr/bin:/bin"}
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				run, err := startOwnedWorkerCommandUsing(cmd, "", h.readStream, func(cmd *exec.Cmd, id string) (workerOwner, error) {
					owner, err := prepareWorkerCommand(cmd, id)
					if err != nil {
						return nil, err
					}
					pipe, err := darwinPipeWriter(os.Getpid(), int(cmd.Stdout.(*os.File).Fd()))
					if err != nil {
						return nil, err
					}
					argmax, err := unix.SysctlUint32("kern.argmax")
					if err != nil {
						return nil, err
					}
					tree := owner.(*workerProcessTree)
					tree.snapshot = func(id string) ([]workerProcess, error) {
						p, err := unix.SysctlKinfoProc("kern.proc.pid", cmd.Process.Pid)
						if err != nil {
							if errors.Is(unix.Kill(cmd.Process.Pid, 0), unix.ESRCH) {
								return nil, nil
							}
							return nil, err
						}
						return darwinWorkerProcesses([]unix.KinfoProc{*p}, uint32(os.Getuid()), id, 0,
							func(pid int) ([]byte, error) { return darwinWorkerArgs(pid, argmax, darwinReadSysctl) },
							func(pid int) (*unix.KinfoProc, error) { return unix.SysctlKinfoProc("kern.proc.pid", pid) },
							func(pid int) (bool, error) { return darwinProcessWritesPipe(pid, pipe) })
					}
					return owner, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				h.run = run
				go h.finish()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				result, err := h.Wait(ctx)
				cancel()
				if err != nil || result.State != harness.StateFailed || result.Containment != workerContained {
					_ = cmd.Process.Kill()
					t.Fatalf("round %d: result=%+v error=%v", i, result, err)
				}
			}
		})
	}
}
