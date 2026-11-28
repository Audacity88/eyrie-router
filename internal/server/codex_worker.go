package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/harness"
	"github.com/Audacity88/eyrie-router/internal/instance"
)

// Each admitted attempt has one supervisor and durable lifecycle receipts.
type codexWorkerJob struct {
	preflight adapter.CodexExecPreflight
	recorder  codexWorkerRecorder
	cancel    context.CancelFunc
	done      chan struct{}
	finalized chan struct{}
	// Restored receipts retain admission fences but have no worker owned by
	// this backend. Only jobs launched here participate in shutdown.
	restored bool
	// Written before done closes. Outcome finalization alone cannot release the slot.
	exitConfirmed   bool
	cancelRequested atomic.Bool
	containment     string
}

type codexWorkerRequest struct {
	RetryOf   string `json:"retry_of,omitempty"`
	RequestID string `json:"request_id"`
	TaskID    string `json:"task_id"`
	AttemptID string `json:"attempt_id"`
	Workspace string `json:"workspace"`
	Prompt    string `json:"prompt"`
}

const codexWorkerPromptLimit = 64 << 10

// JSON can encode each decoded byte as six bytes (\u00XX). Include the
// existing 8 KiB allowance for workspace/IDs before applying that expansion.
const codexWorkerBodyLimit = 6 * (codexWorkerPromptLimit + (8 << 10))

func validWorkerID(id string) bool {
	// ServeMux cleans paths before routing status and cancellation requests.
	if len(id) == 0 || len(id) > 128 || path.Clean("/"+id) != "/"+id {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("_.:-", c)) {
			return false
		}
	}
	return true
}

// Caller holds codexWorkerMu. Direct S2-03 admission is only for unbound
// instances and tasks that have never used a scoped picker approval.
func (s *Server) checkDirectCodexWorker(name string, input codexWorkerRequest, runtime *adapter.CodexExec) error {
	instances, err := s.instanceStore.List()
	if err != nil {
		return err
	}
	var selected *instance.Instance
	protected := make(map[string]struct{})
	for i := range instances {
		inst := &instances[i]
		if inst.Framework == adapter.FrameworkCodex && inst.ProjectID != "" {
			protected[inst.ConfigPath] = struct{}{}
		}
		if inst.Name == name && inst.Framework == adapter.FrameworkCodex {
			if inst.ProjectID != "" {
				return errors.New("project Codex workers require scoped picker approval")
			}
			if selected != nil {
				return errors.New("ambiguous Codex instance")
			}
			selected = inst
		}
	}
	if selected == nil {
		if runtime != nil {
			return errors.New("Codex instance changed after preflight")
		}
		return nil // The route reports missing configuration without launching.
	}
	if runtime != nil {
		current, err := adapter.InspectCodexExec(selected.ConfigPath, selected.WorkspacePath)
		if err != nil || !runtime.SameRuntime(current) || runtime.ConfigurationHash() != current.ConfigurationHash() {
			return errors.New("Codex runtime changed after preflight")
		}
	}
	if s.projectStore != nil {
		projects, err := s.projectStore.List()
		if err != nil {
			return err
		}
		for _, p := range projects {
			for _, b := range p.TargetBindings {
				// Stale or inactive bindings must not downgrade approval policy.
				if b.Runtime != adapter.FrameworkCodex {
					continue
				}
				if b.RuntimeAlias == name || b.RuntimeInstanceID == selected.ID ||
					b.ConfigPath != "" && sameCodexWorkerConfig(b.ConfigPath, selected.ConfigPath) {
					return errors.New("bound Codex workers require scoped picker approval")
				}
				// Neither a mutable instance record nor current config contents
				// can recover the original runtime. Require the store's frozen
				// identity as well as the independent binding config path.
				if b.ConfigPath == "" || b.CodexRuntimeIdentity == "" {
					return errors.New("unresolved Codex binding requires scoped picker approval")
				}
				if runtime == nil {
					runtime, err = adapter.InspectCodexExec(selected.ConfigPath, selected.WorkspacePath)
					if err != nil {
						return err
					}
				}
				identity, err := runtime.RuntimeIdentity()
				if err != nil {
					return err
				}
				if identity == b.CodexRuntimeIdentity {
					return errors.New("frozen project Codex runtime requires scoped picker approval")
				}
				protected[b.ConfigPath] = struct{}{}
				for _, inst := range instances {
					if inst.Framework == adapter.FrameworkCodex && inst.ConfigPath != "" &&
						(inst.ID == b.RuntimeInstanceID || inst.Name == b.RuntimeAlias) {
						protected[inst.ConfigPath] = struct{}{}
					}
				}
			}
		}
	}
	for configPath := range protected {
		if sameCodexWorkerConfig(configPath, selected.ConfigPath) {
			return errors.New("project Codex runtime aliases require scoped picker approval")
		}
		// Inspect only; no binary probes before approval eligibility is known.
		// On final admission runtime is the frozen adapter, not a re-resolved alias.
		if runtime == nil {
			runtime, err = adapter.InspectCodexExec(selected.ConfigPath, selected.WorkspacePath)
			if err != nil {
				return err
			}
		}
		shared, err := runtime.SharesRuntimeConfig(configPath)
		if err != nil {
			return err // Unresolved protected runtimes cannot downgrade policy.
		}
		if shared {
			return errors.New("project Codex runtime aliases require scoped picker approval")
		}
	}
	for _, job := range s.codexWorkers {
		record := job.recorder.snapshot()
		// Unknown exits retain the existing admission conflict below.
		if (record.TaskID == input.TaskID || record.AttemptID == input.RetryOf) &&
			record.ExitConfirmed && record.ApprovalID != "" && record.ApprovalID != "eyrie-read-only" {
			return errors.New("picker task retries require a new scoped approval")
		}
	}
	return nil
}

