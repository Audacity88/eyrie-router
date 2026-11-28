package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

func TestCodexWorkerRequestUsageSurvivesRetryCancelAndRestart(t *testing.T) {
	s, dir, workspace := workerServerFixtureState(t)
	zero, estimate := 0.0, 0.03
	cases := []struct {
		id      string
		request string
		state   harness.State
		usage   *harness.Usage
	}{
		{"a1", "request", harness.StateFailed, &harness.Usage{Kind: harness.UsageReported, CostUSD: &zero}},
		{"a2", "request", harness.StateCancelled, &harness.Usage{Kind: harness.UsageQuota, InputTokens: 13, OutputTokens: 4, Provider: "cursor", Model: "fixture-model"}},
		{"a3", "request", harness.StateSucceeded, &harness.Usage{Kind: harness.UsageEstimated, CostUSD: &estimate}},
		{"a4", "request", harness.StateFailed, nil},
		{"other", "other-request", harness.StateSucceeded, &harness.Usage{Kind: harness.UsageQuota, InputTokens: 900}},
	}
	for i, tc := range cases {
		ctx, cancel := context.WithCancel(context.Background())
		job := &codexWorkerJob{done: make(chan struct{}), cancel: cancel}
		job.recorder.store = s.codexWorkerStore
		job.recorder.record = codexWorkerRecord{RequestID: tc.request, TaskID: "task", AttemptID: tc.id}
		if i > 0 && tc.request == "request" {
			job.recorder.record.RetryOf = cases[i-1].id
		}
		if err := job.recorder.admit(ctx); err != nil {
			t.Fatal(err)
		}
		s.codexWorkers[tc.id] = job
		f := &harness.Fake{NameValue: "fake", Caps: harness.Capabilities{Launch: true, Cancel: true},
			Script: harness.FakeScript{Hang: tc.state == harness.StateCancelled,
				Result: harness.Result{State: tc.state, Containment: "contained", Usage: tc.usage}}}
		req := harness.Request{RequestID: tc.request, TaskID: "task", AttemptID: tc.id,
			OfferingID: "fixture", Harness: "fake", Model: "fixture-model", Workspace: workspace,
			ApprovalMode: harness.ApprovalModeUnattended,
			Approval:     &harness.ApprovalBinding{ApprovalID: "fixture", PayloadHash: "fixture"},
			Limits:       harness.Limits{Timeout: 10 * time.Millisecond, CancelGrace: time.Second}}
		job.run(ctx, f, req)
	}
	read := func(server *Server) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		server.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/codex-worker-requests/request", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("request usage = %d %s", w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	before := read(s)
	var response struct {
		RequestID string             `json:"request_id"`
		Attempts  []harness.Receipt  `json:"attempts"`
		Totals    []workerUsageTotal `json:"usage_total"`
	}
	if err := json.Unmarshal(before, &response); err != nil {
		t.Fatal(err)
	}
	if response.RequestID != "request" || len(response.Attempts) != 4 {
		t.Fatalf("request attempts = %+v", response)
	}
	for i, receipt := range response.Attempts {
		if receipt.AttemptID != cases[i].id || receipt.RequestID != "request" || receipt.State != cases[i].state ||
			receipt.Containment != "contained" ||
			!reflect.DeepEqual(receipt.Usage, harness.NormalizeUsage(cases[i].usage)) {
			t.Fatalf("attempt metadata = %+v", receipt)
		}
	}
	want := []workerUsageTotal{
		{Kind: harness.UsageReported, USD: &zero, Count: 1},
		{Kind: harness.UsageEstimated, USD: &estimate, Count: 1},
		{Kind: harness.UsageQuota, InputTokens: 13, OutputTokens: 4, Count: 1},
		{Kind: harness.UsageUnknown, Count: 1},
	}
	if !reflect.DeepEqual(response.Totals, want) {
		t.Fatalf("totals = %+v, want %+v", response.Totals, want)
	}
	// Every persisted fixture field is metadata. Runtime content cannot be
	// added to the receipt contract without this allowlist failing.
	var recordData string
	if err := s.codexWorkerStore.db.QueryRow(`SELECT record FROM codex_workers WHERE attempt_id = 'a2'`).Scan(&recordData); err != nil {
		t.Fatal(err)
	}
	var stored struct {
		Receipts []map[string]json.RawMessage `json:"receipts"`
	}
	if err := json.Unmarshal([]byte(recordData), &stored); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"RequestID": true, "TaskID": true, "AttemptID": true, "OfferingID": true,
		"Harness": true, "Model": true, "ActualModel": true, "ApprovalID": true, "State": true,
		"Reason": true, "NativeSession": true, "Usage": true, "At": true, "Containment": true}
	for _, receipt := range stored.Receipts {
		for field := range receipt {
			if !allowed[field] {
				t.Fatalf("unexpected persisted receipt field %q", field)
			}
		}
	}
	if err := s.codexWorkerStore.close(); err != nil {
		t.Fatal(err)
	}
	restored := &Server{mux: http.NewServeMux()}
	if err := restored.initCodexWorkers(filepath.Join(dir, "workers.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restored.codexWorkerStore.close() })
	restored.registerRoutes()
	if after := read(restored); string(before) != string(after) {
		t.Fatal("restart changed attempt usage or aggregate")
	}
	w := httptest.NewRecorder()
	restored.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/codex-worker-requests/missing", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing request = %d", w.Code)
	}
}

