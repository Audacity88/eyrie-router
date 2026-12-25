package picker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

func fixtureRunResult(t *testing.T) (RunResult, []byte) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "run-result.json"))
	if err != nil {
		t.Fatal(err)
	}
	var r RunResult
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r, b
}

func TestRunResultWriterPolicy(t *testing.T) {
	r, _ := fixtureRunResult(t)
	for _, policy := range []RunResultPolicy{"", RunResultDisabled} {
		w := NewFakeRunResultWriter(policy)
		for _, record := range []RunResult{r, {}} {
			if wrote, err := w.Write(context.Background(), record); wrote || err != nil || len(w.records) != 0 {
				t.Fatalf("disabled writer: wrote=%v err=%v records=%d", wrote, err, len(w.records))
			}
		}
	}
	var zero FakeRunResultWriter
	if wrote, err := zero.Write(context.Background(), r); wrote || err != nil {
		t.Fatalf("zero writer: wrote=%v err=%v", wrote, err)
	}
	for _, policy := range []RunResultPolicy{"live", "unexpected"} {
		w := NewFakeRunResultWriter(policy)
		if wrote, err := w.Write(context.Background(), r); wrote || !errors.Is(err, ErrRunResultPolicy) {
			t.Fatalf("policy %s: wrote=%v err=%v", policy, wrote, err)
		}
	}
	w := NewFakeRunResultWriter(RunResultFixtures)
	r.Fixture = false
	if wrote, err := w.Write(context.Background(), r); wrote || !errors.Is(err, ErrRunResultPolicy) || len(w.records) != 0 {
		t.Fatalf("live record: wrote=%v err=%v", wrote, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.Fixture = true
	if wrote, err := w.Write(ctx, r); wrote || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled writer: wrote=%v err=%v", wrote, err)
	}
}

type runResultCheckedContext struct {
	context.Context
	checked chan struct{}
	once    sync.Once
}

func (c *runResultCheckedContext) Err() error {
	err := c.Context.Err()
	c.once.Do(func() { close(c.checked) })
	return err
}

func TestRunResultWriterCancelledBeforeRegistration(t *testing.T) {
	r, _ := fixtureRunResult(t)
	w := NewFakeRunResultWriter(RunResultFixtures)
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := &runResultCheckedContext{Context: base, checked: make(chan struct{})}
	w.mu.Lock()
	done := make(chan error, 1)
	go func() {
		wrote, err := w.Write(ctx, r)
		if wrote {
			t.Error("cancelled queued write registered a record")
		}
		done <- err
	}()
	<-ctx.checked // The first eligibility check saw a live context.
	cancel()
	w.mu.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) || len(w.records) != 0 {
		t.Fatalf("queued cancellation: err=%v records=%d", err, len(w.records))
	}
}

func TestRunResultWriterIdempotency(t *testing.T) {
	r, _ := fixtureRunResult(t)
	w := NewFakeRunResultWriter(RunResultFixtures)
	var writes atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			wrote, err := w.Write(context.Background(), r)
			if err != nil {
				t.Error(err)
			}
			if wrote {
				writes.Add(1)
			}
		})
	}
	wg.Wait()
	if writes.Load() != 1 || len(w.records) != 1 {
		t.Fatalf("writes=%d records=%d", writes.Load(), len(w.records))
	}
	retry := r
	retry.NativeSources = append([]RunResultSource(nil), r.NativeSources...)
	retry.NativeSources[0], retry.NativeSources[1] = retry.NativeSources[1], retry.NativeSources[0]
	retry.NativeSources[0].Ref = strings.ToUpper(retry.NativeSources[0].Ref)
	if wrote, err := w.Write(context.Background(), retry); wrote || err != nil {
		t.Fatalf("equivalent source retry: wrote=%v err=%v", wrote, err)
	}
	retry = r
	retry.Receipt.At = r.Receipt.At.In(time.FixedZone("fixture-zone", 8*60*60))
	retry.Receipt.Verification.At = r.Receipt.Verification.At.In(time.FixedZone("fixture-zone", 8*60*60))
	if wrote, err := w.Write(context.Background(), retry); wrote || err != nil {
		t.Fatalf("equivalent timestamp retry: wrote=%v err=%v", wrote, err)
	}
	changed := r
	changed.PickID = "another-pick"
	if wrote, err := w.Write(context.Background(), changed); wrote || !errors.Is(err, ErrRunResultConflict) {
		t.Fatalf("conflicting attempt: wrote=%v err=%v", wrote, err)
	}
	changed = r
	changed.DanVerdict = DanVerdict{Value: "success", By: "dan", At: r.Receipt.At}
	if wrote, err := w.Write(context.Background(), changed); wrote || !errors.Is(err, ErrRunResultConflict) {
		t.Fatalf("verdict overwrite: wrote=%v err=%v", wrote, err)
	}
	r.NativeSources[0].Ref = refDenied
	if strings.Contains(string(w.records[r.TaskID+":"+r.AttemptID]), refDenied) {
		t.Fatal("caller mutation changed stored record")
	}
	r.AttemptID = "second-attempt"
	r.DanVerdict = DanVerdict{Value: "success", By: "dan", At: r.Receipt.At}
	if wrote, err := w.Write(context.Background(), r); !wrote || err != nil || len(w.records) != 2 {
		t.Fatalf("second attempt: wrote=%v err=%v", wrote, err)
	}
	r.DanVerdict.At = r.DanVerdict.At.In(time.FixedZone("fixture-zone", 8*60*60))
	if wrote, err := w.Write(context.Background(), r); wrote || err != nil {
		t.Fatalf("equivalent verdict timestamp retry: wrote=%v err=%v", wrote, err)
	}
}

