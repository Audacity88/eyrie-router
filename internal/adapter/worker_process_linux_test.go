//go:build linux

package adapter

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLinuxWorkerConfirmationSurvivesDelayedEOF(t *testing.T) {
	_, _, _, cfg := codexExecFixture(t)
	cfg.BinaryPath = "/bin/sh"
	readEOF, release := make(chan struct{}), make(chan struct{})
	run, err := startOwnedWorkerUsing(cfg, []string{"-c", "exit 0"}, "", func(r io.Reader) error {
		_, err := io.Copy(io.Discard, r)
		close(readEOF)
		<-release
		return err
	}, prepareWorkerCommand)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
		_ = run.stop()
	}()
	select {
	case <-readEOF:
	case <-time.After(3 * time.Second):
		t.Fatal("supervisor did not close stdout")
	}
	select {
	case result := <-run.done:
		if result.containment != workerEscapeSuspected || !result.exit.Success {
			t.Fatalf("delayed stream outcome=%+v", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream deadline was not bounded")
	}
	select {
	case <-run.reaped:
		t.Fatal("released admission before stream completion")
	default:
	}
	// Each retry must reuse the established supervisor tree proof.
	for i := 0; i < 3; i++ {
		exit, containment := run.owner.ConfirmExit()
		if containment != workerContained || !exit.Success || !exit.StopKnown {
			t.Fatalf("confirmation %d: exit=%+v containment=%s", i, exit, containment)
		}
	}
	close(release)
	select {
	case <-run.reaped:
	case <-time.After(3 * time.Second):
		t.Fatal("late EOF permanently retained admission")
	}
}

func runLinuxOwnedWorker(t *testing.T, script string) (workerExit, string, string) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", script)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.WaitDelay = 20 * time.Millisecond
	owner, err := prepareWorkerCommand(cmd, "linux-test")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("supervisor exit: %v", err)
	}
	exit, containment := owner.ConfirmExit()
	return exit, containment, output.String()
}

func assertLinuxChildExited(t *testing.T, data string) {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(data))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid child PID %q", data)
	}
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		// This is our fixture child, never an Eyrie service.
		syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("contained child %d still exists: %v", pid, err)
	}
}

func TestLinuxWorkerReparentedBeforeFirstScan(t *testing.T) {
	setsid, err := exec.LookPath("setsid")
	if err != nil {
		t.Skip("setsid fixture utility unavailable")
	}
	pidFile := filepath.Join(t.TempDir(), "child-pid")
	// The root exits immediately, before a polling tree scan can see its
	// session-escaped child. Subreaper adoption preserves ownership anyway.
	script := "\"$2\" /bin/sh -c 'echo $$ > \"$1\"; exec sleep 30' sh \"$1\" >/dev/null 2>&1 & while [ ! -s \"$1\" ]; do sleep 0.01; done; exit 0"
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", script, "sh", pidFile, setsid)
	owner, err := prepareWorkerCommand(cmd, "reparented-test")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	exit, containment := owner.ConfirmExit()
	if !exit.Success || containment != "contained" {
		t.Fatalf("exit = %+v, containment = %s", exit, containment)
	}
	pid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	assertLinuxChildExited(t, string(pid))
}

func TestLinuxWorkerWaitDelayCannotHideSurvivingChild(t *testing.T) {
	exit, containment, output := runLinuxOwnedWorker(t, "sleep 30 & echo $!; exit 0")
	if !exit.Success || containment != "contained" {
		t.Fatalf("exit = %+v, containment = %s", exit, containment)
	}
	assertLinuxChildExited(t, output)
}

func TestLinuxWorkerRootStatusSurvivesHelperExit(t *testing.T) {
	exit, containment, _ := runLinuxOwnedWorker(t, "exit 7")
	if exit.Success || exit.Killed || containment != "contained" {
		t.Fatalf("exit = %+v, containment = %s", exit, containment)
	}
	exit, containment, _ = runLinuxOwnedWorker(t, "kill -KILL $$")
	if exit.Success || !exit.Killed || exit.Stopped || !exit.StopKnown || containment != "contained" {
		t.Fatalf("exit = %+v, containment = %s", exit, containment)
	}
}

func TestLinuxWorkerPlainCommandStarts(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	owner, err := prepareWorkerCommand(cmd, "plain-command-test")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if cmd.Cancel != nil {
		t.Fatal("plain command gained an invalid cancellation hook")
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	exit, containment := owner.ConfirmExit()
	if !exit.Success || containment != workerContained {
		t.Fatalf("exit = %+v, containment = %s", exit, containment)
	}
}

func TestLinuxWorkerCancelReapsTree(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", "sleep 30 & echo $!; wait")
	output, err := os.Create(filepath.Join(t.TempDir(), "pid"))
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	cmd.Stdout = output
	owner, err := prepareWorkerCommand(cmd, "cancel-test")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	var child []byte
	for len(child) == 0 && time.Now().Before(deadline) {
		child, _ = os.ReadFile(output.Name())
		time.Sleep(time.Millisecond)
	}
	if err := owner.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := owner.Stop(); err != nil {
		t.Fatalf("duplicate stop: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	exit, containment := owner.ConfirmExit()
	if exit.Success || !exit.Killed || !exit.Stopped || !exit.StopKnown || containment != "contained" {
		t.Fatalf("exit = %+v, containment = %s", exit, containment)
	}
	assertLinuxChildExited(t, string(child))
}

func requireWorkerContainment(t *testing.T) { t.Helper() }
