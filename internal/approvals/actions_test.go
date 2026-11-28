package approvals

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestActionRecordsSnapshotsDoNotTakeWriteLocks(t *testing.T) {
	writer, clock, path := open(t)
	reader, err := Open(path, Options{Now: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	binding := Binding{Actor: "eyrie", Project: "fixture-project", Target: "fixture-captain", Action: "project.captain.message", PayloadHash: HashPayload([]byte("fixture"))}
	var ids []string
	for _, key := range []string{"receipt", "expiry"} {
		row, err := writer.CreateAction(ctx, key, binding, "fixture", "fixture", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Decide(ctx, row.Request.ID, true, "Operator", ViaLocalUI); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, row.Request.ID)
	}
	if _, err := writer.Consume(ctx, ids[0], binding); err != nil {
		t.Fatal(err)
	}
	// Hold an uncommitted outcome write. WAL readers must still observe the
	// previous snapshot instead of waiting for the writer's lock to clear.
	tx, err := writer.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE approval_actions SET outcome = 'delivered' WHERE approval_id = ?`, ids[0]); err != nil {
		t.Fatal(err)
	}
	row, err := reader.Action(ctx, ids[0])
	if err != nil || row.Request.State != Consumed || row.Outcome != "unknown" {
		t.Fatalf("snapshot during write: %+v %v", row, err)
	}
	rows, err := reader.ProjectActions(ctx, binding.Project)
	if err != nil || len(rows) != 2 {
		t.Fatalf("project snapshot during write: %+v %v", rows, err)
	}
	for _, row := range rows {
		if row.Request.ID == ids[0] && row.Outcome != "unknown" {
			t.Fatalf("uncommitted outcome visible: %+v", row)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	row, err = reader.Action(ctx, ids[0])
	if err != nil || row.Outcome != "delivered" {
		t.Fatalf("committed receipt: %+v %v", row, err)
	}
	// Enforce read-only SQL and advance to exact expiry. Status must project
	// expiry without issuing an UPDATE or acquiring an immediate transaction.
	if _, err := reader.db.ExecContext(ctx, `PRAGMA query_only = ON`); err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Minute)
	row, err = reader.Action(ctx, ids[1])
	if err != nil || row.Request.State != Expired {
		t.Fatalf("read-only expired action: %+v %v", row, err)
	}
	rows, err = reader.ProjectActions(ctx, binding.Project)
	if err != nil || len(rows) != 2 {
		t.Fatalf("read-only project snapshot: %+v %v", rows, err)
	}
	for _, row := range rows {
		if row.Request.ID == ids[1] && row.Request.State != Expired {
			t.Fatalf("expiry not projected: %+v", row)
		}
		if row.Request.ID == ids[0] && (row.Request.State != Consumed || row.Outcome != "delivered") {
			t.Fatalf("expired clock changed receipt: %+v", row)
		}
	}
	var stored State
	if err := reader.db.QueryRowContext(ctx, `SELECT state FROM approvals WHERE id = ?`, ids[1]).Scan(&stored); err != nil || stored != Approved {
		t.Fatalf("snapshot read changed stored approval: %s %v", stored, err)
	}
	if _, err := writer.Consume(ctx, ids[1], binding); !errors.Is(err, ErrExpired) {
		t.Fatalf("expiry gate: %v", err)
	}
}

func TestActionRecordsConcurrentReadConsumeAndFinish(t *testing.T) {
	path := filepath.Join(t.TempDir(), "approvals.db")
	var stores []*Store
	for i := 0; i < 3; i++ {
		store, err := Open(path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		stores = append(stores, store)
		t.Cleanup(func() { _ = store.Close() })
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	binding := Binding{Actor: "eyrie", Project: "fixture-project", Target: "fixture-captain", Action: "project.captain.message", PayloadHash: HashPayload([]byte("fixture"))}
	var ids []string
	for i := 0; i < 24; i++ {
		row, err := stores[0].CreateAction(ctx, fmt.Sprintf("request-%d", i), binding, "fixture", "fixture", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stores[0].Decide(ctx, row.Request.ID, true, "Operator", ViaLocalUI); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, row.Request.ID)
	}
	check := func(row ActionRecord, err error) {
		if err != nil {
			t.Errorf("concurrent read: %v", err)
			return
		}
		switch row.Request.State {
		case Approved:
			if row.Outcome != "not_dispatched" {
				t.Errorf("mixed approval/outcome: %+v", row)
			}
		case Consumed:
			if row.Outcome != "unknown" && row.Outcome != "delivered" {
				t.Errorf("mixed approval/outcome: %+v", row)
			}
		default:
			t.Errorf("unexpected approval: %+v", row)
		}
	}
	done := make(chan struct{})
	var readers sync.WaitGroup
	readers.Go(func() {
		for {
			for _, id := range ids {
				check(stores[1].Action(ctx, id))
			}
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			default:
			}
		}
	})
	readers.Go(func() {
		for {
			rows, err := stores[2].ProjectActions(ctx, binding.Project)
			if err != nil {
				t.Errorf("concurrent project read: %v", err)
				return
			}
			if len(rows) != len(ids) {
				t.Errorf("missing project actions: %d", len(rows))
			}
			for _, row := range rows {
				check(row, nil)
			}
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			default:
			}
		}
	})
	for _, id := range ids {
		if _, err := stores[0].Consume(ctx, id, binding); err != nil {
			t.Errorf("concurrent consume: %v", err)
			break
		}
		if err := stores[0].FinishAction(ctx, id, "delivered"); err != nil {
			t.Errorf("concurrent finish: %v", err)
			break
		}
	}
	close(done)
	readers.Wait()
	for _, id := range ids {
		row, err := stores[1].Action(ctx, id)
		if err != nil || row.Request.State != Consumed || row.Outcome != "delivered" {
			t.Errorf("final receipt: %+v %v", row, err)
		}
	}
}

func TestActionRecordsConcurrentDraftRetriesAcrossStores(t *testing.T) {
	path := filepath.Join(t.TempDir(), "approvals.db")
	a, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx := context.Background()
	payload := "fixture message"
	binding := Binding{Actor: "eyrie", Project: "fixture-project", Target: "fixture-captain", Action: "project.captain.message", PayloadHash: HashPayload([]byte(payload))}
	ids := make(chan string, 16)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		store := a
		if i%2 == 1 {
			store = b
		}
		wg.Go(func() {
			row, err := store.CreateAction(ctx, "request-1", binding, payload, "fixture", time.Minute)
			if err != nil {
				t.Errorf("concurrent draft: %v", err)
				return
			}
			ids <- row.Request.ID
		})
	}
	wg.Wait()
	close(ids)
	var id string
	for got := range ids {
		if id != "" && got != id {
			t.Errorf("duplicate approvals: %s %s", id, got)
		}
		id = got
	}
	rows, err := a.ProjectActions(ctx, binding.Project)
	if err != nil || len(rows) != 1 {
		t.Fatalf("duplicate records: %+v %v", rows, err)
	}
	if err := a.FinishAction(ctx, id, "delivered"); !errors.Is(err, ErrNotPending) {
		t.Fatalf("unconsumed outcome: %v", err)
	}
	if _, err := a.Decide(ctx, id, true, "Operator", ViaLocalUI); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Consume(ctx, id, binding); err != nil {
		t.Fatal(err)
	}
	row, err := a.Action(ctx, id)
	if err != nil || row.Outcome != "unknown" {
		t.Fatalf("unresolved consumed action: %+v %v", row, err)
	}
	if err := b.FinishAction(ctx, id, "delivered"); err != nil {
		t.Fatal(err)
	}
	if err := a.FinishAction(ctx, id, "unknown"); !errors.Is(err, ErrNotPending) {
		t.Fatalf("receipt overwritten: %v", err)
	}
	row, err = a.Action(ctx, id)
	if err != nil || row.Outcome != "delivered" || row.Request.State != Consumed {
		t.Fatalf("shared receipt: %+v %v", row, err)
	}
}
