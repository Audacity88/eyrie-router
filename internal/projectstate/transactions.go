package projectstate

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

const (
	writeRetryBudget = 5 * time.Second
	// Registry and ownership changes must tolerate sustained agent write load.
	rightsRetryBudget = 30 * time.Second
)

// ErrRetrySameChange means approval consumption succeeded but the state commit
// failed or its outcome is uncertain. Retry only the exact approved change;
// normal recovery ordering and expiry checks still apply.
var ErrRetrySameChange = errors.New("projectstate: state commit failed after approval consumption; retry the same exact change")

type retrySameChangeError struct{ cause error }

func (e *retrySameChangeError) Error() string { return ErrRetrySameChange.Error() }
func (e *retrySameChangeError) Unwrap() []error {
	return []error{ErrRetrySameChange, e.cause}
}

// writeTransaction retries complete transactions, including their eligibility
// reads. finish runs after every state write, immediately before commit.
// Approval transactions have an independent, bounded lifetime: database/sql must
// not roll them back when the request disconnects after approval consumption.
func (s *Store) writeTransaction(ctx context.Context, budget time.Duration, fn func(context.Context, *sql.Tx) error, finish func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		finished := false
		if s.mu.TryLock() {
			err = func() error {
				defer s.mu.Unlock()
				conn, err := s.db.Conn(ctx)
				if err != nil {
					return err
				}
				defer conn.Close()
				// Short waits let contenders retry with jitter instead of repeatedly
				// losing SQLite's five-second busy handler to a tight writer loop.
				if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout(100)`); err != nil {
					return err
				}
				defer conn.ExecContext(context.Background(), `PRAGMA busy_timeout(5000)`)
				// BeginTx retains its context until COMMIT. Detach that lifetime for
				// approval transactions, but keep all eligibility SQL on ctx.
				txCtx := ctx
				if finish != nil {
					var stop context.CancelFunc
					txCtx, stop = context.WithTimeout(context.WithoutCancel(ctx), budget+approvalCommitBudget)
					defer stop()
				}
				tx, err := conn.BeginTx(txCtx, nil)
				if err != nil {
					return err
				}
				defer tx.Rollback()
				if err := fn(ctx, tx); err != nil {
					return err
				}
				if finish != nil {
					if err := s.applyPhase("before_consume"); err != nil {
						return err
					}
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := finish(ctx); err != nil {
						return err
					}
					finished = true
					if err := s.applyPhase("after_consume"); err != nil {
						return err
					}
				}
				if err := tx.Commit(); err != nil {
					return err
				}
				if finish != nil {
					return s.applyPhase("after_commit")
				}
				return nil
			}()
		} else {
			err = ErrBusy
		}
		if err == nil {
			return nil
		}
		if finished {
			return &retrySameChangeError{cause: validationWriteError(err)}
		}
		// Corruption must survive concurrent cancellation, including raw SQLite
		// CORRUPT/NOTADB errors that have not yet become the public sentinel.
		mapped := validationWriteError(err)
		if errors.Is(mapped, ErrCorrupt) {
			return mapped
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !retryableWrite(err) {
			return mapped
		}
		delay := time.NewTimer(time.Duration(5+rand.IntN(21)) * time.Millisecond)
		select {
		case <-ctx.Done():
			delay.Stop()
			return ctx.Err()
		case <-delay.C:
		}
	}
}

func retryableWrite(err error) bool {
	if errors.Is(err, ErrCorrupt) {
		return false
	}
	if errors.Is(err, ErrBusy) {
		return true
	}
	var code interface{ Code() int }
	return transientMaintenance(err) && errors.As(err, &code) &&
		(code.Code()&0xff == sqlite3.SQLITE_BUSY || code.Code()&0xff == sqlite3.SQLITE_LOCKED)
}

// Preserve public validation/auth sentinels while hiding driver diagnostics.
func validationWriteError(err error) error {
	var code interface{ Code() int }
	if errors.As(err, &code) {
		return validationError("state write failed", err)
	}
	return err
}

// approvalCommitBudget bounds a transaction independently of client cancellation.
// Added to the eligibility budget at BeginTx, it leaves a full finish budget
// even when owner validation uses nearly all of its 30-second retry allowance.
// It exceeds the five-second approval SQL deadline, leaving time for COMMIT.
const approvalCommitBudget = 30 * time.Second

// applyPhase is a per-store deterministic failure/cancellation hook. Set only
// before starting requests in tests; production stores leave it nil.
func (s *Store) applyPhase(phase string) error {
	if s.testApplyPhase != nil {
		return s.testApplyPhase(phase)
	}
	return nil
}
