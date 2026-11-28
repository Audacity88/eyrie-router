package projectstate

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
)

func signalFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
}

func awaitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Re-exec the test binary so SQLite connections and flock ownership are genuinely
// independent. Any error, including ErrBusy, fails the child and parent tests.
func TestMaintenanceProcessHelper(t *testing.T) {
	mode := os.Getenv("SPS_R2_MODE")
	if mode == "" {
		return
	}
	path, control := os.Getenv("SPS_R2_PATH"), os.Getenv("SPS_R2_CONTROL")
	id := os.Getenv("SPS_R2_ID")
	if mode == "validate" {
		testHookValidation = func() { signalFile(t, control+".validating"); awaitFile(t, control+".release") }
	}
	if mode == "migrate" {
		testHookMigrated = func() { fmt.Println("migrated=true") }
	}
	if mode == "fresh" || mode == "read" || mode == "write" || mode == "migrate" {
		signalFile(t, control+".ready"+id)
		awaitFile(t, control+".start")
	}
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if mode == "close" || mode == "deferred-close" {
		var finish func() error
		if mode == "deferred-close" {
			// sql.DB.Close does not wait for checked-out transactions. Their
			// eventual pool disposal still needs a live maintenance descriptor.
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			finish = tx.Rollback
		} else {
			finish = s.Close
		}
		signalFile(t, control+".ready")
		awaitFile(t, control+".close")
		testHookMaintenanceContention = func() { signalFile(t, control+".contended") }
		if err := finish(); err != nil {
			t.Fatal(err)
		}
		signalFile(t, control+".closed")
		return
	}
	if mode == "cancel" {
		// A live recursive statement ensures cancellation reaches SQLite, rather
		// than just returning at database/sql's pre-canceled-context check.
		canceled, cancel := context.WithCancel(ctx)
		defer cancel()
		if err := sqlite.RegisterScalarFunction("sps_query_started", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
			signalFile(t, control+".ready")
			return int64(1), nil
		}); err != nil {
			t.Fatal(err)
		}
		// Registering a function affects new connections, so reopen the Store.
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s, err = Open(path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		testHookMaintenanceContention = func() { signalFile(t, control+".contended") }
		go func() { awaitFile(t, control+".cancel"); cancel() }()
		var total int64
		err = s.db.QueryRowContext(canceled, `WITH RECURSIVE n(x) AS (SELECT sps_query_started() UNION ALL SELECT x+1 FROM n) SELECT sum(x) FROM n`).Scan(&total)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled query: %v", err)
		}
		if n := s.db.Stats().OpenConnections; n != 0 {
			t.Fatalf("interrupted connection was not discarded: %d open", n)
		}
		signalFile(t, control+".disposed")
		awaitFile(t, control+".reconnect")
		if _, _, err := s.Version(ctx, "project"); err != nil {
			t.Fatal(err)
		}
		signalFile(t, control+".reconnected")
		mustPut(t, s, request("state", "after cancellation", 2))
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		return
	}
	if mode == "synthetic" {
		if _, err := s.CreateProject(ctx, "project", "Crash", "operator"); err != nil {
			t.Fatal(err)
		}
		mustPut(t, s, request("state", "checkpointed first", 0))
		execRaw(t, s.db, `PRAGMA wal_checkpoint(TRUNCATE)`)
		mustPut(t, s, request("state", "checkpointed second", 1))
		var busy, log, done int
		if err := s.db.QueryRow(`PRAGMA wal_checkpoint(FULL)`).Scan(&busy, &log, &done); err != nil || busy != 0 || log == 0 || done != log {
			t.Fatalf("checkpoint = %d/%d/%d, %v", busy, log, done, err)
		}
		signalFile(t, control+".ready")
		awaitFile(t, control+".never") // parent sends SIGKILL, without a clean Close
		t.Fatal("unexpected release")
	}
	if mode == "migrate" {
		if s.Created() {
			t.Fatal("migration reported fresh creation")
		}
		assertCurrentStore(t, s)
		got := mustGet(t, s, "project")
		if got.Project.Version != 3 || len(got.Recent) != 3 || sectionNamed(t, s, "state").Version != 2 {
			t.Fatal("process observed incomplete migration or lost v1 data")
		}
		fmt.Printf("opened=v%d\n", schemaVersion)
	} else if mode == "fresh" {
		fmt.Printf("created=%t\n", s.Created())
	} else if mode == "read" || mode == "write" {
		loops := 0
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			if loops > 0 {
				s, err = Open(path, Options{})
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := s.Version(ctx, "project"); err != nil {
				t.Fatal(err)
			}
			if mode == "write" {
				var based uint64
				for {
					r := request("state", fmt.Sprintf("%s/%d/%d", id, loops, time.Now().UnixNano()), based)
					_, _, err := s.PutSection(ctx, r)
					if err == nil {
						break
					}
					var stale *StaleError
					if !errors.As(err, &stale) {
						t.Fatal(err)
					}
					based = stale.Current.Version
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			loops++
		}
		if loops == 0 {
			t.Fatal("no churn iterations")
		}
		fmt.Printf("loops=%d\n", loops)
		return
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

type maintenanceChild struct {
	cmd    *exec.Cmd
	output bytes.Buffer
}

func startMaintenanceChild(t *testing.T, mode, path, control, id string) *maintenanceChild {
	t.Helper()
	timeout, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	c := &maintenanceChild{cmd: exec.CommandContext(timeout, os.Args[0], "-test.run=^TestMaintenanceProcessHelper$")}
	c.cmd.Env = append(os.Environ(), "SPS_R2_MODE="+mode, "SPS_R2_PATH="+path, "SPS_R2_CONTROL="+control, "SPS_R2_ID="+id)
	c.cmd.Stdout, c.cmd.Stderr = &c.output, &c.output
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if c.cmd.ProcessState == nil {
			_ = c.cmd.Process.Kill()
			_ = c.cmd.Wait()
		}
	})
	return c
}

func (c *maintenanceChild) wait(t *testing.T) string {
	t.Helper()
	if err := c.cmd.Wait(); err != nil {
		t.Fatalf("child: %v\n%s", err, c.output.String())
	}
	return c.output.String()
}

func runMaintenanceGroup(t *testing.T, mode, path string) []string {
	t.Helper()
	control := filepath.Join(t.TempDir(), "control")
	children := make([]*maintenanceChild, 12)
	for i := range children {
		children[i] = startMaintenanceChild(t, mode, path, control, strconv.Itoa(i))
	}
	for i := range children {
		awaitFile(t, control+".ready"+strconv.Itoa(i))
	}
	signalFile(t, control+".start")
	out := make([]string, len(children))
	for i, c := range children {
		out[i] = c.wait(t)
	}
	return out
}

func TestConcurrentFreshProcesses(t *testing.T) {
	for round := range 5 {
		t.Run(strconv.Itoa(round), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.db")
			created := 0
			for _, output := range runMaintenanceGroup(t, "fresh", path) {
				if strings.Contains(output, "created=true\n") {
					created++
				} else if !strings.Contains(output, "created=false\n") {
					t.Fatalf("missing result: %s", output)
				}
			}
			if created != 1 {
				t.Fatalf("creators = %d, want 1", created)
			}
		})
	}
}

