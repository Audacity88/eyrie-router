package projectstate

import (
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

type busyOpenDriver struct{ attempts int }

func (d *busyOpenDriver) Open(string) (driver.Conn, error) {
	d.attempts++
	return nil, sqliteCodeError(sqlite3.SQLITE_BUSY)
}

func TestMaintenanceConnectSharesOpenBudget(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gate := &connectionGate{dir: dir}
	if err := gate.take(time.Now().Add(time.Second)); err != nil {
		_ = dir.Close()
		t.Fatal(err)
	}
	defer gate.release(true)
	// Model validation consuming Open's budget before its first connection.
	gate.deadline = time.Now().Add(-time.Second)
	d := &busyOpenDriver{}
	c := &maintenanceConnector{driver: d, gate: gate}
	start := time.Now()
	conn, err := c.Connect(ctx)
	if conn != nil || !errors.Is(err, ErrBusy) || !errors.Is(err, sqliteCodeError(sqlite3.SQLITE_BUSY)) {
		t.Fatalf("expired Open budget: conn=%v err=%v", conn, err)
	}
	if d.attempts != 1 || time.Since(start) >= time.Second {
		t.Fatalf("connection restarted the retry budget: attempts=%d elapsed=%v", d.attempts, time.Since(start))
	}
}

type sqliteCodeError int

func (e sqliteCodeError) Error() string { return "driver diagnostic with untrusted data" }
func (e sqliteCodeError) Code() int     { return int(e) }

func TestMaintenanceErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		name               string
		cause              error
		transient, corrupt bool
	}{
		{"busy", sqliteCodeError(sqlite3.SQLITE_BUSY), true, false},
		{"busy snapshot", sqliteCodeError(sqlite3.SQLITE_BUSY_SNAPSHOT), true, false},
		{"locked", sqliteCodeError(sqlite3.SQLITE_LOCKED), true, false},
		{"readonly recovery", sqliteCodeError(sqlite3.SQLITE_READONLY_RECOVERY), true, false},
		{"readonly cantinit", sqliteCodeError(sqlite3.SQLITE_READONLY_CANTINIT), true, false},
		{"cantopen", sqliteCodeError(sqlite3.SQLITE_CANTOPEN), true, false},
		{"cantopen dirty WAL", sqliteCodeError(sqlite3.SQLITE_CANTOPEN_DIRTYWAL), true, false},
		{"protocol", sqliteCodeError(sqlite3.SQLITE_PROTOCOL), true, false},
		{"side file missing", &os.PathError{Op: "open", Path: "side-file", Err: syscall.ENOENT}, true, false},
		{"lock held", syscall.EWOULDBLOCK, true, false},
		{"corrupt", sqliteCodeError(sqlite3.SQLITE_CORRUPT), false, true},
		{"corrupt index", sqliteCodeError(sqlite3.SQLITE_CORRUPT_INDEX), false, true},
		{"notadb", sqliteCodeError(sqlite3.SQLITE_NOTADB), false, true},
		{"schema mismatch", corrupt("missing table outbox"), false, true},
		{"permission denied", syscall.EACCES, false, false},
		{"IO failure", sqliteCodeError(sqlite3.SQLITE_IOERR), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapped := tc.cause
			if !errors.Is(mapped, ErrCorrupt) {
				mapped = validationError("validation read failed", mapped)
			}
			calls := 0
			err := retryMaintenance(time.Now().Add(time.Second), func() error {
				calls++
				if calls == 1 {
					return mapped
				}
				return nil
			})
			if tc.transient {
				if err != nil || calls != 2 {
					t.Fatalf("transient retry: calls=%d err=%v", calls, err)
				}
				err = retryMaintenance(time.Now().Add(-time.Second), func() error { return mapped })
				if !errors.Is(err, ErrBusy) || !errors.Is(err, tc.cause) || errors.Is(err, ErrCorrupt) || errors.Is(err, ErrStoreLost) {
					t.Fatalf("exhausted transient = %v", err)
				}
			} else if calls != 1 || errors.Is(err, ErrCorrupt) != tc.corrupt || errors.Is(err, ErrBusy) {
				t.Fatalf("nontransient: calls=%d err=%v", calls, err)
			}
			if err != nil && strings.Contains(err.Error(), "untrusted data") {
				t.Fatal("driver text disclosed")
			}
		})
	}
}

func TestMaintenanceLockTimeoutAndRelease(t *testing.T) {
	dir := t.TempDir()
	first, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err := lockMaintenance(first, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(first.Fd()), syscall.LOCK_UN)
	err = lockMaintenance(second, time.Now().Add(20*time.Millisecond))
	if !errors.Is(err, ErrBusy) || !errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, ErrCorrupt) {
		t.Fatalf("held lock: %v", err)
	}
	if err := syscall.Flock(int(first.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := lockMaintenance(second, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
}

func TestCloseAfterLockContention(t *testing.T) {
	path := populatedClosedStore(t)
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// This test exercises continued use of an existing connection after a
	// refused Close. Opening a physical connection must still wait for the
	// maintenance lock, so establish the lazy read connection before blocking.
	if _, _, err := s.Version(ctx, "project"); err != nil {
		t.Fatal(err)
	}
	blocker, err := os.Open(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	if err := lockMaintenance(blocker, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := s.Close(); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected busy: %v", err)
	}
	if elapsed := time.Since(start); elapsed < maintenanceTimeout || elapsed > maintenanceTimeout+2*time.Second {
		t.Fatalf("Close timeout = %v", elapsed)
	}
	if _, _, err := s.Version(ctx, "project"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(blocker.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