func TestRunResultProjectionUsesNativeSourcesOnly(t *testing.T) {
	r, _ := fixtureRunResult(t)
	const excludedText = "fixture-private-text"
	receipt := harness.Receipt{
		TaskID: r.TaskID, RequestID: r.RequestID, AttemptID: r.AttemptID, OfferingID: r.OfferingID,
		Harness: r.Harness, Model: r.Model, ActualModel: r.ActualModel, State: r.Receipt.State, At: r.Receipt.At,
		Reason: excludedText, NativeSession: excludedText, ApprovalID: excludedText,
		Usage: &harness.Usage{Kind: harness.UsageReported, InputTokens: 1234},
	}
	ts := &TaskSources{TaskID: r.TaskID, RequestID: r.RequestID, Sources: []TaskSource{
		{TaskID: r.TaskID, Ref: refWorker, Kind: "run_trace", Harness: "codex", State: "ingested", Visibility: "private", Note: excludedText, Agents: []string{excludedText}, Link: excludedText},
		{TaskID: r.TaskID, Ref: strings.ToUpper(refWorker), Kind: "run_trace", Harness: "codex", State: "pending", Visibility: "private"},
		{TaskID: r.TaskID, Ref: refZC, Kind: "run_trace", Harness: "zeroclaw", State: "ingested", Visibility: "private"},
		{TaskID: r.TaskID, Ref: refNote, Kind: "evidence", State: "ingested", Visibility: "team", Note: excludedText},
	}}
	out, err := NewFixtureRunResult(r.PickID, r.HostID, r.Receipt.Ref, receipt, RunVerification{}, DanVerdict{}, ts)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.NativeSources) != 2 || out.NativeSources[0].Ref != refWorker || out.NativeSources[0].State != "pending" || out.NativeSources[1].State != "unsupported" {
		t.Fatalf("native refs not reused conservatively: %+v", out.NativeSources)
	}
	if out.Receipt.Verification.State != "unknown" || out.DanVerdict.Value != "unknown" {
		t.Fatal("runtime success became verification or acceptance")
	}
	b, _ := json.Marshal(out)
	for _, unwanted := range []string{excludedText, "usage", "native_session", "note", "agents", "link", "prompt", "transcript", "thinking"} {
		if strings.Contains(string(b), unwanted) {
			t.Errorf("projection includes %q", unwanted)
		}
	}
	if ts.Sources[0].State != "ingested" || ts.Sources[2].State != "ingested" {
		t.Fatal("projection mutated source index")
	}
	ts.Sources[0].TaskID = "other-task"
	if _, err := NewFixtureRunResult(r.PickID, r.HostID, r.Receipt.Ref, receipt, RunVerification{}, DanVerdict{}, ts); !errors.Is(err, ErrBadRunResult) {
		t.Fatal("cross-task source accepted")
	}
	ts.Sources[0].TaskID = r.TaskID
	ts.RequestID = "other-request"
	if _, err := NewFixtureRunResult(r.PickID, r.HostID, r.Receipt.Ref, receipt, RunVerification{}, DanVerdict{}, ts); !errors.Is(err, ErrBadRunResult) {
		t.Fatal("cross-request source index accepted")
	}
	ts.RequestID = r.RequestID
	ts.Sources[0].TaskID = "other-task"
	normaliseTaskSources(ts) // A loaded index can already have dropped bad entries.
	if len(ts.Rejected) == 0 {
		t.Fatal("expected rejected cross-task source")
	}
	if _, err := NewFixtureRunResult(r.PickID, r.HostID, r.Receipt.Ref, receipt, RunVerification{}, DanVerdict{}, ts); !errors.Is(err, ErrBadRunResult) {
		t.Fatal("previous source rejection erased")
	}
}

