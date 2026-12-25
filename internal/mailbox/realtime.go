package mailbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const realtimeSchema = `CREATE TABLE IF NOT EXISTS connected_agents (
 agent TEXT PRIMARY KEY,
 key_hash BLOB NOT NULL
);`

var connectedName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// DefaultPath is shared by the dashboard, bridge and local connect action.
func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".eyrie", "bridge", "mailbox.db"), nil
}

// IsRealtimeAgent identifies the reserved transport namespace, including
// addresses not yet provisioned. Runtime ingress must not claim or reconcile it.
func IsRealtimeAgent(agent string) bool { return strings.HasPrefix(agent, "rt:") }

// ConnectAgent creates an identity and returns its key to the caller. It never
// claims messages or seeds a read cursor. Only the key hash is persisted.
func (s *Store) ConnectAgent(ctx context.Context, name string) (agent, key string, err error) {
	return s.connectAgent(ctx, name, nil)
}

// ConnectAgentWithSetup publishes the only recoverable copy of the key before
// committing registration. Failed output rolls back the identity, leaving its
// unread messages intact and provisioning retryable.
func (s *Store) ConnectAgentWithSetup(ctx context.Context, name string, publish func(agent, key string) error) error {
	if publish == nil {
		return errors.New("mailbox: setup publisher is required")
	}
	_, _, err := s.connectAgent(ctx, name, publish)
	return err
}

func (s *Store) connectAgent(ctx context.Context, name string, publish func(agent, key string) error) (agent, key string, err error) {
	if !connectedName.MatchString(name) {
		return "", "", errors.New("agent name must contain 1-64 letters, digits, underscores or hyphens")
	}
	agent = "rt:" + name
	var secret [32]byte
	if _, err = rand.Read(secret[:]); err != nil {
		return "", "", err
	}
	key = hex.EncodeToString(secret[:])
	hash := sha256.Sum256([]byte(key))
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO connected_agents (agent, key_hash) VALUES (?, ?) ON CONFLICT(agent) DO NOTHING`, agent, hash[:])
	if err != nil {
		return "", "", err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", "", err
	}
	if n != 1 {
		return "", "", errors.New("agent already connected; reuse its setup line")
	}
	if publish != nil {
		if err := publish(agent, key); err != nil {
			return "", "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", "", err
	}
	return agent, key, nil
}

func (s *Store) ConnectedAgent(ctx context.Context, agent string) (bool, error) {
	var present int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM connected_agents WHERE agent = ?`, agent).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) AuthenticateAgent(ctx context.Context, agent, key string) bool {
	if key == "" {
		return false
	}
	var stored []byte
	if s.db.QueryRowContext(ctx, `SELECT key_hash FROM connected_agents WHERE agent = ?`, agent).Scan(&stored) != nil {
		return false
	}
	hash := sha256.Sum256([]byte(key))
	return subtle.ConstantTimeCompare(stored, hash[:]) == 1
}

// Subscribe registers before a queue drain, preventing a send from slipping
// between the empty check and waiting. Notifications coalesce; messages stay in
// SQLite. All dashboard ingress uses this same Store.
func (s *Store) Subscribe(agent string) (<-chan struct{}, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan struct{}, 1)
	if s.subscribers == nil {
		s.subscribers = make(map[string]map[chan struct{}]bool)
	}
	if s.subscribers[agent] == nil {
		s.subscribers[agent] = make(map[chan struct{}]bool)
	}
	s.subscribers[agent][ch] = true
	return ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.subscribers[agent], ch)
		if len(s.subscribers[agent]) == 0 {
			delete(s.subscribers, agent)
		}
	}
}

func (s *Store) notifyLocked(agent string) {
	for ch := range s.subscribers[agent] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

const MaxTextBytes = 16 * 1024

// JSON can encode each input byte as six bytes. Include IDs and envelope fields.
const MaxFrameBytes = 6*(MaxTextBytes+128+128) + 1024

var messageID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func ValidMessageID(id string) bool { return messageID.MatchString(id) }

type SendRequest struct {
	ID   string `json:"id"`
	To   string `json:"to"`
	Text string `json:"text"`
}

type Frame struct {
	Type    string `json:"type"`
	Agent   string `json:"agent,omitempty"`
	ID      string `json:"id,omitempty"`
	Sender  string `json:"sender,omitempty"`
	Text    string `json:"text,omitempty"`
	Receipt string `json:"receipt,omitempty"`
}

// NextReadyAt schedules lease recovery after a server crash without polling.
// A zero time means there is no pending queued or leased work.
func (s *Store) NextReadyAt(ctx context.Context, agent string) (time.Time, error) {
	var nanos sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MIN(CASE WHEN state = ? THEN next_attempt_at ELSE lease_until END)
 FROM messages WHERE agent = ? AND state IN (?, ?)`, Queued, agent, Queued, Leased).Scan(&nanos)
	if err != nil || !nanos.Valid {
		return time.Time{}, err
	}
	return time.Unix(0, nanos.Int64), nil
}
