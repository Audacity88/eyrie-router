//go:build darwin || linux || dragonfly || freebsd || netbsd || openbsd

package project

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// lockWrite serializes metadata writers across stores and processes. Keep the
// lock file in place: removing it would let writers lock different inodes.
// Closing the descriptor releases the lock, including on process exit.
func (s *Store) lockWrite() (func(), error) {
	s.mu.Lock()
	f, err := os.OpenFile(filepath.Join(s.dir, ".write.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("opening project write lock: %w", err)
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		s.mu.Unlock()
		return nil, fmt.Errorf("acquiring project write lock: %w", err)
	}
	return func() {
		f.Close()
		s.mu.Unlock()
	}, nil
}
