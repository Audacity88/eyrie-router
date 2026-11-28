package projectstate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var ctx = context.Background()

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) advance() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Minute)
}

func openTestStore(t *testing.T) (*Store, *testClock, string) {
	t.Helper()
	c := &testClock{t: time.Date(2026, 11, 2, 12, 30, 0, 123456789, time.FixedZone("CST", 8*60*60))}
	path := filepath.Join(t.TempDir(), "state", "state.db")
	s, err := Open(path, Options{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, c, path
}

func projectStore(t *testing.T) (*Store, *testClock, string) {
	t.Helper()
	s, c, path := openTestStore(t)
	if _, err := s.CreateProject(ctx, "project", "A shared project", "operator"); err != nil {
		t.Fatal(err)
	}
	return s, c, path
}

func request(section, body string, version uint64) PutRequest {
	return PutRequest{ProjectID: "project", Section: section, Body: body,
		Summary: "update project", Actor: "bot:one", BasedOn: version}
}

func mustPut(t *testing.T, s *Store, req PutRequest) (Section, Change) {
	t.Helper()
	section, change, err := s.PutSection(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	return section, change
}

func mustGet(t *testing.T, s *Store, id string) Record {
	t.Helper()
	record, err := s.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func rowCounts(t *testing.T, s *Store) []int {
	t.Helper()
	var counts []int
	for _, table := range []string{"projects", "sections", "section_history", "changes", "outbox"} {
		var count int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		counts = append(counts, count)
	}
	return counts
}

func assertUnchanged(t *testing.T, s *Store, before Record, counts []int) {
	t.Helper()
	if after := mustGet(t, s, before.Project.ID); !reflect.DeepEqual(after, before) {
		t.Fatal("rejected operation changed the project record")
	}
	if after := rowCounts(t, s); !reflect.DeepEqual(after, counts) {
		t.Fatalf("rejected operation changed row counts: %v -> %v", counts, after)
	}
}

func TestOpenHygiene(t *testing.T) {
	t.Run("new directory and database modes", func(t *testing.T) {
		s, _, path := openTestStore(t)
		for p, want := range map[string]os.FileMode{filepath.Dir(path): 0o700, path: 0o600, path + "-wal": 0o600, path + "-shm": 0o600} {
			fi, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != want {
				t.Fatalf("%s: mode %v, want %v", p, fi.Mode().Perm(), want)
			}
		}
		if s.db.Stats().MaxOpenConnections != 1 {
			t.Fatal("connection count is not limited to one")
		}
		for pragma, want := range map[string]string{"journal_mode": "wal", "busy_timeout": "5000", "foreign_keys": "1", "recursive_triggers": "1"} {
			var got string
			if err := s.db.QueryRow(`PRAGMA ` + pragma).Scan(&got); err != nil || got != want {
				t.Fatalf("pragma %s = %s, %v; want %s", pragma, got, err, want)
			}
		}
	})
	t.Run("tighten existing files", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "state.db")
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// Check all three before SQLite can discard empty sidecar files.
		path, err := resolvePath(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := securePaths(path); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			fi, err := os.Stat(p)
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("existing file was not secured: %v", err)
			}
		}
		s, err := Open(path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	})
	for _, mode := range []os.FileMode{0o770, 0o707} {
		t.Run(fmt.Sprintf("writable directory %o", mode), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			path := filepath.Join(dir, "state.db")
			if s, err := Open(path, Options{}); !errors.Is(err, ErrInsecurePath) {
				if s != nil {
					_ = s.Close()
				}
				t.Fatalf("Open = %v, want ErrInsecurePath", err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("refused Open created a database")
			}
		})
	}
	for _, kind := range []string{"directory", "fifo", "symlink", "dangling symlink", "wal symlink", "shm directory"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "state.db")
			target := filepath.Join(t.TempDir(), "target.db")
			var err error
			switch kind {
			case "directory":
				err = os.Mkdir(path, 0o700)
			case "fifo":
				err = syscall.Mkfifo(path, 0o600)
			case "symlink", "wal symlink":
				if err = os.WriteFile(target, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				link := path
				if kind == "wal symlink" {
					link += "-wal"
				}
				err = os.Symlink(target, link)
			case "dangling symlink":
				err = os.Symlink(target, path)
			case "shm directory":
				err = os.Mkdir(path+"-shm", 0o700)
			}
			if err != nil {
				t.Fatal(err)
			}
			if s, err := Open(path, Options{}); err == nil {
				_ = s.Close()
				t.Fatal("Open accepted an unsafe database path")
			}
			if kind == "dangling symlink" {
				if _, err := os.Stat(target); !os.IsNotExist(err) {
					t.Fatal("Open created a dangling symlink target")
				}
			}
		})
	}
	t.Run("writable ancestor", func(t *testing.T) {
		parent := t.TempDir()
		if err := os.Mkdir(filepath.Join(parent, "private"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, 0o770); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
		if s, err := Open(filepath.Join(parent, "private", "state.db"), Options{}); !errors.Is(err, ErrInsecurePath) {
			if s != nil {
				_ = s.Close()
			}
			t.Fatalf("unsafe ancestor: %v", err)
		}
	})
}

func TestResolvedAndEncodedPaths(t *testing.T) {
	root := t.TempDir()
	safe := filepath.Join(root, "safe")
	real := filepath.Join(root, "real")
	for _, dir := range []string{safe, filepath.Join(real, "child")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(real, "child"), filepath.Join(safe, "link")); err != nil {
		t.Fatal(err)
	}
	// Preserve the '..' rather than letting filepath.Join clean it.
	path := safe + "/link/../state.db"
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.CreateProject(ctx, "project", "Resolved", "operator"); err != nil {
		t.Fatal(err)
	}
	other, err := Open(filepath.Join(real, "state.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if got := mustGet(t, other, "project"); got.Project.Title != "Resolved" {
		t.Fatal("symlink and real path opened different databases")
	}
	if _, err := os.Stat(filepath.Join(safe, "state.db")); !os.IsNotExist(err) {
		t.Fatal("database appeared at a lexically cleaned path")
	}
	for _, name := range []string{"a?mode=ro.db", "b#fragment.db", "c%2e%2e.db", "d%20e.db", "e e.db"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			s, err := Open(path, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.CreateProject(ctx, "test", "Filename", "operator"); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil || !strings.HasPrefix(string(data), "SQLite format 3") {
				t.Fatalf("SQLite did not use the checked filename: %v", err)
			}
			entries, err := os.ReadDir(dir)
			// Open now persists a creation marker beside the exact encoded filename.
			if err != nil || len(entries) != 2 || entries[0].Name() != name || entries[1].Name() != name+".created" {
				t.Fatalf("unexpected database files: %v, %v", entries, err)
			}
		})
	}
}

func TestDefaultPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path, err := DefaultPath()
	if err != nil || path != filepath.Join(home, ".eyrie", "state", "state.db") {
		t.Fatalf("DefaultPath = %s, %v", path, err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatal("DefaultPath created files")
	}
}

func TestCreateProject(t *testing.T) {
	s, c, _ := openTestStore(t)
	p, err := s.CreateProject(ctx, "project", "Shared project", "operator")
	want := Project{ID: "project", Title: "Shared project", CreatedAt: c.now().UTC(), UpdatedAt: c.now().UTC()}
	if err != nil || p != want {
		t.Fatalf("CreateProject = %+v, %v; want %+v", p, err, want)
	}
	record := mustGet(t, s, "project")
	if record.Project != want || len(record.Sections) != 0 || len(record.Recent) != 0 {
		t.Fatalf("new project = %+v", record)
	}
	v, ts, err := s.Version(ctx, "project")
	if err != nil || v != 0 || ts != want.UpdatedAt {
		t.Fatalf("Version = %d, %v, %v", v, ts, err)
	}
	counts := rowCounts(t, s)
	c.advance()
	if _, err := s.CreateProject(ctx, "project", "Replacement", "other"); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate = %v", err)
	}
	assertUnchanged(t, s, record, counts)
	for _, id := range []string{"A0._:-", "_bot", ":bot", strings.Repeat("a", 128)} {
		if _, err := s.CreateProject(ctx, id, "Valid IDs", id); err != nil {
			t.Fatalf("valid ID rejected: %v", err)
		}
	}
	for _, id := range []string{"", ".hidden", "-dash", "bad space", "bad/slash", "bad\nline", "é", "a\x00b", strings.Repeat("a", 129)} {
		t.Run(fmt.Sprintf("bad ID %q", id), func(t *testing.T) {
			if _, err := s.CreateProject(ctx, id, "Title", "operator"); !errors.Is(err, ErrBadID) {
				t.Fatalf("project ID: %v", err)
			}
			if _, err := s.CreateProject(ctx, "valid", "Title", id); !errors.Is(err, ErrBadID) {
				t.Fatalf("actor: %v", err)
			}
		})
	}
	for _, title := range []string{"", "two\nlines", "two\rlines", strings.Repeat("a", 201), strings.Repeat("é", 101)} {
		if _, err := s.CreateProject(ctx, "valid", title, "operator"); !errors.Is(err, ErrBadTitle) {
			t.Fatalf("bad title: %v", err)
		}
	}
	if _, err := s.CreateProject(ctx, "invalid-title", "bad\xffUTF-8", "operator"); !errors.Is(err, ErrBadBody) {
		t.Fatalf("invalid UTF-8 title: %v", err)
	}
	if _, err := s.Get(ctx, "invalid-title"); !errors.Is(err, ErrNotFound) {
		t.Fatal("invalid UTF-8 title created a project")
	}
	if _, err := s.CreateProject(ctx, "max-title", strings.Repeat("é", 100), "operator"); err != nil {
		t.Fatal(err)
	}
}

