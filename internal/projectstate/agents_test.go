package projectstate

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/approvals"
)

func register(t *testing.T, s *Store, id string) string {
	t.Helper()
	key, err := s.RegisterAgent(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestAgentKeys(t *testing.T) {
	s, clock, _ := openTestStore(t)
	for _, id := range []string{"operator", "OPERATOR", "eYrIe", "SYSTEM", "admin", "Admin"} {
		if key, err := s.RegisterAgent(ctx, id); err != ErrReservedID || key != "" {
			t.Fatalf("reserved ID registration error = %v", err)
		}
	}
	for _, id := range []string{"", ".bot", "-bot", "bot/name", strings.Repeat("x", 129)} {
		if _, err := s.RegisterAgent(ctx, id); err != ErrBadID {
			t.Fatalf("invalid ID error = %v", err)
		}
	}
	key := register(t, s, "bot:one")
	if len(key) != 47 || !strings.HasPrefix(key, "eys_") {
		t.Fatal("incorrect key format")
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(key[4:])
	if err != nil || len(data) != 32 {
		t.Fatal("key does not encode 32 random bytes")
	}
	if id, err := s.Authenticate(ctx, key); err != nil || id != "bot:one" {
		t.Fatalf("authentication ID %q, error %v", id, err)
	}
	var stored string
	var created int64
	if err := s.db.QueryRow(`SELECT key_sha256, created_at FROM agents WHERE agent_id = 'bot:one'`).Scan(&stored, &created); err != nil {
		t.Fatal(err)
	}
	if stored != agentKeyHash(key) || len(stored) != 64 || stored != strings.ToLower(stored) || created != clock.now().UTC().UnixNano() {
		t.Fatal("incorrect persisted hash or creation time")
	}
	if _, err := s.RegisterAgent(ctx, "bot:one"); err != ErrAgentExists {
		t.Fatalf("duplicate error = %v", err)
	}
	unknown := "eys_" + base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	for _, invalid := range []string{"", "garbage", "eys_", unknown, "eys_" + strings.Repeat("!", 43), key + "\n"} {
		if id, err := s.Authenticate(ctx, invalid); err != ErrUnauthorized || id != "" {
			t.Fatalf("invalid key error = %v", err)
		}
	}
	if err := s.RevokeAgent(ctx, "missing"); err != ErrNotFound {
		t.Fatalf("unknown revocation error = %v", err)
	}
	if err := s.RevokeAgent(ctx, "bot:one"); err != nil {
		t.Fatal(err)
	}
	var revoked int64
	if err := s.db.QueryRow(`SELECT revoked_at FROM agents WHERE agent_id = 'bot:one'`).Scan(&revoked); err != nil || revoked != clock.now().UTC().UnixNano() {
		t.Fatal("incorrect revocation time")
	}
	clock.advance()
	if err := s.RevokeAgent(ctx, "bot:one"); err != nil {
		t.Fatal(err)
	}
	var again int64
	if err := s.db.QueryRow(`SELECT revoked_at FROM agents WHERE agent_id = 'bot:one'`).Scan(&again); err != nil || again != revoked {
		t.Fatal("idempotent revocation changed timestamp")
	}
	if id, err := s.Authenticate(ctx, key); err != ErrUnauthorized || id != "" {
		t.Fatalf("revoked key error = %v", err)
	}
	if _, err := s.RegisterAgent(ctx, "bot:one"); err != ErrAgentExists {
		t.Fatalf("re-registration error = %v", err)
	}
}

func TestAgentKeyNotPersistedOrDisclosed(t *testing.T) {
	s, _, path := projectStore(t)
	key := register(t, s, "bot:one")
	// Exercise both successful and rejected operations before inspecting files.
	_, change := mustPut(t, s, request("state", "ordinary project record", 0))
	a, err := approvals.Open(filepath.Join(t.TempDir(), "approvals.db"), approvals.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	g := NewGuard(s, a)
	r, err := g.RequestOwnerChange(ctx, "bot:one", "project", "state", []string{"bot:one"})
	if err != nil {
		t.Fatal(err)
	}
	approve(t, g, r)
	if _, err := g.ApplyOwnerChange(ctx, r.ID, "bot:one", "project", "state", []string{"bot:one"}); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range []struct {
		name string
		run  func() error
	}{
		{"guard body", func() error {
			_, _, err := g.PutSection(ctx, "bot:one", request("state", "prefix"+key+"suffix", 1))
			return err
		}},
		{"guard summary", func() error {
			req := request("state", "updated record", 1)
			req.Summary = key
			_, _, err := g.PutSection(ctx, "bot:one", req)
			return err
		}},
		{"guard revert summary", func() error {
			_, _, err := g.Revert(ctx, "bot:one", RevertRequest{ProjectID: "project", Section: "state",
				ToVersion: 1, BasedOn: 1, Summary: key})
			return err
		}},
		{"open item", func() error {
			_, _, err := g.AppendOpenItem(ctx, "bot:one", "project", "Investigate "+key)
			return err
		}},
		{"proposal", func() error {
			_, err := g.ProposeDecision(ctx, "bot:one", "project", "Use "+key)
			return err
		}},
		{"agent ID", func() error {
			_, err := s.RegisterAgent(ctx, key)
			return err
		}},
		{"owner ID", func() error {
			_, err := g.RequestOwnerChange(ctx, "bot:one", "project", "state", []string{key})
			return err
		}},
	} {
		t.Run(attempt.name, func(t *testing.T) {
			before := snapshotRights(t, s)
			var agentsBefore int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM agents`).Scan(&agentsBefore); err != nil {
				t.Fatal(err)
			}
			err := attempt.run()
			if !errors.Is(err, ErrSecretLike) || strings.Contains(err.Error(), key) {
				t.Fatal("generated key was not safely rejected")
			}
			rightsUnchanged(t, g, before)
			var agentsAfter int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM agents`).Scan(&agentsAfter); err != nil {
				t.Fatal(err)
			}
			if agentsAfter != agentsBefore {
				t.Fatal("rejected operation changed the agent registry")
			}
		})
	}
	_, duplicate := s.RegisterAgent(ctx, "bot:one")
	_, unknown := s.Authenticate(ctx, key[:len(key)-1])
	if err := s.RevokeAgent(ctx, "bot:one"); err != nil {
		t.Fatal(err)
	}
	_, revoked := s.Authenticate(ctx, key)
	for _, err := range []error{duplicate, unknown, revoked} {
		if err == nil || strings.Contains(err.Error(), key) {
			t.Fatal("operation failed to return a body-free error")
		}
	}
	changes, err := s.ChangesSince(ctx, "project", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprint(change, changes), key) {
		t.Fatal("change records disclose plaintext key")
	}
	if _, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(filepath.Dir(path), entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte(key)) {
			t.Fatal("database directory contains plaintext key")
		}
	}
}

func TestAgentRegistrationAcrossStores(t *testing.T) {
	s, clock, path := openTestStore(t)
	other, err := Open(path, Options{Now: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	results := make(chan error, 2)
	for _, store := range []*Store{s, other} {
		go func() { _, err := store.RegisterAgent(ctx, "shared"); results <- err }()
	}
	one, two := <-results, <-results
	if !(one == nil && errors.Is(two, ErrExists) || two == nil && errors.Is(one, ErrExists)) {
		t.Fatalf("concurrent registration errors %v, %v", one, two)
	}
}

func TestRegisterAgentRetriesBeyondOrdinaryWriteBudget(t *testing.T) {
	s, _, path := openTestStore(t)
	blocker := rawStore(t, path)
	conn, err := blocker.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(ctx, `ROLLBACK`)
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	type result struct {
		key string
		err error
	}
	done := make(chan result, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		key, err := s.RegisterAgent(bounded, "waiting-agent")
		done <- result{key, err}
	}()
	<-started
	// Registration must survive contention longer than an ordinary Guard write,
	// without requiring the caller to issue a second registration request.
	timer := time.NewTimer(writeRetryBudget + 250*time.Millisecond)
	defer timer.Stop()
	select {
	case r := <-done:
		t.Fatalf("registration returned before the write lock was released: %v", r.err)
	case <-timer.C:
	}
	if _, err := conn.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("single registration call failed after lock release: %v", r.err)
	}
	if id, err := s.Authenticate(ctx, r.key); err != nil || id != "waiting-agent" {
		t.Fatalf("registered agent did not authenticate: %v", err)
	}
}

func TestRegisterAgentCaseVariantError(t *testing.T) {
	s, _, _ := openTestStore(t)
	register(t, s, "alice")
	for _, id := range []string{"Alice", "alice"} {
		key, err := s.RegisterAgent(ctx, id)
		if key != "" || !errors.Is(err, ErrAgentExists) || !errors.Is(err, ErrExists) || err.Error() != "projectstate: agent already exists" {
			t.Fatalf("duplicate %q returned key or wrong error: %v", id, err)
		}
	}
}
