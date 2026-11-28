package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/harness"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/picker"
	"github.com/Audacity88/eyrie-router/internal/project"
)

const pickerWorkerAction = "picker-codex-read-only"
const pickerWorkerApprovalTTL = 5 * time.Minute

type pickerWorkerSelection struct {
	ProjectID      string             `json:"project_id"`
	AgentID        string             `json:"agent_id"`
	OfferingID     string             `json:"offering_id"`
	Harness        string             `json:"harness"`
	Model          string             `json:"model"`
	TimeoutSeconds int                `json:"timeout_seconds"`
	Worker         codexWorkerRequest `json:"worker"`
}

type pickerWorkerScope struct {
	Selection         pickerWorkerSelection      `json:"selection"`
	ProjectRevision   uint64                     `json:"project_revision"`
	Preflight         adapter.CodexExecPreflight `json:"preflight"`
	ConfigurationHash string                     `json:"configuration_hash"`
	Limits            harness.Limits             `json:"limits"`
	// Reconstructed from current stores on every decision. Never client authority.
	Offering picker.Offering       `json:"-"`
	Target   project.TargetBinding `json:"-"`
	Instance instance.Instance     `json:"-"`
}

type pickerWorkerApproval struct {
	ApprovalID  string            `json:"approval_id"`
	PayloadHash string            `json:"payload_hash"`
	State       approvals.State   `json:"state"`
	ExpiresAt   time.Time         `json:"expires_at"`
	Scope       pickerWorkerScope `json:"scope"`
}

func (p pickerWorkerScope) binding() approvals.Binding {
	payload, _ := json.Marshal(struct {
		Scope      pickerWorkerScope
		Offering   picker.Offering
		Target     project.TargetBinding
		InstanceID string
		ConfigPath string
		Policy     string
	}{p, p.Offering, p.Target, p.Instance.ID, p.Instance.ConfigPath, "read-only;approval=never;one-attempt"})
	return approvals.Binding{Actor: "picker", Project: p.Selection.ProjectID, Target: p.Selection.AgentID,
		Action: pickerWorkerAction, PayloadHash: approvals.HashPayload(payload)}
}

func (s *Server) registerPickerWorkerRoutes() {
	s.mux.HandleFunc("POST /api/picker/workers/open-session", loopbackOnly(sameOriginJSON(s.handlePickerOpenSession)))
	s.mux.HandleFunc("POST /api/picker/workers/session", loopbackOnly(sameOriginJSON(s.handlePickerSession)))
	s.mux.HandleFunc("GET /api/picker/workers/pending", loopbackOnly(s.handlePickerPendingApproval))
	s.mux.HandleFunc("GET /api/picker/workers/targets", loopbackOnly(s.handlePickerWorkerTargets))
	s.mux.HandleFunc("POST /api/picker/workers/request", loopbackOnly(sameOriginJSON(s.handlePickerWorkerRequest)))
	s.mux.HandleFunc("POST /api/picker/workers/decide", loopbackOnly(sameOriginJSON(s.handlePickerWorkerDecision)))
}

func decodePickerWorker(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, (6*64+8)<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil || dec.Decode(&struct{}{}) != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid worker selection"})
		return false
	}
	return true
}

// Use the project execution policy for both selectable targets and dispatch.
// Validation alone does not authorize a target assigned to another machine.
func checkPickerWorkerExecution(b project.TargetBinding) error {
	machineID, err := os.Hostname()
	if err != nil {
		return err
	}
	return b.CheckExecution(machineID, true)
}

