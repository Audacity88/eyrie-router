package projectstate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func corrupt(reason string) error { return fmt.Errorf("%w: %s", ErrCorrupt, reason) }

func openStore(path string, opts Options) (*Store, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	path, err := resolvePath(path)
	if err != nil {
		return nil, err
	}
	if err := checkAncestry(filepath.Dir(path)); err != nil {
		return nil, err
	}
	// Open and Close share a short exclusive maintenance lock. SQLite
	// transactions serialize writes; idle Stores do not hold this lock.
	deadline := time.Now().Add(maintenanceTimeout)
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	keepDir := false
	gate := &connectionGate{dir: dir}
	defer func() {
		_ = gate.release(!keepDir)
	}()
	if err := gate.take(deadline); err != nil {
		return nil, err
	}

	fresh, err := classifyStore(path)
	if err != nil {
		return nil, err
	}
	var version int
	if !fresh {
		if err := retryMaintenance(deadline, func() error {
			var err error
			version, err = existingVersion(path)
			return err
		}); err != nil {
			return nil, err
		}
	}
	// Only validated or genuinely new stores reach file creation, chmod, or
	// journal-mode configuration. A schema/content refusal is read-only.
	if err := securePaths(path); err != nil {
		return nil, err
	}
	db, err := openMaintenanceDB(sqliteDSN(path), gate)
	if err != nil {
		return nil, validationError("cannot open database", err)
	}
	db.SetMaxOpenConns(1)
	readDB, err := openMaintenanceDB(readDSN(path), gate)
	if err != nil {
		_ = db.Close()
		return nil, validationError("cannot open read pool", err)
	}
	// A separate pool keeps reads independent of a writer waiting on SQLite.
	// Open lazily: no read handle may bypass preflight/schema preparation.
	readDB.SetMaxOpenConns(4)
	readDB.SetMaxIdleConns(4)
	s := &Store{path: path, db: db, readDB: readDB, now: opts.Now, maintenance: gate}
	ok := false
	defer func() {
		if !ok {
			_ = readDB.Close()
			_ = db.Close()
		}
	}()
	if fresh || version < schemaVersion {
		// Retry the entire transaction, rolling back partial DDL before each
		// attempt. Migration shares Open's maintenance lock and retry budget.
		if err := retryMaintenance(deadline, func() error {
			var err error
			s.created, err = prepareSchema(db, fresh)
			return err
		}); err != nil {
			return nil, err
		}
	} else if err := retryMaintenance(deadline, db.Ping); err != nil {
		return nil, validationError("cannot open validated database", err)
	}
	if err := createMarker(path, s.now().UTC()); err != nil {
		return nil, err
	}
	ok, keepDir = true, true
	return s, nil
}

// classifyStore never creates, removes, or changes a file. In particular it
// must run before SQLite can recover or discard orphaned journals.
func classifyStore(path string) (bool, error) {
	var nonemptyDB, evidence bool
	for _, suffix := range []string{"", "-wal", "-shm", "-journal", ".created"} {
		fi, err := os.Lstat(path + suffix)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !fi.Mode().IsRegular() {
			return false, errors.New("projectstate: database or side file is not a regular file")
		}
		if suffix == "" {
			nonemptyDB = fi.Size() > 0
		} else if suffix == ".created" || fi.Size() > 0 {
			evidence = true
		}
	}
	if !nonemptyDB && evidence {
		return false, ErrStoreLost
	}
	return !nonemptyDB, nil
}

