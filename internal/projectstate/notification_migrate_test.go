package projectstate

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

func populatedV2Store(t *testing.T) string {
	t.Helper()
	path := populatedV1Store(t)
	db := rawStore(t, path)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, object := range rightsSchemaObjects {
		if _, err := tx.Exec(object.statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, statement := range []string{
		`PRAGMA user_version = 2`,
		`INSERT INTO agents VALUES('reader','a-reader-key-hash',1,0)`,
		`INSERT INTO owners VALUES('project','state','reader')`,
		`INSERT INTO decisions(id,project_id,text,status,proposed_by,created_at) VALUES('decision','project','Keep old records','proposed','reader',1)`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	// Include v2's actual system render, not just its mutable decision row.
	// V2 wrote the audit actor without separate notification attribution.
	g := &Guard{store: &Store{now: time.Now}}
	if _, _, err := g.renderSection(ctx, tx, "project", "decisions", "- Keep old records (proposed by reader)", "eyrie", "decision proposed by reader"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	closeRaw(t, db)
	return path
}
func TestSchemaV2ToV3Migration(t *testing.T) {
	t.Run("preserves all v2 data", func(t *testing.T) {
		path := populatedV2Store(t)
		raw := rawStore(t, path)
		before := snapshotV1Rows(t, raw)
		// Only the unattributed system render's outbox state may change.
		if len(before["outbox"]) != 4 {
			t.Fatal("incomplete v2 fixture")
		}
		before["outbox"][3] = strings.Replace(before["outbox"][3], `"pending"`, `"sent"`, 1)
		closeRaw(t, raw)
		s, err := Open(path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if s.Created() {
			t.Fatal("upgrade reported store creation")
		}
		assertCurrentStore(t, s)
		if after := snapshotV1Rows(t, s.db); !reflect.DeepEqual(before, after) {
			t.Fatal("v2 migration changed original rows")
		}
		for table, want := range map[string]int{"agents": 1, "owners": 1, "decisions": 1, "subscription": 0, "notify_delivery": 0, "notify_processed": 1} {
			var got int
			if err := s.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&got); err != nil || got != want {
				t.Fatalf("%s count=%d, %v", table, got, err)
			}
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		beforeDisk := migrationDiskHashes(t, path)
		s, err = Open(path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(beforeDisk, migrationDiskHashes(t, path)) {
			t.Fatal("current-schema reopen changed store")
		}
	})
	for _, mutation := range []struct {
		name, sql string
		want      error
	}{
		{"half migrated", notificationSchemaObjects[0].statement, ErrCorrupt},
		{"wrong v3 version", `PRAGMA user_version=3`, ErrCorrupt},
		{"wrong v4 version", `PRAGMA user_version=4`, ErrCorrupt},
		{"unknown future", `PRAGMA user_version=5`, ErrSchemaTooNew},
		{"unknown old", `PRAGMA user_version=0`, ErrCorrupt},
		{"weakened v2", `CREATE TABLE weakened AS SELECT * FROM owners; DROP TABLE owners; ALTER TABLE weakened RENAME TO owners`, ErrCorrupt},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			path := populatedV2Store(t)
			raw := rawStore(t, path)
			execRaw(t, raw, mutation.sql)
			closeRaw(t, raw)
			assertMigrationRefusedUnchanged(t, path, mutation.want)
		})
	}
	t.Run("atomic at every new object", func(t *testing.T) {
		statements := []string{
			"PRAGMA user_version = 3",
			"INSERT INTO notify_processed(outbox_id) SELECT id FROM outbox",
			"UPDATE outbox SET state=CASE WHEN EXISTS",
		}
		for _, o := range notificationSchemaObjects {
			statements = append(statements, o.statement)
		}
		for i, statement := range statements {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				path := populatedV2Store(t)
				raw := rawStore(t, path)
				before := snapshotV1Rows(t, raw)
				fault := &migrationFaultConnector{base: raw.Driver(), dsn: sqliteDSN(path), statement: statement, cause: sqliteCodeError(sqlite3.SQLITE_IOERR)}
				closeRaw(t, raw)
				db := sql.OpenDB(fault)
				db.SetMaxOpenConns(1)
				defer db.Close()
				if _, err := prepareSchema(db, false); !errors.Is(err, fault.cause) || !fault.fired {
					t.Fatalf("fault not observed: %v", err)
				}
				if version, err := existingVersion(path); err != nil || version != 2 {
					t.Fatalf("rollback left v%d: %v", version, err)
				}
				if after := snapshotV1Rows(t, db); !reflect.DeepEqual(before, after) {
					t.Fatal("failed migration changed old data")
				}
				if _, err := prepareSchema(db, false); err != nil {
					t.Fatal(err)
				}
				if version, err := existingVersion(path); err != nil || version != schemaVersion {
					t.Fatalf("retry left v%d: %v", version, err)
				}
			})
		}
	})
	t.Run("two independent openers", func(t *testing.T) {
		path := populatedV2Store(t)
		var wg sync.WaitGroup
		stores := make(chan *Store, 2)
		errs := make(chan error, 2)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s, err := Open(path, Options{})
				if err != nil {
					errs <- err
				} else {
					stores <- s
				}
			}()
		}
		wg.Wait()
		close(stores)
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		for s := range stores {
			assertCurrentStore(t, s)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestNotifySchemaRefusesCorruptMetadata(t *testing.T) {
	for _, statement := range []string{
		`UPDATE subscription SET wake_ref='https://private.invalid'`,
		`UPDATE subscription SET sections='["all","state"]'`,
		`UPDATE subscription SET sections='["state","state"]'`,
		`UPDATE subscription SET sections='["state/1"]'`,
	} {
		t.Run(statement, func(t *testing.T) {
			s, _, path := projectStore(t)
			notifySubscribe(t, s, "reader", "all")
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			raw := rawStore(t, path)
			execRaw(t, raw, statement)
			closeRaw(t, raw)
			assertMigrationRefusedUnchanged(t, path, ErrCorrupt)
		})
	}
}

func TestNotifyMigratedDecisionBacklogDoesNotWake(t *testing.T) {
	path := populatedV2Store(t)
	raw := rawStore(t, path)
	before := snapshotV1Rows(t, raw)
	closeRaw(t, raw)
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	after := snapshotV1Rows(t, s.db)
	for _, table := range []string{"changes", "section_history", "projects", "sections"} {
		if !reflect.DeepEqual(before[table], after[table]) {
			t.Fatalf("migration changed %s", table)
		}
	}
	if err := s.Subscribe(ctx, Subscription{ProjectID: "project", AgentID: "reader", Sections: []string{"decisions"}, WakeRef: "wake-ref"}); err != nil {
		t.Fatal(err)
	}
	w := &recordingWake{}
	notifyStep(t, NewNotifier(s, w, NotifyOptions{}))
	if len(w.all()) != 0 {
		t.Fatalf("historical system render woke its proposer: %+v", w.all())
	}
	var state string
	if err := s.db.QueryRow(`SELECT state FROM outbox WHERE section='decisions'`).Scan(&state); err != nil || state != "sent" {
		t.Fatalf("excluded backlog=%s, %v", state, err)
	}
	// New changes retain normal attribution and delivery after the migration.
	notifyPut(t, s, "decisions", "bob", "new body", "new summary")
	notifyStep(t, NewNotifier(s, w, NotifyOptions{}))
	if p := w.all(); len(p) != 1 || p[0].AgentID != "bob" {
		t.Fatalf("new delivery=%+v", p)
	}
}
