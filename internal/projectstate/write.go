package projectstate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"
)

type PutRequest struct {
	ProjectID string
	Section   string
	Body      string
	Summary   string
	Actor     string
	BasedOn   uint64
}

type RevertRequest struct {
	ProjectID string
	Section   string
	ToVersion uint64
	BasedOn   uint64
	Actor     string
	Summary   string
}

var secretPatterns = []*regexp.Regexp{
	// Eyrie state keys and bridge tokens have 43 base64url characters.
	// No word boundary: embedding a credential in other text must not hide it.
	regexp.MustCompile(`ey[bsl]_[A-Za-z0-9_-]{43,}`),
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}`),
	regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`eys_[A-Za-z0-9_-]{43}`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}`),
}

func validateID(id string) error {
	if err := validateSecrets(id); err != nil {
		return err
	}
	if len(id) < 1 || len(id) > 128 || id[0] == '.' || id[0] == '-' {
		return ErrBadID
	}
	for i := range len(id) {
		c := id[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.ContainsRune("._:-", rune(c))) {
			return ErrBadID
		}
	}
	return nil
}

func validateSection(name string) error {
	switch name {
	case "state", "owners", "open_items", "decisions":
		return nil
	}
	if strings.HasPrefix(name, "state/") {
		n := strings.TrimPrefix(name, "state/")
		if len(n) >= 1 && len(n) <= 2 && n[0] >= '1' && n[0] <= '9' && (len(n) == 1 || n[1] >= '0' && n[1] <= '9') {
			return nil
		}
	}
	return ErrBadSection
}

func singleLine(text string) bool {
	return len(text) >= 1 && len(text) <= 200 && !strings.ContainsAny(text, "\r\n")
}

func validateBody(body string) error {
	if len(body) > 32768 {
		return ErrTooLarge
	}
	if !utf8.ValidString(body) {
		return ErrBadBody
	}
	return validateSecrets(body)
}

func validateSecrets(text string) error {
	for _, pattern := range secretPatterns {
		if pattern.MatchString(text) {
			return ErrSecretLike
		}
	}
	return nil
}

func validateWrite(projectID, section, actor, summary string) error {
	if err := validateID(projectID); err != nil {
		return err
	}
	if err := validateID(actor); err != nil {
		return err
	}
	if err := validateSection(section); err != nil {
		return err
	}
	if !singleLine(summary) {
		return ErrBadSummary
	}
	return validateBody(summary)
}