func createMarker(path string, now time.Time) error {
	fd, err := syscall.Open(path+".created", syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if errors.Is(err, syscall.EEXIST) {
		return nil // classifyStore and securePaths checked this existing file.
	}
	if err != nil {
		return fmt.Errorf("projectstate: create marker: %w", err)
	}
	f := os.NewFile(uintptr(fd), path+".created")
	defer f.Close()
	if _, err := f.WriteString("projectstate store created\n" + now.Format(time.RFC3339) + "\n"); err != nil {
		return err
	}
	return f.Sync()
}

func validateExisting(path string) error {
	_, err := existingVersion(path)
	return err
}

// existingVersion returns the version validated in the read-only snapshot.
// Keep picker's WAL recovery and immutable-mode rules for all supported versions.
func existingVersion(path string) (int, error) {
	if err := checkRollbackJournal(path); err != nil {
		return 0, err
	}
	// mode=ro never writes or checkpoints database/WAL contents. SQLite may
	// rebuild SHM, its derived index, using its normal recovery locks. Requiring
	// readonly_shm would prevent recovery of a healthy stale index after SIGKILL.
	dsn := strings.SplitN(sqliteDSN(path), "?", 2)[0] + "?mode=ro&_pragma=busy_timeout(100)&_pragma=query_only(1)"
	// With no WAL, immutable mode prevents even creation of an empty WAL on
	// refusal. The maintenance lock also guards physical connection disposal and
	// reconnection, so a live Store with no WAL cannot recreate it or write until
	// validation finishes. Never ignore an existing WAL.
	if _, err := os.Lstat(path + "-wal"); os.IsNotExist(err) {
		dsn += "&immutable=1"
	} else if err != nil {
		return 0, validationError("cannot inspect WAL", err)
	}
	return validateReadOnly(dsn)
}

// testHookValidation lets tests pause an Open while its maintenance lock is held.
var testHookValidation func()

func validateReadOnly(dsn string) (int, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return 0, validationError("cannot open database for validation", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, validationError("cannot begin validation", err)
	}
	defer tx.Rollback()
	if testHookValidation != nil {
		testHookValidation()
	}
	if err := validateStore(tx); err != nil {
		return 0, err
	}
	return storeVersion(tx)
}

// SQLite ignores a rollback journal with an absent or zero first byte, even
// when the file is nonempty. Such a journal must not disable immutable mode:
// mode=ro can otherwise create a WAL before validation refuses the store.
// Refuse a potentially hot journal instead of ignoring it with immutable mode
// or asking SQLite to recover it. Read only the byte needed for this decision.
func checkRollbackJournal(path string) error {
	f, err := os.Open(path + "-journal")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return validationError("cannot read rollback journal", err)
	}
	defer f.Close()
	var first [1]byte
	if _, err := f.Read(first[:]); err != nil && !errors.Is(err, io.EOF) {
		return validationError("cannot read rollback journal", err)
	}
	if first[0] != 0 {
		return corrupt("rollback journal may require recovery")
	}
	return nil
}

// testHookMigrated observes committed migrations, never attempts or current-version reopens.
var testHookMigrated func()

