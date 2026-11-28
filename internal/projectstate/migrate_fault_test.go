package projectstate

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

// Inject driver failures without changing the real v1 database or migration
// statements. Later DDL and version failures exercise rollback of partial DDL.
type migrationFaultConnector struct {
	base           driver.Driver
	dsn, statement string
	cause          error
	fired          bool
}

func (c *migrationFaultConnector) Connect(context.Context) (driver.Conn, error) {
	raw, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &migrationFaultConn{sqliteConnection: raw.(sqliteConnection), fault: c}, nil
}

func (c *migrationFaultConnector) Driver() driver.Driver { return c.base }

type migrationFaultConn struct {
	sqliteConnection
	fault *migrationFaultConnector
}

func (c *migrationFaultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	f := c.fault
	if !f.fired && strings.HasPrefix(query, f.statement) {
		f.fired = true
		return nil, f.cause
	}
	return c.sqliteConnection.ExecContext(ctx, query, args)
}

func TestMigrationFailureRollbackAndRetry(t *testing.T) {
	for _, statement := range []string{"CREATE TABLE agents", "CREATE TABLE owners", "CREATE TABLE decisions", "PRAGMA user_version = 2"} {
		for _, transient := range []bool{false, true} {
			name := statement + "/operational"
			cause := sqliteCodeError(sqlite3.SQLITE_IOERR)
			if transient {
				name, cause = statement+"/transient", sqliteCodeError(sqlite3.SQLITE_BUSY)
			}
			t.Run(name, func(t *testing.T) {
				path := populatedV1Store(t)
				raw := rawStore(t, path)
				before := snapshotV1Rows(t, raw)
				fault := &migrationFaultConnector{base: raw.Driver(), dsn: sqliteDSN(path), statement: statement, cause: cause}
				closeRaw(t, raw)
				db := sql.OpenDB(fault)
				db.SetMaxOpenConns(1)
				defer db.Close()
				if created, err := prepareSchema(db, false); created || !errors.Is(err, cause) || errors.Is(err, ErrCorrupt) || strings.Contains(err.Error(), "untrusted data") {
					t.Fatalf("failed migration: created=%t, error=%v", created, err)
				}
				if !fault.fired {
					t.Fatal("migration did not reach injected failure")
				}
				// A failure after any number of CREATE statements still leaves
				// exactly the frozen v1 schema and its original contents.
				if version, err := existingVersion(path); err != nil || version != 1 {
					t.Fatalf("failed migration left v%d: %v", version, err)
				}
				if after := snapshotV1Rows(t, db); !reflect.DeepEqual(before, after) {
					t.Fatal("failed migration changed v1 rows")
				}
				if transient {
					fault.fired = false
					err := retryMaintenance(time.Now().Add(-time.Second), func() error {
						_, err := prepareSchema(db, false)
						return err
					})
					if !errors.Is(err, ErrBusy) || !errors.Is(err, cause) || errors.Is(err, ErrCorrupt) {
						t.Fatalf("exhausted migration budget: %v", err)
					}
					if version, err := existingVersion(path); err != nil || version != 1 {
						t.Fatalf("exhausted migration left v%d: %v", version, err)
					}
				}
				// Reset the injection so the retry loop must handle the fault
				// itself, rather than only succeeding on a later clean attempt.
				fault.fired = false
				attempts := 0
				err := retryMaintenance(time.Now().Add(time.Second), func() error {
					attempts++
					_, err := prepareSchema(db, false)
					return err
				})
				if transient {
					if err != nil || attempts != 2 {
						t.Fatalf("transient migration retry: attempts=%d error=%v", attempts, err)
					}
					if version, err := existingVersion(path); err != nil || version != schemaVersion {
						t.Fatalf("retried migration left v%d: %v", version, err)
					}
				} else if attempts != 1 || !errors.Is(err, cause) || errors.Is(err, ErrCorrupt) {
					t.Fatalf("operational migration error: attempts=%d error=%v", attempts, err)
				}
			})
		}
	}
}
