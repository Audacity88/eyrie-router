package server

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/harness"
)

// Adapter wire mapping is exercised by the net.Pipe fixtures in adapter.
// This socket-free fixture checks the same H-01 receipt boundary against the
// existing S2-04 durable recorder, including reopen and duplicate fencing.
func TestZeroClawACPReceiptStore(t *testing.T) {
	for _, state := range []harness.State{harness.StateSucceeded, harness.StateFailed, harness.StateCancelled, harness.StateUnknown} {
		t.Run(string(state), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "workers.db")
			s := &Server{}
			if err := s.initCodexWorkers(path); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.codexWorkerStore.close() })
			req := harness.Request{RequestID: "request", TaskID: "task", AttemptID: "acp-attempt", OfferingID: "offering", Harness: "zeroclaw-acp", Model: "fixture-model",
				Workspace: "/fixture/workspace", Prompt: "PRIVATE brief", ApprovalMode: harness.ApprovalModeUnattended,
				Approval: &harness.ApprovalBinding{ApprovalID: "approval", PayloadHash: "hash"},
				Limits:   harness.Limits{Timeout: time.Second, CancelGrace: 30 * time.Millisecond}}
			rec := &codexWorkerRecorder{store: s.codexWorkerStore, record: codexWorkerRecord{
				RequestID: req.RequestID, TaskID: req.TaskID, AttemptID: req.AttemptID, Instance: "fixture-zc", SupervisorID: s.codexWorkerStore.owner,
				Deadline: time.Now().Add(req.Limits.Timeout), Preflight: adapter.CodexExecPreflight{Harness: req.Harness, Model: req.Model, Workspace: req.Workspace, Cancel: true, Timeout: req.Limits.Timeout}}}
			if err := rec.admit(context.Background()); err != nil {
				t.Fatal(err)
			}
			fake := &harness.Fake{NameValue: req.Harness, Caps: harness.Capabilities{Launch: true, Cancel: true}, Script: harness.FakeScript{
				Result: harness.Result{State: state, NativeSession: "fixture-native-session", Summary: "PRIVATE answer", Err: "PRIVATE error"}}}
			got, err := harness.Run(context.Background(), fake, rec, nil, req)
			if err != nil || got.State != state {
				t.Fatalf("receipt=%+v err=%v", got, err)
			}
			var data []byte
			if err := s.codexWorkerStore.db.QueryRow("SELECT record FROM codex_workers WHERE attempt_id = ?", req.AttemptID).Scan(&data); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "PRIVATE") {
				t.Fatal("private text persisted in worker receipts")
			}
			if err := s.codexWorkerStore.close(); err != nil {
				t.Fatal(err)
			}
			restored := &Server{}
			if err := restored.initCodexWorkers(path); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { restored.codexWorkerStore.close() })
			snapshot := restored.codexWorkers[req.AttemptID].recorder.snapshot()
			last := snapshot.Receipts[len(snapshot.Receipts)-1]
			if last.State != state || last.Harness != req.Harness || last.NativeSession != got.NativeSession || snapshot.ExitConfirmed != (state != harness.StateUnknown) {
				t.Fatalf("reopen=%+v", snapshot)
			}
			before := fake.Starts()
			_, err = harness.Run(context.Background(), fake, &restored.codexWorkers[req.AttemptID].recorder, nil, req)
			if !errors.Is(err, harness.ErrDuplicateAttempt) || fake.Starts() != before {
				t.Fatal("duplicate ACP attempt launched")
			}
			var roundTrip codexWorkerRecord
			if json.Unmarshal(data, &roundTrip) != nil || len(roundTrip.Receipts) != len(snapshot.Receipts) {
				t.Fatal("reopen changed receipt history")
			}
		})
	}
}