func sameCodexWorkerConfig(left, right string) bool {
	if left == "" || right == "" {
		return false
	}
	if filepath.Clean(left) == filepath.Clean(right) {
		return true
	}
	// Stat follows symlinks and SameFile also catches hard links.
	l, lerr := os.Stat(left)
	r, rerr := os.Stat(right)
	return lerr == nil && rerr == nil && os.SameFile(l, r)
}

func (s *Server) handleCodexWorker(w http.ResponseWriter, r *http.Request) {
	s.handleCodexWorkerUsing(w, r, adapter.NewCodexExec)
}

func (s *Server) handleCodexWorkerUsing(w http.ResponseWriter, r *http.Request, preflight func(context.Context, string, string) (*adapter.CodexExec, error)) {
	var input codexWorkerRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, codexWorkerBodyLimit))
	dec.DisallowUnknownFields()
	err := dec.Decode(&input)
	if err == nil {
		err = dec.Decode(&struct{}{})
		if err == io.EOF {
			err = nil
		} else if err == nil {
			err = errors.New("multiple JSON values")
		}
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "worker request body exceeds the encoded JSON size limit"})
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid worker request JSON"})
		}
		return
	}
	if len(input.Prompt) > codexWorkerPromptLimit {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "prompt exceeds the 64 KiB decoded size limit"})
		return
	}
	if strings.TrimSpace(input.Prompt) == "" ||
		(input.RetryOf != "" && !validWorkerID(input.RetryOf)) || !validWorkerID(input.RequestID) || !validWorkerID(input.TaskID) || !validWorkerID(input.AttemptID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a bounded prompt, workspace and request/task/attempt IDs are required"})
		return
	}
	if s.instanceStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "instance store unavailable"})
		return
	}
	s.codexWorkerMu.Lock()
	err = s.checkDirectCodexWorker(r.PathValue("name"), input, nil)
	s.codexWorkerMu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "scoped picker approval required; direct dispatch refused"})
		return
	}
	instances, err := s.instanceStore.List()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "instance store unavailable"})
		return
	}
	configPath, allowed := "", ""
	for _, inst := range instances {
		if inst.Name == r.PathValue("name") && inst.Framework == adapter.FrameworkCodex {
			if configPath != "" {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "ambiguous Codex instance"})
				return
			}
			configPath, allowed = inst.ConfigPath, inst.WorkspacePath
		}
	}
	if configPath == "" || allowed == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "configured Codex instance required"})
		return
	}
	workspace, err := filepath.EvalSymlinks(input.Workspace)
	allowedWorkspace, allowedErr := filepath.EvalSymlinks(allowed)
	if !filepath.IsAbs(input.Workspace) || err != nil || allowedErr != nil || workspace != allowedWorkspace {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "workspace must match the explicit instance allowlist"})
		return
	}
	input.Workspace = workspace
	// This route admits only the fixed read-only policy. The hash binds that
	// local admission to the exact request; it authorizes no write operation.
	payload, _ := json.Marshal(input)
	req := harness.Request{RequestID: input.RequestID, TaskID: input.TaskID, AttemptID: input.AttemptID,
		OfferingID: "codex-read-only", Harness: "codex-exec",
		Workspace: input.Workspace, Prompt: input.Prompt, ApprovalMode: harness.ApprovalModeUnattended,
		Approval: &harness.ApprovalBinding{ApprovalID: "eyrie-read-only", PayloadHash: fmt.Sprintf("%x", sha256.Sum256(payload))},
		Limits:   harness.Limits{Timeout: adapter.CodexWorkerTimeout}}
	s.admitCodexWorkerUsing(w, r, input, nil, req, func(ctx context.Context) (*adapter.CodexExec, harness.Request, error) {
		a, err := preflight(ctx, configPath, allowed)
		if err == nil {
			req.Model = a.Preflight().Model
		}
		return a, req, err
	}, nil)
}