func TestUnknownProjectsAndBadReadIDs(t *testing.T) {
	s, _, _ := openTestStore(t)
	for _, tc := range []struct {
		id   string
		want error
	}{{"missing", ErrNotFound}, {".bad", ErrBadID}} {
		if _, err := s.Get(ctx, tc.id); !errors.Is(err, tc.want) {
			t.Fatalf("Get: %v", err)
		}
		if _, _, err := s.Version(ctx, tc.id); !errors.Is(err, tc.want) {
			t.Fatalf("Version: %v", err)
		}
		if _, err := s.ChangesSince(ctx, tc.id, math.MaxUint64, 0); !errors.Is(err, tc.want) {
			t.Fatalf("ChangesSince: %v", err)
		}
		put := request("state", "body", 0)
		put.ProjectID = tc.id
		if _, _, err := s.PutSection(ctx, put); !errors.Is(err, tc.want) {
			t.Fatalf("PutSection: %v", err)
		}
		if _, _, err := s.Revert(ctx, RevertRequest{ProjectID: tc.id, Section: "state", Actor: "operator", ToVersion: 1}); !errors.Is(err, tc.want) {
			t.Fatalf("Revert: %v", err)
		}
	}
	if got := rowCounts(t, s); !reflect.DeepEqual(got, []int{0, 0, 0, 0, 0}) {
		t.Fatalf("unknown projects wrote rows: %v", got)
	}
}

