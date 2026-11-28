package projectstate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"syscall"
)

// tryNotificationLock fences a delivery's token changes and HTTP request with
// the same kernel lock. Unlike a persisted lease, flock cannot expire when the
// wall clock jumps. Independent opens conflict even within one process, and
// process exit releases the lock so a crashed sender can be retried.
func (s *Store) tryNotificationLock(id string) (*os.File, error) {
	// Hash the stored ID so even a corrupt value cannot become a path component.
	sum := sha256.Sum256([]byte(id))
	path := s.path + ".notify-" + hex.EncodeToString(sum[:]) + ".lock"
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, validationError("cannot open delivery lock", err)
	}
	f := os.NewFile(uintptr(fd), path)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		f.Close()
		return nil, validationError("cannot inspect delivery lock", err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Mode&0o777 != 0o600 || st.Uid != uint32(os.Getuid()) || st.Nlink != 1 {
		f.Close()
		return nil, ErrInsecurePath
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, validationError("cannot acquire delivery lock", err)
	}
	return f, nil
}

// Remove only after a terminal state commits. A contender may already have the
// old inode open, but it must recheck the terminal row before changing a token
// or sending. Pending deliveries must always keep the same lock inode.
func retireNotificationLock(f *os.File) { _ = os.Remove(f.Name()) }