// Already-inspected adapters use the same reservation and final eligibility
// checks as routes that still need CLI probes.
func (s *Server) admitCodexWorker(w http.ResponseWriter, r *http.Request, input codexWorkerRequest,
	a *adapter.CodexExec, req harness.Request, authorize func() error) {
	s.admitCodexWorkerUsing(w, r, input, a, req, func(context.Context) (*adapter.CodexExec, harness.Request, error) {
		return a, req, nil
	}, authorize)
}

// Both picker approvals and direct jobs reserve durable admission before
// preflight. Shutdown and cancellation can reach probes without waiting on
// the registry lock. Approval is consumed only after admission can succeed.
func (s *Server) admitCodexWorkerUsing(w http.ResponseWriter, r *http.Request, input codexWorkerRequest,
	a *adapter.CodexExec, req harness.Request,
	prepare func(context.Context) (*adapter.CodexExec, harness.Request, error), authorize func() error) {
	workspace := input.Workspace
	// Reserve admission before preflight, but never hold the registry lock
	// across subprocess execution. Shutdown must be able to cancel the probe.
	s.codexWorkerMu.Lock()
	defer s.codexWorkerMu.Unlock()
	if r.Context().Err() != nil {
		return
	}
	if s.codexWorkerStore == nil || s.codexWorkerClosed {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "worker registry unavailable"})
		return
	}
	// Recheck after runtime probes under the registration/shutdown lock.
	// Only the picker decision path supplies server-held authorization.
	if authorize == nil {
		if err := s.checkDirectCodexWorker(r.PathValue("name"), input, a); err != nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "scoped picker approval required; direct dispatch refused"})
			return
		}
	}
	if _, exists := s.codexWorkers[input.AttemptID]; exists {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "attempt already admitted; no retry"})
		return
	}
	for _, job := range s.codexWorkers {
		select {
		case <-job.done:
			if !job.exitConfirmed {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "previous worker exit is unconfirmed; reconciliation required"})
				return
			}
		default:
			writeJSON(w, http.StatusConflict, map[string]string{"error": "one Codex worker may run at a time"})
			return
		}
	}
	// A retry is a new, explicitly linked attempt. Unconfirmed exits never
	// release admission, including after restart.
	priorTask, superseded := false, false
	for _, prior := range s.codexWorkers {
		record := prior.recorder.snapshot()
		if record.TaskID == input.TaskID {
			priorTask = true
			if input.RetryOf != "" && record.RetryOf == input.RetryOf {
				superseded = true
			}
		}
	}
	if input.RetryOf != "" {
		// Durable links identify the latest attempt without relying on map
		// order or receipt timestamps. This check and reservation share the
		// admission lock, so concurrent retries cannot fork the lineage.
		if superseded {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "retry requires the latest attempt of the task"})
			return
		}
		prior := s.codexWorkers[input.RetryOf]
		if prior == nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "retry requires a known prior attempt"})
			return
		}
		record := prior.recorder.snapshot()
		if record.TaskID != input.TaskID || record.RequestID != input.RequestID || record.Instance != r.PathValue("name") || record.Preflight.Workspace != workspace || !record.ExitConfirmed {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "retry identity mismatch or prior exit unconfirmed"})
			return
		}
	} else if priorTask {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "existing task requires explicit retry_of and a new attempt_id"})
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &codexWorkerJob{preflight: adapter.CodexExecPreflight{Workspace: workspace, Harness: "codex-exec"}, cancel: cancel, done: make(chan struct{}), finalized: make(chan struct{})}
	if s.codexWorkers == nil {
		s.codexWorkers = make(map[string]*codexWorkerJob)
	}
	job.recorder.store = s.codexWorkerStore
	job.recorder.record = codexWorkerRecord{RequestID: input.RequestID, TaskID: input.TaskID, AttemptID: input.AttemptID,
		OfferingID: req.OfferingID, RetryOf: input.RetryOf, Instance: r.PathValue("name"), SupervisorID: s.codexWorkerStore.owner,
		Deadline: time.Now().UTC().Add(req.Limits.Timeout), Preflight: job.preflight}
	if req.Approval != nil {
		job.recorder.record.ApprovalID = req.Approval.ApprovalID
	}
	if err := job.recorder.admit(r.Context()); err != nil {
		cancel()
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "worker admission could not be persisted"})
		return
	}
	s.codexWorkers[input.AttemptID] = job
	s.codexWorkerMu.Unlock()
	stopRequest := context.AfterFunc(r.Context(), cancel)
	a, req, err := prepare(ctx)
	stopRequest()
	s.codexWorkerMu.Lock()
	// On a rejected dispatch the reservation ends only after preflight has
	// returned from its owned-process cleanup. Shutdown may still hold job.
	reject := func(suspected bool) {
		cancel()
		job.exitConfirmed = !suspected
		if suspected {
			job.containment = "escape suspected"
			_ = job.recorder.Record(context.Background(), harness.Receipt{RequestID: input.RequestID, TaskID: input.TaskID, AttemptID: input.AttemptID, OfferingID: req.OfferingID, ApprovalID: job.recorder.record.ApprovalID, Harness: req.Harness, Model: req.Model, State: harness.StateUnknown, Containment: "escape suspected", Reason: "preflight process containment requires reconciliation", At: time.Now().UTC()})
		} else if err := job.recorder.discard(context.Background()); err != nil {
			// Persistence remains an admission fence until reconciled.
			job.exitConfirmed = false
		} else {
			delete(s.codexWorkers, input.AttemptID)
		}
		close(job.finalized)
		if suspected && a != nil {
			go func() {
				if a.WaitForExit(context.Background()) == nil {
					job.exitConfirmed = job.recorder.confirmExit(context.Background()) == nil
				}
				close(job.done)
			}()
		} else {
			close(job.done)
		}
	}
	if err != nil {
		reject(errors.Is(err, adapter.ErrCodexWorkerEscapeSuspected))
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	// Eligibility and run registration share the admission lock. A shutdown
	// or cancellation during preflight cannot lose to a subsequent launch.
	if s.codexWorkerClosed || ctx.Err() != nil || r.Context().Err() != nil {
		reject(false)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "worker admission cancelled"})
		return
	}
	// Runtime identity can change while probes run. Recheck the frozen
	// adapter under the same lock that protects registration and shutdown.
	if authorize == nil {
		if err := s.checkDirectCodexWorker(r.PathValue("name"), input, a); err != nil {
			reject(false)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "scoped picker approval required; direct dispatch refused"})
			return
		}
	}
	caps, _ := a.Capabilities(r.Context())
	if err := harness.Check(a.Name(), caps, req); err != nil {
		reject(false)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	job.preflight = a.Preflight()
	if err := job.recorder.setPreflight(r.Context(), job.preflight); err != nil {
		reject(false)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "worker admission could not be persisted"})
		return
	}
	if authorize != nil {
		if err := authorize(); err != nil {
			reject(false)
			writeJSON(w, http.StatusConflict, map[string]string{"error": "approval is unavailable, changed, expired or already used"})
			return
		}
	}
	go job.run(ctx, a, req)
	w.Header().Set("Location", "/api/codex-workers/"+input.AttemptID)
	writeJSON(w, http.StatusAccepted, map[string]any{"attempt_id": input.AttemptID, "preflight": job.preflight})
}

