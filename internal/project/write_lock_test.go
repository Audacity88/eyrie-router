//go:build darwin || linux || dragonfly || freebsd || netbsd || openbsd

package project

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestProjectSeparateStoresStaleRevision(t *testing.T) {
	s := &Store{dir: t.TempDir()}
	p, err := s.Create(CreateRequest{Name: "original"})
	if err != nil {
		t.Fatal(err)
	}
	other := &Store{dir: s.dir}
	start := make(chan struct{})
	results := make(chan error, 2)
	for i, store := range []*Store{s, other} {
		snapshot := *p
		snapshot.Name = fmt.Sprintf("writer-%d", i)
		go func() {
			<-start
			results <- store.Save(snapshot)
		}()
	}
	close(start)
	assertOneConflict(t, <-results, <-results)
	got, err := s.Get(p.ID)
	if err != nil || got.Revision != p.Revision+1 {
		t.Fatalf("revision after competing saves: %+v, %v", got, err)
	}
}

func assertOneConflict(t *testing.T, first, second error) {
	t.Helper()
	if !((first == nil && errors.Is(second, ErrConflict)) ||
		(second == nil && errors.Is(first, ErrConflict))) {
		t.Fatalf("want one save and one conflict, got %v and %v", first, second)
	}
}

// Check every metadata entry point against a lock held by a different Store.
func TestProjectWritersShareCoordination(t *testing.T) {
	writers := map[string]func(*Store, *Project) error{
		"create": func(s *Store, p *Project) error {
			_, err := s.Create(CreateRequest{Name: p.Name})
			return err
		},
		"save":   func(s *Store, p *Project) error { return s.Save(*p) },
		"delete": func(s *Store, p *Project) error { return s.Delete(p.ID) },
		"add":    func(s *Store, p *Project) error { return s.AddAgent(p.ID, "new") },
		"remove": func(s *Store, p *Project) error { return s.RemoveAgent(p.ID, "old") },
		"fields": func(s *Store, p *Project) error { return s.LinkCaptain(p.ID, "", "captain") },
		"targets": func(s *Store, p *Project) error {
			b := targetFixture()
			b.ProjectID = p.ID
			_, err := s.SetTargetBindings(p.ID, p.Revision, []TargetBinding{b}, nil)
			return err
		},
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			s := &Store{dir: t.TempDir()}
			p, err := s.Create(CreateRequest{Name: "shared lock"})
			if err != nil {
				t.Fatal(err)
			}
			unlock, err := s.lockWrite()
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- write(&Store{dir: s.dir}, p) }()
			select {
			case err := <-done:
				unlock()
				t.Fatalf("writer bypassed shared lock: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			unlock()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("writer did not resume after lock release")
			}
		})
	}
}

type fixtureWriter struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	output *bufio.Scanner
	stderr bytes.Buffer
}

func startFixtureWriter(t *testing.T, s *Store, id, mode string) *fixtureWriter {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	w := &fixtureWriter{cmd: exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProjectWriterProcess$")}
	w.cmd.Env = append(os.Environ(), "EYRIE_PROJECT_WRITER_DIR="+s.dir,
		"EYRIE_PROJECT_WRITER_ID="+id, "EYRIE_PROJECT_WRITER_MODE="+mode)
	w.cmd.Stderr = &w.stderr
	input, err := w.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	w.input = input
	output, err := w.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	w.output = bufio.NewScanner(output)
	if err := w.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = w.cmd.Wait()
	})
	if !w.output.Scan() || w.output.Text() != "ready" {
		_ = w.cmd.Wait()
		t.Fatalf("writer did not become ready: %s, %s", w.output.Text(), w.stderr.String())
	}
	return w
}

func (w *fixtureWriter) run(t *testing.T) string {
	t.Helper()
	if _, err := io.WriteString(w.input, "go\n"); err != nil {
		t.Fatal(err)
	}
	_ = w.input.Close()
	return w.finish(t)
}