func TestCodexWorkerLegacyUsageMigration(t *testing.T) {
	s, dir, _ := workerServerFixtureState(t)
	for _, id := range []string{"tokens", "empty", "charged"} {
		usage := map[string]any{"Kind": "reported", "InputTokens": 0, "OutputTokens": 0, "CostUSD": 0}
		if id == "tokens" {
			usage["InputTokens"] = 7
		}
		if id == "charged" {
			usage["CostUSD"] = 0.12
		}
		// The pre-S2-11 record shape had no usage_version and a scalar cost.
		data, _ := json.Marshal(map[string]any{"request_id": "legacy", "task_id": "task", "attempt_id": id,
			"exit_confirmed": true, "receipts": []any{map[string]any{"RequestID": "legacy",
				"TaskID": "task", "AttemptID": id, "State": "failed", "Usage": usage}}})
		if _, err := s.codexWorkerStore.db.Exec(`INSERT INTO codex_workers (attempt_id, record) VALUES (?, ?)`, id, string(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.codexWorkerStore.close(); err != nil {
		t.Fatal(err)
	}
	restored := &Server{}
	if err := restored.initCodexWorkers(filepath.Join(dir, "workers.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restored.codexWorkerStore.close() })
	for _, id := range []string{"tokens", "empty", "charged"} {
		record := restored.codexWorkers[id].recorder.snapshot()
		u := record.Receipts[0].Usage
		if record.UsageVersion != 1 || !record.ExitConfirmed {
			t.Fatal("migration changed exit confirmation or omitted usage version")
		}
		switch id {
		case "tokens":
			if u.Kind != harness.UsageQuota || u.InputTokens != 7 || u.CostUSD != nil {
				t.Fatalf("legacy token usage = %+v", u)
			}
		case "empty":
			if u.Kind != harness.UsageUnknown || u.CostUSD != nil {
				t.Fatalf("legacy empty usage = %+v", u)
			}
		case "charged":
			if u.Kind != harness.UsageReported || u.CostUSD == nil || *u.CostUSD != 0.12 {
				t.Fatalf("legacy cost = %+v", u)
			}
		}
		var data string
		if err := restored.codexWorkerStore.db.QueryRow(`SELECT record FROM codex_workers WHERE attempt_id = ?`, id).Scan(&data); err != nil {
			t.Fatal(err)
		}
		var persisted codexWorkerRecord
		if err := json.Unmarshal([]byte(data), &persisted); err != nil || !reflect.DeepEqual(persisted, record) {
			t.Fatal("migration was not persisted")
		}
	}
}