func prepareSchema(db *sql.DB, fresh bool) (bool, error) {
	// _txlock=immediate rechecks the version under SQLite's write lock, even
	// if a raw SQLite client changed the store after read-only preflight.
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return false, validationError("cannot begin schema transaction", err)
	}
	defer tx.Rollback()
	created, migrated := false, false
	if fresh {
		var count int
		if err := tx.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE substr(name, 1, 7) <> 'sqlite_'`).Scan(&count); err != nil {
			return false, validationError("cannot read schema", err)
		}
		if count == 0 {
			for _, object := range schemaObjects {
				if _, err := tx.Exec(object.statement); err != nil {
					return false, validationError("cannot create schema", err)
				}
			}
			if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
				return false, validationError("cannot set schema version", err)
			}
			created = true
		}
	}
	if !created {
		version, err := storeVersion(tx)
		if err != nil {
			return false, err
		}
		if err := migrateSchema(tx); err != nil {
			return false, err
		}
		migrated = version < schemaVersion
	}
	if err := validateCurrentStore(tx); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, validationError("cannot commit schema transaction", err)
	}
	if migrated && testHookMigrated != nil {
		testHookMigrated()
	}
	return created, nil
}

// migrateSchema runs only after read-only preflight, under BEGIN IMMEDIATE.
// DDL, version advancement, and full current-schema validation share the transaction.
// The caller rolls it back on every error, preserving the old store.
func migrateSchema(tx *sql.Tx) error {
	version, err := storeVersion(tx)
	if err != nil {
		return err
	}
	// Validate the complete old schema again while holding the write lock.
	if err := validateStore(tx); err != nil {
		return err
	}
	if version == 1 {
		for _, object := range rightsSchemaObjects {
			if _, err := tx.Exec(object.statement); err != nil {
				return validationError("cannot migrate schema", err)
			}
		}
		if _, err := tx.Exec("PRAGMA user_version = 2"); err != nil {
			return validationError("cannot set schema version", err)
		}
		if err := validateStore(tx); err != nil {
			return err
		}
		version = 2
	}
	if version == 2 {
		for _, object := range notificationSchemaObjects {
			if _, err := tx.Exec(object.statement); err != nil {
				return validationError("cannot migrate notification schema", err)
			}
		}
		// V2 system-rendered decisions retain only the audit actor "eyrie".
		// Do not invent an initiating writer or wake an author for old work.
		// Exclude that backlog atomically; immutable audit history is untouched.
		if _, err := tx.Exec(`INSERT INTO notify_processed(outbox_id) SELECT id FROM outbox WHERE state='pending' AND section='decisions' AND actor='eyrie'`); err != nil {
			return validationError("cannot exclude unattributed notification backlog", err)
		}
		if err := finalizeOutbox(context.Background(), tx); err != nil {
			return validationError("cannot finalize notification backlog", err)
		}
		if _, err := tx.Exec("PRAGMA user_version = 3"); err != nil {
			return validationError("cannot set schema version", err)
		}
		if err := validateStore(tx); err != nil {
			return err
		}
		version = 3
	}
	if version == 3 {
		for _, object := range workSchemaObjects {
			if _, err := tx.Exec(object.statement); err != nil {
				return validationError("cannot migrate work schema", err)
			}
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
			return validationError("cannot set schema version", err)
		}
	}
	return validateCurrentStore(tx)
}

func storeVersion(tx *sql.Tx) (int, error) {
	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return 0, validationError("cannot read schema version", err)
	}
	if version > schemaVersion {
		return 0, ErrSchemaTooNew
	}
	if version != 1 && version != 2 && version != 3 && version != schemaVersion {
		return 0, corrupt("unsupported schema version")
	}
	return version, nil
}

func validateCurrentStore(tx *sql.Tx) error {
	version, err := storeVersion(tx)
	if err != nil {
		return err
	}
	if version != schemaVersion {
		return corrupt("schema migration incomplete")
	}
	return validateStore(tx)
}

// validateStore accepts the frozen v1/v2 schemas or the complete current schema.
// It never performs DDL, including when called through the read-only path.
func validateStore(tx *sql.Tx) error {
	version, err := storeVersion(tx)
	if err != nil {
		return err
	}
	objects := schemaObjects
	if version == 1 {
		objects = schemaV1Objects
	} else if version == 2 {
		objects = schemaV2Objects
	} else if version == 3 {
		objects = schemaV3Objects
	}
	if err := validateSchema(tx, objects); err != nil {
		return err
	}
	if err := validateContents(tx); err != nil {
		return err
	}
	if version >= 3 {
		if err := validateNotificationContents(tx); err != nil {
			return err
		}
	}
	if version >= 4 {
		return validateWorkContents(tx)
	}
	return nil
}

func normalizeSQL(s string) string { return strings.Join(strings.Fields(s), " ") }

func validateSchema(tx *sql.Tx, objects []schemaObject) error {
	expected := make(map[string]schemaObject, len(objects))
	for _, object := range objects {
		expected[object.name] = object
	}
	rows, err := tx.Query(`SELECT type, name, tbl_name, sql FROM sqlite_schema`)
	if err != nil {
		return validationError("cannot read schema", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, name, table string
		var statement sql.NullString
		if err := rows.Scan(&kind, &name, &table, &statement); err != nil {
			return validationError("cannot read schema object", err)
		}
		if want, found := expected[name]; found {
			if kind != want.kind || table != want.table || !statement.Valid || normalizeSQL(statement.String) != normalizeSQL(want.statement) {
				return corrupt("changed " + want.kind + " " + want.name)
			}
			delete(expected, name)
		} else {
			// Reserve names and tables from every supported version, so v1
			// cannot conceal v2 objects among unrelated application objects.
			for _, object := range schemaObjects {
				if strings.EqualFold(name, object.name) {
					return corrupt("unexpected store object")
				}
				if object.kind == "table" && strings.EqualFold(table, object.name) {
					if kind == "index" && !statement.Valid && strings.HasPrefix(name, "sqlite_autoindex_"+object.name+"_") {
						continue // SQLite creates these from the validated table constraints.
					}
					return corrupt("unexpected object on store table")
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return validationError("cannot read schema", err)
	}
	// Iterate the trusted list to keep error reasons deterministic.
	for _, object := range objects {
		if _, missing := expected[object.name]; missing {
			return corrupt("missing " + object.kind + " " + object.name)
		}
	}
	return nil
}