func TestChurnProcesses(t *testing.T) {
	for _, mode := range []string{"read", "write"} {
		t.Run(mode, func(t *testing.T) {
			path := populatedClosedStore(t)
			runMaintenanceGroup(t, mode, path)
			s, err := Open(path, Options{}) // full consistency check after every process exits
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestConcurrentCloseWaitsForValidation(t *testing.T) {
	for _, mode := range []string{"close", "deferred-close"} {
		t.Run(mode, func(t *testing.T) { testCloseWaitsForValidation(t, mode) })
	}
}

func testCloseWaitsForValidation(t *testing.T, mode string) {
	t.Helper()
	path := populatedClosedStore(t)
	control := filepath.Join(t.TempDir(), "control")
	closer := startMaintenanceChild(t, mode, path, control, "")
	awaitFile(t, control+".ready")
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatalf("live physical connection has no WAL: %v", err)
	}
	before := diskHashes(t, path)
	validator := startMaintenanceChild(t, "validate", path, control, "")
	awaitFile(t, control+".validating")
	signalFile(t, control+".close")
	awaitFile(t, control+".contended") // proves Close tried and failed to acquire the lock
	if _, err := os.Stat(control + ".closed"); !os.IsNotExist(err) {
		t.Fatalf("Close passed validation lock: %v", err)
	}
	after := diskHashes(t, path)
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatal("Close changed files under validation")
	}
	signalFile(t, control+".release")
	validator.wait(t)
	closer.wait(t)
	awaitFile(t, control+".closed")
}

func TestConcurrentCancellationWaitsForValidation(t *testing.T) {
	path := populatedClosedStore(t)
	control := filepath.Join(t.TempDir(), "control")
	canceler := startMaintenanceChild(t, "cancel", path, control, "")
	awaitFile(t, control+".ready")
	before := diskHashes(t, path)
	validator := startMaintenanceChild(t, "validate", path, control, "")
	awaitFile(t, control+".validating")
	signalFile(t, control+".cancel")
	awaitFile(t, control+".contended")
	if _, err := os.Stat(control + ".disposed"); !os.IsNotExist(err) {
		t.Fatalf("physical disposal passed validation lock: %v", err)
	}
	if after := diskHashes(t, path); fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatal("cancellation changed files under validation")
	}
	signalFile(t, control+".release")
	validator.wait(t)
	awaitFile(t, control+".disposed")
	if _, err := os.Stat(path + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("expected no WAL before immutable validation: %v", err)
	}

	// The Store remains live but has no physical connection and no WAL. Its
	// replacement connection must not race immutable validation either.
	if err := os.Remove(control + ".contended"); err != nil {
		t.Fatal(err)
	}
	reconnectControl := filepath.Join(t.TempDir(), "control")
	validator = startMaintenanceChild(t, "validate", path, reconnectControl, "")
	awaitFile(t, reconnectControl+".validating")
	before = diskHashes(t, path)
	signalFile(t, control+".reconnect")
	awaitFile(t, control+".contended")
	if _, err := os.Stat(control + ".reconnected"); !os.IsNotExist(err) {
		t.Fatalf("physical reconnect passed validation lock: %v", err)
	}
	if after := diskHashes(t, path); fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatal("reconnection changed files under validation")
	}
	signalFile(t, reconnectControl+".release")
	validator.wait(t)
	canceler.wait(t)
	awaitFile(t, control+".reconnected")
	s, err := Open(path, Options{}) // cancellation followed by a write stays consistent
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCrashSyntheticHeaderWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	control := filepath.Join(t.TempDir(), "control")
	child := startMaintenanceChild(t, "synthetic", path, control, "")
	awaitFile(t, control+".ready")
	if err := child.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.cmd.Wait(); err == nil {
		t.Fatal("helper was not killed")
	}
	fi, err := os.Stat(path + "-shm")
	if err != nil || fi.Size() != 32768 {
		t.Fatalf("stale SHM: %v", err)
	}
	if err := os.Truncate(path+"-wal", 32); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if time.Since(start) >= 5*time.Second {
		t.Fatal("slow crash recovery")
	}
	v, _, err := s.Version(ctx, "project")
	if err != nil || v != 2 {
		t.Fatalf("version = %d, %v", v, err)
	}
	mustPut(t, s, request("state", "after synthetic crash", 2))
}
