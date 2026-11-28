package adapter

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestDarwinCensusForkChurnStress(t *testing.T) {
	if os.Getenv("EYRIE_STRESS_FORK_CHURN") != "1" {
		t.Skip("set EYRIE_STRESS_FORK_CHURN=1 to run the real-process churn stress test")
	}
	// Check only our own process for sandbox restrictions. Once churn starts,
	// every census error is a failure, including transient inspection errors.
	argmax, err := unix.SysctlUint32("kern.argmax")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := darwinWorkerArgs(os.Getpid(), argmax, darwinReadSysctl); err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
			t.Skipf("process arguments require unrestricted sysctl access: %v", err)
		}
		t.Fatal(err)
	}
	reader, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer output.Close()
	id := workerRunID()
	protectFixtureWorkerRun(t, id)
	cmd := exec.Command("/bin/sh", "-c", "while :; do /bin/echo x >/dev/null & /usr/bin/true; wait; done")
	cmd.Env = []string{"PATH=/usr/bin:/bin", workerRunEnv + "=" + id}
	cmd.Stdout = output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	owner, err := prepareWorkerCommand(cmd, id)
	if err != nil {
		// prepareWorkerCommand probes proc_info for our own output pipe.
		t.Skipf("process pipe inspection unavailable: %v", err)
	}
	defer owner.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(done) }()
	defer func() {
		// Kill the private group as well as the shell so in-flight execs do
		// not survive a failed census or an early test exit.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		<-done
	}()
	// This is Cancel's actual snapshot closure, including the launch-time
	// notBefore, private pipe, and run marker, rather than a fake inventory.
	snapshot := owner.(*workerProcessTree).snapshot
	censuses, failures := 0, 0
	var firstErr error
	defer func() { t.Logf("censuses=%d inspection_errors=%d", censuses, failures) }()
	until := time.Now().Add(3 * time.Second)
	for time.Now().Before(until) {
		select {
		case <-done:
			t.Fatalf("churn process exited before stress completed: %v", waitErr)
		default:
		}
		_, err := snapshot(id)
		censuses++
		if err != nil {
			failures++
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if failures != 0 {
		t.Fatalf("%d of %d censuses failed; first inspection error: %v", failures, censuses, firstErr)
	}
}
