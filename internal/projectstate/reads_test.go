package projectstate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

func TestReadsUnderWriteLock(t *testing.T) {
	s, _, path := projectStore(t)
	mustPut(t, s, request("state", "readable snapshot", 0))
	key := register(t, s, "reader")
	other := rawStore(t, path)
	execRaw(t, other, `BEGIN IMMEDIATE`)
	defer execRaw(t, other, `ROLLBACK`)

	// Model a local writer already waiting for the external write lock. Pure
	// reads must use neither that writer's pool nor its Go mutex.
	s.mu.Lock()
	defer s.mu.Unlock()
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	reads := map[string]func() error{
		"get": func() error {
			r, err := s.Get(readCtx, "project")
			if err == nil && (r.Project.Version != 1 || len(r.Sections) != 1 || r.Sections[0].Body != "readable snapshot") {
				return errors.New("get returned an incomplete snapshot")
			}
			return err
		},
		"changes": func() error {
			changes, err := s.ChangesSince(readCtx, "project", 0, 100)
			if err == nil && (len(changes) != 1 || changes[0].ProjectVersion != 1) {
				return errors.New("changes returned an incomplete snapshot")
			}
			return err
		},
		"version": func() error {
			version, _, err := s.Version(readCtx, "project")
			if err == nil && version != 1 {
				return fmt.Errorf("version = %d, want 1", version)
			}
			return err
		},
		"projects": func() error {
			projects, err := s.ListProjects(readCtx)
			if err == nil && (len(projects) != 1 || projects[0].ID != "project") {
				return errors.New("list projects omitted the project")
			}
			return err
		},
		"authenticate": func() error {
			id, err := s.Authenticate(readCtx, key)
			if err == nil && id != "reader" {
				return errors.New("authentication returned a different agent")
			}
			return err
		},
		"agents": func() error {
			agents, err := s.ListAgents(readCtx)
			if err == nil && (len(agents) != 1 || agents[0].ID != "reader") {
				return errors.New("list agents omitted the agent")
			}
			return err
		},
		"pending": func() error {
			items, err := s.Pending(readCtx, 100)
			if err == nil && len(items) != 1 {
				return errors.New("pending omitted the state change")
			}
			return err
		},
	}
	type result struct {
		name string
		err  error
	}
	done := make(chan result, len(reads))
	for name, read := range reads {
		go func() { done <- result{name, read()} }()
	}
	for range reads {
		select {
		case got := <-done:
			if got.err != nil {
				t.Errorf("%s under write lock: %v", got.name, got.err)
			}
		case <-readCtx.Done():
			t.Fatal("read waited for the SQLite write lock or Store.mu")
		}
	}
}

func TestReadPoolRejectsWrites(t *testing.T) {
	s, _, _ := projectStore(t)
	register(t, s, "reader")
	if _, err := s.ListAgents(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.readDB.ExecContext(ctx, `DELETE FROM agents`); err == nil {
		t.Fatal("read pool accepted a write")
	}
	agents, err := s.ListAgents(ctx)
	if err != nil || len(agents) != 1 {
		t.Fatalf("read pool write changed agents: count=%d err=%v", len(agents), err)
	}
}

func TestReadErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		busy  bool
		bad   bool
	}{
		{"busy", sqliteCodeError(sqlite3.SQLITE_BUSY), true, false},
		{"locked", sqliteCodeError(sqlite3.SQLITE_LOCKED), true, false},
		{"recovery", sqliteCodeError(sqlite3.SQLITE_READONLY_RECOVERY), true, false},
		{"cantinit", sqliteCodeError(sqlite3.SQLITE_READONLY_CANTINIT), true, false},
		{"cantopen", sqliteCodeError(sqlite3.SQLITE_CANTOPEN), true, false},
		{"protocol", sqliteCodeError(sqlite3.SQLITE_PROTOCOL), true, false},
		{"deadline", context.DeadlineExceeded, true, false},
		{"canceled", context.Canceled, true, false},
		{"corrupt", sqliteCodeError(sqlite3.SQLITE_CORRUPT), false, true},
		{"notadb", sqliteCodeError(sqlite3.SQLITE_NOTADB), false, true},
		{"corrupt and canceled", errors.Join(sqliteCodeError(sqlite3.SQLITE_CORRUPT), context.Canceled), false, true},
		{"IO error", sqliteCodeError(sqlite3.SQLITE_IOERR), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := readError(tc.cause)
			if errors.Is(err, ErrBusy) != tc.busy || IsTransient(err) != tc.busy || errors.Is(err, ErrCorrupt) != tc.bad {
				t.Fatalf("classification: busy=%t transient=%t corrupt=%t", errors.Is(err, ErrBusy), IsTransient(err), errors.Is(err, ErrCorrupt))
			}
			if !tc.bad && !errors.Is(err, tc.cause) {
				t.Fatal("read error lost its cause")
			}
			if strings.Contains(err.Error(), "untrusted data") {
				t.Fatal("read error disclosed driver diagnostics")
			}
		})
	}
}
