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
	"sync"
	"testing"
	"time"
)

func rawStore(t *testing.T, path string) *sql.DB {
	t.Helper()
	// No recursive_triggers, foreign_keys, or schema setup from the Store.
	dsn := strings.SplitN(sqliteDSN(path), "?", 2)[0] + "?mode=rw&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func execRaw(t *testing.T, db *sql.DB, statement string) {
	t.Helper()
	if _, err := db.Exec(statement); err != nil {
		t.Fatal(err)
	}
}

func closeRaw(t *testing.T, db *sql.DB) {
	t.Helper()
	execRaw(t, db, `PRAGMA wal_checkpoint(TRUNCATE)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func populatedClosedStore(t *testing.T) string {
	t.Helper()
	s, _, path := projectStore(t)
	mustPut(t, s, request("state", "first historical body", 0))
	mustPut(t, s, request("state", "second historical body", 1))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func diskHashes(t *testing.T, path string) map[string][32]byte {
	t.Helper()
	hashes := make(map[string][32]byte)
	for _, suffix := range []string{"", "-wal", "-journal", ".created"} {
		data, err := os.ReadFile(path + suffix)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		hashes[suffix] = sha256.Sum256(data)
	}
	return hashes
}

func assertRefusedUnchanged(t *testing.T, path string, want error) error {
	t.Helper()
	before := diskHashes(t, path)
	s, err := Open(path, Options{})
	if s != nil {
		_ = s.Close()
		t.Fatal("refused Open returned a Store")
	}
	if !errors.Is(err, want) {
		t.Fatalf("Open = %v, want %v", err, want)
	}
	for _, text := range []string{"historical body", "SELECT", "CREATE", "untrusted schema text"} {
		if strings.Contains(err.Error(), text) {
			t.Fatal("Open error disclosed file contents")
		}
	}
	if after := diskHashes(t, path); !reflect.DeepEqual(after, before) {
		t.Fatal("refused Open changed database, WAL, journal, or marker bytes/existence")
	}
	return err
}

func TestOpenRefusalWithNonHotJournal(t *testing.T) {
	for _, tc := range []struct {
		name, mutation string
		want           error
	}{
		{"zero version", `PRAGMA user_version = 0`, ErrCorrupt},
		{"future version", `PRAGMA user_version = 5`, ErrSchemaTooNew},
		{"missing table", `DROP TABLE outbox`, ErrCorrupt},
		{"inconsistent contents", `UPDATE projects SET version = 3`, ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := populatedClosedStore(t)
			db := rawStore(t, path)
			execRaw(t, db, tc.mutation)
			closeRaw(t, db)
			// A checkpointed, closed database retains WAL format in its header,
			// but has no WAL or SHM. SQLite ignores this non-hot journal, so
			// mode=ro alone can create a WAL before rejecting the database.
			for _, suffix := range []string{"-wal", "-shm"} {
				if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
					t.Fatalf("expected absent %s before Open, got %v", suffix, err)
				}
			}
			if err := os.WriteFile(path+"-journal", make([]byte, 4096), 0o600); err != nil {
				t.Fatal(err)
			}
			assertRefusedUnchanged(t, path, tc.want)
			if _, err := os.Stat(path + "-shm"); !os.IsNotExist(err) {
				t.Fatalf("refused Open created SHM: %v", err)
			}
		})
	}
}

func TestOpenRollbackJournal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first byte
	}{
		{"non-hot", 0},
		{"potentially hot", 0xd9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := populatedClosedStore(t)
			journal := make([]byte, 4096)
			journal[0] = tc.first
			if err := os.WriteFile(path+"-journal", journal, 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.first != 0 {
				// Immutable mode must never conceal a possible recovery need,
				// even if the main database alone would pass validation.
				assertRefusedUnchanged(t, path, ErrCorrupt)
				return
			}
			// The non-hot journal must not stop normal validation or writes.
			s, err := Open(path, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if s.Created() {
				t.Fatal("existing store reported schema creation")
			}
			got := mustGet(t, s, "project")
			if got.Project.Version != 2 || got.Sections[0].Body != "second historical body" {
				t.Fatal("Open lost checkpointed history")
			}
			mustPut(t, s, request("state", "normal subsequent write", 2))
		})
	}
}

func TestOpenCreationAndMarker(t *testing.T) {
	s, clock, path := openTestStore(t)
	if !s.Created() {
		t.Fatal("first Open did not report creation")
	}
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("user_version = %d, %v", version, err)
	}
	marker, err := os.ReadFile(path + ".created")
	want := "projectstate store created\n" + clock.now().UTC().Format(time.RFC3339) + "\n"
	if err != nil || string(marker) != want {
		t.Fatalf("unexpected creation marker: %v", err)
	}
	fi, err := os.Stat(path + ".created")
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("marker permissions: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, removeMarker := range []bool{false, true} {
		if removeMarker {
			if err := os.Remove(path + ".created"); err != nil {
				t.Fatal(err)
			}
		}
		s, err = Open(path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if s.Created() {
			t.Fatal("existing store reported creation")
		}
		if _, err := os.Stat(path + ".created"); err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	}
}

func TestOpenRejectsSchemaDamage(t *testing.T) {
	for _, object := range schemaObjects {
		t.Run("drop "+object.name, func(t *testing.T) {
			path := populatedClosedStore(t)
			db := rawStore(t, path)
			execRaw(t, db, "DROP "+strings.ToUpper(object.kind)+" "+object.name)
			closeRaw(t, db)
			assertRefusedUnchanged(t, path, ErrCorrupt)
		})
	}
	for _, tc := range []struct {
		name, statement string
		want            error
	}{
		{"weakened changes", `CREATE TABLE weakened AS SELECT * FROM changes;
			DROP TABLE changes; ALTER TABLE weakened RENAME TO changes`, ErrCorrupt},
		{"changed trigger", `DROP TRIGGER changes_no_update;
			CREATE TRIGGER changes_no_update BEFORE UPDATE ON changes
			BEGIN SELECT RAISE(ABORT, 'untrusted schema text'); END`, ErrCorrupt},
		{"extra trigger", `CREATE TRIGGER extra AFTER INSERT ON changes BEGIN SELECT 1; END`, ErrCorrupt},
		{"extra index", `CREATE INDEX extra ON projects(title)`, ErrCorrupt},
		{"renamed index", `DROP INDEX outbox_pending; CREATE INDEX other_pending ON outbox(state, id)`, ErrCorrupt},
		{"zero version", `PRAGMA user_version = 0`, ErrCorrupt},
		{"negative version", `PRAGMA user_version = -1`, ErrCorrupt},
		{"future version", `PRAGMA user_version = 5`, ErrSchemaTooNew},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := populatedClosedStore(t)
			db := rawStore(t, path)
			execRaw(t, db, tc.statement)
			closeRaw(t, db)
			// Invalid older stores must not get a replacement marker either.
			if err := os.Remove(path + ".created"); err != nil {
				t.Fatal(err)
			}
			assertRefusedUnchanged(t, path, tc.want)
		})
	}
	t.Run("unrelated objects", func(t *testing.T) {
		path := populatedClosedStore(t)
		db := rawStore(t, path)
		execRaw(t, db, `CREATE TABLE zz_other (id INTEGER); CREATE INDEX zz_index ON zz_other(id);
			CREATE TRIGGER zz_trigger AFTER INSERT ON zz_other BEGIN SELECT 1; END`)
		closeRaw(t, db)
		s, err := Open(path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	})
}

func TestOpenLostStore(t *testing.T) {
	for _, emptyDB := range []bool{false, true} {
		for _, suffix := range []string{"-wal", "-shm", "-journal", ".created"} {
			t.Run(fmt.Sprintf("empty=%v evidence=%s", emptyDB, suffix), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "state.db")
				if emptyDB {
					if err := os.WriteFile(path, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				evidence := []byte("recovery evidence must stay untouched")
				if suffix == ".created" {
					evidence = nil // Presence alone counts, even with no content.
				}
				if err := os.WriteFile(path+suffix, evidence, 0o600); err != nil {
					t.Fatal(err)
				}
				assertRefusedUnchanged(t, path, ErrStoreLost)
				got, err := os.ReadFile(path + suffix)
				if err != nil || string(got) != string(evidence) {
					t.Fatal("lost-store evidence was touched")
				}
				if !emptyDB {
					if _, err := os.Stat(path); !os.IsNotExist(err) {
						t.Fatal("lost database was recreated")
					}
				}
			})
		}
	}
	t.Run("zero bytes without evidence", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state.db")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := Open(path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if !s.Created() {
			t.Fatal("empty store was not created")
		}
	})
	for _, keepWAL := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleted existing database keep WAL=%v", keepWAL), func(t *testing.T) {
			path := populatedClosedStore(t)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if keepWAL {
				if err := os.Remove(path + ".created"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path+"-wal", []byte("retained WAL evidence"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			assertRefusedUnchanged(t, path, ErrStoreLost)
		})
	}
}

func withDisabledTrigger(t *testing.T, db *sql.DB, name, mutation string) {
	t.Helper()
	for _, object := range schemaObjects {
		if object.kind == "trigger" && object.name == name {
			execRaw(t, db, "DROP TRIGGER "+name)
			execRaw(t, db, mutation)
			execRaw(t, db, object.statement)
			return
		}
	}
	t.Fatalf("unknown test trigger %s", name)
}

func TestOpenRejectsInconsistentContents(t *testing.T) {
	for _, tc := range []struct {
		name, trigger, mutation string
	}{
		{"project rolled back", "", `UPDATE projects SET version = 1`},
		{"project advanced", "", `UPDATE projects SET version = 3`},
		{"section rolled back", "", `UPDATE sections SET version = 1`},
		{"section body edited", "", `UPDATE sections SET body = 'edited historical body'`},
		{"section actor edited", "", `UPDATE sections SET actor = 'other'`},
		{"section timestamp edited", "", `UPDATE sections SET ts = ts + 1`},
		{"outbox row deleted", "", `DELETE FROM outbox WHERE change_seq = 1`},
		{"outbox version edited", "", `UPDATE outbox SET project_version = 999 WHERE change_seq = 1`},
		{"outbox actor edited", "", `UPDATE outbox SET actor = 'other' WHERE change_seq = 1`},
		{"outbox timestamp edited", "", `UPDATE outbox SET created_at = created_at + 1 WHERE change_seq = 1`},
		{"change actor edited", "changes_no_update", `UPDATE changes SET actor = 'other' WHERE seq = 1`},
		{"change timestamp edited", "changes_no_update", `UPDATE changes SET ts = ts + 1 WHERE seq = 1`},
		{"outbox project edited", "", `INSERT INTO projects (id, title, created_at, updated_at) VALUES ('other', 'Other', 0, 0);
			UPDATE outbox SET project_id = 'other' WHERE change_seq = 1`},
		{"outbox section edited", "", `UPDATE outbox SET section = 'owners' WHERE change_seq = 1`},
		{"extra outbox row", "", `INSERT INTO outbox (change_seq, project_id, section, project_version, actor, created_at)
			VALUES (999, 'project', 'state', 999, 'operator', 0)`},
		{"negative outbox attempts", "", `PRAGMA ignore_check_constraints = ON; UPDATE outbox SET attempts = -1`},
		{"nonnumeric outbox attempts", "", `UPDATE outbox SET attempts = 'invalid'`},
		{"invalid outbox state", "", `PRAGMA ignore_check_constraints = ON; UPDATE outbox SET state = 'unknown'`},
		{"section deleted", "", `DELETE FROM sections`},
		{"hash mismatch", "changes_no_update", `UPDATE changes SET body_sha256 = 'wrong' WHERE project_version = 1`},
		{"project version gap", "changes_no_update", `UPDATE changes SET project_version = 3 WHERE project_version = 2;
			UPDATE projects SET version = 3`},
		{"section chain", "changes_no_update", `UPDATE changes SET from_version = 1, to_version = 2 WHERE project_version = 1`},
		{"missing history", "history_no_delete", `DELETE FROM section_history WHERE version = 1`},
		{"extra history", "", `INSERT INTO section_history SELECT project_id, section, 3, body, actor, ts FROM section_history WHERE version = 2;
			UPDATE sections SET version = 3`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := populatedClosedStore(t)
			db := rawStore(t, path)
			if tc.trigger != "" {
				withDisabledTrigger(t, db, tc.trigger, tc.mutation)
			} else {
				execRaw(t, db, tc.mutation)
			}
			// Check both a live WAL-backed refusal and a checkpointed refusal.
			assertRefusedUnchanged(t, path, ErrCorrupt)
			closeRaw(t, db)
			assertRefusedUnchanged(t, path, ErrCorrupt)
		})
	}
}

func TestOpenManyWritesAndReverts(t *testing.T) {
	s, _, path := projectStore(t)
	for _, section := range []string{"state", "state/1", "owners", "open_items", "decisions"} {
		for i := uint64(0); i < 25; i++ {
			mustPut(t, s, request(section, fmt.Sprintf("body %d", i), i))
		}
		for i := uint64(25); i < 35; i++ {
			if _, _, err := s.Revert(ctx, RevertRequest{ProjectID: "project", Section: section,
				ToVersion: i%2 + 1, BasedOn: i, Actor: "operator"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := s.CreateProject(ctx, "empty", "No changes", "operator"); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
}

func TestSecretScanAllText(t *testing.T) {
	s, _, _ := projectStore(t)
	mustPut(t, s, request("state", "first body", 0))
	mustPut(t, s, request("state", "second body", 1))
	for _, sample := range []struct{ name, token string }{
		{"sk-", "sk-" + strings.Repeat("a", 24)},
		{"github_pat_", "github_pat_" + strings.Repeat("a", 24)},
		{"glpat-", "glpat-" + strings.Repeat("a", 24)},
		{"agent key", register(t, s, "secret-scan-test")},
	} {
		token := sample.token
		for _, field := range []string{"put summary", "revert summary", "title", "body", "create actor", "create project", "put actor", "put project", "revert actor", "revert project"} {
			t.Run(sample.name+"/"+field, func(t *testing.T) {
				before, counts := mustGet(t, s, "project"), rowCounts(t, s)
				var err error
				switch field {
				case "create actor":
					_, err = s.CreateProject(ctx, "new-project", "title", token)
				case "create project":
					_, err = s.CreateProject(ctx, token, "title", "operator")
				case "put actor", "put project":
					r := request("state", "third body", 2)
					if field == "put actor" {
						r.Actor = token
					} else {
						r.ProjectID = token
					}
					_, _, err = s.PutSection(ctx, r)
				case "revert actor", "revert project":
					r := RevertRequest{ProjectID: "project", Section: "state", ToVersion: 1, BasedOn: 2, Actor: "operator"}
					if field == "revert actor" {
						r.Actor = token
					} else {
						r.ProjectID = token
					}
					_, _, err = s.Revert(ctx, r)
				case "put summary":
					r := request("state", "third body", 2)
					r.Summary = token
					_, _, err = s.PutSection(ctx, r)
				case "revert summary":
					_, _, err = s.Revert(ctx, RevertRequest{ProjectID: "project", Section: "state", ToVersion: 1,
						BasedOn: 2, Actor: "operator", Summary: token})
				case "title":
					_, err = s.CreateProject(ctx, "new-project", token, "operator")
				case "body":
					_, _, err = s.PutSection(ctx, request("state", token, 2))
				}
				if !errors.Is(err, ErrSecretLike) || strings.Contains(err.Error(), token) {
					t.Fatal("secret-shaped text was not safely rejected")
				}
				assertUnchanged(t, s, before, counts)
			})
		}
	}
}

func logHash(t *testing.T, db *sql.DB, table string) [32]byte {
	t.Helper()
	order := "seq"
	if table == "section_history" {
		order = "project_id, section, version"
	}
	rows, err := db.Query("SELECT * FROM " + table + " ORDER BY " + order)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	for rows.Next() {
		values := make([]any, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(hash, "%#v\n", values)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var sum [32]byte
	copy(sum[:], hash.Sum(nil))
	return sum
}

func TestReplaceWithoutRecursiveTriggers(t *testing.T) {
	path := populatedClosedStore(t)
	db := rawStore(t, path)
	var recursive int
	if err := db.QueryRow(`PRAGMA recursive_triggers`).Scan(&recursive); err != nil || recursive != 0 {
		t.Fatalf("plain connection recursive_triggers = %d, %v", recursive, err)
	}
	beforeChanges := logHash(t, db, "changes")
	beforeHistory := logHash(t, db, "section_history")
	for _, statement := range []string{
		`INSERT OR REPLACE INTO changes SELECT seq, project_id, section, from_version, to_version,
			project_version, actor, 'attempted overwrite', body_sha256, imported, revert_of, ts FROM changes WHERE seq = 1`,
		// A new seq can still collide with the unique project/version key.
		`REPLACE INTO changes SELECT 1000, project_id, section, from_version, to_version,
			project_version, actor, summary, body_sha256, imported, revert_of, ts FROM changes WHERE seq = 1`,
		`REPLACE INTO section_history SELECT project_id, section, version, 'attempted overwrite', actor, ts
			FROM section_history WHERE version = 1`,
	} {
		if _, err := db.Exec(statement); err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Fatalf("plain connection replacement = %v", err)
		}
		if logHash(t, db, "changes") != beforeChanges || logHash(t, db, "section_history") != beforeHistory {
			t.Fatal("rejected replacement changed a log row")
		}
	}
	// A new composite key must not bypass the history guard by colliding
	// with an implicit rowid. WITHOUT ROWID removes all three aliases from
	// history; changes aliases still refer to the guarded INTEGER PRIMARY KEY.
	for _, verb := range []string{"INSERT OR REPLACE", "REPLACE"} {
		for _, alias := range []string{"rowid", "_rowid_", "oid"} {
			for _, table := range []string{"section_history", "changes"} {
				t.Run(verb+"/"+table+"/"+alias, func(t *testing.T) {
					statement := fmt.Sprintf(`%s INTO section_history
						(%s, project_id, section, version, body, actor, ts)
						VALUES (1, 'project', 'owners', 1, 'attempted overwrite', 'operator', 0)`, verb, alias)
					wantError := "has no column named " + alias
					if table == "changes" {
						statement = fmt.Sprintf(`%s INTO changes
							(%s, project_id, section, from_version, to_version, project_version,
							actor, summary, body_sha256, imported, revert_of, ts)
							SELECT 1, project_id, section, from_version, to_version, 3,
							actor, summary, body_sha256, imported, revert_of, ts FROM changes WHERE seq = 1`, verb, alias)
						wantError = "immutable"
					}
					if _, err := db.Exec(statement); err == nil || !strings.Contains(err.Error(), wantError) {
						t.Fatalf("rowid replacement = %v, want %q", err, wantError)
					}
					if logHash(t, db, "changes") != beforeChanges || logHash(t, db, "section_history") != beforeHistory {
						t.Fatal("rejected rowid replacement changed a log row")
					}
				})
			}
		}
	}
	closeRaw(t, db)
	// Full consistency validation also proves that history and hashes survived.
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := mustGet(t, s, "project")
	if got.Project.Version != 2 || len(got.Recent) != 2 || got.Recent[1].Seq != 1 || got.Sections[0].Body != "second historical body" {
		t.Fatal("replacement altered existing rows")
	}
	mustPut(t, s, request("state", "normal subsequent write", 2))
}

func TestConcurrentFreshOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	start := make(chan struct{})
	type result struct {
		store *Store
		err   error
	}
	results := make(chan result, 8)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			s, err := Open(path, Options{})
			results <- result{s, err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	created := 0
	for r := range results {
		if r.err != nil {
			t.Errorf("concurrent Open: %v", r.err)
			continue
		}
		if r.store.Created() {
			created++
		}
		_ = r.store.Close()
	}
	if created != 1 {
		t.Fatalf("created = %d, want 1", created)
	}
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
}

func TestOpenValidatesLiveWAL(t *testing.T) {
	s, _, path := projectStore(t)
	mustPut(t, s, request("state", "history still in WAL", 0))
	// A second Open must see committed WAL rows, not just the main file.
	other, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := mustGet(t, other, "project")
	if got.Project.Version != 1 || got.Sections[0].Body != "history still in WAL" {
		t.Fatal("Open ignored live WAL contents")
	}
	_ = other.Close()
	execRaw(t, s.db, `UPDATE projects SET version = 2`)
	assertRefusedUnchanged(t, path, ErrCorrupt)
}

// Exit without Close to leave the same WAL/SHM state as a killed writer.
func TestOpenCrashHelper(t *testing.T) {
	path := os.Getenv("SPS1_CRASH_PATH")
	if path == "" {
		return
	}
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProject(ctx, "project", "Crash test", "operator"); err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, request("state", "uncheckpointed history", 0))
	switch os.Getenv("SPS1_CRASH_DAMAGE") {
	case "corrupt":
		execRaw(t, s.db, `UPDATE projects SET version = 2`)
	case "checkpointed":
		execRaw(t, s.db, `UPDATE projects SET version = 2`)
		execRaw(t, s.db, `PRAGMA wal_checkpoint(TRUNCATE)`)
	case "schema":
		execRaw(t, s.db, `DROP TABLE outbox`)
	case "future":
		execRaw(t, s.db, `PRAGMA user_version = 5`)
	case "journal":
		if err := os.WriteFile(path+"-journal", []byte{0xd9}, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	os.Exit(0)
}

func TestOpenAfterAbruptExit(t *testing.T) {
	for _, shm := range []string{"present", "absent", "empty"} {
		for _, damage := range []string{"clean", "corrupt", "checkpointed", "lost", "schema", "future", "journal"} {
			t.Run(damage+"/SHM="+shm, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "state.db")
				snapshots := t.TempDir()
				t.Setenv("TMPDIR", snapshots)
				cmd := exec.Command(os.Args[0], "-test.run=^TestOpenCrashHelper$")
				cmd.Env = append(os.Environ(), "SPS1_CRASH_PATH="+path, "SPS1_CRASH_DAMAGE="+damage)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("crash helper: %v: %s", err, output)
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
				// Validation must not use temporary snapshot copies.
				defer func() {
					entries, err := os.ReadDir(snapshots)
					if err != nil || len(entries) != 0 {
						t.Fatalf("validation snapshot cleanup: %d entries, %v", len(entries), err)
					}
				}()
				// SHM is a derived WAL index. SQLite may rebuild it during
				// validation, including on refusal. diskHashes still checks every
				// durable file's bytes and existence, including WAL and journal.

				if damage == "lost" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					if err := os.Remove(path + ".created"); err != nil {
						t.Fatal(err)
					}
					assertRefusedUnchanged(t, path, ErrStoreLost)
					return
				}
				if damage != "clean" {
					want, reason := ErrCorrupt, "project version mismatch"
					if damage == "schema" {
						reason = "missing table outbox"
					} else if damage == "future" {
						want, reason = ErrSchemaTooNew, ""
					} else if damage == "journal" {
						reason = "rollback journal may require recovery"
					}
					if err := assertRefusedUnchanged(t, path, want); !strings.HasSuffix(err.Error(), reason) {
						t.Fatalf("validation did not inspect WAL-backed contents: %v", err)
					}
					return
				}
				// Validate separately to prove that even a successful read leaves
				// the source files intact before Open enables normal writes.
				before := diskHashes(t, path)
				if err := validateExisting(path); err != nil {
					t.Fatal(err)
				}
				if after := diskHashes(t, path); !reflect.DeepEqual(after, before) {
					t.Fatal("successful validation changed source files")
				}
				s, err := Open(path, Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				got := mustGet(t, s, "project")
				if got.Project.Version != 1 || got.Sections[0].Body != "uncheckpointed history" || s.Created() {
					t.Fatal("Open lost committed WAL history after abrupt exit")
				}
				mustPut(t, s, request("state", "write after WAL recovery", 1))
			})
		}
	}
}
