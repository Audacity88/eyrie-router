package instance

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/fileutil"
)

func TestRepairHoldsLockAgainstSeparateLifecycleProcess(t *testing.T) {
	f := installFixtureZeroClaw(t)
	store, inst := repairFixture(t, stampedBody)
	zeroClawExec = func(ctx context.Context, binary, dir string, stdin []byte, args ...string) (string, error) {
		if strings.Join(args, " ") == "config migrate" {
			// The child calls the actual lifecycle entry point, but must time out
			// before it can execute any process command while repair owns the lock.
			for _, mode := range []string{"env", "plain"} {
				cmd := exec.Command(os.Args[0], "-test.run=^TestRepairLifecycleChild$")
				cmd.Env = append(os.Environ(), "EY_INST_LIFECYCLE_FIXTURE="+inst.ConfigPath, "EY_INST_LIFECYCLE_MODE="+mode)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("lifecycle fixture process: %v\n%s", err, out)
				}
			}
		}
		return f.exec(ctx, binary, dir, stdin, args...)
	}
	rep, err := RepairZeroClaw(context.Background(), store, inst, RepairOptions{Keys: fixtureKeys{"openrouter": f.marker}})
	markerAbsent(t, f.marker, rep, err)
	if err != nil {
		t.Fatal(err)
	}
}

func TestRepairWaitsForLifecycleAndReloadsState(t *testing.T) {
	f := installFixtureZeroClaw(t)
	store, inst := repairFixture(t, stampedBody)
	release, err := fileutil.LockInstance(context.Background(), inst.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	_, err = RepairZeroClaw(ctx, store, inst, RepairOptions{Keys: fixtureKeys{}})
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || len(f.calls) != 0 {
		t.Fatal("repair bypassed an active lifecycle operation")
	}
	if err := store.UpdateStatus(inst.ID, StatusStarting); err != nil {
		t.Fatal(err)
	}
	release()
	_, err = RepairZeroClaw(context.Background(), store, inst, RepairOptions{Keys: fixtureKeys{}})
	if err == nil || !strings.Contains(err.Error(), "running or starting") || len(f.calls) != 0 {
		t.Fatal("repair used state from before the lifecycle operation")
	}
}

func TestRepairWorkspaceUpdatePreservesConcurrentMetadata(t *testing.T) {
	f := installFixtureZeroClaw(t)
	store, inst := repairFixture(t, stampedBody)
	var expected Instance
	zeroClawExec = func(ctx context.Context, binary, dir string, stdin []byte, args ...string) (string, error) {
		out, err := f.exec(ctx, binary, dir, stdin, args...)
		if strings.Join(args, " ") == "config migrate" && err == nil {
			// Emulate a status observation from a separate Store after repair's
			// initial snapshot, before it follows the newly migrated workspace.
			other := &Store{dir: store.dir}
			if err := other.UpdateStatus(inst.ID, StatusError); err != nil {
				t.Fatal(err)
			}
			saved, err := other.Get(inst.ID)
			if err != nil {
				t.Fatal(err)
			}
			saved.PID = 42
			saved.RestartCount = 7
			saved.HealthStatus = "fixture-status"
			saved.LastSeen = time.Unix(123, 0)
			if err := other.Save(*saved); err != nil {
				t.Fatal(err)
			}
			expected = *saved
		}
		return out, err
	}
	rep, err := RepairZeroClaw(context.Background(), store, inst, RepairOptions{Keys: fixtureKeys{"openrouter": f.marker}})
	markerAbsent(t, f.marker, rep, err)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.Get(inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.WorkspacePath == expected.WorkspacePath {
		t.Fatal("repair did not follow migrated workspace")
	}
	saved.WorkspacePath = expected.WorkspacePath
	got, _ := json.Marshal(saved)
	want, _ := json.Marshal(expected)
	if string(got) != string(want) {
		t.Fatal("repair overwrote concurrent lifecycle or observation metadata")
	}
}

func TestMetadataWritersShareLockAndPreserveFields(t *testing.T) {
	store, inst := repairFixture(t, migratedBody)
	release, err := fileutil.LockFile(context.Background(), filepath.Join(store.Dir(inst.ID), ".metadata.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	done := make(chan error, 1)
	go func() { done <- store.Save(*inst) }()
	select {
	case <-done:
		t.Fatal("Save bypassed the metadata lock")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Partial writers operate on fresh metadata even from separate Store objects.
	other := &Store{dir: store.dir}
	if _, err := other.updateWorkspacePath(context.Background(), inst.ID, "/fixture/migrated/workspace"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateStatus(inst.ID, StatusError); err != nil {
		t.Fatal(err)
	}
	saved, err := other.UpdateNames(inst.ID, "renamed", "Fixture Name")
	if err != nil {
		t.Fatal(err)
	}
	if saved.WorkspacePath != "/fixture/migrated/workspace" || saved.Status != StatusError || saved.Name != "renamed" || saved.DisplayName != "Fixture Name" {
		t.Fatal("partial metadata write overwrote another field")
	}
}