func TestPutSection(t *testing.T) {
	s, clock, _ := projectStore(t)
	created := clock.now().UTC()
	clock.advance()
	body := "A project update\nwith UTF-8: 世界"
	req := request("state", body, 0)
	section, change := mustPut(t, s, req)
	wantSection := Section{Name: "state", Body: body, Version: 1, UpdatedBy: req.Actor, UpdatedAt: clock.now().UTC()}
	if section != wantSection {
		t.Fatalf("section metadata = %+v", section)
	}
	sum := sha256.Sum256([]byte(body))
	wantChange := Change{Seq: 1, ProjectID: req.ProjectID, Section: req.Section,
		FromVersion: 0, ToVersion: 1, ProjectVersion: 1, Actor: req.Actor,
		Summary: req.Summary, BodySHA256: hex.EncodeToString(sum[:]), TS: clock.now().UTC()}
	if change != wantChange {
		t.Fatalf("change = %+v, want %+v", change, wantChange)
	}
	record := mustGet(t, s, "project")
	if record.Project.Version != 1 || record.Project.CreatedAt != created || record.Project.UpdatedAt != section.UpdatedAt ||
		!reflect.DeepEqual(record.Sections, []Section{section}) || !reflect.DeepEqual(record.Recent, []Change{change}) {
		t.Fatal("Get differs from committed write")
	}
	v, ts, err := s.Version(ctx, "project")
	if err != nil || v != 1 || ts != section.UpdatedAt {
		t.Fatalf("Version = %d, %v, %v", v, ts, err)
	}
	var historyBody, historyActor string
	var historyVersion uint64
	var historyTS int64
	if err := s.db.QueryRow(`SELECT version, body, actor, ts FROM section_history WHERE project_id = ? AND section = ?`, "project", "state").
		Scan(&historyVersion, &historyBody, &historyActor, &historyTS); err != nil {
		t.Fatal(err)
	}
	if historyVersion != 1 || historyBody != body || historyActor != req.Actor || historyTS != section.UpdatedAt.UnixNano() {
		t.Fatal("history does not match the section write")
	}
	pending, err := s.Pending(ctx, 0)
	wantOutbox := OutboxItem{ID: 1, ChangeSeq: change.Seq, ProjectID: req.ProjectID, Section: req.Section,
		ProjectVersion: 1, Actor: req.Actor, State: "pending", CreatedAt: section.UpdatedAt}
	if err != nil || !reflect.DeepEqual(pending, []OutboxItem{wantOutbox}) {
		t.Fatalf("Pending = %+v, %v", pending, err)
	}
	clock.advance()
	req.Body, req.BasedOn, req.Actor = "Next state", 1, "operator"
	next, second := mustPut(t, s, req)
	if next.Version != 2 || next.UpdatedBy != "operator" || next.UpdatedAt != clock.now().UTC() ||
		second.FromVersion != 1 || second.ToVersion != 2 || second.ProjectVersion != 2 || second.Seq <= change.Seq {
		t.Fatal("second write did not advance metadata")
	}
	if got := rowCounts(t, s); !reflect.DeepEqual(got, []int{1, 1, 2, 2, 2}) {
		t.Fatalf("row counts = %v", got)
	}
}

