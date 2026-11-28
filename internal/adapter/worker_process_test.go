package adapter

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

func reapedWorkerCommand(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func TestWorkerSignalable(t *testing.T) {
	valid := workerProcess{PID: 987650, Identity: "original"}
	for _, tc := range []struct {
		name          string
		before, after workerProcess
		want          bool
	}{
		{name: "same identity", before: valid, after: valid, want: true},
		{name: "different PID", before: valid, after: workerProcess{PID: valid.PID + 1, Identity: valid.Identity}},
		{name: "different identity", before: valid, after: workerProcess{PID: valid.PID, Identity: "replacement"}},
		{name: "empty before identity", before: workerProcess{PID: valid.PID}, after: valid},
		{name: "empty after identity", before: valid, after: workerProcess{PID: valid.PID}},
		{name: "both identities empty", before: workerProcess{PID: valid.PID}, after: workerProcess{PID: valid.PID}},
		{name: "disproved before", before: workerProcess{PID: valid.PID, Identity: valid.Identity, IdentityDisproved: true}, after: valid},
		{name: "disproved after", before: valid, after: workerProcess{PID: valid.PID, Identity: valid.Identity, IdentityDisproved: true}},
		{name: "zombie before", before: workerProcess{PID: valid.PID, Identity: valid.Identity, Zombie: true}, after: valid},
		{name: "zombie after", before: valid, after: workerProcess{PID: valid.PID, Identity: valid.Identity, Zombie: true}},
		{name: "zero PID", before: workerProcess{Identity: valid.Identity}, after: workerProcess{Identity: valid.Identity}},
		{name: "negative PID", before: workerProcess{PID: -1, Identity: valid.Identity}, after: workerProcess{PID: -1, Identity: valid.Identity}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workerSignalable(tc.before, tc.after); got != tc.want {
				t.Fatalf("workerSignalable(%+v, %+v)=%v; want %v", tc.before, tc.after, got, tc.want)
			}
		})
	}
}

func TestWorkerTreeReparentedBeforeFirstScan(t *testing.T) {
	for _, writer := range []bool{false, true} {
		child := workerProcess{PID: 987654, PPID: 1, PGID: 987654, Identity: "child-identity", Tagged: !writer, Writer: writer}
		kills := 0
		tree := &workerProcessTree{cmd: reapedWorkerCommand(t), runID: "test", known: map[int]string{},
			snapshot: func(string) ([]workerProcess, error) { return []workerProcess{child}, nil },
			signal: func(pid int, sig syscall.Signal) error {
				if pid != child.PID || sig != syscall.SIGKILL {
					t.Fatalf("unexpected signal %d %v", pid, sig)
				}
				kills++
				child = workerProcess{}
				return nil
			},
		}
		exit, containment := tree.ConfirmExit()
		if !exit.Success || containment != workerContained || kills != 1 {
			t.Fatalf("exit=%+v containment=%s kills=%d", exit, containment, kills)
		}
	}
}

func TestWorkerTreeReparentedSameGroupWithoutTag(t *testing.T) {
	cmd := reapedWorkerCommand(t)
	child := workerProcess{PID: 987654, PPID: 1, PGID: cmd.Process.Pid, Identity: "scrubbed-child"}
	kills := 0
	tree := &workerProcessTree{cmd: cmd, known: map[int]string{},
		snapshot: func(string) ([]workerProcess, error) { return []workerProcess{child}, nil },
		signal: func(pid int, sig syscall.Signal) error {
			if pid != child.PID || sig != syscall.SIGKILL {
				t.Fatalf("unexpected signal %d %v", pid, sig)
			}
			kills++
			child = workerProcess{}
			return nil
		},
	}
	exit, containment := tree.ConfirmExit()
	if !exit.Success || containment != workerContained || kills != 1 {
		t.Fatalf("exit=%+v containment=%s kills=%d", exit, containment, kills)
	}
}

