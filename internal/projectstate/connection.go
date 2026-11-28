package projectstate

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"sync"
	"syscall"
	"time"
)

// connectionGate covers physical connection lifetimes, including pool disposal
// after cancellation and reconnection. held lets these calls use Open/Close's
// existing lock without trying to acquire it again on a different descriptor.
// mu prevents release while a driver call is still using that lock.
type connectionGate struct {
	mu       sync.Mutex
	dir      *os.File
	held     bool
	deadline time.Time
	retired  bool
	active   int
}

func (g *connectionGate) take(deadline time.Time) error {
	if err := g.lockMu(deadline); err != nil {
		return err
	}
	defer g.mu.Unlock()
	if err := lockMaintenance(g.dir, deadline); err != nil {
		return err
	}
	g.held = true
	g.deadline = deadline
	return nil
}

func (g *connectionGate) lockMu(deadline time.Time) error {
	return retryMaintenance(deadline, func() error {
		if !g.mu.TryLock() {
			return syscall.EAGAIN
		}
		return nil
	})
}

// release retires the descriptor on Close or a failed Open. A canceled
// transaction may still be returning its connection after sql.DB.Close returns;
// keep the descriptor until that last physical connection has closed as well.
func (g *connectionGate) release(retire bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.retired = g.retired || retire
	g.held = false
	err := syscall.Flock(int(g.dir.Fd()), syscall.LOCK_UN)
	return errors.Join(err, g.closeRetired())
}

func (g *connectionGate) closeRetired() error {
	if g.retired && !g.held && g.active == 0 && g.dir != nil {
		err := g.dir.Close()
		g.dir = nil
		return err
	}
	return nil
}

func (g *connectionGate) withLock(deadline time.Time, call func() error) error {
	if deadline.IsZero() {
		g.mu.Lock()
	} else if err := g.lockMu(deadline); err != nil {
		return err
	}
	defer g.mu.Unlock()
	if g.dir == nil {
		return sql.ErrConnDone
	}
	if !g.held {
		if deadline.IsZero() {
			// database/sql has already discarded this connection. Close must
			// finish, rather than leak it or checkpoint without the lock when
			// a retry budget expires. Explicit Store.Close takes a bounded lock
			// before touching the pool, and remains retryable on timeout.
			err := lockMaintenance(g.dir, time.Now())
			if errors.Is(err, ErrBusy) {
				for {
					err = syscall.Flock(int(g.dir.Fd()), syscall.LOCK_EX)
					if !errors.Is(err, syscall.EINTR) {
						break
					}
				}
			}
			if err != nil {
				return err
			}
		} else if err := lockMaintenance(g.dir, deadline); err != nil {
			return err
		}
		defer syscall.Flock(int(g.dir.Fd()), syscall.LOCK_UN)
	}
	return call()
}

type maintenanceConnector struct {
	driver driver.Driver
	dsn    string
	gate   *connectionGate
}

func openMaintenanceDB(dsn string, gate *connectionGate) (*sql.DB, error) {
	// Get the registered driver's instance without opening a physical connection.
	unused, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	d := unused.Driver()
	_ = unused.Close()
	return sql.OpenDB(&maintenanceConnector{driver: d, dsn: dsn, gate: gate}), nil
}

func (c *maintenanceConnector) Driver() driver.Driver { return c.driver }

func (c *maintenanceConnector) Connect(ctx context.Context) (conn driver.Conn, err error) {
	deadline := time.Now().Add(maintenanceTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	err = c.gate.withLock(deadline, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.gate.retired {
			return sql.ErrConnDone
		}
		// The first connection shares Open's remaining maintenance budget.
		// A later replacement connection gets its own bounded budget.
		if c.gate.held && c.gate.deadline.Before(deadline) {
			deadline = c.gate.deadline
		}
		var raw driver.Conn
		if err := retryMaintenance(deadline, func() error {
			var err error
			raw, err = c.driver.Open(c.dsn)
			return err
		}); err != nil {
			return validationError("cannot open connection", err)
		}
		c.gate.active++
		conn = &maintenanceConn{sqliteConnection: raw.(sqliteConnection), gate: c.gate}
		return nil
	})
	return conn, err
}

// Preserve the installed modernc driver's context, transaction, and health
// interfaces. In particular, do not conceal IsValid or ResetSession: interrupted
// connections must still be discarded, with their physical Close guarded.
type sqliteConnection interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

type maintenanceConn struct {
	sqliteConnection
	gate *connectionGate
}

func (c *maintenanceConn) Close() error {
	err := c.gate.withLock(time.Time{}, func() error {
		err := c.sqliteConnection.Close()
		c.gate.active--
		return err
	})
	// withLock must unlock the directory before the last close retires its fd.
	c.gate.mu.Lock()
	defer c.gate.mu.Unlock()
	return errors.Join(err, c.gate.closeRetired())
}