func (w *fixtureWriter) finish(t *testing.T) string {
	t.Helper()
	var lines []string
	for w.output.Scan() {
		lines = append(lines, w.output.Text())
	}
	if err := w.output.Err(); err != nil {
		t.Fatal(err)
	}
	if err := w.cmd.Wait(); err != nil {
		t.Fatalf("fixture writer: %v, %s", err, w.stderr.String())
	}
	return strings.Join(lines, "\n")
}

func TestProjectSubprocessStaleRevision(t *testing.T) {
	for _, mode := range []string{"save", "replace-targets"} {
		t.Run(mode, func(t *testing.T) { testProjectSubprocessStaleRevision(t, mode) })
	}
}

func testProjectSubprocessStaleRevision(t *testing.T, mode string) {
	t.Helper()
	s := &Store{dir: t.TempDir()}
	p, err := s.Create(CreateRequest{Name: "original"})
	if err != nil {
		t.Fatal(err)
	}
	first := startFixtureWriter(t, s, p.ID, mode)
	second := startFixtureWriter(t, s, p.ID, mode)
	// Both subprocesses have read the same revision before either writes.
	for _, w := range []*fixtureWriter{first, second} {
		if _, err := io.WriteString(w.input, "go\n"); err != nil {
			t.Fatal(err)
		}
		_ = w.input.Close()
	}
	results := []string{first.finish(t), second.finish(t)}
	slices.Sort(results)
	if !slices.Equal(results, []string{"conflict", "saved"}) {
		t.Fatalf("subprocess saves: %v", results)
	}
	got, err := s.Get(p.ID)
	if err != nil || got.Revision != p.Revision+1 {
		t.Fatalf("revision after subprocess saves: %+v, %v", got, err)
	}
}

func TestProjectSubprocessFieldsAndAtomicReplacement(t *testing.T) {
	s := &Store{dir: t.TempDir()}
	p, err := s.Create(CreateRequest{Name: "original"})
	if err != nil {
		t.Fatal(err)
	}
	first := startFixtureWriter(t, s, p.ID, "agents")
	second := startFixtureWriter(t, s, p.ID, "targets")
	// This reader uses no Store mutex or filesystem lock.
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	observed := make(chan error, 1)
	go func() {
		var revision uint64
		for {
			data, err := os.ReadFile(s.path(p.ID))
			var got Project
			if err == nil {
				err = json.Unmarshal(data, &got)
			}
			if err == nil && (got.ID != p.ID || got.Name != p.Name || got.Revision < revision) {
				err = fmt.Errorf("incomplete or regressed project: %+v", got)
			}
			if err != nil {
				observed <- err
				return
			}
			revision = got.Revision
			select {
			case <-ctx.Done():
				observed <- nil
				return
			default:
			}
		}
	}()
	for _, w := range []*fixtureWriter{first, second} {
		if _, err := io.WriteString(w.input, "go\n"); err != nil {
			t.Fatal(err)
		}
		_ = w.input.Close()
	}
	if first.finish(t) != "updated" || second.finish(t) != "updated" {
		t.Fatal("subprocess updates did not complete")
	}
	// Stop the reader before inspecting the final result.
	stop()
	if err := <-observed; err != nil {
		t.Fatalf("atomic replacement reader: %v", err)
	}
	got, err := s.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.RoleAgentIDs) != 25 || len(got.TargetBindings) != 1 ||
		got.TargetBindings[0].NativeThreadID != "thread-24" ||
		!slices.Equal(got.UnmappedConfigModels, []string{"local-model"}) || got.Revision != 51 {
		t.Fatalf("unrelated fields lost: %+v", got)
	}
	for i := range 25 {
		if !slices.Contains(got.RoleAgentIDs, fmt.Sprintf("agent-%d", i)) {
			t.Fatalf("missing agent-%d", i)
		}
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".tmp-") {
			t.Fatalf("successful replacement left temporary file %s", entry.Name())
		}
	}
}

