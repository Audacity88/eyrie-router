package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/harness"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

// Only lifecycle metadata is persisted. Prompts and runtime text stay out.
type codexWorkerRecord struct {
	UsageVersion  int                        `json:"usage_version,omitempty"`
	RequestID     string                     `json:"request_id"`
	TaskID        string                     `json:"task_id"`
	OfferingID    string                     `json:"offering_id,omitempty"`
	ApprovalID    string                     `json:"approval_id,omitempty"`
	AttemptID     string                     `json:"attempt_id"`
	RetryOf       string                     `json:"retry_of,omitempty"`
	Instance      string                     `json:"instance"`
	SupervisorID  string                     `json:"supervisor_id"`
	Deadline      time.Time                  `json:"deadline"`
	Preflight     adapter.CodexExecPreflight `json:"preflight"`
	Receipts      []harness.Receipt          `json:"receipts"`
	ExitConfirmed bool                       `json:"exit_confirmed"`
}

type codexWorkerStore struct {
	db        *sql.DB
	owner     string
	lock      *os.File
	closeOnce sync.Once
	closeErr  error
}

var (
	errCodexWorkerStoreOwned           = errors.New("worker store already owned by another backend")
	errCodexWorkerStoreDanglingSymlink = errors.New("dangling worker database symlink unsupported")
)

// The lock file stays in place: unlinking it could let two owners lock
// different inodes. Closing the descriptor or exiting releases ownership.
func (s *codexWorkerStore) close() error {
	s.closeOnce.Do(func() { s.closeErr = errors.Join(s.db.Close(), s.lock.Close()) })
	return s.closeErr
}

// Called once at server startup, before admission. No PID is trusted across
// restarts and no attempt is resumed or relaunched.
func (s *Server) initCodexWorkers(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// A database symlink must share its target's ownership lock.
	if canonical, err := filepath.EvalSymlinks(path); err == nil {
		path = canonical
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else if _, statErr := os.Lstat(path); statErr == nil {
		// SQLite would follow this dangling link and create a different target.
		// Refuse it before choosing a lock path or creating either database.
		return errCodexWorkerStoreDanglingSymlink
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return errCodexWorkerStoreOwned
		}
		return err
	}
	owned := false
	defer func() {
		if !owned {
			lock.Close()
		}
	}()
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path}).String()+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	ok := false
	defer func() {
		if !ok {
			db.Close()
		}
	}()
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS codex_workers (attempt_id TEXT PRIMARY KEY, record TEXT NOT NULL)`); err != nil {
		return err
	}
	if err = os.Chmod(path, 0o600); err != nil {
		return err
	}
	store := &codexWorkerStore{db: db, owner: uuid.NewString(), lock: lock}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT record FROM codex_workers`)
	if err != nil {
		return err
	}
	var records []codexWorkerRecord
	for rows.Next() {
		var data []byte
		var record codexWorkerRecord
		if err = rows.Scan(&data); err != nil {
			rows.Close()
			return err
		}
		if err = json.Unmarshal(data, &record); err != nil {
			rows.Close()
			return errors.New("invalid worker receipt record")
		}
		records = append(records, record)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	jobs := make(map[string]*codexWorkerJob)
	for _, record := range records {
		usageMigrated := record.UsageVersion == 0
		if usageMigrated {
			// Before nullable cost, the Codex worker always wrote scalar zero
			// when no price was reported. It is not evidence of a free call.
			for i := range record.Receipts {
				u := record.Receipts[i].Usage
				if u != nil && u.CostUSD != nil && *u.CostUSD == 0 {
					u.CostUSD = nil
				}
				record.Receipts[i].Usage = harness.NormalizeUsage(u)
			}
			record.UsageVersion = 1
		}
		last := harness.Receipt{RequestID: record.RequestID, TaskID: record.TaskID, AttemptID: record.AttemptID,
			OfferingID: record.OfferingID, ApprovalID: record.ApprovalID,
			Harness: record.Preflight.Harness, Model: record.Preflight.Model}
		if len(record.Receipts) > 0 {
			last = record.Receipts[len(record.Receipts)-1]
		}
		last.Usage = harness.NormalizeUsage(last.Usage)
		needsUpdate := usageMigrated || !last.State.Terminal()
		// Older or interrupted supervisors may have an incomplete first
		// receipt. Admission retains the identity even before H-01 records it.
		if last.OfferingID == "" {
			last.OfferingID = record.OfferingID
		}
		if last.ApprovalID == "" {
			last.ApprovalID = record.ApprovalID
		}
		if !last.State.Terminal() {
			last.State, last.Reason, last.At = harness.StateUnknown, "backend restarted; worker exit unconfirmed; no automatic resume", time.Now().UTC()
			record.Receipts = append(record.Receipts, last)
			record.ExitConfirmed = false
		}
		if needsUpdate {
			data, err := json.Marshal(record)
			if err != nil {
				return err
			}
			if _, err = tx.Exec(`UPDATE codex_workers SET record = ? WHERE attempt_id = ?`, string(data), record.AttemptID); err != nil {
				return err
			}
		}
		job := &codexWorkerJob{preflight: record.Preflight, done: make(chan struct{}), cancel: func() {}, restored: true, exitConfirmed: record.ExitConfirmed, containment: last.Containment}
		job.recorder.store, job.recorder.record = store, record
		close(job.done)
		jobs[record.AttemptID] = job
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.codexWorkerStore, s.codexWorkers = store, jobs
	ok, owned = true, true
	return nil
}

type codexWorkerRecorder struct {
	mu     sync.Mutex
	store  *codexWorkerStore
	record codexWorkerRecord
}

func (r *codexWorkerRecorder) Record(ctx context.Context, receipt harness.Receipt) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	receipt.Usage = harness.NormalizeUsage(receipt.Usage)
	if len(r.record.Receipts) > 0 {
		if receipt.State == harness.StateDispatching {
			return harness.ErrDuplicateAttempt
		}
		if r.record.Receipts[len(r.record.Receipts)-1].State.Terminal() {
			return errors.New("attempt already terminal")
		}
	}
	next := r.record
	next.Receipts = append(append([]harness.Receipt(nil), next.Receipts...), receipt)
	next.ExitConfirmed = receipt.State.Terminal() && receipt.State != harness.StateUnknown
	if r.store != nil {
		data, err := json.Marshal(next)
		if err != nil {
			return err
		}
		// Compare the full previous record: restart reconciliation fences an
		// old supervisor from overwriting unknown with a late success.
		previous, _ := json.Marshal(r.record)
		result, err := r.store.db.ExecContext(ctx, `UPDATE codex_workers SET record = ? WHERE attempt_id = ? AND record = ?`, string(data), next.AttemptID, string(previous))
		if err == nil {
			n, e := result.RowsAffected()
			err = e
			if err == nil && n != 1 {
				err = errors.New("worker ownership changed")
			}
		}
		if err != nil {
			return err
		}
	}
	r.record = next
	return nil
}