func TestStaleAndNoChangeWriteNothing(t *testing.T) {
	s, clock, _ := projectStore(t)
	current, _ := mustPut(t, s, request("state", "stored body excluded from errors", 0))
	for _, tc := range []struct {
		name    string
		req     PutRequest
		want    error
		current Section
	}{
		{"stale existing", request("state", "proposed body excluded from errors", 0), ErrStale, current},
		{"stale missing", request("owners", "a body", 1), ErrStale, Section{Name: "owners"}},
		{"huge stale version", request("state", "a body", math.MaxUint64), ErrStale, current},
		{"stale identical", request("state", current.Body, 0), ErrStale, current},
		{"no change", request("state", current.Body, 1), ErrNoChange, Section{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, counts := mustGet(t, s, "project"), rowCounts(t, s)
			clock.advance()
			section, change, err := s.PutSection(ctx, tc.req)
			if !errors.Is(err, tc.want) || section != (Section{}) || change != (Change{}) {
				t.Fatalf("rejected write = %+v, %+v, %v", section, change, err)
			}
			if errors.Is(err, ErrStale) {
				var stale *StaleError
				if !errors.As(err, &stale) || stale.Current != tc.current {
					t.Fatal("StaleError did not carry the current section")
				}
			}
			if strings.Contains(err.Error(), current.Body) || strings.Contains(err.Error(), tc.req.Body) {
				t.Fatal("error contained body text")
			}
			assertUnchanged(t, s, before, counts)
		})
	}
}

func TestWriteValidation(t *testing.T) {
	s, _, _ := projectStore(t)
	type validationCase struct {
		name   string
		mutate func(*PutRequest)
		want   error
	}
	var cases []validationCase
	for _, name := range []string{"", "state/0", "state/01", "state/100", "state/-1", "state/+1", "state/1/2", "state/١", "state/1\n", "notes", "State"} {
		cases = append(cases, validationCase{"section " + name, func(r *PutRequest) { r.Section = name }, ErrBadSection})
	}
	for _, summary := range []string{"", "two\nlines", "two\rlines", strings.Repeat("s", 201), strings.Repeat("é", 101)} {
		cases = append(cases, validationCase{fmt.Sprintf("summary %q", summary), func(r *PutRequest) { r.Summary = summary }, ErrBadSummary})
	}
	cases = append(cases,
		validationCase{"oversize", func(r *PutRequest) { r.Body = strings.Repeat("b", 32769) }, ErrTooLarge},
		validationCase{"invalid UTF-8", func(r *PutRequest) { r.Body = "bad\xffUTF-8" }, ErrBadBody},
		validationCase{"invalid UTF-8 summary", func(r *PutRequest) { r.Summary = "bad\xffUTF-8" }, ErrBadBody},
		validationCase{"bad project ID", func(r *PutRequest) { r.ProjectID = "-bad" }, ErrBadID},
		validationCase{"bad actor", func(r *PutRequest) { r.Actor = ".bad" }, ErrBadID},
	)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before, counts := mustGet(t, s, "project"), rowCounts(t, s)
			req := request("state", "private body text", 0)
			tc.mutate(&req)
			_, _, err := s.PutSection(ctx, req)
			if !errors.Is(err, tc.want) {
				t.Fatalf("validation = %v, want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), req.Body) {
				t.Fatal("validation error contained body text")
			}
			assertUnchanged(t, s, before, counts)
		})
	}
	// Sizes are bytes, and multiline and empty bodies are permitted.
	for i, body := range []string{strings.Repeat("b", 32768), strings.Repeat("é", 16384), "", "line 1\nline 2"} {
		req := request(fmt.Sprintf("state/%d", i+1), body, 0)
		req.Summary = strings.Repeat("s", 200)
		mustPut(t, s, req)
	}
	before, counts := mustGet(t, s, "project"), rowCounts(t, s)
	if _, _, err := s.PutSection(ctx, request("state/3", "", 1)); !errors.Is(err, ErrNoChange) {
		t.Fatalf("existing empty body = %v", err)
	}
	assertUnchanged(t, s, before, counts)
}

func TestSecretPatterns(t *testing.T) {
	s, _, _ := projectStore(t)
	// These are synthetic pattern matches, not credentials.
	bodies := []string{"-----BEGIN PRIVATE KEY-----", "-----BEGIN RSA PRIVATE KEY-----",
		"AKIA" + strings.Repeat("A", 16), "sk-" + strings.Repeat("a", 20), "AIza" + strings.Repeat("a", 35)}
	for _, prefix := range []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_"} {
		bodies = append(bodies, prefix+strings.Repeat("a", 30))
	}
	for _, prefix := range []string{"xoxa-", "xoxb-", "xoxp-", "xoxr-", "xoxs-"} {
		bodies = append(bodies, prefix+strings.Repeat("a", 10))
	}
	before, counts := mustGet(t, s, "project"), rowCounts(t, s)
	for i, body := range bodies {
		t.Run(fmt.Sprintf("pattern %d", i), func(t *testing.T) {
			_, _, err := s.PutSection(ctx, request("state", "prefix\n"+body+"\nsuffix", 0))
			if !errors.Is(err, ErrSecretLike) {
				t.Fatalf("secret pattern was not rejected: %v", err)
			}
			if strings.Contains(err.Error(), body) {
				t.Fatal("error disclosed the matched text")
			}
			assertUnchanged(t, s, before, counts)
		})
	}
}

