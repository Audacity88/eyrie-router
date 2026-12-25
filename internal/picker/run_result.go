package picker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
)

// RunResult is a metadata-only summary, never a native session. NS-I3
// implements only synthetic fixtures; live writing needs a Dan policy.
type RunResult struct {
	Version       int               `json:"version"`
	Kind          string            `json:"kind"`
	Fixture       bool              `json:"fixture"`
	TaskID        string            `json:"task_id"`
	RequestID     string            `json:"request_id"`
	PickID        string            `json:"pick_id"`
	AttemptID     string            `json:"attempt_id"`
	OfferingID    string            `json:"offering_id"`
	Harness       string            `json:"harness"`
	Model         string            `json:"model"` // requested, not proof of actual model
	ActualModel   string            `json:"actual_model,omitempty"`
	HostID        string            `json:"host_id"` // opaque label, never a path or address
	Receipt       RunResultReceipt  `json:"receipt"`
	DanVerdict    DanVerdict        `json:"dan_verdict"`
	NativeSources []RunResultSource `json:"native_sources"`
}

type RunResultReceipt struct {
	Ref          string          `json:"ref"` // local receipt handle
	State        harness.State   `json:"state"`
	At           time.Time       `json:"at"`
	Verification RunVerification `json:"verification"`
}

// RunVerification records a separate check of the result. Runtime success
// does not supply this check or Dan's acceptance.
type RunVerification struct {
	State string    `json:"state"`         // unknown | passed | failed
	Ref   string    `json:"ref,omitempty"` // local verification receipt handle
	At    time.Time `json:"at,omitzero"`
}

type DanVerdict struct {
	Value string    `json:"value"`        // success | partial | failure | abandoned | unknown
	By    string    `json:"by,omitempty"` // dan for an explicit verdict
	At    time.Time `json:"at,omitzero"`
}

// RunResultSource reuses picker refs and ingestion states. It carries no
// native transcript or duplicate trace. Scope comes from the enclosing task.
type RunResultSource struct {
	Ref     string `json:"ref"`
	Harness string `json:"harness"`
	State   string `json:"state"`
}

var (
	ErrBadRunResult      = errors.New("invalid run result")
	ErrRunResultPolicy   = errors.New("run result policy permits only disabled or fixtures")
	ErrRunResultConflict = errors.New("run result already exists with different metadata")
	runMetadataID        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
)

// NewFixtureRunResult projects an existing receipt and task source index.
// The caller supplies synthetic metadata only. Receipt reasons, usage and
// native session text, and source notes, agents and links are never copied.
func NewFixtureRunResult(pickID, hostID, receiptRef string, receipt harness.Receipt, verification RunVerification, verdict DanVerdict, sources *TaskSources) (RunResult, error) {
	r := RunResult{
		Version: 1, Kind: "run_result", Fixture: true,
		TaskID: receipt.TaskID, RequestID: receipt.RequestID, PickID: pickID,
		AttemptID: receipt.AttemptID, OfferingID: receipt.OfferingID,
		Harness: receipt.Harness, Model: receipt.Model, ActualModel: receipt.ActualModel, HostID: hostID,
		Receipt:    RunResultReceipt{Ref: receiptRef, State: receipt.State, At: receipt.At, Verification: verification},
		DanVerdict: verdict, NativeSources: []RunResultSource{},
	}
	if sources == nil || sources.TaskID != r.TaskID || sources.RequestID != r.RequestID || len(sources.Rejected) != 0 {
		return RunResult{}, ErrBadRunResult
	}
	// Normalise a copy with the native-source loader's existing rules.
	ts := *sources
	ts.Sources = append([]TaskSource(nil), sources.Sources...)
	// mergeSource appends agents; avoid mutating the caller's backing arrays.
	for i := range ts.Sources {
		ts.Sources[i].Agents = append([]string(nil), ts.Sources[i].Agents...)
	}
	normaliseTaskSources(&ts)
	if len(ts.Rejected) != 0 {
		return RunResult{}, ErrBadRunResult
	}
	for _, s := range ts.Sources {
		if s.Kind == "run_trace" {
			r.NativeSources = append(r.NativeSources, RunResultSource{Ref: s.Ref, Harness: s.Harness, State: s.State})
		}
	}
	return normaliseRunResult(r)
}

