package projectstate

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/Audacity88/eyrie-router/internal/approvals"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWorkSchemaV1ToV4Migration(t *testing.T) {
	path := populatedV1Store(t)
	db := rawStore(t, path)
	before := snapshotV1Rows(t, db)
	closeRaw(t, db)
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Created() {
		t.Fatal("migration reported fresh creation")
	}
	assertWorkSchema(t, s)
	if got := snapshotV1Rows(t, s.db); !reflect.DeepEqual(before, got) {
		t.Fatal("v1 to v4 migration changed existing records")
	}
}

func TestWorkSchemaV2ToV4Migration(t *testing.T) {
	path := populatedV1Store(t)
	db := rawStore(t, path)
	for _, object := range rightsSchemaObjects {
		execRaw(t, db, object.statement)
	}
	execRaw(t, db, `PRAGMA user_version = 2`)
	before := snapshotV1Rows(t, db)
	closeRaw(t, db)
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Created() {
		t.Fatal("migration reported fresh creation")
	}
	assertWorkSchema(t, s)
	if got := snapshotV1Rows(t, s.db); !reflect.DeepEqual(before, got) {
		t.Fatal("v2 to v4 migration changed existing records")
	}
}

// populatedV3Store builds a valid FAC-WAKES v3 store exactly as the v2 -> v3
// migration leaves it (notification objects, unattributed backlog excluded and
// finalized, user_version 3), with no FAC-QUEUE objects.
func populatedV3Store(t *testing.T) string {
	t.Helper()
	path := populatedV2Store(t)
	db := rawStore(t, path)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, object := range notificationSchemaObjects {
		if _, err := tx.Exec(object.statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO notify_processed(outbox_id) SELECT id FROM outbox WHERE state='pending' AND section='decisions' AND actor='eyrie'`); err != nil {
		t.Fatal(err)
	}
	if err := finalizeOutbox(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`PRAGMA user_version = 3`); err != nil {
		t.Fatal(err)
	}
	if err := validateStore(tx); err != nil {
		t.Fatalf("v3 fixture invalid: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	closeRaw(t, db)
	return path
}

func notificationRowCounts(t *testing.T, db *sql.DB) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for _, object := range notificationSchemaObjects {
		if object.kind != "table" {
			continue
		}
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + object.name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		counts[object.name] = n
	}
	return counts
}

func TestWorkSchemaV3ToV4Migration(t *testing.T) {
	path := populatedV3Store(t)
	db := rawStore(t, path)
	before := snapshotV1Rows(t, db)
	beforeNotify := notificationRowCounts(t, db)
	var beforeVersion int
	if err := db.QueryRow(`SELECT version FROM projects WHERE id='project'`).Scan(&beforeVersion); err != nil {
		t.Fatal(err)
	}
	closeRaw(t, db)
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Created() {
		t.Fatal("migration reported fresh creation")
	}
	assertWorkSchema(t, s)
	if got := snapshotV1Rows(t, s.db); !reflect.DeepEqual(before, got) {
		t.Fatal("v3 to v4 migration changed existing records")
	}
	if got := notificationRowCounts(t, s.db); !reflect.DeepEqual(beforeNotify, got) {
		t.Fatalf("v3 to v4 migration changed notification rows: %v -> %v", beforeNotify, got)
	}
	var afterVersion int
	if err := s.db.QueryRow(`SELECT version FROM projects WHERE id='project'`).Scan(&afterVersion); err != nil || afterVersion != beforeVersion {
		t.Fatalf("v3 to v4 migration changed projects.version %d -> %d (%v)", beforeVersion, afterVersion, err)
	}
	for _, table := range []string{"work_items", "work_gate_results", "work_events", "work_outbox"} {
		var n int
		if err := s.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s count=%d, %v", table, n, err)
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
		t.Fatal("v4 reopen changed store")
	}
}

func assertWorkSchema(t *testing.T, s *Store) {
	t.Helper()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if version, err := storeVersion(tx); err != nil || version != schemaVersion || schemaVersion != 4 {
		t.Fatalf("version=%d err=%v", version, err)
	}
	if err := validateCurrentStore(tx); err != nil {
		t.Fatal(err)
	}
}

func TestWorkSchemaHalfMigrationRefused(t *testing.T) {
	for _, object := range workSchemaObjects {
		// Every partial v4 object is refused at v2 and v3, including an object whose
		// table must first exist. This ensures no CREATE IF NOT EXISTS repair.
		if object.kind != "table" {
			continue
		}
		t.Run("v2/"+object.name, func(t *testing.T) {
			path := populatedV1Store(t)
			db := rawStore(t, path)
			for _, v2 := range rightsSchemaObjects {
				execRaw(t, db, v2.statement)
			}
			execRaw(t, db, `PRAGMA user_version = 2`)
			execRaw(t, db, object.statement)
			closeRaw(t, db)
			assertMigrationRefusedUnchanged(t, path, ErrCorrupt)
		})
		t.Run("v3/"+object.name, func(t *testing.T) {
			path := populatedV3Store(t)
			db := rawStore(t, path)
			execRaw(t, db, object.statement)
			closeRaw(t, db)
			assertMigrationRefusedUnchanged(t, path, ErrCorrupt)
		})
	}
}

func TestWorkReadOnlyRefusesWrites(t *testing.T) {
	for _, version := range []int{2, 3, 4} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			path := populatedV1Store(t)
			db := rawStore(t, path)
			for _, object := range rightsSchemaObjects {
				execRaw(t, db, object.statement)
			}
			if version >= 3 {
				for _, object := range notificationSchemaObjects {
					execRaw(t, db, object.statement)
				}
			}
			if version >= 4 {
				for _, object := range workSchemaObjects {
					execRaw(t, db, object.statement)
				}
			}
			execRaw(t, db, fmt.Sprintf("PRAGMA user_version = %d", version))
			closeRaw(t, db)
			ro, err := sql.Open("sqlite", readDSN(path))
			if err != nil {
				t.Fatal(err)
			}
			defer ro.Close()
			if _, err := ro.Exec(`UPDATE projects SET title = 'write through readonly'`); err == nil {
				t.Fatal("read-only database accepted a write")
			}
			if version < schemaVersion {
				if _, err := prepareSchema(ro, false); err == nil {
					t.Fatal("read-only database accepted schema migration")
				}
			}
			readonly := &Store{db: ro, now: time.Now}
			if err := readonly.writeTransaction(ctx, writeRetryBudget, func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE projects SET title = 'write through transaction'`)
				return err
			}, nil); err == nil {
				t.Fatal("write transaction accepted a read-only write")
			}
			if got, err := existingVersion(path); err != nil || got != version {
				t.Fatalf("read-only refusal changed version: %d %v", got, err)
			}
		})
	}
}