func TestEyrieCredentialsRejectedAcrossStoredText(t *testing.T) {
	s, _, _ := projectStore(t)
	key, err := s.RegisterAgent(ctx, "writer")
	if err != nil {
		t.Fatal(err)
	}
	before, counts := mustGet(t, s, "project"), rowCounts(t, s)
	for _, field := range []string{"body", "summary", "revert summary", "title"} {
		t.Run(field, func(t *testing.T) {
			req := request("state", "replacement", 0)
			switch field {
			case "body":
				req.Body = key
				_, _, err = s.PutSection(ctx, req)
			case "summary":
				req.Summary = key
				_, _, err = s.PutSection(ctx, req)
			case "revert summary":
				_, _, err = s.Revert(ctx, RevertRequest{ProjectID: "project", Section: "state", Actor: "writer", Summary: key, ToVersion: 1})
			case "title":
				_, err = s.CreateProject(ctx, "another-project", key, "operator")
			}
			if !errors.Is(err, ErrSecretLike) {
				t.Fatal("credential was not rejected as secret_like")
			}
			assertUnchanged(t, s, before, counts)
		})
	}
}

func TestStrandsAndSectionOrder(t *testing.T) {
	s, _, _ := projectStore(t)
	for _, section := range []string{"decisions", "state/99", "state/10", "owners", "state/2", "state/1", "open_items", "state"} {
		mustPut(t, s, request(section, "initial "+section, 0))
	}
	first, _ := mustPut(t, s, request("state/1", "changed first strand", 1))
	second, _ := mustPut(t, s, request("state/2", "changed second strand", 1))
	if first.Version != 2 || second.Version != 2 {
		t.Fatal("strands share a version counter")
	}
	record := mustGet(t, s, "project")
	var names []string
	for _, section := range record.Sections {
		names = append(names, section.Name)
		wantVersion := uint64(1)
		if section.Name == "state/1" || section.Name == "state/2" {
			wantVersion = 2
		}
		if section.Version != wantVersion {
			t.Fatal("unexpected independent section version")
		}
	}
	if want := []string{"state", "state/1", "state/2", "state/10", "state/99", "owners", "open_items", "decisions"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("section order = %v", names)
	}
	if record.Project.Version != 10 {
		t.Fatalf("project version = %d", record.Project.Version)
	}
}

func TestChangesSinceAndRecent(t *testing.T) {
	s, clock, _ := projectStore(t)
	if _, err := s.CreateProject(ctx, "other", "Other project", "operator"); err != nil {
		t.Fatal(err)
	}
	for i := uint64(0); i < 505; i++ {
		clock.advance()
		mustPut(t, s, request("state", fmt.Sprintf("body %d", i), i))
		if i == 250 {
			req := request("state", "isolated other project", 0)
			req.ProjectID = "other"
			mustPut(t, s, req)
		}
	}
	for _, tc := range []struct {
		name  string
		since uint64
		limit int
		want  int
	}{
		{"default", 0, 0, 100}, {"negative", 0, -1, 1}, {"one", 0, 1, 1},
		{"bounded", 0, 500, 500}, {"clamped", 0, 999, 500}, {"since", 500, 100, 5},
		{"at head", 505, 100, 0}, {"future", 1000, 100, 0}, {"unsigned maximum", math.MaxUint64, 100, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changes, err := s.ChangesSince(ctx, "project", tc.since, tc.limit)
			if err != nil || len(changes) != tc.want {
				t.Fatalf("changes = %d, %v; want %d", len(changes), err, tc.want)
			}
			for i, change := range changes {
				if change.ProjectID != "project" || change.ProjectVersion != tc.since+uint64(i)+1 ||
					change.ToVersion != change.ProjectVersion || i > 0 && change.Seq <= changes[i-1].Seq {
					t.Fatalf("wrong ordering or filter at change %d", i)
				}
			}
		})
	}
	record := mustGet(t, s, "project")
	if len(record.Recent) != 20 {
		t.Fatalf("recent count = %d", len(record.Recent))
	}
	for i, change := range record.Recent {
		if change.ProjectVersion != 505-uint64(i) || change.ProjectID != "project" ||
			i > 0 && change.Seq >= record.Recent[i-1].Seq {
			t.Fatal("Recent is not newest-first")
		}
	}
}