func normaliseRunResult(r RunResult) (RunResult, error) {
	bad := func() (RunResult, error) { return RunResult{}, ErrBadRunResult }
	if !r.Fixture || r.Version != 1 || r.Kind != "run_result" || !taskIDRE.MatchString(r.TaskID) || !r.Receipt.State.Terminal() || r.Receipt.At.IsZero() {
		return bad()
	}
	for _, id := range []string{r.RequestID, r.PickID, r.AttemptID, r.OfferingID, r.Harness, r.Model, r.HostID, r.Receipt.Ref} {
		if !runMetadataID.MatchString(id) {
			return bad()
		}
	}
	if r.ActualModel != "" && !runMetadataID.MatchString(r.ActualModel) {
		return bad()
	}
	v := r.Receipt.Verification
	switch v.State {
	case "", "unknown":
		if v.Ref != "" || !v.At.IsZero() {
			return bad()
		}
		r.Receipt.Verification.State = "unknown"
	case "passed", "failed":
		if !runMetadataID.MatchString(v.Ref) || v.At.IsZero() {
			return bad()
		}
	default:
		return bad()
	}
	if r.DanVerdict.Value == "" {
		r.DanVerdict.Value = "unknown"
	}
	if !contains(outcomes, r.DanVerdict.Value) {
		return bad()
	}
	// Dan can explicitly leave a verdict unknown. It still extracts as
	// unknown, never as acceptance. Absent verdicts have no attribution.
	if r.DanVerdict.Value == "unknown" && r.DanVerdict.By == "" && r.DanVerdict.At.IsZero() {
		// No verdict supplied.
	} else if r.DanVerdict.By != "dan" || r.DanVerdict.At.IsZero() {
		return bad()
	}
	// Equal instants have one encoding, regardless of the caller's timezone.
	r.Receipt.At = r.Receipt.At.UTC()
	r.Receipt.Verification.At = r.Receipt.Verification.At.UTC()
	r.DanVerdict.At = r.DanVerdict.At.UTC()
	r.NativeSources = append([]RunResultSource{}, r.NativeSources...)
	seen := map[string]bool{}
	for i := range r.NativeSources {
		s := &r.NativeSources[i]
		s.Ref = strings.ToLower(strings.TrimSpace(s.Ref))
		if !nessieRef.MatchString(s.Ref) || s.Harness == "" || !runMetadataID.MatchString(s.Harness) || !contains(SourceStates, s.State) || seen[s.Ref] {
			return bad()
		}
		if !contains(NessieHarnesses, s.Harness) && s.State != "unsupported" && s.State != "denied" {
			return bad()
		}
		seen[s.Ref] = true
	}
	sort.Slice(r.NativeSources, func(i, j int) bool { return r.NativeSources[i].Ref < r.NativeSources[j].Ref })
	return r, nil
}

// ExtractRunResult deterministically extracts metadata, without an LLM.
// Its source is the summary's local identity, not an invented Nessie node
// or native session. Fixture output is for tests, never the live evidence file.
func ExtractRunResult(data []byte, at time.Time) (Observation, error) {
	var r RunResult
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil {
		return Observation{}, ErrBadRunResult // no input text in errors
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return Observation{}, ErrBadRunResult
	}
	r, err := normaliseRunResult(r)
	if err != nil || at.IsZero() {
		return Observation{}, ErrBadRunResult
	}
	id := "run-result:" + r.TaskID + ":" + r.AttemptID
	date := r.Receipt.At.UTC().Format("2006-01-02")
	modelRaw := r.ActualModel
	var model *string
	if modelRaw == "" {
		modelRaw = "unknown"
	} else {
		model = &modelRaw
	}
	basis := "none"
	if r.DanVerdict.Value != "unknown" {
		basis = "explicit"
	}
	return Observation{
		ID: id, Kind: "run_result", Model: model, ModelRaw: modelRaw, Harness: &r.Harness,
		Task:    ObsTask{Summary: fmt.Sprintf("Run result for task %s, offering %s", r.TaskID, r.OfferingID), Types: []string{"other"}},
		Outcome: r.DanVerdict.Value, OutcomeBasis: basis, Visibility: "private",
		Source:    ObsSource{System: "manual", Ref: id, Date: &date},
		Extracted: ObsExtract{By: "eyrie-run-result-v1", At: at.UTC().Format(time.RFC3339), Confidence: 1},
	}, nil
}

type RunResultPolicy string

const (
	RunResultDisabled RunResultPolicy = "disabled"
	RunResultFixtures RunResultPolicy = "fixtures"
)

// FakeRunResultWriter has no disk, network, retention or sharing path.
// Its zero value is disabled. Fixtures must be opted into explicitly.
type FakeRunResultWriter struct {
	policy  RunResultPolicy
	mu      sync.Mutex
	records map[string][]byte
}

func NewFakeRunResultWriter(policy RunResultPolicy) *FakeRunResultWriter {
	return &FakeRunResultWriter{policy: policy}
}

// Write returns true only for a new fixture. Identical retries do nothing;
// a conflicting retry is refused rather than silently changing a verdict.
func (w *FakeRunResultWriter) Write(ctx context.Context, r RunResult) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	switch w.policy {
	case "", RunResultDisabled:
		return false, nil
	case RunResultFixtures:
	default:
		return false, ErrRunResultPolicy
	}
	if !r.Fixture {
		return false, ErrRunResultPolicy
	}
	r, err := normaliseRunResult(r)
	if err != nil {
		return false, err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return false, ErrBadRunResult
	}
	key := r.TaskID + ":" + r.AttemptID
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if prior, ok := w.records[key]; ok {
		if !bytes.Equal(prior, b) {
			return false, ErrRunResultConflict
		}
		return false, nil
	}
	if w.records == nil {
		w.records = map[string][]byte{}
	}
	w.records[key] = b
	return true, nil
}
