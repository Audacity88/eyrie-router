package server

import (
	"golang.org/x/sys/unix"
	"testing"
)

func requireWorkerContainment(t *testing.T) {
	t.Helper()
	if _, err := unix.SysctlKinfoProcSlice("kern.proc.all"); err != nil {
		t.Skipf("macOS worker containment inventory denied: %v", err)
	}
}
