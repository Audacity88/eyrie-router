//go:build unix

package adapter

import (
	"os"
	"syscall"
)

func openWorkerRegularFile(path string) (*os.File, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, execUnsupported("configuration must be a regular file")
	}
	// A path may become a FIFO after Stat. Nonblocking open and descriptor
	// validation avoid waiting for a writer or reading a substituted device.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	st, err = f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, execUnsupported("configuration must be a regular file")
	}
	return f, nil
}