func TestWorkerTreeCancellationWithLeaderSnapshotBeforeReaping(t *testing.T) {
	cmd := reapedWorkerCommand(t)
	leader := workerProcess{PID: cmd.Process.Pid, PGID: cmd.Process.Pid, Identity: "original-leader", Zombie: true}
	child := workerProcess{PID: 987654, PPID: 1, PGID: cmd.Process.Pid, Identity: "scrubbed-child"}
	scans, kills := 0, 0
	tree := &workerProcessTree{cmd: cmd, known: map[int]string{leader.PID: leader.Identity},
		snapshot: func(string) ([]workerProcess, error) {
			scans++
			if scans == 1 {
				// Census precedes Go marking its Process handle done. The
				// stale leader is still original, not evidence of PID reuse.
				return []workerProcess{leader, child}, nil
			}
			return []workerProcess{child}, nil
		},
		signal: func(pid int, sig syscall.Signal) error {
			if pid != child.PID || sig != syscall.SIGKILL {
				t.Fatalf("unexpected signal %d %v", pid, sig)
			}
			kills++
			child = workerProcess{}
			return nil
		},
	}
	if err := tree.Stop(); err != nil {
		t.Fatal(err)
	}
	_, containment := tree.ConfirmExit()
	if tree.groupRetired || kills != 1 || containment != workerContained {
		t.Fatalf("retired=%v kills=%d containment=%s", tree.groupRetired, kills, containment)
	}
}

func TestWorkerTreeDoesNotOwnReusedGroupLeader(t *testing.T) {
	cmd := reapedWorkerCommand(t)
	processes := []workerProcess{
		{PID: cmd.Process.Pid, PGID: cmd.Process.Pid, Identity: "reused-leader"},
		{PID: 987654, PGID: cmd.Process.Pid, Identity: "unrelated-child"},
	}
	tree := &workerProcessTree{cmd: cmd, known: map[int]string{cmd.Process.Pid: "original-leader"},
		snapshot: func(string) ([]workerProcess, error) { return processes, nil },
		signal: func(pid int, _ syscall.Signal) error {
			t.Errorf("signalled reused group member %d", pid)
			return syscall.ESRCH
		},
	}
	_, containment := tree.ConfirmExit()
	if containment != workerContained {
		t.Fatalf("containment=%s", containment)
	}
}

func TestWorkerTreeKnownIdentityAndAncestrySurviveScrub(t *testing.T) {
	processes := []workerProcess{
		{PID: 987650, PPID: 1, Identity: "owned", Tagged: false},
		{PID: 987651, PPID: 987650, Identity: "grandchild"},
		{PID: 987652, PPID: 1, Identity: "reused", Tagged: false},
	}
	var killed []int
	tree := &workerProcessTree{runID: "test", known: map[int]string{987650: "owned", 987652: "old"},
		snapshot: func(string) ([]workerProcess, error) { return processes, nil },
		signal:   func(pid int, _ syscall.Signal) error { killed = append(killed, pid); return syscall.ESRCH },
	}
	if _, err := tree.sweep(); err != nil {
		t.Fatal(err)
	}
	if len(killed) != 2 || killed[0] != 987650 || killed[1] != 987651 {
		t.Fatalf("killed=%v", killed)
	}
}

func TestWorkerTreeDiscoveryFailureNeverConfirmsExit(t *testing.T) {
	scans := 0
	tree := &workerProcessTree{cmd: reapedWorkerCommand(t), known: map[int]string{},
		snapshot: func(string) ([]workerProcess, error) {
			scans++
			// An unowned, unreadable live candidate prevents proof of
			// absence even though the census itself has a usable identity.
			return []workerProcess{{PID: 987654, Identity: "unclassified"}}, syscall.EPERM
		},
		signal: func(int, syscall.Signal) error { t.Fatal("killed an unowned candidate"); return nil },
	}
	_, containment := tree.ConfirmExit()
	if containment != workerEscapeSuspected || scans < 4 {
		t.Fatalf("containment=%s scans=%d", containment, scans)
	}
}