func TestRevert(t *testing.T) {
	s, clock, _ := projectStore(t)
	one, _ := mustPut(t, s, request("state", "original", 0))
	mustPut(t, s, request("state", "replacement", 1))
	clock.advance()
	req := RevertRequest{ProjectID: "project", Section: "state", ToVersion: 1, BasedOn: 2, Actor: "operator"}
	section, change, err := s.Revert(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if section.Body != one.Body || section.Version != 3 || section.UpdatedBy != "operator" || section.UpdatedAt != clock.now().UTC() ||
		change.FromVersion != 2 || change.ToVersion != 3 || change.RevertOf != 1 || change.ProjectVersion != 3 ||
		change.Summary != "revert to v1" || change.Actor != "operator" || change.TS != clock.now().UTC() || change.Imported {
		t.Fatal("revert metadata is incorrect")
	}
	if got := mustGet(t, s, "project"); got.Recent[0] != change || got.Sections[0] != section {
		t.Fatal("revert did not persist its result")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*RevertRequest)
		want   error
	}{
		{"stale", func(r *RevertRequest) { r.BasedOn = 2 }, ErrStale},
		{"missing history", func(r *RevertRequest) { r.ToVersion = 99 }, ErrNotFound},
		{"zero history", func(r *RevertRequest) { r.ToVersion = 0 }, ErrNotFound},
		{"large history", func(r *RevertRequest) { r.ToVersion = math.MaxUint64 }, ErrNotFound},
		{"identical", func(r *RevertRequest) { r.ToVersion = 1 }, ErrNoChange},
		{"bad section", func(r *RevertRequest) { r.Section = "state/01" }, ErrBadSection},
		{"bad actor", func(r *RevertRequest) { r.Actor = ".actor" }, ErrBadID},
		{"bad project", func(r *RevertRequest) { r.ProjectID = "-project" }, ErrBadID},
		{"bad summary", func(r *RevertRequest) { r.Summary = "two\nlines" }, ErrBadSummary},
		{"other section history", func(r *RevertRequest) { r.Section, r.BasedOn = "owners", 0 }, ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, counts := mustGet(t, s, "project"), rowCounts(t, s)
			r := req
			r.BasedOn = 3
			tc.mutate(&r)
			_, _, err := s.Revert(ctx, r)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Revert = %v, want %v", err, tc.want)
			}
			if errors.Is(err, ErrStale) {
				var stale *StaleError
				if !errors.As(err, &stale) || stale.Current != section {
					t.Fatal("revert lost the current section")
				}
			}
			assertUnchanged(t, s, before, counts)
		})
	}
	// An explicit summary is preserved, and the previous replacement remains
	// available even after a revert.
	req.ToVersion, req.BasedOn, req.Summary = 2, 3, "restore replacement"
	section, change, err = s.Revert(ctx, req)
	if err != nil || section.Body != "replacement" || section.Version != 4 || change.RevertOf != 2 || change.Summary != req.Summary {
		t.Fatalf("second revert = %+v, %+v, %v", section, change, err)
	}
}

func TestAppendOnlyTriggers(t *testing.T) {
	s, _, _ := projectStore(t)
	mustPut(t, s, request("state", "immutable history", 0))
	before, counts := mustGet(t, s, "project"), rowCounts(t, s)
	for _, statement := range []string{
		`UPDATE changes SET summary = 'changed'`,
		`DELETE FROM changes`,
		`UPDATE section_history SET body = 'changed'`,
		`DELETE FROM section_history`,
		`INSERT OR REPLACE INTO changes SELECT * FROM changes`,
		`INSERT OR REPLACE INTO section_history SELECT * FROM section_history`,
	} {
		if _, err := s.db.Exec(statement); err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Fatalf("immutable table accepted %s: %v", statement, err)
		}
		assertUnchanged(t, s, before, counts)
	}
	var body string
	if err := s.db.QueryRow(`SELECT body FROM section_history`).Scan(&body); err != nil || body != "immutable history" {
		t.Fatal("history changed despite triggers")
	}
}