func TestProjectWriteLockReleaseOnFailureAndExit(t *testing.T) {
	s := &Store{dir: t.TempDir()}
	p, err := s.Create(CreateRequest{Name: "original"})
	if err != nil {
		t.Fatal(err)
	}
	other := &Store{dir: s.dir}
	// Force a persistence failure after acquiring the lock and reading JSON.
	_, err = s.updateFields(p.ID, func(p *Project) (bool, error) {
		p.Name = "must not persist"
		// AtomicWrite cannot rename a file over a directory.
		if err := os.Remove(s.path(p.ID)); err != nil {
			return false, err
		}
		return true, os.Mkdir(s.path(p.ID), 0o700)
	})
	if err == nil {
		t.Fatal("expected failed atomic replacement")
	}
	if err := os.Remove(s.path(p.ID)); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(p.ID), data, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- other.AddAgent(p.ID, "after-failure") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("failed writer retained lock")
	}
	w := startFixtureWriter(t, s, p.ID, "abandon")
	go func() { done <- other.AddAgent(p.ID, "after-exit") }()
	select {
	case err := <-done:
		t.Fatalf("writer bypassed subprocess lock: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if result := w.run(t); result != "" {
		t.Fatalf("abandoned writer output: %s", result)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("exited writer retained lock")
	}
	listed, err := s.List()
	if err != nil || len(listed) != 1 {
		t.Fatalf("lock file affected listing: %+v, %v", listed, err)
	}
	if _, err := os.Stat(filepath.Join(s.dir, ".write.lock")); err != nil {
		t.Fatal("lock file must remain in place:", err)
	}
}

func TestProjectWriteLockFailureRejectsWrite(t *testing.T) {
	s := &Store{dir: t.TempDir()}
	p, err := s.Create(CreateRequest{Name: "original"})
	if err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(s.dir, ".write.lock")
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	p.Name = "must not persist"
	if err := s.Save(*p); err == nil {
		t.Fatal("write succeeded without coordination")
	}
	got, err := s.Get(p.ID)
	if err != nil || got.Name != "original" || got.Revision != p.Revision {
		t.Fatalf("lock failure changed project: %+v, %v", got, err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	// Retrying the same Store also checks release of its instance mutex.
	if err := s.Save(*p); err != nil {
		t.Fatal(err)
	}
}

// This helper only touches the temporary project fixtures passed by its parent.
func TestProjectWriterProcess(t *testing.T) {
	dir := os.Getenv("EYRIE_PROJECT_WRITER_DIR")
	if dir == "" {
		return
	}
	s := &Store{dir: dir}
	id, mode := os.Getenv("EYRIE_PROJECT_WRITER_ID"), os.Getenv("EYRIE_PROJECT_WRITER_MODE")
	p, err := s.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if mode == "abandon" {
		unlock, err := s.lockWrite()
		if err != nil {
			t.Fatal(err)
		}
		// Retain the descriptor until os.Exit, which skips deferred cleanup.
		defer unlock()
	}
	fmt.Println("ready")
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	switch mode {
	case "abandon":
		os.Exit(0)
	case "save", "replace-targets":
		var err error
		if mode == "save" {
			p.Name = "subprocess"
			err = s.Save(*p)
		} else {
			b := targetFixture()
			b.ProjectID = id
			_, err = s.SetTargetBindings(id, p.Revision, []TargetBinding{b}, nil)
		}
		if errors.Is(err, ErrConflict) {
			fmt.Println("conflict")
		} else if err != nil {
			t.Fatal(err)
		} else {
			fmt.Println("saved")
		}
	case "agents", "targets":
		for i := range 25 {
			if mode == "agents" {
				err = s.AddAgent(id, fmt.Sprintf("agent-%d", i))
			} else {
				b := targetFixture()
				b.ProjectID, b.NativeThreadID = id, fmt.Sprintf("thread-%d", i)
				for {
					fresh, readErr := s.Get(id)
					if readErr != nil {
						t.Fatal(readErr)
					}
					// These controlled fixtures intentionally replace the same
					// map while the other process adds roster entries.
					_, err = s.SetTargetBindings(id, fresh.Revision, []TargetBinding{b}, nil)
					if !errors.Is(err, ErrConflict) {
						break
					}
				}
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		fmt.Println("updated")
	default:
		t.Fatalf("unknown fixture writer mode %q", mode)
	}
	// Keep stdout a protocol instead of adding the test runner's PASS line.
	os.Exit(0)
}