func TestWorkerTreeRetriesIncompleteInventory(t *testing.T) {
	for _, failScan := range []int{1, 2, 3} {
		t.Run(strconv.Itoa(failScan), func(t *testing.T) {
			cmd := reapedWorkerCommand(t)
			child := workerProcess{PID: 987654, PPID: 1, PGID: cmd.Process.Pid, Identity: "scrubbed-child"}
			scans, kills := 0, 0
			tree := &workerProcessTree{cmd: cmd, known: map[int]string{},
				snapshot: func(string) ([]workerProcess, error) {
					scans++
					if scans == failScan {
						// A live process can be temporarily uninspectable during
						// exec/exit. This census cannot prove absence.
						return nil, syscall.EPERM
					}
					return []workerProcess{child}, nil
				},
				signal: func(pid int, sig syscall.Signal) error {
					if pid != child.PID || sig != syscall.SIGKILL {
						t.Fatalf("unexpected signal %d %v", pid, sig)
					}
					kills++
					child = workerProcess{}
					return nil
				},
			}
			exit, containment := tree.ConfirmExit()
			if !exit.Success || containment != workerContained || kills != 1 || scans < failScan+4 {
				t.Fatalf("exit=%+v containment=%s kills=%d scans=%d", exit, containment, kills, scans)
			}
		})
	}
}

func TestWorkerTreeRetainsDiscoveryAcrossIncompleteRefresh(t *testing.T) {
	child := workerProcess{PID: 987654, PPID: 1, PGID: 987654, Identity: "detached-child", Tagged: true}
	scans, kills := 0, 0
	tree := &workerProcessTree{cmd: reapedWorkerCommand(t), known: map[int]string{},
		snapshot: func(string) ([]workerProcess, error) {
			scans++
			if scans == 2 {
				// After discovery the child execs with a cleared environment.
				// A failed refresh must not erase its recorded identity.
				child.Tagged = false
				return nil, syscall.EINVAL
			}
			return []workerProcess{child}, nil
		},
		signal: func(pid int, sig syscall.Signal) error {
			if pid != child.PID || sig != syscall.SIGKILL {
				t.Fatalf("unexpected signal %d %v", pid, sig)
			}
			kills++
			child = workerProcess{}
			return nil
		},
	}
	_, containment := tree.ConfirmExit()
	if containment != workerContained || kills != 1 {
		t.Fatalf("containment=%s kills=%d", containment, kills)
	}
}

func TestWorkerTreeIncompleteInventoryBreaksEmptySequence(t *testing.T) {
	scans := 0
	tree := &workerProcessTree{cmd: reapedWorkerCommand(t), known: map[int]string{},
		snapshot: func(string) ([]workerProcess, error) {
			scans++
			if scans == 3 {
				return nil, syscall.EPERM
			}
			return nil, nil
		}, signal: syscall.Kill,
	}
	_, containment := tree.ConfirmExit()
	if containment != workerContained || scans != 8 {
		t.Fatalf("containment=%s scans=%d; require two complete empty sweeps after the error", containment, scans)
	}
}

func TestWorkerTreeRetainsDiscoveryFromRefresh(t *testing.T) {
	child := workerProcess{PID: 987654, PPID: 1, PGID: 987654, Identity: "detached-child", Tagged: true}
	scans, kills := 0, 0
	tree := &workerProcessTree{cmd: reapedWorkerCommand(t), known: map[int]string{},
		snapshot: func(string) ([]workerProcess, error) {
			scans++
			if scans == 1 {
				return nil, syscall.EPERM
			}
			if scans > 2 {
				child.Tagged = false
			}
			return []workerProcess{child}, nil
		},
		signal: func(int, syscall.Signal) error { kills++; child = workerProcess{}; return nil },
	}
	_, containment := tree.ConfirmExit()
	if containment != workerContained || kills != 1 {
		t.Fatalf("refresh discovery lost: containment=%s kills=%d", containment, kills)
	}
}

func TestWorkerTreeStopInventoryFailureCanBeConfirmedLater(t *testing.T) {
	for _, inventoryFailure := range []bool{true, false} {
		child := workerProcess{PID: 987654, PPID: 1, Identity: "child", Tagged: true}
		scans := 0
		tree := &workerProcessTree{cmd: reapedWorkerCommand(t), known: map[int]string{},
			snapshot: func(string) ([]workerProcess, error) {
				scans++
				if inventoryFailure && scans == 1 {
					return nil, syscall.EPERM
				}
				return []workerProcess{child}, nil
			},
			signal: func(int, syscall.Signal) error {
				if !inventoryFailure {
					return syscall.EPERM
				}
				child = workerProcess{}
				return nil
			},
		}
		if err := tree.Stop(); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("stop error=%v", err)
		}
		if !inventoryFailure {
			// An actual failed kill remains uncertain even if its target
			// subsequently exits. Inventory recovery cannot clear that error.
			child = workerProcess{}
		}
		_, containment := tree.ConfirmExit()
		want := workerEscapeSuspected
		if inventoryFailure {
			want = workerContained
		}
		if containment != want {
			t.Fatalf("inventoryFailure=%v containment=%s want=%s", inventoryFailure, containment, want)
		}
	}
}

