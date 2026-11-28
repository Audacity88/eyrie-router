//go:build darwin && !cgo

package embedded

// Without cgo there is no sandbox_check, and no other way to find every
// process of the call, so exec fails closed.
type execMark struct{ allowed, denied string }

func newExecMark() (*execMark, error) {
	return nil, errorf("exec refused: this macOS build lacks cgo, which the sandbox needs to find and stop every process a command starts")
}

func (*execMark) close()            {}
func (*execMark) contains(int) bool { return false }