func TestWorkSchemaMigrationFailureRollsBack(t *testing.T) {
	statements := []string{"CREATE TABLE work_items", "CREATE TABLE work_gate_results", "CREATE TABLE work_events", "CREATE TABLE work_outbox", "CREATE TRIGGER work_events_no_replace", "PRAGMA user_version = 4"}
	for _, start := range []int{2, 3} {
		for _, statement := range statements {
			t.Run(fmt.Sprintf("v%d/%s", start, statement), func(t *testing.T) {
				var path string
				if start == 3 {
					path = populatedV3Store(t)
				} else {
					path = populatedV1Store(t)
					seed := rawStore(t, path)
					for _, object := range rightsSchemaObjects {
						execRaw(t, seed, object.statement)
					}
					execRaw(t, seed, `PRAGMA user_version = 2`)
					closeRaw(t, seed)
				}
				raw := rawStore(t, path)
				before := snapshotV1Rows(t, raw)
				cause := fmt.Errorf("injected migration failure")
				fault := &migrationFaultConnector{base: raw.Driver(), dsn: sqliteDSN(path), statement: statement, cause: cause}
				closeRaw(t, raw)
				db := sql.OpenDB(fault)
				db.SetMaxOpenConns(1)
				defer db.Close()
				if _, err := prepareSchema(db, false); err == nil || !fault.fired {
					t.Fatalf("injected failure not observed: %v", err)
				}
				if version, err := existingVersion(path); err != nil || version != start {
					t.Fatalf("failed v4 migration left version %d: %v", version, err)
				}
				if got := snapshotV1Rows(t, db); !reflect.DeepEqual(before, got) {
					t.Fatal("migration failure changed old records")
				}
				if _, err := prepareSchema(db, false); err != nil {
					t.Fatalf("retry after rollback: %v", err)
				}
				if version, err := existingVersion(path); err != nil || version != schemaVersion {
					t.Fatalf("retry left version %d: %v", version, err)
				}
			})
		}
	}
}

func TestWorkOwnerTargetsRequireOperator(t *testing.T) {
	g, _ := guardStore(t)
	setOwners(t, g, "state", "alice")
	if _, err := g.Work(ctx, "alice", "project", "", "create", "", WorkRequest{RequestID: "state-is-not-work", ID: "not-authorized", Kind: "code", Title: "No queue rights", TargetBranch: "main"}); err != ErrForbidden {
		t.Fatalf("state ownership granted queue rights: %v", err)
	}
	targets := []string{"work", "merge", "gate:astra", "gate:tests", "gate:probe", "gate:rubric", "gate:accept", "approver", "gate:dow"}
	for _, target := range targets {
		r, err := g.RequestOwnerChange(ctx, "alice", "project", target, []string{"bob"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.ApplyOwnerChange(ctx, r.ID, "alice", "project", target, []string{"bob"}); err == nil {
			t.Fatalf("%s granted before Operator's decision", target)
		}
		if _, err := g.appr.Decide(ctx, r.ID, true, "Operator", approvals.ViaLocalUI); err != nil {
			t.Fatal(err)
		}
		if _, err := g.ApplyOwnerChange(ctx, r.ID, "alice", "project", target, []string{"bob"}); err != ErrForbidden {
			t.Fatalf("wrong decider granted %s: %v", target, err)
		}
		pending, err := g.appr.Get(ctx, r.ID)
		if err != nil || pending.State != approvals.Approved || !pending.ConsumedAt.IsZero() {
			t.Fatalf("refused owner request consumed approval: %+v %v", pending, err)
		}
		setOwners(t, g, target, "bob")
	}
	lines := []string{"- state: alice"}
	for _, target := range targets {
		lines = append(lines, "- "+target+": bob")
	}
	if got := sectionNamed(t, g.store, "owners").Body; got != strings.Join(lines, "\n") {
		t.Fatalf("owner rendering order: %s", got)
	}
	for _, target := range []string{"gate:merge_yes", "gate:unknown", "work/child"} {
		if _, err := g.RequestOwnerChange(ctx, "alice", "project", target, []string{"bob"}); err != ErrBadSection {
			t.Fatalf("invalid target %s: %v", target, err)
		}
	}
}