func TestTransactionRollsBackAllRows(t *testing.T) {
	for _, revert := range []bool{false, true} {
		t.Run(fmt.Sprintf("revert=%v", revert), func(t *testing.T) {
			s, _, _ := projectStore(t)
			mustPut(t, s, request("state", "first", 0))
			mustPut(t, s, request("state", "second", 1))
			before, counts := mustGet(t, s, "project"), rowCounts(t, s)
			// Fail at the final insert, after section, project, history, and
			// change mutations have all executed inside the transaction.
			if _, err := s.db.Exec(`CREATE TRIGGER reject_outbox BEFORE INSERT ON outbox
				BEGIN SELECT RAISE(ABORT, 'injected outbox failure'); END`); err != nil {
				t.Fatal(err)
			}
			var err error
			if revert {
				_, _, err = s.Revert(ctx, RevertRequest{ProjectID: "project", Section: "state", ToVersion: 1, BasedOn: 2, Actor: "operator"})
			} else {
				_, _, err = s.PutSection(ctx, request("state", "third body excluded from errors", 2))
			}
			if err == nil || !strings.Contains(err.Error(), "injected outbox failure") || strings.Contains(err.Error(), "third body") {
				t.Fatalf("expected final-insert failure, got %v", err)
			}
			assertUnchanged(t, s, before, counts)
			if _, err := s.db.Exec(`DROP TRIGGER reject_outbox`); err != nil {
				t.Fatal(err)
			}
			section, change := mustPut(t, s, request("state", "after rollback", 2))
			if section.Version != 3 || change.ProjectVersion != 3 {
				t.Fatal("rollback consumed versions")
			}
		})
	}
}

func TestConcurrentWrites(t *testing.T) {
	for _, handles := range []int{1, 2} {
		for _, initial := range []uint64{0, 1} {
			t.Run(fmt.Sprintf("same section handles=%d initial=%d", handles, initial), func(t *testing.T) {
				s, clock, path := projectStore(t)
				stores := []*Store{s}
				if handles == 2 {
					other, err := Open(path, Options{Now: clock.now})
					if err != nil {
						t.Fatal(err)
					}
					defer other.Close()
					stores = append(stores, other)
				}
				if initial == 1 {
					mustPut(t, s, request("state", "initial body", 0))
				}
				type result struct {
					section Section
					change  Change
					err     error
				}
				start := make(chan struct{})
				results := make(chan result, 8)
				for i := range 8 {
					go func() {
						<-start
						section, change, err := stores[i%len(stores)].PutSection(ctx, request("state", fmt.Sprintf("contender %d", i), initial))
						results <- result{section, change, err}
					}()
				}
				close(start)
				var winner Section
				wins, staleCount := 0, 0
				var staleSections []Section
				for range 8 {
					r := <-results
					if r.err == nil {
						wins++
						winner = r.section
						if r.change.ProjectVersion != initial+1 {
							t.Fatal("winner got wrong project version")
						}
					} else if errors.Is(r.err, ErrStale) {
						staleCount++
						var stale *StaleError
						if !errors.As(r.err, &stale) {
							t.Fatal("stale error is missing Current")
						}
						staleSections = append(staleSections, stale.Current)
					} else {
						t.Fatalf("unexpected race error: %v", r.err)
					}
				}
				if wins != 1 || staleCount != 7 {
					t.Fatalf("wins=%d stale=%d", wins, staleCount)
				}
				for _, current := range staleSections {
					if current != winner {
						t.Fatal("loser did not see the committed winner")
					}
				}
				record := mustGet(t, s, "project")
				if record.Project.Version != initial+1 || len(record.Sections) != 1 || record.Sections[0] != winner {
					t.Fatal("race left inconsistent versions")
				}
				wantRows := int(initial + 1)
				if got := rowCounts(t, s); !reflect.DeepEqual(got, []int{1, 1, wantRows, wantRows, wantRows}) {
					t.Fatalf("losers left audit rows: %v", got)
				}
			})
		}
		for _, sections := range [][2]string{{"state", "owners"}, {"state/1", "state/2"}} {
			t.Run(fmt.Sprintf("different sections handles=%d %v", handles, sections), func(t *testing.T) {
				s, clock, path := projectStore(t)
				other := s
				if handles == 2 {
					var err error
					other, err = Open(path, Options{Now: clock.now})
					if err != nil {
						t.Fatal(err)
					}
					defer other.Close()
				}
				start := make(chan struct{})
				results := make(chan error, 2)
				for i, store := range []*Store{s, other} {
					go func() {
						<-start
						_, _, err := store.PutSection(ctx, request(sections[i], fmt.Sprintf("writer %d", i), 0))
						results <- err
					}()
				}
				close(start)
				for range 2 {
					if err := <-results; err != nil {
						t.Fatalf("independent write failed: %v", err)
					}
				}
				record := mustGet(t, s, "project")
				if record.Project.Version != 2 || len(record.Sections) != 2 || len(record.Recent) != 2 ||
					record.Recent[0].ProjectVersion != 2 || record.Recent[1].ProjectVersion != 1 {
					t.Fatal("independent writes lost a project version")
				}
				for _, section := range record.Sections {
					if section.Version != 1 {
						t.Fatal("independent section version was advanced twice")
					}
				}
				if got := rowCounts(t, s); !reflect.DeepEqual(got, []int{1, 2, 2, 2, 2}) {
					t.Fatalf("independent write row counts = %v", got)
				}
			})
		}
	}
}

