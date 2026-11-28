package projectstate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

const maintenanceTimeout = 10 * time.Second

// operationError hides driver text, which can contain file-supplied schema or
// data, but keeps the underlying error available to errors.Is/errors.As.
type operationError struct {
	reason string
	cause  error
}

func (e *operationError) Error() string { return "projectstate: " + e.reason }
func (e *operationError) Unwrap() error { return e.cause }

func validationError(reason string, cause error) error {
	var code interface{ Code() int }
	if errors.As(cause, &code) {
		switch code.Code() & 0xff {
		case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
			return fmt.Errorf("%w: %s", ErrCorrupt, reason)
		}
	}
	return &operationError{reason: reason, cause: cause}
}

func transientMaintenance(err error) bool {
	var code interface{ Code() int }
	if errors.As(err, &code) {
		switch code.Code() & 0xff {
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED, sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_PROTOCOL:
			return true
		}
		return code.Code() == sqlite3.SQLITE_READONLY_RECOVERY || code.Code() == sqlite3.SQLITE_READONLY_CANTINIT
	}
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR)
}

// busyError wraps both the sentinel and the cause without displaying driver text.
type busyError struct{ cause error }

func (e *busyError) Error() string   { return ErrBusy.Error() }
func (e *busyError) Unwrap() []error { return []error{ErrBusy, e.cause} }

func retryMaintenance(deadline time.Time, operation func() error) error {
	for {
		err := operation()
		if err == nil || !transientMaintenance(err) {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return &busyError{cause: err}
		}
		time.Sleep(min(10*time.Millisecond, remaining))
	}
}

// testHookMaintenanceContention signals that a process really attempted the lock.
var testHookMaintenanceContention func()

func lockMaintenance(dir *os.File, deadline time.Time) error {
	return retryMaintenance(deadline, func() error {
		if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			if errors.Is(err, syscall.EWOULDBLOCK) && testHookMaintenanceContention != nil {
				testHookMaintenanceContention()
			}
			return &operationError{reason: "cannot lock directory", cause: err}
		}
		return nil
	})
}

// readError uses the same transient/corrupt classification as maintenance opens.
// Keep the underlying cause available while excluding SQLite diagnostics from
// the public error string. Reads never hold the writer mutex while SQLite waits.
func readError(err error) error {
	if err == nil || errors.Is(err, ErrCorrupt) {
		return err
	}
	mapped := err
	var code interface{ Code() int }
	if errors.As(err, &code) {
		mapped = validationError("state read failed", err)
		if errors.Is(mapped, ErrCorrupt) {
			return mapped
		}
	}
	if IsTransient(err) {
		return &busyError{cause: mapped}
	}
	return mapped
}

// IsTransient reports a store operation that may succeed after a retry. Keep
// corruption distinct even if cancellation raced with a corrupt SQLite result.
func IsTransient(err error) bool {
	if errors.Is(err, ErrCorrupt) {
		return false
	}
	var code interface{ Code() int }
	if errors.As(err, &code) && (code.Code()&0xff == sqlite3.SQLITE_CORRUPT || code.Code()&0xff == sqlite3.SQLITE_NOTADB) {
		return false
	}
	return errors.Is(err, ErrBusy) || transientMaintenance(err) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, sql.ErrConnDone)
}