func (s *Server) pickerWorkerScope(sel pickerWorkerSelection) (pickerWorkerScope, error) {
	var scope pickerWorkerScope
	input := sel.Worker
	if s.projectStore == nil || s.instanceStore == nil || sel.TimeoutSeconds != int(adapter.CodexWorkerTimeout/time.Second) || sel.Harness != "codex-exec" ||
		!validWorkerID(input.RequestID) || !validWorkerID(input.TaskID) || !validWorkerID(input.AttemptID) ||
		input.RetryOf != "" && !validWorkerID(input.RetryOf) || strings.TrimSpace(input.Prompt) == "" || len(input.Prompt) > 64<<10 {
		return scope, errors.New("incomplete selection or unsupported read-only limits")
	}
	p, err := s.projectStore.Get(sel.ProjectID)
	if err != nil || p.ID != sel.ProjectID || p.Status != project.PStatusActive {
		return scope, errors.New("active project required")
	}
	var bound *project.TargetBinding
	for i := range p.TargetBindings {
		b := &p.TargetBindings[i]
		if b.AgentID == sel.AgentID {
			if bound != nil {
				return scope, errors.New("ambiguous project worker")
			}
			bound = b
		}
	}
	if bound == nil || bound.Validate(p.ID) != nil || bound.Role != "worker" || bound.Origin != "managed" ||
		bound.Runtime != adapter.FrameworkCodex || bound.OfferingID != sel.OfferingID ||
		bound.ModelMapping.State != "mapped" || bound.ModelMapping.Model != sel.Model || bound.ConfigModel != sel.Model {
		return scope, errors.New("selection must match an explicit managed Codex worker binding")
	}
	if err := checkPickerWorkerExecution(*bound); err != nil {
		return scope, errors.New("project worker cannot execute on this machine")
	}
	eng, err := pickerEngine()
	if err != nil {
		return scope, errors.New("picker catalog unavailable")
	}
	// Codex CLI offerings are catalog entries. Do not invoke live inventory or a ranker.
	cat, _, err := picker.LoadCatalog(eng.DataDir)
	if err != nil {
		return scope, errors.New("picker catalog unavailable")
	}
	var offering *picker.Offering
	for i := range cat.Offerings {
		if cat.Offerings[i].ID == sel.OfferingID {
			if offering != nil {
				return scope, errors.New("ambiguous offering")
			}
			offering = &cat.Offerings[i]
		}
	}
	if offering == nil || offering.Harness.ID != "codex-cli" || offering.Model.ID != sel.Model ||
		offering.Dispatch == nil || offering.Dispatch.Mode != picker.DispatchEyrie || offering.Dispatch.Adapter != "codex" {
		return scope, errors.New("selected offering is not a supported Codex CLI offering")
	}
	instances, err := s.instanceStore.List()
	if err != nil {
		return scope, errors.New("instance store unavailable")
	}
	var inst *instance.Instance
	for i := range instances {
		if instances[i].ID == bound.RuntimeInstanceID || instances[i].Name == bound.RuntimeAlias {
			if inst != nil {
				return scope, errors.New("ambiguous runtime instance")
			}
			inst = &instances[i]
		}
	}
	if inst == nil || inst.ID != bound.RuntimeInstanceID || inst.Name != bound.RuntimeAlias ||
		inst.Framework != bound.Runtime || inst.ProjectID != p.ID || inst.ConfigPath == "" ||
		bound.ConfigPath != "" && bound.ConfigPath != inst.ConfigPath {
		return scope, errors.New("runtime instance no longer matches the project binding")
	}
	a, err := adapter.InspectCodexExec(inst.ConfigPath, inst.WorkspacePath)
	if err != nil {
		return scope, errors.New("configured read-only runtime unavailable")
	}
	if bound.CodexRuntimeIdentity != "" {
		identity, err := a.RuntimeIdentity()
		if err != nil || identity != bound.CodexRuntimeIdentity {
			return scope, errors.New("runtime identity no longer matches the project binding")
		}
	}
	if a.Preflight().Model != sel.Model || input.Workspace != "" && input.Workspace != a.Preflight().Workspace {
		return scope, errors.New("runtime model or workspace differs from selection")
	}
	sel.Worker.Workspace = a.Preflight().Workspace
	return pickerWorkerScope{Selection: sel, ProjectRevision: p.Revision, Preflight: a.Preflight(),
		ConfigurationHash: a.ConfigurationHash(), Limits: harness.Limits{Timeout: adapter.CodexWorkerTimeout,
			CancelGrace: harness.DefaultCancelGrace, ReceiptTimeout: harness.DefaultReceiptTimeout}, Offering: *offering, Target: *bound, Instance: *inst}, nil
}

func (s *Server) handlePickerWorkerTargets(w http.ResponseWriter, r *http.Request) {
	if s.projectStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "project store unavailable"})
		return
	}
	projects, err := s.projectStore.List()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "project store unavailable"})
		return
	}
	type target struct {
		ProjectID   string `json:"project_id"`
		ProjectName string `json:"project_name"`
		AgentID     string `json:"agent_id"`
		Name        string `json:"name"`
	}
	targets := []target{}
	for _, p := range projects {
		if p.Status != project.PStatusActive {
			continue
		}
		for _, b := range p.TargetBindings {
			if b.Validate(p.ID) == nil && checkPickerWorkerExecution(b) == nil && b.Role == "worker" && b.Origin == "managed" && b.Runtime == "codex" &&
				b.ModelMapping.State == "mapped" && b.OfferingID == r.URL.Query().Get("offering") {
				targets = append(targets, target{p.ID, p.Name, b.AgentID, b.DisplayName})
			}
		}
	}
	writeJSON(w, http.StatusOK, targets)
}