func (s *Store) CreateProject(ctx context.Context, projectID, title, actor string) (Project, error) {
	if err := validateID(projectID); err != nil {
		return Project{}, err
	}
	if err := validateID(actor); err != nil {
		return Project{}, err
	}
	if !singleLine(title) {
		return Project{}, ErrBadTitle
	}
	if err := validateBody(title); err != nil {
		return Project{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Project{}, err
	}
	defer tx.Rollback()
	if _, err := getProject(ctx, tx, projectID); err == nil {
		return Project{}, ErrExists
	} else if !errors.Is(err, ErrNotFound) {
		return Project{}, err
	}
	now := s.now().UTC()
	if _, err := tx.ExecContext(ctx, `INSERT INTO projects (id, title, created_at, updated_at) VALUES (?, ?, ?, ?)`,
		projectID, title, now.UnixNano(), now.UnixNano()); err != nil {
		return Project{}, err
	}
	if err := tx.Commit(); err != nil {
		return Project{}, err
	}
	return Project{ID: projectID, Title: title, CreatedAt: now, UpdatedAt: now}, nil
}

func (s *Store) PutSection(ctx context.Context, req PutRequest) (Section, Change, error) {
	if err := validateWrite(req.ProjectID, req.Section, req.Actor, req.Summary); err != nil {
		return Section{}, Change{}, err
	}
	if err := validateBody(req.Body); err != nil {
		return Section{}, Change{}, err
	}
	return s.write(ctx, req, 0, false)
}

// Revert copies a historical body into a new section version. It never edits
// the historical row or resets either version counter.
func (s *Store) Revert(ctx context.Context, req RevertRequest) (Section, Change, error) {
	if req.Summary == "" {
		req.Summary = fmt.Sprintf("revert to v%d", req.ToVersion)
	}
	if err := validateWrite(req.ProjectID, req.Section, req.Actor, req.Summary); err != nil {
		return Section{}, Change{}, err
	}
	return s.write(ctx, PutRequest{ProjectID: req.ProjectID, Section: req.Section,
		Actor: req.Actor, Summary: req.Summary, BasedOn: req.BasedOn}, req.ToVersion, true)
}

// write holds an immediate transaction from the first version read through
// commit. The SQLite lock also serializes writers using separate Store values.
func (s *Store) write(ctx context.Context, req PutRequest, revertOf uint64, revert bool) (Section, Change, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Section{}, Change{}, err
	}
	defer tx.Rollback()
	p, err := getProject(ctx, tx, req.ProjectID)
	if err != nil {
		return Section{}, Change{}, err
	}
	current, err := scanSection(tx.QueryRowContext(ctx, `SELECT section, body, version, actor, ts
		FROM sections WHERE project_id = ? AND section = ?`, req.ProjectID, req.Section))
	if errors.Is(err, sql.ErrNoRows) {
		current = Section{Name: req.Section}
	} else if err != nil {
		return Section{}, Change{}, err
	}
	if current.Version != req.BasedOn {
		return Section{}, Change{}, &StaleError{Current: current}
	}
	if revert {
		if revertOf == 0 || revertOf > math.MaxInt64 {
			return Section{}, Change{}, ErrNotFound
		}
		err := tx.QueryRowContext(ctx, `SELECT body FROM section_history WHERE project_id = ? AND section = ? AND version = ?`,
			req.ProjectID, req.Section, revertOf).Scan(&req.Body)
		if errors.Is(err, sql.ErrNoRows) {
			return Section{}, Change{}, ErrNotFound
		}
		if err != nil {
			return Section{}, Change{}, err
		}
		if err := validateBody(req.Body); err != nil {
			return Section{}, Change{}, err
		}
	}
	// A missing section and an existing empty section are different states.
	if current.Version != 0 && current.Body == req.Body {
		return Section{}, Change{}, ErrNoChange
	}
	if current.Version >= math.MaxInt64 || p.Version >= math.MaxInt64 {
		return Section{}, Change{}, errors.New("projectstate: version counter exhausted")
	}
	now := s.now().UTC()
	next := Section{Name: req.Section, Body: req.Body, Version: req.BasedOn + 1, UpdatedBy: req.Actor, UpdatedAt: now}
	sum := sha256.Sum256([]byte(req.Body))
	change := Change{ProjectID: req.ProjectID, Section: req.Section, FromVersion: req.BasedOn,
		ToVersion: next.Version, ProjectVersion: p.Version + 1, Actor: req.Actor, Summary: req.Summary,
		BodySHA256: hex.EncodeToString(sum[:]), RevertOf: revertOf, TS: now}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sections (project_id, section, body, version, actor, ts) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (project_id, section) DO UPDATE SET body = excluded.body, version = excluded.version, actor = excluded.actor, ts = excluded.ts`,
		req.ProjectID, req.Section, req.Body, next.Version, req.Actor, now.UnixNano()); err != nil {
		return Section{}, Change{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET version = ?, updated_at = ? WHERE id = ?`,
		change.ProjectVersion, now.UnixNano(), req.ProjectID); err != nil {
		return Section{}, Change{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO section_history (project_id, section, version, body, actor, ts) VALUES (?, ?, ?, ?, ?, ?)`,
		req.ProjectID, req.Section, next.Version, req.Body, req.Actor, now.UnixNano()); err != nil {
		return Section{}, Change{}, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO changes
		(project_id, section, from_version, to_version, project_version, actor, summary, body_sha256, imported, revert_of, ts)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, req.ProjectID, req.Section, req.BasedOn,
		next.Version, change.ProjectVersion, req.Actor, req.Summary, change.BodySHA256, false, revertOf, now.UnixNano())
	if err != nil {
		return Section{}, Change{}, err
	}
	change.Seq, err = result.LastInsertId()
	if err != nil {
		return Section{}, Change{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO outbox (change_seq, project_id, section, project_version, actor, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, change.Seq, req.ProjectID, req.Section, change.ProjectVersion, req.Actor, now.UnixNano()); err != nil {
		return Section{}, Change{}, err
	}
	if err := tx.Commit(); err != nil {
		return Section{}, Change{}, err
	}
	return next, change, nil
}

func (s *Store) MarkSent(ctx context.Context, id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	result, err := s.db.ExecContext(ctx, `UPDATE outbox SET state = 'sent' WHERE id = ? AND state IN ('pending', 'failed')
 AND NOT EXISTS(SELECT 1 FROM notify_processed p WHERE p.outbox_id=outbox.id)`, id)
	return transitionResult(result, err)
}

// MarkFailed records the caller's attempt count, without retrying delivery.
func (s *Store) MarkFailed(ctx context.Context, id int64, attempts int) error {
	if attempts < 0 {
		return ErrBadTransition
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	result, err := s.db.ExecContext(ctx, `UPDATE outbox SET state = 'failed', attempts = ? WHERE id = ? AND state = 'pending'
 AND NOT EXISTS(SELECT 1 FROM notify_processed p WHERE p.outbox_id=outbox.id)`, attempts, id)
	return transitionResult(result, err)
}

func transitionResult(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrBadTransition
	}
	return nil
}

// ValidateID applies the store's project, decision and actor ID rules.
func ValidateID(id string) error { return validateID(id) }

// ValidateSection applies the store's section-name rules. Write permissions
// remain the responsibility of Guard, including for managed sections.
func ValidateSection(name string) error { return validateSection(name) }
