package projectstate

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

// Build the old store with its frozen DDL and raw SQL, never with current Open
// or the current schema list. Two sections, a superseded body, an empty project,
// and all outbox states exercise preservation beyond the current section body.
func populatedV1Store(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, object := range schemaV1Objects {
		if _, err := tx.Exec(object.statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 2, 1, 0, 0, 0, time.UTC)
	for _, id := range []string{"project", "empty"} {
		if _, err := tx.Exec(`INSERT INTO projects (id, title, created_at, updated_at) VALUES (?, ?, ?, ?)`,
			id, "A shared project", now.UnixNano(), now.UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	for i, change := range []struct {
		section, body, state string
		from                 int
	}{
		{"state", "first historical body", "sent", 0},
		{"open_items", "- [ ] investigate migration", "failed", 0},
		{"state", "second historical body", "pending", 1},
	} {
		ts := now.Add(time.Duration(i+1) * time.Minute).UnixNano()
		version := i + 1
		if _, err := tx.Exec(`INSERT INTO sections (project_id, section, body, version, actor, ts)
			VALUES ('project', ?, ?, ?, 'bot:one', ?)
			ON CONFLICT (project_id, section) DO UPDATE SET body = excluded.body,
			version = excluded.version, actor = excluded.actor, ts = excluded.ts`,
			change.section, change.body, change.from+1, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO section_history (project_id, section, version, body, actor, ts)
			VALUES ('project', ?, ?, ?, 'bot:one', ?)`, change.section, change.from+1, change.body, ts); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(change.body))
		result, err := tx.Exec(`INSERT INTO changes (project_id, section, from_version, to_version,
			project_version, actor, summary, body_sha256, imported, revert_of, ts)
			VALUES ('project', ?, ?, ?, ?, 'bot:one', 'update project', ?, 0, 0, ?)`,
			change.section, change.from, change.from+1, version, fmt.Sprintf("%x", sum), ts)
		if err != nil {
			t.Fatal(err)
		}
		seq, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO outbox (change_seq, project_id, section, project_version,
			actor, state, attempts, created_at) VALUES (?, 'project', ?, ?, 'bot:one', ?, ?, ?)`,
			seq, change.section, version, change.state, i, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`UPDATE projects SET version = ?, updated_at = ? WHERE id = 'project'`, version, ts); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	closeRaw(t, db)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".created", []byte("projectstate store created\n"+now.Format(time.RFC3339)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func snapshotV1Rows(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	out := make(map[string][]string)
	for table, order := range map[string]string{
		"projects": "id", "sections": "project_id, section", "section_history": "project_id, section, version",
		"changes": "seq", "outbox": "id", "sqlite_sequence": "name",
	} {
		rows, err := db.Query("SELECT * FROM " + table + " ORDER BY " + order)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		for rows.Next() {
			values, destinations := make([]any, len(columns)), make([]any, len(columns))
			for i := range values {
				destinations[i] = &values[i]
			}
			if err := rows.Scan(destinations...); err != nil {
				_ = rows.Close()
				t.Fatal(err)
			}
			out[table] = append(out[table], fmt.Sprintf("%#v", values))
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func assertCurrentStore(t *testing.T, s *Store) {
	t.Helper()
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("user_version = %d, %v; want %d", version, err, schemaVersion)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := validateCurrentStore(tx); err != nil {
		t.Fatal(err)
	}
}

// Exercise each SPS-2 table and the existing approvals boundary on either a
// fresh v2 store or a migrated v1 store. The caller supplies project creation.
func exerciseV2Rights(t *testing.T, s *Store) {
	t.Helper()
	key := register(t, s, "alice")
	if id, err := s.Authenticate(ctx, key); err != nil || id != "alice" {
		t.Fatalf("new agent authentication = %q, %v", id, err)
	}
	otherKey := register(t, s, "bob")
	a, err := approvals.Open(filepath.Join(t.TempDir(), "approvals.db"), approvals.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	g := NewGuard(s, a)
	setOwners(t, g, "state", "alice")
	current := sectionNamed(t, s, "state")
	section, change, err := g.PutSection(ctx, "alice", PutRequest{ProjectID: "project", Section: "state",
		Body: "owner write after schema upgrade", Summary: "owner update", BasedOn: current.Version})
	if err != nil || section.Version != current.Version+1 || change.Actor != "alice" {
		t.Fatalf("owner write after schema upgrade = v%d, %v", section.Version, err)
	}
	if _, _, err := g.AppendOpenItem(ctx, "alice", "project", "check upgraded rights"); err != nil {
		t.Fatal(err)
	}
	decision, err := g.ProposeDecision(ctx, "alice", "project", "Use the validated schema")
	if err != nil {
		t.Fatal(err)
	}
	r, err := g.RequestDecided(ctx, "alice", "project", decision.ID)
	if err != nil {
		t.Fatal(err)
	}
	approve(t, g, r)
	decision, err = g.ApplyDecided(ctx, r.ID, "alice", "project", decision.ID)
	if err != nil || decision.Status != "decided" || decision.DecidedBy != "operator" {
		t.Fatalf("decision after schema upgrade = %q, %v", decision.Status, err)
	}
	if err := s.RevokeAgent(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, otherKey); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked agent authentication = %v", err)
	}
	assertCurrentStore(t, s)
}

func TestOpenFreshV2Rights(t *testing.T) {
	s, _, _ := projectStore(t)
	if !s.Created() {
		t.Fatal("fresh v2 Open did not report creation")
	}
	assertCurrentStore(t, s)
	exerciseV2Rights(t, s)
}

func TestOpenMigratesV1PreservingRows(t *testing.T) {
	path := populatedV1Store(t)
	db := rawStore(t, path)
	before := snapshotV1Rows(t, db)
	closeRaw(t, db)
	marker, err := os.ReadFile(path + ".created")
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if s.Created() {
		t.Fatal("migration reported fresh store creation")
	}
	assertCurrentStore(t, s)
	if after := snapshotV1Rows(t, s.db); !reflect.DeepEqual(before, after) {
		t.Fatal("migration changed v1 rows or sequence counters")
	}
	got := mustGet(t, s, "project")
	if got.Project.Version != 3 || sectionNamed(t, s, "state").Version != 2 || len(got.Recent) != 3 {
		t.Fatal("migration lost project, section, or change versions")
	}
	if after, err := os.ReadFile(path + ".created"); err != nil || string(after) != string(marker) {
		t.Fatal("migration changed the original creation marker")
	}
	exerciseV2Rights(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	beforeDisk := migrationDiskHashes(t, path)
	s, err = Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Created() {
		t.Fatal("reopening migrated store reported creation")
	}
	assertCurrentStore(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if after := migrationDiskHashes(t, path); !reflect.DeepEqual(beforeDisk, after) {
		t.Fatal("reopening v2 changed database or side files")
	}
}

// Include SHM for migration snapshots whose connections have exited. A live
// writer can legitimately move SQLite read marks in SHM, so the older live-WAL
// tests retain their original diskHashes semantics.
func migrationDiskHashes(t *testing.T, path string) map[string][32]byte {
	t.Helper()
	hashes := diskHashes(t, path)
	data, err := os.ReadFile(path + "-shm")
	if os.IsNotExist(err) {
		return hashes
	}
	if err != nil {
		t.Fatal(err)
	}
	hashes["-shm"] = sha256.Sum256(data)
	return hashes
}

func assertMigrationRefusedUnchanged(t *testing.T, path string, want error) {
	t.Helper()
	before := migrationDiskHashes(t, path)
	assertRefusedUnchanged(t, path, want)
	if after := migrationDiskHashes(t, path); !reflect.DeepEqual(before, after) {
		t.Fatal("refused migration changed database, WAL, SHM, journal, or marker bytes/existence")
	}
}

func assertNoWALOrSHM(t *testing.T, path string) {
	t.Helper()
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(path + suffix); !os.IsNotExist(err) {
			t.Fatalf("expected absent %s, got %v", suffix, err)
		}
	}
}

func TestOpenRefusesDamagedV1BeforeMigration(t *testing.T) {
	for _, tc := range []struct{ name, mutation string }{
		{"dropped v1 trigger", `DROP TRIGGER history_no_replace`},
		{"v2 table present", `CREATE TABLE agents (agent_id TEXT PRIMARY KEY)`},
		{"weakened changes", `CREATE TABLE weakened AS SELECT * FROM changes;
			DROP TABLE changes; ALTER TABLE weakened RENAME TO changes`},
		{"rolled back project version", `UPDATE projects SET version = 1 WHERE id = 'project'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := populatedV1Store(t)
			db := rawStore(t, path)
			execRaw(t, db, tc.mutation)
			closeRaw(t, db)
			assertNoWALOrSHM(t, path)
			assertMigrationRefusedUnchanged(t, path, ErrCorrupt)
			assertNoWALOrSHM(t, path)
		})
	}
}

func TestOpenRefusesDamagedV2RightsSchema(t *testing.T) {
	// The existing schemaObjects drop test covers every v2 table, index, and
	// trigger. These cases also cover weakening and adding objects on each new
	// table. SPS-2 has no explicit indexes or append-only tables of its own.
	for _, table := range []string{"agents", "owners", "decisions"} {
		for _, mutation := range []struct{ name, sql string }{
			{"weakened", "CREATE TABLE weakened AS SELECT * FROM " + table + "; DROP TABLE " + table + "; ALTER TABLE weakened RENAME TO " + table},
			{"extra trigger", "CREATE TRIGGER extra AFTER INSERT ON " + table + " BEGIN SELECT 1; END"},
			{"extra index", "CREATE INDEX extra ON " + table + "(" + map[string]string{"agents": "created_at", "owners": "target", "decisions": "status"}[table] + ")"},
		} {
			t.Run(table+"/"+mutation.name, func(t *testing.T) {
				path := populatedClosedStore(t)
				db := rawStore(t, path)
				execRaw(t, db, mutation.sql)
				closeRaw(t, db)
				assertNoWALOrSHM(t, path)
				assertMigrationRefusedUnchanged(t, path, ErrCorrupt)
				assertNoWALOrSHM(t, path)
			})
		}
	}
	for _, tc := range []struct {
		version int
		want    error
	}{{1, ErrCorrupt}, {schemaVersion + 1, ErrSchemaTooNew}} {
		t.Run(fmt.Sprintf("version %d", tc.version), func(t *testing.T) {
			path := populatedClosedStore(t)
			db := rawStore(t, path)
			execRaw(t, db, fmt.Sprintf("PRAGMA user_version = %d", tc.version))
			closeRaw(t, db)
			assertNoWALOrSHM(t, path)
			assertMigrationRefusedUnchanged(t, path, tc.want)
			assertNoWALOrSHM(t, path)
		})
	}
}

func TestOpenRejectsOrphanedRightsReferences(t *testing.T) {
	for _, row := range []struct{ name, table, project, agent string }{
		{"owner missing project", "owners", "missing", "alice"},
		{"owner missing agent", "owners", "project", "missing"},
		{"decision missing project", "decisions", "missing", "alice"},
		{"decision missing proposer", "decisions", "project", "missing"},
	} {
		t.Run(row.name, func(t *testing.T) {
			s, _, path := projectStore(t)
			register(t, s, "alice")
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			db := rawStore(t, path)
			statement := `INSERT INTO owners (project_id, target, agent_id) VALUES (?, 'state', ?)`
			if row.table == "decisions" {
				statement = `INSERT INTO decisions (id, project_id, text, status, proposed_by, created_at)
					VALUES ('dec_example', ?, 'A proposal', 'proposed', ?, 1)`
			}
			if _, err := db.Exec(statement, row.project, row.agent); err != nil {
				t.Fatal(err)
			}
			closeRaw(t, db)
			assertMigrationRefusedUnchanged(t, path, ErrCorrupt)
		})
	}
}

func TestOpenConcurrentV1Migration(t *testing.T) {
	var migrations atomic.Int32
	testHookMigrated = func() { migrations.Add(1) }
	t.Cleanup(func() { testHookMigrated = nil })
	path := populatedV1Store(t)
	db := rawStore(t, path)
	before := snapshotV1Rows(t, db)
	closeRaw(t, db)
	type result struct {
		store *Store
		err   error
	}
	start := make(chan struct{})
	results := make(chan result, 8)
	for range 8 {
		go func() {
			<-start
			s, err := Open(path, Options{})
			results <- result{s, err}
		}()
	}
	close(start)
	var stores []*Store
	for range 8 {
		got := <-results
		if got.err != nil {
			t.Errorf("concurrent migration: %v", got.err)
			continue
		}
		stores = append(stores, got.store)
		t.Cleanup(func() { _ = got.store.Close() })
		if got.store.Created() {
			t.Error("concurrent migration reported fresh creation")
		}
	}
	if len(stores) != 8 {
		t.Fatalf("only %d of 8 concurrent opens succeeded", len(stores))
	}
	for _, s := range stores {
		assertCurrentStore(t, s)
		if after := snapshotV1Rows(t, s.db); !reflect.DeepEqual(before, after) {
			t.Fatal("concurrent migration changed v1 data")
		}
	}
	if got := migrations.Load(); got != 1 {
		t.Fatalf("committed migrations = %d, want 1", got)
	}
	// Exact validation rules out duplicate or partially installed schema
	// objects, and all eight handles must observe the same completed upgrade.
	for _, s := range stores {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := validateExisting(path); err != nil {
		t.Fatal(err)
	}
}

func TestOpenConcurrentV1MigrationProcesses(t *testing.T) {
	path := populatedV1Store(t)
	db := rawStore(t, path)
	before := snapshotV1Rows(t, db)
	closeRaw(t, db)
	migrations := 0
	// The shared barrier releases 12 independent OS processes only after all
	// have started. Their committed-migration hooks count actual upgrades.
	for _, output := range runMaintenanceGroup(t, "migrate", path) {
		if strings.Count(output, fmt.Sprintf("opened=v%d\n", schemaVersion)) != 1 {
			t.Fatalf("missing successful v2 open: %s", output)
		}
		migrations += strings.Count(output, "migrated=true\n")
	}
	if migrations != 1 {
		t.Fatalf("committed migrations = %d, want 1", migrations)
	}
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	assertCurrentStore(t, s)
	if after := snapshotV1Rows(t, s.db); !reflect.DeepEqual(before, after) {
		t.Fatal("multi-process migration changed v1 data or sequence counters")
	}
}

// Leave raw v1 changes committed in the WAL without checkpointing them. The
// parent can remove or empty SHM to exercise the read-only validation snapshot.
func TestV1MigrationCrashHelper(t *testing.T) {
	path := os.Getenv("SPS2_V1_CRASH_PATH")
	if path == "" {
		return
	}
	db := rawStore(t, path)
	execRaw(t, db, `PRAGMA journal_mode = WAL; PRAGMA wal_autocheckpoint = 0`)
	execRaw(t, db, `INSERT INTO projects (id, title, created_at, updated_at)
		VALUES ('uncheckpointed', 'Written to the v1 WAL', 1, 1)`)
	if os.Getenv("SPS2_V1_CRASH_DAMAGE") == "corrupt" {
		execRaw(t, db, `UPDATE projects SET version = 1 WHERE id = 'project'`)
	}
	os.Exit(0)
}

func TestOpenV1MigrationWithWAL(t *testing.T) {
	for _, shm := range []string{"present", "absent", "empty"} {
		for _, damage := range []string{"clean", "corrupt"} {
			t.Run(damage+"/SHM="+shm, func(t *testing.T) {
				path := populatedV1Store(t)
				snapshots := t.TempDir()
				t.Setenv("TMPDIR", snapshots)
				cmd := exec.Command(os.Args[0], "-test.run=^TestV1MigrationCrashHelper$")
				cmd.Env = append(os.Environ(), "SPS2_V1_CRASH_PATH="+path, "SPS2_V1_CRASH_DAMAGE="+damage)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("v1 crash helper: %v: %s", err, output)
				}
				switch shm {
				case "absent":
					if err := os.Remove(path + "-shm"); err != nil {
						t.Fatal(err)
					}
				case "empty":
					if err := os.Truncate(path+"-shm", 0); err != nil {
						t.Fatal(err)
					}
				}
				// Final SPS-1 lets SQLite rebuild derived SHM after a crash.
				// DB, WAL, journal, and marker bytes must remain unchanged.
				before := diskHashes(t, path)
				if damage == "corrupt" {
					assertRefusedUnchanged(t, path, ErrCorrupt)
				} else {
					if err := validateExisting(path); err != nil {
						t.Fatal(err)
					}
					if after := diskHashes(t, path); !reflect.DeepEqual(before, after) {
						t.Fatal("validating v1 WAL changed store contents")
					}
					s, err := Open(path, Options{})
					if err != nil {
						t.Fatal(err)
					}
					defer s.Close()
					assertCurrentStore(t, s)
					if s.Created() || mustGet(t, s, "project").Project.Version != 3 ||
						mustGet(t, s, "uncheckpointed").Project.Title != "Written to the v1 WAL" {
						t.Fatal("migration lost committed v1 WAL rows or reported fresh creation")
					}
				}
				if entries, err := os.ReadDir(snapshots); err != nil || len(entries) != 0 {
					t.Fatalf("validation snapshots remain: %d entries, %v", len(entries), err)
				}
			})
		}
	}
}
