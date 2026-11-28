// Package projectstate stores shared project records, section history, and a
// body-free change outbox. The raw Store grants no rights and performs no
// authorization. Guard is the authenticated agent write boundary.
package projectstate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound      = errors.New("projectstate: project or history version not found")
	ErrExists        = errors.New("projectstate: project already exists")
	ErrBadID         = errors.New("projectstate: invalid project or actor ID")
	ErrBadTitle      = errors.New("projectstate: title must be 1..200 bytes and single line")
	ErrBadSection    = errors.New("projectstate: invalid section")
	ErrTooLarge      = errors.New("projectstate: body exceeds 32768 bytes")
	ErrBadBody       = errors.New("projectstate: body must be valid UTF-8")
	ErrBadSummary    = errors.New("projectstate: summary must be 1..200 bytes and single line")
	ErrSecretLike    = errors.New("projectstate: text resembles a secret")
	ErrNoChange      = errors.New("projectstate: body is unchanged")
	ErrStale         = errors.New("projectstate: section version is stale")
	ErrBadTransition = errors.New("projectstate: invalid outbox transition")
	ErrBusy          = errors.New("projectstate: maintenance is busy; retry the operation")
	ErrCorrupt       = errors.New("projectstate: store schema or contents failed validation")
	ErrSchemaTooNew  = errors.New("projectstate: store schema version is too new")
	ErrStoreLost     = errors.New("projectstate: store is missing but creation evidence remains")
	ErrInsecurePath  = errors.New("projectstate: directory is group- or world-writable")
)

// StaleError carries the section the caller must read before retrying. A
// missing section has its requested Name, Version 0, and an empty Body.
// Error deliberately excludes Current.Body.
type StaleError struct{ Current Section }

func (e *StaleError) Error() string { return ErrStale.Error() }
func (e *StaleError) Unwrap() error { return ErrStale }

type Options struct{ Now func() time.Time }

type Project struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Version   uint64    `json:"version"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Section struct {
	Name      string    `json:"name"`
	Body      string    `json:"body"`
	Version   uint64    `json:"version"`
	UpdatedBy string    `json:"updated_by"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Record struct {
	Project  Project   `json:"project"`
	Sections []Section `json:"sections"`
	Recent   []Change  `json:"recent"`
}

type Change struct {
	Seq            int64     `json:"seq"`
	ProjectID      string    `json:"project_id"`
	Section        string    `json:"section"`
	FromVersion    uint64    `json:"from_version"`
	ToVersion      uint64    `json:"to_version"`
	ProjectVersion uint64    `json:"project_version"`
	Actor          string    `json:"actor"`
	Summary        string    `json:"summary"`
	BodySHA256     string    `json:"body_sha256"`
	Imported       bool      `json:"imported"`
	RevertOf       uint64    `json:"revert_of"`
	TS             time.Time `json:"ts"`
}

type OutboxItem struct {
	ID             int64
	ChangeSeq      int64
	ProjectID      string
	Section        string
	ProjectVersion uint64
	Actor          string
	State          string
	Attempts       int
	CreatedAt      time.Time
}

type Store struct {
	path           string  // resolved database path, also namespaces delivery locks
	db             *sql.DB // immediate write transactions
	readDB         *sql.DB // query-only deferred transactions, independent of mu
	mu             sync.Mutex
	now            func() time.Time
	created        bool
	maintenance    *connectionGate
	closed         bool
	testApplyPhase func(string) error
}

// DefaultPath returns the default location without creating any files.
func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".eyrie", "state", "state.db"), nil
}

// Open uses the same path and file hygiene as internal/approvals. New
// directories are 0700, database files are 0600, and unsafe paths are refused.
func Open(path string, opts Options) (*Store, error) {
	return openStore(path, opts)
}

// Created reports whether this Open created the schema.
func (s *Store) Created() bool { return s.created }

// Close serializes the final checkpoint and side-file removal with validation.
// If the maintenance lock times out, the Store stays open and Close can be retried.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if err := s.maintenance.take(time.Now().Add(maintenanceTimeout)); err != nil {
		return err
	}
	readErr := s.readDB.Close()
	writeErr := s.db.Close()
	s.closed = true
	return errors.Join(readErr, writeErr, s.maintenance.release(true))
}