func TestRunResultExtractorRequiresFixture(t *testing.T) {
	r, b := fixtureRunResult(t)
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{false, nil} {
		raw["fixture"] = value
		data, _ := json.Marshal(raw)
		if _, err := ExtractRunResult(data, r.Receipt.At); err != ErrBadRunResult {
			t.Fatalf("non-fixture marker accepted: %v", err)
		}
	}
	delete(raw, "fixture")
	data, _ := json.Marshal(raw)
	if _, err := ExtractRunResult(data, r.Receipt.At); err != ErrBadRunResult {
		t.Fatalf("missing fixture marker accepted: %v", err)
	}
}

func TestRunResultExtractorUnknownVerdictStaysUnknown(t *testing.T) {
	r, b := fixtureRunResult(t)
	o, err := ExtractRunResult(b, r.Receipt.At)
	if err != nil {
		t.Fatal(err)
	}
	if o.Kind != "run_result" || o.Outcome != "unknown" || o.OutcomeBasis != "none" || o.Source.System != "manual" || o.Source.Ref != "run-result:demo-task-1:attempt-demo-1" || o.Visibility != "private" {
		t.Fatalf("summary fabricated a session or acceptance: %+v", o)
	}
	b, _ = json.Marshal(o)
	if _, err := parseObservation(b); err == nil {
		t.Fatal("fixture summary accepted as live picker evidence without Dan policy")
	}
	for _, value := range []string{"success", "partial", "failure", "abandoned", "unknown"} {
		r.DanVerdict = DanVerdict{Value: value}
		if value != "unknown" {
			r.DanVerdict.By, r.DanVerdict.At = "dan", r.Receipt.At
		}
		r.ActualModel = "" // requested model is not proof of actual model
		b, _ := json.Marshal(r)
		o, err := ExtractRunResult(b, r.Receipt.At)
		if err != nil || o.Outcome != value || o.Model != nil || o.ModelRaw != "unknown" {
			t.Fatalf("verdict %s: obs=%+v err=%v", value, o, err)
		}
		if (o.OutcomeBasis == "explicit") != (value != "unknown") {
			t.Fatalf("verdict %s basis %s", value, o.OutcomeBasis)
		}
	}
	r.DanVerdict = DanVerdict{Value: "unknown", By: "dan", At: r.Receipt.At}
	b, _ = json.Marshal(r)
	if o, err := ExtractRunResult(b, r.Receipt.At); err != nil || o.Outcome != "unknown" || o.OutcomeBasis != "none" {
		t.Fatalf("explicit unknown verdict: obs=%+v err=%v", o, err)
	}
}

func TestRunResultRefusesContentAndUnverifiedClaims(t *testing.T) {
	r, b := fixtureRunResult(t)
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"prompt", "transcript", "thinking", "secrets"} {
		for _, object := range []map[string]any{raw, raw["receipt"].(map[string]any), raw["dan_verdict"].(map[string]any), raw["native_sources"].([]any)[0].(map[string]any)} {
			object[field] = "fixture-private-text"
			data, _ := json.Marshal(raw)
			if _, err := ExtractRunResult(data, r.Receipt.At); err != ErrBadRunResult {
				t.Errorf("content field %s accepted or echoed: %v", field, err)
			}
			delete(object, field)
		}
	}
	if _, err := ExtractRunResult(append(b, []byte(` {}`)...), r.Receipt.At); err != ErrBadRunResult {
		t.Fatal("trailing JSON accepted")
	}
	cases := map[string]func(*RunResult){
		"missing pick":                            func(r *RunResult) { r.PickID = "" },
		"host path":                               func(r *RunResult) { r.HostID = "/fixture/host" },
		"nonterminal receipt":                     func(r *RunResult) { r.Receipt.State = harness.StateStarted },
		"verification lacks receipt":              func(r *RunResult) { r.Receipt.Verification.Ref = "" },
		"verification lacks time":                 func(r *RunResult) { r.Receipt.Verification.At = time.Time{} },
		"agent acceptance":                        func(r *RunResult) { r.DanVerdict = DanVerdict{Value: "success", By: "agent", At: r.Receipt.At} },
		"undated acceptance":                      func(r *RunResult) { r.DanVerdict = DanVerdict{Value: "success", By: "dan"} },
		"unsupported marked ingested":             func(r *RunResult) { r.NativeSources[2].State = "ingested" },
		"local session masquerades as native ref": func(r *RunResult) { r.NativeSources[0].Ref = "codex-sessions:fixture-session" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			r, _ := fixtureRunResult(t)
			change(&r)
			data, _ := json.Marshal(r)
			if _, err := ExtractRunResult(data, r.Receipt.At); err != ErrBadRunResult {
				t.Errorf("invalid claim accepted: %v", err)
			}
			w := NewFakeRunResultWriter(RunResultFixtures)
			if wrote, err := w.Write(context.Background(), r); wrote || err != ErrBadRunResult || len(w.records) != 0 {
				t.Errorf("invalid record written: wrote=%v err=%v", wrote, err)
			}
		})
	}
}
