package projectstate

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
)

// All queries run in the same read snapshot as schema validation. SQL finds
// structural inconsistencies; hashes stream one history body at a time.
func validateContents(tx *sql.Tx) error {
	rows, err := tx.Query(`PRAGMA quick_check`)
	if err != nil {
		return validationError("quick check failed", err)
	}
	checks := 0
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			_ = rows.Close()
			return validationError("quick check failed", err)
		}
		if result != "ok" {
			_ = rows.Close()
			return corrupt("quick check failed")
		}
		checks++
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return validationError("quick check failed", err)
	}
	if checks != 1 {
		return corrupt("quick check failed")
	}

	for _, check := range []struct{ reason, query string }{
		// Uses the validated schema of either version. In v2 this also checks
		// owners' projects/agents and decisions' projects/proposing agents,
		// even if a raw connection inserted them with foreign_keys disabled.
		{"foreign key mismatch", `SELECT EXISTS (SELECT 1 FROM pragma_foreign_key_check)`},
		{"project version mismatch", `SELECT EXISTS (
			SELECT 1 FROM projects p WHERE p.version <> COALESCE(
				(SELECT MAX(c.project_version) FROM changes c WHERE c.project_id = p.id), 0))`},
		{"project version gap", `SELECT EXISTS (SELECT 1 FROM (
			SELECT project_version, ROW_NUMBER() OVER (PARTITION BY project_id ORDER BY seq) AS expected
			FROM changes) WHERE project_version <> expected)`},
		{"current section mismatch", `SELECT EXISTS (
			SELECT 1 FROM sections s LEFT JOIN section_history h
			ON h.project_id = s.project_id AND h.section = s.section AND h.version = s.version
			WHERE h.version IS NULL OR h.body <> s.body OR h.actor <> s.actor OR h.ts <> s.ts OR s.version <>
				(SELECT MAX(version) FROM section_history WHERE project_id = s.project_id AND section = s.section))`},
		{"missing current section", `SELECT EXISTS (
			SELECT 1 FROM section_history h LEFT JOIN sections s
			ON s.project_id = h.project_id AND s.section = h.section WHERE s.version IS NULL)`},
		{"change history mismatch", `SELECT EXISTS (
			SELECT 1 FROM changes c LEFT JOIN section_history h
			ON h.project_id = c.project_id AND h.section = c.section AND h.version = c.to_version
			WHERE h.version IS NULL OR h.actor <> c.actor OR h.ts <> c.ts)`},
		{"section version chain mismatch", `SELECT EXISTS (SELECT 1 FROM (
			SELECT from_version, LAG(to_version, 1, 0) OVER (PARTITION BY project_id, section ORDER BY seq) AS expected
			FROM changes) WHERE from_version <> expected)`},
		{"outbox change mismatch", `SELECT EXISTS (
			SELECT 1 FROM changes c LEFT JOIN outbox o ON o.change_seq = c.seq
			WHERE o.id IS NULL OR o.project_id <> c.project_id OR o.section <> c.section
			OR o.project_version <> c.project_version OR o.actor <> c.actor OR o.created_at <> c.ts)`},
		{"orphan outbox row", `SELECT EXISTS (
			SELECT 1 FROM outbox o LEFT JOIN changes c ON c.seq = o.change_seq WHERE c.seq IS NULL)`},
		{"invalid outbox delivery state", `SELECT EXISTS (
			SELECT 1 FROM outbox WHERE typeof(attempts) <> 'integer' OR attempts < 0
			OR state NOT IN ('pending', 'sent', 'failed'))`},
		{"history count mismatch", `SELECT (SELECT COUNT(*) FROM section_history) <> (SELECT COUNT(*) FROM changes)`},
	} {
		var failed bool
		if err := tx.QueryRow(check.query).Scan(&failed); err != nil {
			return validationError(check.reason, err)
		}
		if failed {
			return corrupt(check.reason)
		}
	}

	rows, err = tx.Query(`SELECT h.body, c.body_sha256 FROM changes c JOIN section_history h
		ON h.project_id = c.project_id AND h.section = c.section AND h.version = c.to_version`)
	if err != nil {
		return validationError("cannot read history hashes", err)
	}
	defer rows.Close()
	for rows.Next() {
		var body, want string
		if err := rows.Scan(&body, &want); err != nil {
			return validationError("cannot read history hash", err)
		}
		sum := sha256.Sum256([]byte(body))
		if hex.EncodeToString(sum[:]) != want {
			return corrupt("history hash mismatch")
		}
	}
	if err := rows.Err(); err != nil {
		return validationError("cannot read history hashes", err)
	}
	return nil
}