func TestOutbox(t *testing.T) {
	s, clock, _ := projectStore(t)
	body := "body text never copied into outbox columns"
	_, first := mustPut(t, s, request("state", body, 0))
	clock.advance()
	_, second := mustPut(t, s, request("owners", "second body", 0))
	pending, err := s.Pending(ctx, 0)
	if err != nil || len(pending) != 2 || pending[0].ChangeSeq != first.Seq || pending[1].ChangeSeq != second.Seq ||
		pending[0].ID >= pending[1].ID || !pending[0].CreatedAt.Before(pending[1].CreatedAt) {
		t.Fatalf("pending order = %+v, %v", pending, err)
	}
	for _, limit := range []int{1, -1} {
		limited, err := s.Pending(ctx, limit)
		if err != nil || len(limited) != 1 || limited[0] != pending[0] {
			t.Fatalf("Pending limit %d = %+v, %v", limit, limited, err)
		}
	}
	// Inspect every actual column, including fields not exposed by the API.
	for _, table := range []string{"outbox", "changes"} {
		rows, err := s.db.Query(`SELECT * FROM ` + table)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for _, column := range columns {
			if column == "body" {
				t.Fatalf("%s has a body column", table)
			}
		}
		for rows.Next() {
			values := make([]any, len(columns))
			dest := make([]any, len(columns))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			for _, value := range values {
				if strings.Contains(fmt.Sprint(value), body) {
					t.Fatalf("%s contains body text", table)
				}
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
	}
	if err := s.MarkFailed(ctx, pending[0].ID, 3); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkFailed(ctx, pending[0].ID, 4); !errors.Is(err, ErrBadTransition) {
		t.Fatalf("failed -> failed = %v", err)
	}
	if err := s.MarkSent(ctx, pending[1].ID); err != nil {
		t.Fatal(err)
	}
	if items, err := s.Pending(ctx, 0); err != nil || len(items) != 0 {
		t.Fatalf("Pending includes failed/sent items: %+v, %v", items, err)
	}
	if err := s.MarkSent(ctx, pending[0].ID); err != nil {
		t.Fatalf("failed -> sent = %v", err)
	}
	for _, item := range pending {
		if err := s.MarkSent(ctx, item.ID); !errors.Is(err, ErrBadTransition) {
			t.Fatalf("sent -> sent = %v", err)
		}
		if err := s.MarkFailed(ctx, item.ID, 9); !errors.Is(err, ErrBadTransition) {
			t.Fatalf("sent -> failed = %v", err)
		}
		var state string
		var attempts int
		if err := s.db.QueryRow(`SELECT state, attempts FROM outbox WHERE id = ?`, item.ID).Scan(&state, &attempts); err != nil {
			t.Fatal(err)
		}
		wantAttempts := 0
		if item.ID == pending[0].ID {
			wantAttempts = 3
		}
		if state != "sent" || attempts != wantAttempts {
			t.Fatal("outbox transition changed attempts or left wrong state")
		}
	}
	if err := s.MarkSent(ctx, 999); !errors.Is(err, ErrBadTransition) {
		t.Fatalf("unknown MarkSent = %v", err)
	}
	if err := s.MarkFailed(ctx, 999, 1); !errors.Is(err, ErrBadTransition) {
		t.Fatalf("unknown MarkFailed = %v", err)
	}
	mustPut(t, s, request("decisions", "third body", 0))
	items, err := s.Pending(ctx, 0)
	if err != nil || len(items) != 1 {
		t.Fatal("missing third outbox entry")
	}
	if err := s.MarkFailed(ctx, items[0].ID, -1); !errors.Is(err, ErrBadTransition) {
		t.Fatalf("negative attempts = %v", err)
	}
	if after, err := s.Pending(ctx, 0); err != nil || !reflect.DeepEqual(after, items) {
		t.Fatal("invalid attempts changed the pending row")
	}
}

func TestReopen(t *testing.T) {
	s, clock, path := projectStore(t)
	mustPut(t, s, request("state", "persistent first", 0))
	mustPut(t, s, request("state", "persistent second", 1))
	if _, _, err := s.Revert(ctx, RevertRequest{ProjectID: "project", Section: "state", ToVersion: 1, BasedOn: 2, Actor: "operator"}); err != nil {
		t.Fatal(err)
	}
	before := mustGet(t, s, "project")
	pending, err := s.Pending(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	counts := rowCounts(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, Options{Now: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if after := mustGet(t, reopened, "project"); !reflect.DeepEqual(after, before) {
		t.Fatal("record changed across reopen")
	}
	if after, err := reopened.Pending(ctx, 0); err != nil || !reflect.DeepEqual(after, pending) {
		t.Fatal("outbox changed across reopen")
	}
	if after := rowCounts(t, reopened); !reflect.DeepEqual(after, counts) {
		t.Fatal("row counts changed across reopen")
	}
	mustPut(t, reopened, request("state", "write after reopen", 3))
}