func TestWorkerOutcomeSingleRule(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		termination                workerTermination
		invalid, failed, completed bool
		state                      harness.State
	}{
		{"success", workerTermination{exit: workerExit{Success: true}, containment: workerContained}, false, false, true, harness.StateSucceeded},
		{"late cancel ESRCH does not override success", workerTermination{exit: workerExit{Success: true}, containment: workerContained, stopped: true}, false, false, true, harness.StateSucceeded},
		{"terminal event before cancel kill", workerTermination{exit: workerExit{Killed: true}, containment: workerContained, stopped: true}, false, false, true, harness.StateCancelled},
		{"invalid output beats cancellation", workerTermination{exit: workerExit{Killed: true}, containment: workerContained, stopped: true}, true, false, true, harness.StateFailed},
		{"failed turn beats completed turn", workerTermination{exit: workerExit{Success: true}, containment: workerContained}, false, true, true, harness.StateFailed},
		{"unrelated SIGKILL", workerTermination{exit: workerExit{Killed: true}, containment: workerContained}, false, false, true, harness.StateFailed},
		{"tree escape beats all terminal signals", workerTermination{exit: workerExit{Success: true}, containment: workerEscapeSuspected, stopped: true}, true, true, true, harness.StateUnknown},
		{"incomplete clean stream fails and releases", workerTermination{exit: workerExit{Success: true}, containment: workerContained}, false, false, false, harness.StateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 100; i++ {
				if got := workerOutcome(tc.termination, tc.invalid, tc.failed, tc.completed); got != tc.state {
					t.Fatalf("outcome=%s want=%s", got, tc.state)
				}
			}
		})
	}
}

type testWorkerOwner struct {
	cmd     *exec.Cmd
	confirm func() (workerExit, string)
}

