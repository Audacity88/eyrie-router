//go:build darwin && cgo

package embedded

/*
#include <sys/types.h>
#include <stdlib.h>

// Private but stable libsystem_sandbox interface (used by WebKit and
// Chromium). It is variadic, so cgo calls it through these wrappers.
extern const int SANDBOX_CHECK_NO_REPORT;
int sandbox_check(pid_t pid, const char *operation, int type, ...);

static int eyrie_sandboxed(pid_t pid) {
	return sandbox_check(pid, NULL, 0);
}

static int eyrie_path_denied(pid_t pid, const char *path) {
	return sandbox_check(pid, "file-read-metadata", 1 | SANDBOX_CHECK_NO_REPORT, path);
}
*/
import "C"

import (
	"os"
	"path/filepath"
	"unsafe"

	"github.com/Audacity88/eyrie-router/internal/gitsafe"
)

// execMark is a pair of files unique to one call. The call's profile allows
// reading the metadata of allowed and not of denied. A process is in the
// call's sandbox exactly when the kernel reports it sandboxed, allowed to see
// allowed, and refused denied: an unsandboxed process may see both, and no
// other profile names this call's random directory.
type execMark struct {
	dir     string
	allowed string
	denied  string
}

// newExecMark makes the pair in a fresh 0700 directory inside Eyrie's
// private marker directory (gitsafe.ExecMarkDir), never under TMPDIR: exec
// refuses any workspace that holds or lies inside that directory, so no
// grant of the call's profile covers a marker, and the profile also denies
// the negative marker last.
func newExecMark() (*execMark, error) {
	root, err := gitsafe.ExecMarkDir()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(root, "m-")
	if err != nil {
		return nil, causef(err, "exec process marker")
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	m := &execMark{dir: dir, allowed: filepath.Join(dir, "in"), denied: filepath.Join(dir, "out")}
	for _, path := range []string{m.allowed, m.denied} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			m.close()
			return nil, causef(err, "exec process marker")
		}
	}
	return m, nil
}

func (m *execMark) close() { os.RemoveAll(m.dir) }

func (m *execMark) contains(pid int) bool {
	if C.eyrie_sandboxed(C.pid_t(pid)) != 1 {
		return false
	}
	allowed, denied := C.CString(m.allowed), C.CString(m.denied)
	defer C.free(unsafe.Pointer(allowed))
	defer C.free(unsafe.Pointer(denied))
	return C.eyrie_path_denied(C.pid_t(pid), allowed) == 0 && C.eyrie_path_denied(C.pid_t(pid), denied) == 1
}
