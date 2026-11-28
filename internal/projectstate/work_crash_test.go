package projectstate

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func workSchemaFixture(t *testing.T) (*Guard, string) {
	t.Helper()
	s, _, path := projectStore(t)
	register(t, s, "alice")
	register(t, s, "reviewer")
	execRaw(t, s.db, `INSERT INTO owners (project_id,target,agent_id) VALUES ('project','work','alice'),('project','gate:tests','reviewer'),('project','gate:astra','reviewer'),('project','gate:dow','reviewer')`)
	g := NewGuard(s, nil)
	body, acceptance := "Implement the card", "The result is checked"
	if _, err := g.Work(ctx, "alice", "project", "", "create", "", WorkRequest{RequestID: "schema-create", ID: "schema-item", Kind: "code", Title: "A queue item", Owner: "alice", Spec: &body, Acceptance: &acceptance, TargetBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	return g, path
}

func workSchemaToken(t *testing.T) string {
	t.Helper()
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		t.Fatal(err)
	}
	return "ey" + "l_" + base64.RawURLEncoding.EncodeToString(token[:])
}

func TestWorkC3(t *testing.T) {
	g, path := workSchemaFixture(t)
	if err := g.store.Close(); err != nil {
		t.Fatal(err)
	}
	control := filepath.Join(t.TempDir(), "crash")
	cmd := exec.Command(os.Args[0], "-test.run=^TestWorkC3CrashHelper$")
	cmd.Env = append(os.Environ(), "FAC_QUEUE_C3_PATH="+path, "FAC_QUEUE_C3_CONTROL="+control)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	awaitFile(t, control+".ready")
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatalf("crash helper exited cleanly: %s", output.String())
	}
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatalf("reopen after kill during transaction: %v", err)
	}
	defer s.Close()
	record, err := s.GetWork(ctx, "project", "schema-item")
	if err != nil {
		t.Fatal(err)
	}
	if record.Item.Title != "A queue item" || record.Item.Version != 1 || len(record.Events) != 1 {
		t.Fatalf("half transaction survived: %+v", record)
	}
}

func TestWorkC3CrashHelper(t *testing.T) {
	path := os.Getenv("FAC_QUEUE_C3_PATH")
	if path == "" {
		return
	}
	control := os.Getenv("FAC_QUEUE_C3_CONTROL")
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	// Do not close or roll back this transaction. The parent kills this
	// process after the current row changes but before the audit/outbox write.
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE work_items SET title='half transaction', version=version+1 WHERE id='schema-item'`); err != nil {
		t.Fatal(err)
	}
	signalFile(t, control+".ready")
	awaitFile(t, control+".never")
	t.Fatal("crash helper unexpectedly resumed")
}

func TestWorkConsistencyMismatchCorrupt(t *testing.T) {
	for _, mutation := range []struct{ name, statement string }{
		{"item replay", `UPDATE work_items SET title='not in the audit log'`},
		{"missing outbox", `DELETE FROM work_outbox`},
		{"extra gate", `INSERT INTO work_gate_results(item_id,submission,gate,head,result,by_agent,ts) VALUES ('schema-item',0,'tests','','pass','reviewer',1)`},
		{"lease state", `UPDATE work_items SET lease_expires_at=1`},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			g, path := workSchemaFixture(t)
			if err := g.store.Close(); err != nil {
				t.Fatal(err)
			}
			db := rawStore(t, path)
			execRaw(t, db, mutation.statement)
			closeRaw(t, db)
			assertMigrationRefusedUnchanged(t, path, ErrCorrupt)
		})
	}
}

func TestWorkReplayMatchesRows(t *testing.T) {
	g, path := workSchemaFixture(t)
	execRaw(t, g.store.db, `INSERT INTO owners (project_id,target,agent_id) VALUES ('project','merge','reviewer')`)
	record, err := g.store.GetWork(ctx, "project", "schema-item")
	if err != nil {
		t.Fatal(err)
	}
	item := record.Item
	n := 0
	run := func(actor, action, gate string, req WorkRequest) {
		t.Helper()
		n++
		req.RequestID = fmt.Sprintf("replay-%d", n)
		req.Version = item.Version
		var err error
		item, err = g.Work(ctx, actor, "project", "schema-item", action, gate, req)
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		tx, err := g.store.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		check := validateWorkContents(tx)
		_ = tx.Rollback()
		if check != nil {
			t.Fatalf("replay after %s: %v", action, check)
		}
	}
	token := workSchemaToken(t)
	run("alice", "claim", "", WorkRequest{ItemID: item.ID, LeaseToken: token})
	run("alice", "submit", "", WorkRequest{Epoch: item.Epoch, LeaseToken: token, Head: strings.Repeat("a", 40), Branch: "work/schema-item"})
	for _, gate := range []string{"tests", "dow", "astra", "merge_yes"} {
		run("reviewer", "gate", gate, WorkRequest{Submission: item.Submission, Head: item.Head, TargetBranch: item.TargetBranch, Result: "pass"})
	}
	if item.Status != "approved" {
		t.Fatalf("all review gates left status %s", item.Status)
	}
	run("alice", "block", "", WorkRequest{Reason: "Acceptance needs revision"})
	acceptance := "Updated acceptance requires a new review"
	run("alice", "edit", "", WorkRequest{Acceptance: &acceptance})
	run("alice", "unblock", "", WorkRequest{})
	if item.Status != "changes_requested" {
		t.Fatalf("substantive edit restored %s", item.Status)
	}
	record, err = g.store.GetWork(ctx, "project", "schema-item")
	if err != nil {
		t.Fatal(err)
	}
	if len(record.Gates) != 0 {
		t.Fatalf("substantive edit retained gates: %+v", record.Gates)
	}
	if err := g.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
}

func TestWorkSnapshotIsFullFlatRow(t *testing.T) {
	g, _ := workSchemaFixture(t)
	rec, e := g.store.GetWork(ctx, "project", "schema-item")
	if e != nil {
		t.Fatal(e)
	}
	var fields map[string]json.RawMessage
	if e := json.Unmarshal([]byte(rec.Events[0].Snapshot), &fields); e != nil {
		t.Fatal(e)
	}
	for _, column := range strings.Split(workColumns, ",") {
		if _, ok := fields[column]; !ok {
			t.Fatalf("snapshot missing column %s", column)
		}
	}
	if len(fields) != len(strings.Split(workColumns, ",")) {
		t.Fatal("snapshot contains a wrapper or non-row field")
	}
}