func (r *codexWorkerRecorder) snapshot() codexWorkerRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	record := r.record
	record.Receipts = append([]harness.Receipt(nil), record.Receipts...)
	for i := range record.Receipts {
		record.Receipts[i].Usage = harness.NormalizeUsage(record.Receipts[i].Usage)
	}
	return record
}
func (r *codexWorkerRecorder) Receipts() []harness.Receipt { return r.snapshot().Receipts }

// Exit proof is independent of the single outcome. A late reap may release
// admission after an unknown receipt, without rewriting that receipt on restart.
func (r *codexWorkerRecorder) confirmExit(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.record.Receipts) == 0 || !r.record.Receipts[len(r.record.Receipts)-1].State.Terminal() {
		return errors.New("worker outcome not finalized")
	}
	if r.record.ExitConfirmed {
		return nil
	}
	next := r.record
	next.ExitConfirmed = true
	if r.store != nil {
		data, err := json.Marshal(next)
		if err != nil {
			return err
		}
		previous, err := json.Marshal(r.record)
		if err != nil {
			return err
		}
		result, err := r.store.db.ExecContext(ctx, `UPDATE codex_workers SET record = ? WHERE attempt_id = ? AND record = ?`, string(data), next.AttemptID, string(previous))
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("worker ownership changed")
		}
	}
	r.record = next
	return nil
}

func (r *codexWorkerRecorder) admit(ctx context.Context) error {
	r.record.UsageVersion = 1
	data, err := json.Marshal(r.record)
	if err != nil {
		return err
	}
	_, err = r.store.db.ExecContext(ctx, `INSERT INTO codex_workers (attempt_id, record) VALUES (?, ?)`, r.record.AttemptID, string(data))
	return err
}

// A confirmed preflight rejection consumes no attempt or retry. Compare the
// record so a stale supervisor cannot remove recovery's admission fence.
func (r *codexWorkerRecorder) discard(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	previous, err := json.Marshal(r.record)
	if err != nil {
		return err
	}
	result, err := r.store.db.ExecContext(ctx, `DELETE FROM codex_workers WHERE attempt_id = ? AND record = ?`, r.record.AttemptID, string(previous))
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		err = errors.New("worker ownership changed")
	}
	return err
}

func (r *codexWorkerRecorder) setPreflight(ctx context.Context, preflight adapter.CodexExecPreflight) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.record
	next.Preflight = preflight
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	previous, err := json.Marshal(r.record)
	if err != nil {
		return err
	}
	result, err := r.store.db.ExecContext(ctx, `UPDATE codex_workers SET record = ? WHERE attempt_id = ? AND record = ?`, string(data), next.AttemptID, string(previous))
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		err = errors.New("worker ownership changed")
	}
	if err == nil {
		r.record = next
	}
	return err
}