func (job *codexWorkerJob) run(ctx context.Context, a harness.Adapter, req harness.Request) {
	defer job.cancel()
	defer close(job.done)
	// The persisted approved deadline also bounds startup and receipt latency.
	// Exchange/HTTP budgets never become the supervisor's context.
	if deadline := job.recorder.snapshot().Deadline; !deadline.IsZero() {
		var stop context.CancelFunc
		ctx, stop = context.WithDeadline(ctx, deadline)
		defer stop()
	}
	// H-01 writes before launch, enforces the deadline, confirms cancel,
	// and records the terminal receipt. It never launches a second attempt.
	receipt, err := harness.Run(ctx, a, &job.recorder, nil, req)
	job.containment = receipt.Containment
	job.exitConfirmed = err == nil && receipt.State.Terminal() && receipt.State != harness.StateUnknown && receipt.Containment != "escape suspected"
	if err != nil && len(job.recorder.Receipts()) == 0 {
		failed := harness.Receipt{
			RequestID: req.RequestID, TaskID: req.TaskID, AttemptID: req.AttemptID,
			OfferingID: req.OfferingID, Harness: req.Harness, Model: req.Model,
			State: harness.StateFailed, Reason: "not dispatched", At: time.Now().UTC()}
		if req.Approval != nil {
			failed.ApprovalID = req.Approval.ApprovalID
		}
		recordErr := job.recorder.Record(context.Background(), failed)
		job.exitConfirmed = recordErr == nil // Run returned before launch; persistence still gates admission.
	}
	if job.finalized != nil {
		close(job.finalized)
	}
	if cleanup, ok := a.(interface{ WaitForExit(context.Context) error }); ok {
		// Outcome publication does not free admission. A late reaper can
		// establish exit while the original unknown receipt stays unchanged.
		job.exitConfirmed = cleanup.WaitForExit(context.Background()) == nil && job.recorder.confirmExit(context.Background()) == nil
	}
}

