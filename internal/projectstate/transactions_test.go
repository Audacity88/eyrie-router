package projectstate

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

func TestWriteCancellationPreservesCorruption(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"sentinel", ErrCorrupt},
		{"sqlite corrupt", sqliteCodeError(sqlite3.SQLITE_CORRUPT)},
		{"sqlite corrupt index", sqliteCodeError(sqlite3.SQLITE_CORRUPT_INDEX)},
		{"sqlite notadb", sqliteCodeError(sqlite3.SQLITE_NOTADB)},
	} {
		for _, stage := range []string{"write", "finish"} {
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				s, _, _ := projectStore(t)
				before := mustGet(t, s, "project")
				counts := rowCounts(t, s)
				bounded, cancel := context.WithCancel(ctx)
				defer cancel()
				calls := 0
				fail := func() error {
					calls++
					cancel()
					return &operationError{reason: "injected transaction error", cause: tc.cause}
				}
				var finish func(context.Context) error
				if stage == "finish" {
					finish = func(context.Context) error { return fail() }
				}
				err := s.writeTransaction(bounded, time.Second, func(c context.Context, tx *sql.Tx) error {
					if _, err := tx.ExecContext(c, `UPDATE projects SET version = version + 1`); err != nil {
						return err
					}
					if stage == "write" {
						return fail()
					}
					return nil
				}, finish)
				if !errors.Is(err, ErrCorrupt) || errors.Is(err, context.Canceled) || calls != 1 {
					t.Fatalf("corruption lost or retried: calls=%d, error=%v", calls, err)
				}
				if strings.Contains(err.Error(), "untrusted data") {
					t.Fatal("driver diagnostic disclosed")
				}
				assertUnchanged(t, s, before, counts)
			})
		}
	}
}