func (s *Server) handlePickerWorkerRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var sel pickerWorkerSelection
	if !decodePickerWorker(w, r, &sel) {
		return
	}
	if s.pickerApprovals == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "approval store unavailable"})
		return
	}
	scope, err := s.pickerWorkerScope(sel)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	approval, err := s.pickerApprovals.Create(r.Context(), scope.binding(),
		fmt.Sprintf("Run %s with %s for project %s, task %s. Read-only, 120 seconds, one attempt.", sel.OfferingID, sel.Model, sel.ProjectID, sel.Worker.TaskID), pickerWorkerApprovalTTL)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "approval could not be recorded"})
		return
	}
	writeJSON(w, http.StatusCreated, pickerWorkerApproval{approval.ID, approval.PayloadHash, approval.State, approval.ExpiresAt, scope})
}

func (s *Server) handlePickerWorkerDecision(w http.ResponseWriter, r *http.Request) {
	s.handlePickerWorkerDecisionUsing(w, r, adapter.NewCodexExec)
}

func (s *Server) handlePickerWorkerDecisionUsing(w http.ResponseWriter, r *http.Request,
	preflight func(context.Context, string, string) (*adapter.CodexExec, error)) {
	w.Header().Set("Cache-Control", "no-store")
	// Browser metadata protects against CSRF, not local caller impersonation.
	// Both approve and deny require a separately provisioned UI credential.
	if r.Header.Get("Origin") != requestOrigin(r) || r.Header.Get("Sec-Fetch-Site") != "same-origin" ||
		!s.pickerDecisionSession.permits(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "authenticated local approval UI required"})
		return
	}
	var input struct {
		Selection   pickerWorkerSelection `json:"selection"`
		ApprovalID  string                `json:"approval_id"`
		PayloadHash string                `json:"payload_hash"`
		Decision    string                `json:"decision"`
		Typed       string                `json:"typed"`
	}
	if !decodePickerWorker(w, r, &input) {
		return
	}
	if s.pickerApprovals == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "approval store unavailable"})
		return
	}
	approval, err := s.pickerApprovals.Get(r.Context(), input.ApprovalID)
	if err != nil || approval.Actor != "picker" || approval.Action != pickerWorkerAction || approval.State != approvals.Requested {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "approval is unavailable, expired or already decided"})
		return
	}
	if input.Decision == "deny" {
		_, err = s.pickerApprovals.Decide(r.Context(), input.ApprovalID, false, "operator", approvals.ViaLocalUI)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "approval could not be denied"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"state": "denied"})
		return
	}
	if input.Decision != "approve" || input.Typed != "approve "+approval.ID {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "type the exact scoped approval"})
		return
	}
	scope, err := s.pickerWorkerScope(input.Selection)
	if err != nil || scope.binding() != approval.Binding || input.PayloadHash != approval.PayloadHash {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "selection changed; request approval again"})
		return
	}
	sel := scope.Selection
	req := harness.Request{RequestID: sel.Worker.RequestID, TaskID: sel.Worker.TaskID, AttemptID: sel.Worker.AttemptID,
		OfferingID: sel.OfferingID, Harness: sel.Harness, Model: sel.Model, Workspace: sel.Worker.Workspace, Prompt: sel.Worker.Prompt,
		ApprovalMode: harness.ApprovalModeUnattended, Approval: &harness.ApprovalBinding{ApprovalID: approval.ID, PayloadHash: approval.PayloadHash},
		Limits: scope.Limits}
	r.SetPathValue("name", scope.Instance.Name)
	s.admitCodexWorkerUsing(w, r, sel.Worker, nil, req, func(ctx context.Context) (*adapter.CodexExec, harness.Request, error) {
		a, err := preflight(ctx, scope.Instance.ConfigPath, scope.Preflight.Workspace)
		if err != nil {
			return nil, req, err
		}
		if a.ConfigurationHash() != scope.ConfigurationHash {
			return nil, req, errors.New("runtime configuration changed")
		}
		return a, req, nil
	}, func() error {
		// Re-read after CLI probes and admission guards, immediately before consume.
		if !s.pickerDecisionSession.permits(r) {
			return approvals.ErrUntrustedVia
		}
		current, err := s.pickerWorkerScope(sel)
		if err != nil || current.binding() != approval.Binding {
			return approvals.ErrMismatch
		}
		if _, err := s.pickerApprovals.Decide(r.Context(), approval.ID, true, "operator", approvals.ViaLocalUI); err != nil {
			return err
		}
		_, err = s.pickerApprovals.Consume(r.Context(), approval.ID, current.binding())
		return err
	})
}