func (s *Server) handleCodexWorkerStatus(w http.ResponseWriter, r *http.Request) {
	s.codexWorkerMu.Lock()
	job := s.codexWorkers[r.PathValue("attempt")]
	var preflight adapter.CodexExecPreflight
	if job != nil {
		preflight = job.preflight
	}
	s.codexWorkerMu.Unlock()
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "attempt unavailable"})
		return
	}
	if r.Method == http.MethodPost {
		job.requestCancellation()
	}
	done := false
	select {
	case <-job.done:
		done = true
	default:
	}
	finalized := done
	if job.finalized != nil {
		select {
		case <-job.finalized:
			finalized = true
		default:
		}
	}
	record := job.recorder.snapshot()
	state := harness.StateDispatching
	if len(record.Receipts) > 0 {
		state = record.Receipts[len(record.Receipts)-1].State
	}
	if job.cancelRequested.Load() && !done && !state.Terminal() {
		state = harness.StateCancelRequested
	}
	if done && !job.exitConfirmed {
		state = harness.StateUnknown
	}
	writeJSON(w, http.StatusOK, map[string]any{"preflight": preflight, "done": done && job.exitConfirmed, "finalized": finalized,
		"state": state, "exit_confirmed": done && job.exitConfirmed, "receipts": record.Receipts,
		"supervisor_id": record.SupervisorID, "deadline": record.Deadline, "containment": func() string {
			if finalized {
				return job.containment
			}
			return ""
		}()})
}

func (s *Server) stopCodexWorkers(ctx context.Context) error {
	// Bound shutdown even when the CLI supplies context.Background(). Leave
	// the HTTP listener open on failure so Serve cannot let the CLI exit
	// while a detached worker still needs supervision.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	s.codexWorkerMu.Lock()
	s.codexWorkerClosed = true
	jobs := make([]*codexWorkerJob, 0, len(s.codexWorkers))
	for _, job := range s.codexWorkers {
		if !job.restored {
			jobs = append(jobs, job)
		}
	}
	s.codexWorkerMu.Unlock()
	for _, job := range jobs {
		job.requestCancellation()
	}
	for _, job := range jobs {
		select {
		case <-job.done:
			if !job.exitConfirmed {
				return errors.New("codex worker exit is unconfirmed; listener remains open")
			}
		case <-ctx.Done():
			return fmt.Errorf("waiting for Codex worker termination: %w", ctx.Err())
		}
	}
	return nil
}

func (job *codexWorkerJob) requestCancellation() {
	job.cancelRequested.Store(true)
	job.cancel()
}
