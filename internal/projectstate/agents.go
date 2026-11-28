package projectstate

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

var (
	ErrUnauthorized = errors.New("projectstate: unauthorized agent")
	ErrForbidden    = errors.New("projectstate: write forbidden")
	ErrReservedID   = errors.New("projectstate: reserved agent ID")
	ErrAgentExists  = agentExistsError{}
)

// agentExistsError keeps compatibility with callers matching ErrExists while
// identifying the registry operation in its message and dedicated sentinel.
type agentExistsError struct{}

func (agentExistsError) Error() string { return "projectstate: agent already exists" }
func (agentExistsError) Unwrap() error { return ErrExists }

// RegisterAgent returns a new bearer key once. Only its SHA-256 is persisted.
// Revoked IDs remain registered and cannot be reused.
// Registration shares the longer rights-change retry budget with revocation.
func (s *Store) RegisterAgent(ctx context.Context, agentID string) (string, error) {
	if err := validateAgentID(agentID); err != nil {
		return "", err
	}
	var key string
	err := s.writeTransaction(ctx, rightsRetryBudget, func(ctx context.Context, tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agents WHERE lower(agent_id) = lower(?)`, agentID).Scan(&exists); err != nil {
			return err
		}
		if exists != 0 {
			return ErrAgentExists
		}
		var entropy [32]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return err
		}
		key = "eys_" + base64.RawURLEncoding.EncodeToString(entropy[:])
		if _, err := tx.ExecContext(ctx, `INSERT INTO agents (agent_id, key_sha256, created_at) VALUES (?, ?, ?)`,
			agentID, agentKeyHash(key), s.now().UTC().UnixNano()); err != nil {
			return err
		}
		return nil
	}, nil)
	if err != nil {
		return "", err
	}
	return key, nil
}

func agentKeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// Authenticate deliberately gives the same error for malformed, unknown, and
// revoked keys. Neither query arguments nor errors contain the plaintext key.
func (s *Store) Authenticate(ctx context.Context, key string) (agentID string, err error) {
	defer func() { err = readError(err) }()
	hash := agentKeyHash(key)
	if len(key) != 47 || !strings.HasPrefix(key, "eys_") {
		return "", ErrUnauthorized
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(key[4:])
	if err != nil || len(decoded) != 32 || base64.RawURLEncoding.EncodeToString(decoded) != key[4:] {
		return "", ErrUnauthorized
	}
	var id, stored string
	var revoked int64
	err = s.readDB.QueryRowContext(ctx, `SELECT agent_id, key_sha256, revoked_at FROM agents WHERE key_sha256 = ?`, hash).
		Scan(&id, &stored, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrUnauthorized
	}
	if err != nil {
		return "", err
	}
	if subtle.ConstantTimeCompare([]byte(hash), []byte(stored)) != 1 || revoked != 0 {
		return "", ErrUnauthorized
	}
	return id, nil
}

// RevokeAgent retains the key hash and ID, making revocation permanent.
func (s *Store) RevokeAgent(ctx context.Context, agentID string) error {
	if err := validateID(agentID); err != nil {
		return err
	}
	return s.writeTransaction(ctx, rightsRetryBudget, func(ctx context.Context, tx *sql.Tx) error {
		// Zero is the active sentinel, even with a clock set to the Unix epoch.
		now := s.now().UTC().UnixNano()
		if now == 0 {
			now = 1
		}
		result, err := tx.ExecContext(ctx, `UPDATE agents SET revoked_at = CASE WHEN revoked_at = 0 THEN ? ELSE revoked_at END WHERE agent_id = ?`, now, agentID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	}, nil)
}

// validateAgentID applies only to new registrations. Stored IDs, project IDs
// and section syntax retain their original meaning.
func validateAgentID(id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	alnum := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' }
	if !alnum(id[0]) || !alnum(id[len(id)-1]) {
		return ErrBadID
	}
	// Reserve components as well as prefixes, including the probe's rt:operator.
	for _, part := range strings.FieldsFunc(strings.ToLower(id), func(r rune) bool { return strings.ContainsRune(".-_:", r) }) {
		switch part {
		case "operator", "eyrie", "system", "admin", "root", "chief":
			return ErrReservedID
		}
	}
	return nil
}

func requireAgent(ctx context.Context, q rowQuerier, agentID string) error {
	var active int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM agents WHERE agent_id = ? AND revoked_at = 0`, agentID).Scan(&active); err != nil {
		return err
	}
	if active != 1 {
		return ErrUnauthorized
	}
	return nil
}

// AgentInfo contains public registry metadata, never a key or key hash.
type AgentInfo struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	RevokedAt time.Time `json:"revoked_at"`
}

// ListAgents includes revoked identities, in ID order.
func (s *Store) ListAgents(ctx context.Context) (agents []AgentInfo, err error) {
	defer func() { err = readError(err) }()
	rows, err := s.readDB.QueryContext(ctx, `SELECT agent_id, created_at, revoked_at FROM agents ORDER BY agent_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AgentInfo, 0)
	for rows.Next() {
		var agent AgentInfo
		var created, revoked int64
		if err := rows.Scan(&agent.ID, &created, &revoked); err != nil {
			return nil, err
		}
		agent.CreatedAt = time.Unix(0, created).UTC()
		if revoked != 0 {
			agent.RevokedAt = time.Unix(0, revoked).UTC()
		}
		out = append(out, agent)
	}
	return out, rows.Err()
}