func (o *testWorkerOwner) Stop() error {
	err := o.cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
func (o *testWorkerOwner) ConfirmExit() (workerExit, string) { return o.confirm() }
func (o *testWorkerOwner) Close()                            {}

// A failed assertion must not leave a fixture, its writer, or a registered
// run alive for the next repetition. These fixtures use their own process group.
func cleanupOwnedWorkerFixture(t *testing.T, run *ownedWorker) {
	t.Helper()
	t.Cleanup(func() {
		select {
		case <-run.reaped:
			return
		default:
		}
		_ = syscall.Kill(-run.cmd.Process.Pid, syscall.SIGKILL)
		_ = run.stop()
		select {
		case <-run.reaped:
		case <-time.After(10 * time.Second):
			t.Error("fixture cleanup did not confirm exit")
		}
	})
}

type delayedStopWorkerOwner struct {
	testWorkerOwner
	stop func() error
}

func (o *delayedStopWorkerOwner) Stop() error { return o.stop() }

func TestOwnedWorkerRejectionAfterReapingDoesNotStopAgain(t *testing.T) {
	confirmed, releaseStop := make(chan struct{}), make(chan struct{})
	defer close(releaseStop)
	h := &claudeExecHandle{codexExecHandle: codexExecHandle{
		done: make(chan struct{}), events: make(chan harness.Event, 8), requestedModel: "claude-sonnet-4-20250514",
	}}
	cmd := exec.Command("/bin/sh", "-c", `printf '%s\n' "$@"`, "fixture",
		`{"type":"system","subtype":"init","session_id":"fixture-session","model":"claude-sonnet-4-20250514","tools":[],"mcp_servers":[]}`,
		`{"type":"result","subtype":"error_during_execution","session_id":"fixture-session","is_error":true}`)
	run, err := startOwnedWorkerCommandUsing(cmd, "", func(r io.Reader) error {
		err := h.readStream(r)
		// Force the parser rejection to arrive after the root is reaped.
		<-confirmed
		return err
	}, func(cmd *exec.Cmd, _ string) (workerOwner, error) {
		return &delayedStopWorkerOwner{testWorkerOwner: testWorkerOwner{cmd: cmd, confirm: func() (workerExit, string) {
			close(confirmed)
			return workerExit{Success: cmd.ProcessState.Success()}, workerContained
		}}, stop: func() error {
			// A redundant census here must not delay the stream's EOF proof.
			<-releaseStop
			return nil
		}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	h.run = run
	go h.finish()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r, err := h.Wait(ctx)
	if err != nil || r.State != harness.StateFailed || r.Containment != workerContained {
		t.Fatalf("reaped rejection = %+v, error = %v", r, err)
	}
}

func TestOwnedWorkerStopFinishesBeforeExitConfirmation(t *testing.T) {
	stopping, releaseStop, confirming := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseStop) }) }
	defer release()
	h := &codexExecHandle{done: make(chan struct{}), events: make(chan harness.Event)}
	cmd := exec.Command("/bin/sh", "-c", "printf 'not JSON\\n'; exec /bin/sleep 30")
	run, err := startOwnedWorkerCommandUsing(cmd, "", h.readStream, func(cmd *exec.Cmd, _ string) (workerOwner, error) {
		owner := &delayedStopWorkerOwner{testWorkerOwner: testWorkerOwner{cmd: cmd, confirm: func() (workerExit, string) {
			close(confirming)
			return workerExit{Killed: true}, workerContained
		}}}
		owner.stop = func() error {
			err := owner.testWorkerOwner.Stop()
			close(stopping)
			<-releaseStop
			return err
		}
		return owner, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	h.run = run
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	go h.finish()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	select {
	case <-stopping:
	case <-ctx.Done():
		t.Fatal("rejection did not request stop")
	}
	select {
	case <-confirming:
		t.Fatal("exit confirmation overlapped an unfinished stop")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	r, err := h.Wait(ctx)
	if err != nil || r.State != harness.StateFailed || r.Containment != workerContained {
		t.Fatalf("stopped rejection = %+v, error = %v", r, err)
	}
}

func TestOwnedWorkerWaitsForContainmentBeforePublishing(t *testing.T) {
	_, _, _, cfg := codexExecFixture(t)
	checked, allow := make(chan struct{}), make(chan struct{})
	run, err := startOwnedWorkerUsing(cfg, []string{"exec"}, "", func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err }, func(cmd *exec.Cmd, _ string) (workerOwner, error) {
		return &testWorkerOwner{cmd: cmd, confirm: func() (workerExit, string) {
			close(checked)
			<-allow
			return workerExit{Success: true}, workerContained
		}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-checked
	select {
	case <-run.done:
		t.Fatal("published before tree termination")
	default:
	}
	// Cancellation after root reaping cannot replace its natural success.
	if err := run.stop(); err != nil {
		t.Fatal(err)
	}
	close(allow)
	termination := <-run.done
	if termination.stopped || termination.containment != workerContained {
		t.Fatalf("termination=%+v", termination)
	}
}

func TestOwnedWorkerInvalidStreamConfirmsAndFinishes(t *testing.T) {
	for _, output := range []string{"invalid\n", strings.Repeat("x", 1<<20) + "\n", strings.Repeat("{\"type\":\"progress\",\"data\":\""+strings.Repeat("x", 512<<10)+"\"}\n", 9)} {
		t.Run(strconv.Itoa(len(output)), func(t *testing.T) {
			dir, _, _, cfg := codexExecFixture(t)
			os.WriteFile(filepath.Join(dir, "output"), []byte(output), 0600)
			os.WriteFile(filepath.Join(dir, "hold-exit"), nil, 0600)
			h := &codexExecHandle{done: make(chan struct{}), events: make(chan harness.Event)}
			var once sync.Once
			rejected := make(chan struct{})
			consume := func(r io.Reader) error {
				err := h.readStream(r)
				close(rejected)
				return err
			}
			run, err := startOwnedWorkerUsing(cfg, []string{"exec"}, "", consume, func(cmd *exec.Cmd, _ string) (workerOwner, error) {
				return &testWorkerOwner{cmd: cmd, confirm: func() (workerExit, string) {
					// A real group kill ends our fixture's children before containment.
					once.Do(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
					return workerExit{Killed: true}, workerContained
				}}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			cleanupOwnedWorkerFixture(t, run)
			h.run = run
			go h.finish()
			// Bound startup and multi-megabyte delivery independently of the
			// cleanup assertion, as in the timeout-readiness fixtures.
			select {
			case <-rejected:
			case <-time.After(10 * time.Second):
				t.Fatal("fixture stream was not rejected")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result, err := h.Wait(ctx)
			if err != nil || result.State != harness.StateFailed || result.Containment != workerContained {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			// Repeated competing signals cannot mutate the final outcome.
			for i := 0; i < 10; i++ {
				go h.Cancel(context.Background())
			}
			again, err := h.Wait(ctx)
			if err != nil || again.State != result.State {
				t.Fatalf("changed=%+v err=%v", again, err)
			}
		})
	}
}

func TestOwnedWorkerSurvivingWriterIsEscapeSuspected(t *testing.T) {
	for _, output := range []string{"{\"type\":\"turn.completed\"}", "invalid"} {
		t.Run(output, func(t *testing.T) {
			dir, _, _, cfg := codexExecFixture(t)
			pidFile := filepath.Join(dir, "survivor")
			// This fake owner deliberately misses a writer, simulating a scrubbed
			// escaped child. EOF proof must catch it even after a parser error.
			script := "sleep 30 & echo $! > \"$1\"; printf '%s\\n' \"$2\""
			cfg.BinaryPath = "/bin/sh"
			t.Cleanup(func() {
				data, _ := os.ReadFile(pidFile)
				pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
				if pid > 0 {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			h := &codexExecHandle{done: make(chan struct{}), events: make(chan harness.Event)}
			run, err := startOwnedWorkerUsing(cfg, []string{"-c", script, "fixture", pidFile, output}, "", h.readStream, func(cmd *exec.Cmd, _ string) (workerOwner, error) {
				return &testWorkerOwner{cmd: cmd, confirm: func() (workerExit, string) { return workerExit{Success: true}, workerContained }}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			h.run = run
			go h.finish()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result, err := h.Wait(ctx)
			if err != nil || result.Containment != workerEscapeSuspected || result.State != harness.StateUnknown {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}

type deniedWorkerOwner struct {
	cmd    *exec.Cmd
	closed chan struct{}
}

func (o *deniedWorkerOwner) Stop() error { return syscall.EPERM }
func (o *deniedWorkerOwner) ConfirmExit() (workerExit, string) {
	return workerExit{Killed: true}, workerContained
}
func (o *deniedWorkerOwner) Close() { close(o.closed) }

func TestOwnedWorkerKillErrorKeepsOneSuspectedOutcome(t *testing.T) {
	_, _, _, cfg := codexExecFixture(t)
	cfg.BinaryPath = "/bin/sh"
	closed := make(chan struct{})
	h := &codexExecHandle{done: make(chan struct{}), events: make(chan harness.Event)}
	run, err := startOwnedWorkerUsing(cfg, []string{"-c", "printf '%s\\n' '{\"type\":\"turn.completed\"}'; sleep 30"}, "", h.readStream, func(cmd *exec.Cmd, _ string) (workerOwner, error) {
		return &deniedWorkerOwner{cmd: cmd, closed: closed}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-run.cmd.Process.Pid, syscall.SIGKILL) })
	h.run = run
	go h.finish()
	if err := h.Cancel(context.Background()); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("cancel=%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	result, err := h.Wait(ctx)
	if err != nil || result.State != harness.StateUnknown || result.Containment != workerEscapeSuspected {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	// Release our test's unkillable fixture. Continued supervision cleans up,
	// but confirmed termination cannot turn the already-suspected run successful.
	_ = syscall.Kill(-run.cmd.Process.Pid, syscall.SIGKILL)
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("owner did not confirm eventual exit")
	}
	again, err := h.Wait(ctx)
	if err != nil || again.State != result.State || again.Containment != result.Containment {
		t.Fatalf("overwritten=%+v err=%v", again, err)
	}
}

func TestWorkerTreeZombieCannotReleaseAdmission(t *testing.T) {
	child := workerProcess{PID: 987654, Identity: "unreaped", Tagged: true, Zombie: true}
	scans := 0
	tree := &workerProcessTree{cmd: reapedWorkerCommand(t), known: map[int]string{},
		snapshot: func(string) ([]workerProcess, error) {
			scans++
			if scans <= 6 {
				return []workerProcess{child}, nil
			}
			return nil, nil
		}, signal: func(int, syscall.Signal) error { t.Fatal("signalled zombie"); return nil },
	}
	_, containment := tree.ConfirmExit()
	if containment != workerContained || scans < 10 || !tree.ExitConfirmed() {
		t.Fatalf("containment=%s scans=%d", containment, scans)
	}
}

func TestWorkerTreeKillErrorsStillSignalWholeTree(t *testing.T) {
	for _, killErr := range []error{syscall.ESRCH, syscall.EPERM} {
		processes := []workerProcess{{PID: 987650, Identity: "one", Tagged: true}, {PID: 987651, Identity: "two", Tagged: true}}
		kills := 0
		tree := &workerProcessTree{cmd: reapedWorkerCommand(t), known: map[int]string{},
			snapshot: func(string) ([]workerProcess, error) { return processes, nil },
			signal:   func(int, syscall.Signal) error { kills++; return killErr },
		}
		empty, err := tree.sweep()
		if empty || kills != 2 || (killErr == syscall.EPERM && !errors.Is(err, killErr)) {
			t.Fatalf("empty=%t err=%v kills=%d", empty, err, kills)
		}
		if tree.ExitConfirmed() {
			t.Fatal("kill observation released admission")
		}
	}
}

type gatedCleanupOwner struct {
	cmd              *exec.Cmd
	checked, release chan struct{}
	stopErr          error
	once             sync.Once
}

func (o *gatedCleanupOwner) Stop() error {
	_ = syscall.Kill(-o.cmd.Process.Pid, syscall.SIGKILL)
	return o.stopErr
}
func (o *gatedCleanupOwner) ConfirmExit() (workerExit, string) {
	o.once.Do(func() { close(o.checked) })
	<-o.release
	return workerExit{Killed: true}, workerContained
}
func (o *gatedCleanupOwner) Close() {}

func TestOwnedWorkerEveryKillPathHoldsAdmissionUntilConfirmed(t *testing.T) {
	for _, path := range []string{"cancel", "timeout", "invalid", "oversized record", "oversized stream", "stream error", "ESRCH", "EPERM"} {
		t.Run(path, func(t *testing.T) {
			dir, _, _, cfg := codexExecFixture(t)
			output := "{\"type\":\"thread.started\"}\n"
			switch path {
			case "invalid":
				output = "invalid\n"
			case "oversized record":
				output = strings.Repeat("x", 1<<20) + "\n"
			case "oversized stream":
				output = strings.Repeat("{\"type\":\"progress\",\"data\":\""+strings.Repeat("x", 512<<10)+"\"}\n", 9)
			}
			for name, data := range map[string]string{"output": output, "hold-exit": ""} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			owner := &gatedCleanupOwner{checked: make(chan struct{}), release: make(chan struct{})}
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(owner.release) }) }
			defer unblock()
			if path == "ESRCH" {
				owner.stopErr = syscall.ESRCH
			}
			if path == "EPERM" {
				owner.stopErr = syscall.EPERM
			}
			h := &codexExecHandle{done: make(chan struct{}), events: make(chan harness.Event)}
			consume := h.readStream
			if path == "stream error" {
				consume = func(io.Reader) error { return syscall.EIO }
			}
			run, err := startOwnedWorkerUsing(cfg, []string{"exec"}, "", consume, func(cmd *exec.Cmd, _ string) (workerOwner, error) { owner.cmd = cmd; return owner, nil })
			if err != nil {
				t.Fatal(err)
			}
			cleanupOwnedWorkerFixture(t, run)
			h.run = run
			go h.finish()
			switch path {
			case "timeout":
				time.AfterFunc(10*time.Millisecond, func() { _ = run.stop() })
			case "cancel", "ESRCH", "EPERM":
				if err := h.Cancel(context.Background()); !errors.Is(err, owner.stopErr) {
					t.Fatalf("cancel=%v want=%v", err, owner.stopErr)
				}
			}
			select {
			case <-owner.checked:
			case <-time.After(10 * time.Second):
				t.Fatal("cleanup was not reached")
			}
			a := &CodexExec{runs: []*ownedWorker{run}}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			if err := a.WaitForExit(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("admission released before tree exit: %v", err)
			}
			cancel()
			select {
			case <-h.done:
				t.Fatal("outcome published before confirmation")
			default:
			}
			unblock()
			ctx, cancel = context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := a.WaitForExit(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := h.Wait(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOwnedWorkerRunMarkerMatchesOwnerAndReplacesInheritedTag(t *testing.T) {
	_, _, _, cfg := codexExecFixture(t)
	t.Setenv(workerRunEnv, "inherited-marker")
	run, err := startOwnedWorkerUsing(cfg, []string{"exec"}, "", func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err }, func(cmd *exec.Cmd, id string) (workerOwner, error) {
		markers := 0
		for _, value := range cmd.Env {
			if strings.HasPrefix(value, workerRunEnv+"=") {
				markers++
				if value != workerRunEnv+"="+id {
					t.Fatal("owner and process marker differ")
				}
			}
		}
		if markers != 1 || id == "inherited-marker" {
			t.Fatal("inherited marker was not replaced")
		}
		return &testWorkerOwner{cmd: cmd, confirm: func() (workerExit, string) { return workerExit{Success: true}, workerContained }}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-run.done
	<-run.reaped
}

func TestOwnedWorkerSharedCommandStaysRegisteredUntilReaped(t *testing.T) {
	confirming, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	cmd.Env = []string{"PATH=/usr/bin:/bin", workerRunEnv + "=inherited-marker"}
	var runID string
	active := func() bool {
		codexWorkerReaper.mu.Lock()
		defer codexWorkerReaper.mu.Unlock()
		return codexWorkerReaper.active[runID]
	}
	run, err := startOwnedWorkerCommandUsing(cmd, "", func(r io.Reader) error {
		_, err := io.Copy(io.Discard, r)
		return err
	}, func(cmd *exec.Cmd, id string) (workerOwner, error) {
		runID = id
		if !active() || len(cmd.Env) != 2 || cmd.Env[0] != "PATH=/usr/bin:/bin" || cmd.Env[1] != workerRunEnv+"="+id {
			t.Fatal("shared runtime lost its active reservation or environment")
		}
		return &testWorkerOwner{cmd: cmd, confirm: func() (workerExit, string) {
			close(confirming)
			<-release
			return workerExit{Success: true}, workerContained
		}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-confirming
	if !active() {
		t.Fatal("shared worker became reaper-eligible before exit proof")
	}
	select {
	case <-run.reaped:
		t.Fatal("shared worker released before exit proof")
	default:
	}
	unblock()
	<-run.reaped
	deadline := time.Now().Add(time.Second)
	for active() {
		if time.Now().After(deadline) {
			t.Fatal("confirmed shared worker retained its active reservation")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestOwnedWorkerSharedCommandRejectedLaunchReleasesReservation(t *testing.T) {
	for _, stage := range []string{"prepare", "start"} {
		t.Run(stage, func(t *testing.T) {
			cmd := exec.Command(filepath.Join(t.TempDir(), "missing-binary"))
			var runID string
			_, err := startOwnedWorkerCommandUsing(cmd, "", func(io.Reader) error {
				t.Error("rejected launch consumed output")
				return nil
			}, func(cmd *exec.Cmd, id string) (workerOwner, error) {
				runID = id
				if stage == "prepare" {
					return nil, errors.New("fixture preparation failure")
				}
				return &testWorkerOwner{cmd: cmd}, nil
			})
			codexWorkerReaper.mu.Lock()
			active := codexWorkerReaper.active[runID]
			codexWorkerReaper.mu.Unlock()
			if err == nil || runID == "" || active {
				t.Fatalf("rejected %s launch retained reservation: active=%t error=%v", stage, active, err)
			}
		})
	}
}