// URI encoding ensures SQLite opens exactly the path checked by securePaths.
func sqliteDSN(path string) string {
	u := url.URL{Scheme: "file", Path: path, OmitHost: true}
	return u.String() + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_txlock=immediate" +
		"&_pragma=foreign_keys(1)&_pragma=recursive_triggers(1)"
}

// readDSN avoids both the writer pool's BEGIN IMMEDIATE and journal-mode
// configuration. Query-only mode also prevents accidental writes through a read
// transaction. Physical opens and closes still use the maintenance connector.
func readDSN(path string) string {
	u := url.URL{Scheme: "file", Path: path, OmitHost: true}
	return u.String() + "?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)&_txlock=deferred" +
		"&_pragma=foreign_keys(1)&_pragma=recursive_triggers(1)"
}

// ListProjects returns all registered projects in ID order.
func (s *Store) ListProjects(ctx context.Context) (projects []Project, err error) {
	defer func() { err = readError(err) }()
	rows, err := s.readDB.QueryContext(ctx, `SELECT id, title, version, created_at, updated_at FROM projects ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Project, 0)
	for rows.Next() {
		var p Project
		var created, updated int64
		if err := rows.Scan(&p.ID, &p.Title, &p.Version, &created, &updated); err != nil {
			return nil, err
		}
		p.CreatedAt, p.UpdatedAt = time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
		out = append(out, p)
	}
	return out, rows.Err()
}

// Get reads the project, sections, and recent changes in one transaction, so
// another Store cannot make their versions disagree during the read.
func (s *Store) Get(ctx context.Context, projectID string) (record Record, err error) {
	defer func() { err = readError(err) }()
	if err := validateID(projectID); err != nil {
		return Record{}, err
	}
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	p, err := getProject(ctx, tx, projectID)
	if err != nil {
		return Record{}, err
	}
	out := Record{Project: p}
	rows, err := tx.QueryContext(ctx, `SELECT section, body, version, actor, ts FROM sections WHERE project_id = ?`, projectID)
	if err != nil {
		return Record{}, err
	}
	for rows.Next() {
		section, err := scanSection(rows)
		if err != nil {
			_ = rows.Close()
			return Record{}, err
		}
		out.Sections = append(out.Sections, section)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return Record{}, err
	}
	sort.Slice(out.Sections, func(i, j int) bool {
		return sectionOrder(out.Sections[i].Name) < sectionOrder(out.Sections[j].Name)
	})
	out.Recent, err = queryChanges(ctx, tx, `WHERE project_id = ? ORDER BY seq DESC LIMIT 20`, projectID)
	if err != nil {
		return Record{}, err
	}
	if err := tx.Commit(); err != nil {
		return Record{}, err
	}
	return out, nil
}

func sectionOrder(name string) int {
	switch name {
	case "state":
		return 0
	case "owners":
		return 100
	case "open_items":
		return 101
	case "decisions":
		return 102
	}
	n, _ := strconv.Atoi(strings.TrimPrefix(name, "state/"))
	return n
}

func (s *Store) Version(ctx context.Context, projectID string) (version uint64, updatedAt time.Time, err error) {
	defer func() { err = readError(err) }()
	if err := validateID(projectID); err != nil {
		return 0, time.Time{}, err
	}
	p, err := getProject(ctx, s.readDB, projectID)
	return p.Version, p.UpdatedAt, err
}

// ChangesSince returns changes in commit order. Zero limit means 100;
// other limits are clamped to 1..500.
func (s *Store) ChangesSince(ctx context.Context, projectID string, sinceProjectVersion uint64, limit int) (changes []Change, err error) {
	defer func() { err = readError(err) }()
	if err := validateID(projectID); err != nil {
		return nil, err
	}
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := getProject(ctx, tx, projectID); err != nil {
		return nil, err
	}
	// SQLite integers are signed. A larger uint64 cannot have any successors.
	var out []Change
	if sinceProjectVersion < math.MaxInt64 {
		out, err = queryChanges(ctx, tx, `WHERE project_id = ? AND project_version > ? ORDER BY seq LIMIT ?`,
			projectID, sinceProjectVersion, clampLimit(limit))
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func clampLimit(limit int) int {
	if limit == 0 {
		return 100
	}
	if limit < 1 {
		return 1
	}
	if limit > 500 {
		return 500
	}
	return limit
}

// Pending returns pending outbox entries in insertion order, with the same
// limit defaults and bounds as ChangesSince. Failed entries remain available
// to MarkSent, but are not pending.
func (s *Store) Pending(ctx context.Context, limit int) (items []OutboxItem, err error) {
	defer func() { err = readError(err) }()
	rows, err := s.readDB.QueryContext(ctx, `SELECT id, change_seq, project_id, section, project_version, actor, state, attempts, created_at
		FROM outbox WHERE state = 'pending' ORDER BY id LIMIT ?`, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxItem
	for rows.Next() {
		var item OutboxItem
		var ts int64
		if err := rows.Scan(&item.ID, &item.ChangeSeq, &item.ProjectID, &item.Section,
			&item.ProjectVersion, &item.Actor, &item.State, &item.Attempts, &ts); err != nil {
			return nil, err
		}
		item.CreatedAt = time.Unix(0, ts).UTC()
		out = append(out, item)
	}
	return out, rows.Err()
}

type scanner interface{ Scan(dest ...any) error }
type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func getProject(ctx context.Context, q rowQuerier, id string) (Project, error) {
	var p Project
	var created, updated int64
	err := q.QueryRowContext(ctx, `SELECT id, title, version, created_at, updated_at FROM projects WHERE id = ?`, id).
		Scan(&p.ID, &p.Title, &p.Version, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	if err != nil {
		return Project{}, err
	}
	p.CreatedAt, p.UpdatedAt = time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
	return p, nil
}

func scanSection(row scanner) (Section, error) {
	var section Section
	var ts int64
	if err := row.Scan(&section.Name, &section.Body, &section.Version, &section.UpdatedBy, &ts); err != nil {
		return Section{}, err
	}
	section.UpdatedAt = time.Unix(0, ts).UTC()
	return section, nil
}

const changeColumns = `seq, project_id, section, from_version, to_version, project_version, actor, summary, body_sha256, imported, revert_of, ts`

func queryChanges(ctx context.Context, tx *sql.Tx, suffix string, args ...any) ([]Change, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+changeColumns+` FROM changes `+suffix, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Change
	for rows.Next() {
		var change Change
		var ts int64
		if err := rows.Scan(&change.Seq, &change.ProjectID, &change.Section, &change.FromVersion,
			&change.ToVersion, &change.ProjectVersion, &change.Actor, &change.Summary,
			&change.BodySHA256, &change.Imported, &change.RevertOf, &ts); err != nil {
			return nil, err
		}
		change.TS = time.Unix(0, ts).UTC()
		out = append(out, change)
	}
	return out, rows.Err()
}

// resolvePath turns path into the one absolute, symlink-free path that both
// the permission checks and SQLite then use. The directory is created first
// and resolved the way the OS resolves it (EvalSymlinks follows a symlink
// before applying "..", as open(2) does); a lexical filepath.Abs would turn
// "/safe/link/../a.db" into "/safe/a.db" while the OS opens
// "<link target>/../a.db".
// resolveExisting resolves dir the way open(2) would. EvalSymlinks does
// that for an existing path. If dir doesn't exist yet, the missing tail is
// peeled off component by component (by hand, no lexical clean), the
// existing head is resolved, and the tail is re-attached. A ".." in the
// missing tail is refused, because it can't be resolved without the
// directory existing.
func resolveExisting(dir string) (string, error) {
	var tail []string
	cur := dir
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			r, err = filepath.Abs(r)
			if err != nil {
				return "", err
			}
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return r, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
		i := strings.LastIndexByte(cur, filepath.Separator)
		if i < 0 {
			if cur == "" || cur == "." {
				return "", fmt.Errorf("cannot resolve %q", dir)
			}
			tail = append(tail, cur)
			cur = "."
			continue
		}
		comp := cur[i+1:]
		if comp == ".." {
			return "", fmt.Errorf("%q has '..' below a directory that doesn't exist yet", dir)
		}
		if comp != "" && comp != "." {
			tail = append(tail, comp)
		}
		cur = cur[:i]
		if cur == "" {
			cur = string(filepath.Separator)
		}
	}
}

func resolvePath(path string) (string, error) {
	// Split on the last separator by hand: filepath.Dir/Base clean the path
	// lexically, which is the bug this function exists to avoid.
	dir, base := ".", path
	if i := strings.LastIndexByte(path, filepath.Separator); i >= 0 {
		dir, base = path[:i], path[i+1:]
		if dir == "" {
			dir = string(filepath.Separator)
		}
	}
	if base == "" || base == "." || base == ".." {
		return "", fmt.Errorf("projectstate: %q does not name a file", path)
	}
	// Resolve the existing part of dir as the OS would, before anything
	// touches it: os.MkdirAll, filepath.Join and Abs all clean lexically.
	real, err := resolveExisting(dir)
	if err != nil {
		return "", fmt.Errorf("projectstate: %w", err)
	}
	if err := os.MkdirAll(real, 0o700); err != nil {
		return "", fmt.Errorf("projectstate: %w", err)
	}
	return filepath.Join(real, base), nil
}

// securePaths checks that path (already resolved by resolvePath, so it has
// no symlinks or "..") can't be redirected by anyone else, then creates the
// database file without following a symlink.
//
// The directory and every ancestor up to / must be owned by root or the
// current user, and must not be group- or world-writable unless it has the
// sticky bit (like /tmp), where others can't rename or delete entries they
// don't own. That is the same rule ssh applies to ~/.ssh. Without it, a
// 0700 directory under a group-writable parent could be swapped out between
// this check and SQLite's open.
func securePaths(path string) error {
	dir := filepath.Dir(path)
	if err := checkAncestry(dir); err != nil {
		return err
	}
	// O_NOFOLLOW: a symlink (dangling or not) at the db path is refused
	// without creating anything at its target.
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("projectstate: %s is a symlink", path)
		}
		return fmt.Errorf("projectstate: %s: %w", path, err)
	}
	var st syscall.Stat_t
	ferr := syscall.Fstat(fd, &st)
	if ferr == nil && st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		ferr = fmt.Errorf("%s is not a regular file", path)
	}
	if ferr == nil && st.Mode&0o777 != 0o600 {
		ferr = syscall.Fchmod(fd, 0o600)
	}
	_ = syscall.Close(fd)
	if ferr != nil {
		return fmt.Errorf("projectstate: %w", ferr)
	}
	for _, p := range []string{path + "-wal", path + "-shm", path + "-journal", path + ".created"} {
		fi, err := os.Lstat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("projectstate: %w", err)
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("projectstate: %s is not a regular file", p)
		}
		if fi.Mode().Perm() != 0o600 {
			if err := os.Chmod(p, 0o600); err != nil {
				return fmt.Errorf("projectstate: securing %s: %w", p, err)
			}
		}
	}
	return nil
}

// checkAncestry walks from dir up to / (dir is absolute and symlink-free).
// dir itself must be owned by the current user and 0700-or-tighter on
// group/other write; each ancestor must be owned by root or the current user
// and either not group/world-writable or sticky.
func checkAncestry(dir string) error {
	uid := uint32(os.Getuid())
	for cur, first := dir, true; ; first = false {
		fi, err := os.Lstat(cur)
		if err != nil {
			return fmt.Errorf("projectstate: %w", err)
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("projectstate: cannot read owner of %s", cur)
		}
		mode := fi.Mode()
		if mode&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s is a symlink", ErrInsecurePath, cur)
		}
		if first {
			if st.Uid != uid {
				return fmt.Errorf("%w: %s is owned by uid %d, not %d", ErrInsecurePath, cur, st.Uid, uid)
			}
			if mode.Perm()&0o022 != 0 {
				return fmt.Errorf("%w: %s (%v)", ErrInsecurePath, cur, mode.Perm())
			}
		} else {
			if st.Uid != uid && st.Uid != 0 {
				return fmt.Errorf("%w: ancestor %s is owned by uid %d", ErrInsecurePath, cur, st.Uid)
			}
			if mode.Perm()&0o022 != 0 && mode&os.ModeSticky == 0 {
				return fmt.Errorf("%w: ancestor %s is group/world-writable and not sticky (%v)", ErrInsecurePath, cur, mode.Perm())
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}
