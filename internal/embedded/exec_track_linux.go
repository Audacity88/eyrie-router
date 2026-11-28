package embedded

// Linux runs the command as PID 1 of a private PID namespace (bwrap
// --unshare-all --die-with-parent); the kernel kills every process in it when
// that init exits, so no host-side tracking is needed.
type procTracker struct{}

func newProcTracker(int, *execMark) *procTracker                   { return &procTracker{} }
func (*procTracker) watch(stop <-chan struct{}, _ chan<- struct{}) { <-stop }
func (*procTracker) killAll() error                                { return nil }

// execMark identifies one call's sandboxed processes; the PID namespace does
// that on Linux.
type execMark struct{}

func newExecMark() (*execMark, error) { return &execMark{}, nil }
func (*execMark) close()              {}

// Memory: 4 GiB of address space per process (ulimit -v is in KiB).
const ulimitMemory = " && ulimit -v 4194304"

// dash spells the process limit -p; bash spells it -u.
func ulimitProcs(n string) string {
	return "{ ulimit -u " + n + " 2>/dev/null || ulimit -p " + n + "; }"
}

// RLIMIT_NPROC is charged per user namespace, and bwrap --unshare-user
// starts the command in a fresh one, so the count there starts at zero.
func userProcessCount() (int, error) { return 0, nil }
