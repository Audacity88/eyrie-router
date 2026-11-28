package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func (s *Server) handleSetProjectTargets(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ExpectedRevision *uint64                   `json:"expected_revision"`
		Bindings         *[]project.TargetBinding  `json:"bindings"`
		CatalogOfferings []project.CatalogOffering `json:"catalog_offerings"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Bindings == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid target map"})
		return
	}
	if req.ExpectedRevision == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected_revision is required"})
		return
	}
	id := r.PathValue("id")
	p, err := s.projectStore.SetTargetBindings(id, *req.ExpectedRevision, *req.Bindings, req.CatalogOfferings)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, project.ErrNotFound) {
			status = http.StatusNotFound
		} else if errors.Is(err, project.ErrConflict) {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// resolveBoundRuntime checks the stable instance or explicit external config
// location before using the native alias. A duplicate match is never selected.
func resolveBoundRuntime(b project.TargetBinding, disc discovery.Result) (*discovery.AgentResult, error) {
	var found *discovery.AgentResult
	for i := range disc.Agents {
		ar := &disc.Agents[i]
		if ar.Agent.Framework != b.Runtime || ar.Agent.Name != b.RuntimeAlias || ar.Agent.ConfigPath == "" {
			continue
		}
		if b.Origin == "managed" {
			if ar.Agent.InstanceID != b.RuntimeInstanceID {
				continue
			}
		} else {
			if discovery.ManagedInstance(ar.Agent) ||
				discovery.CanonicalConfigPath(ar.Agent.ConfigPath) != discovery.CanonicalConfigPath(b.ConfigPath) {
				continue
			}
			// Older external bindings used a caller-owned runtime ID plus an
			// explicit path. New discovered IDs must match both ID and location.
			if strings.HasPrefix(b.RuntimeInstanceID, "discovered-") && ar.Agent.InstanceID != b.RuntimeInstanceID {
				continue
			}
		}
		if b.ConfigPath != "" && discovery.CanonicalConfigPath(ar.Agent.ConfigPath) != discovery.CanonicalConfigPath(b.ConfigPath) {
			continue
		}
		if found != nil {
			return nil, project.ErrTargetAmbiguous
		}
		found = ar
	}
	if found == nil {
		return nil, project.ErrTargetMissing
	}
	return found, nil
}

// checkTargetAdapter checks the live model before sending to an existing runtime.
func checkTargetAdapter(ctx context.Context, b project.TargetBinding, agent adapter.Agent) error {
	status, err := agent.Status(ctx)
	if err != nil || status == nil || (status.Model != b.ConfigModel && status.Model != b.ModelMapping.Model) {
		return fmt.Errorf("%w: runtime model does not match the binding", project.ErrTargetBlocked)
	}
	return checkTargetThread(b, agent)
}

func checkTargetThread(b project.TargetBinding, agent adapter.Agent) error {
	if b.NativeThreadID != "" {
		checker, ok := agent.(interface{ CheckTargetSession(string, string) error })
		if !ok {
			return fmt.Errorf("%w: native thread verification unsupported", project.ErrTargetBlocked)
		}
		if err := checker.CheckTargetSession(b.NativeSessionID, b.NativeThreadID); err != nil {
			return fmt.Errorf("%w: %v", project.ErrTargetBlocked, err)
		}
	}
	return nil
}

// checkTargetLaunchConfig reads the file the manager will launch. Status may
// still describe an older daemon, so it cannot establish the launch model.
func checkTargetLaunchConfig(b project.TargetBinding, path string) error {
	data, err := os.ReadFile(config.ExpandHome(path))
	if err != nil {
		return fmt.Errorf("%w: launch config is unreadable", project.ErrTargetBlocked)
	}
	var cfg map[string]any
	var modelPaths [][]string
	switch b.Runtime {
	case adapter.FrameworkZeroClaw:
		err = toml.Unmarshal(data, &cfg)
		modelPaths = [][]string{{"default_model"}}
	case adapter.FrameworkCodex, adapter.FrameworkEmbedded:
		err = json.Unmarshal(data, &cfg)
		modelPaths = [][]string{{"model"}}
	case adapter.FrameworkOpenClaw:
		err = json.Unmarshal(data, &cfg)
		modelPaths = [][]string{{"agents", "defaults", "model", "primary"}, {"model"}}
	case adapter.FrameworkPicoClaw:
		err = json.Unmarshal(data, &cfg)
		modelPaths = [][]string{{"agents", "defaults", "model_name"}, {"model", "default"}}
	case adapter.FrameworkHermes:
		err = yaml.Unmarshal(data, &cfg)
		modelPaths = [][]string{{"model", "default"}, {"model"}}
	default:
		return fmt.Errorf("%w: unsupported launch config", project.ErrTargetBlocked)
	}
	if err != nil {
		// Parser errors can quote config contents. Do not expose them.
		return fmt.Errorf("%w: launch config is invalid", project.ErrTargetBlocked)
	}
	found := false
	for _, keys := range modelPaths {
		var value any = cfg
		for _, key := range keys {
			section, _ := value.(map[string]any)
			value = section[key]
		}
		model, ok := value.(string)
		if !ok {
			continue
		}
		if model == "" || (model != b.ConfigModel && model != b.ModelMapping.Model) {
			return fmt.Errorf("%w: launch config model does not match the binding", project.ErrTargetBlocked)
		}
		found = true
	}
	if !found {
		return fmt.Errorf("%w: launch config has no explicit model", project.ErrTargetBlocked)
	}
	return nil
}

func launchTarget(ctx context.Context, b project.TargetBinding, path string, agent adapter.Agent, environment func() []string,
	execute func(context.Context, string, string, manager.LifecycleAction, []string) error) error {
	if err := checkTargetLaunchConfig(b, path); err != nil {
		return err
	}
	if b.Runtime == adapter.FrameworkEmbedded {
		// Discovery reuses embedded adapters, and Start uses their cached
		// model. Both the disk config and that adapter state must match.
		if err := checkTargetAdapter(ctx, b, agent); err != nil {
			return err
		}
		return agent.Start(ctx)
	}
	if err := checkTargetThread(b, agent); err != nil {
		return err
	}
	if lifecycleViaAdapter(b.Runtime) {
		return agent.Start(ctx)
	}
	var env []string
	if environment != nil {
		env = environment()
	}
	return execute(ctx, b.Runtime, path, manager.ActionStart, env)
}

func streamTargetMessage(ctx context.Context, b project.TargetBinding, agent adapter.Agent, message string) (<-chan adapter.ChatEvent, error) {
	if err := checkTargetAdapter(ctx, b, agent); err != nil {
		return nil, err
	}
	ch, err := agent.StreamMessage(targetDispatchContext(ctx, b), message, b.NativeSessionID)
	return ch, targetDispatchError(err)
}

// Carry constraints into adapters that reload their config during dispatch.
// The early preflight remains useful, but cannot establish the launch snapshot.
func targetDispatchContext(ctx context.Context, b project.TargetBinding) context.Context {
	if b.Runtime != adapter.FrameworkCodex {
		return ctx
	}
	return adapter.WithCodexTargetBinding(ctx, adapter.CodexTargetBinding{
		SessionKey: b.NativeSessionID, ThreadID: b.NativeThreadID,
		ConfigModel: b.ConfigModel, Model: b.ModelMapping.Model,
	})
}

func targetDispatchError(err error) error {
	if errors.Is(err, adapter.ErrCodexTargetChanged) {
		return errors.Join(project.ErrTargetBlocked, err)
	}
	return err
}

// handleProjectTargetAction is the explicit binding-based wake/launch path.
// Legacy name-based APIs do not supply or infer bindings for this path.
func (s *Server) handleProjectTargetAction(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	if action != "wake" && action != "launch" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "action must be wake or launch"})
		return
	}
	p, err := s.projectStore.Get(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		return
	}
	b, err := p.ResolveTarget(r.PathValue("target"))
	if err == nil {
		var machineID string
		machineID, err = os.Hostname()
		if err == nil {
			err = b.CheckExecution(machineID, action == "launch")
		}
	}
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	var req struct {
		Message string `json:"message"`
	}
	if action == "wake" {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Message == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "message is required"})
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	ar, err := resolveBoundRuntime(*b, s.runDiscovery(ctx))
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	agent := discovery.NewAgent(ar.Agent)
	if action == "launch" {
		// Managed metadata must still agree with the binding at launch time.
		inst, err := s.instanceStore.Get(b.RuntimeInstanceID)
		if err != nil || inst.Framework != b.Runtime || inst.Name != b.RuntimeAlias ||
			filepath.Clean(config.ExpandHome(inst.ConfigPath)) != filepath.Clean(config.ExpandHome(ar.Agent.ConfigPath)) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "managed instance no longer matches the binding"})
			return
		}
		var environment func() []string
		unlock, err := s.lockCodexLifecycle(inst.Framework, inst.ID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		defer unlock()
		if s.vault != nil {
			environment = s.vault.EnvSlice
		}
		err = launchTarget(ctx, *b, inst.ConfigPath, agent, environment, manager.ExecuteWithConfigEnv)
		if err != nil {
			if errors.Is(err, project.ErrTargetBlocked) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			} else {
				writeAdapterError(w, err)
			}
			return
		}
		status := instance.StatusStarting
		if inst.Framework == adapter.FrameworkCodex {
			status = instance.StatusRunning
		}
		if err := s.instanceStore.UpdateStatus(inst.ID, status); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist instance lifecycle"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"agent_id": b.AgentID, "status": string(status)})
		return
	}
	if !ar.Alive {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "bound runtime is not running"})
		return
	}
	if _, ok := w.(http.Flusher); !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming not supported"})
		return
	}
	ch, err := streamTargetMessage(ctx, *b, agent, req.Message)
	if err != nil {
		if errors.Is(err, project.ErrTargetBlocked) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		} else {
			writeAdapterError(w, err)
		}
		return
	}
	sse, err := NewSSEWriter(w)
	if err != nil {
		return // Flushing support was checked before starting the stream.
	}
	sse.WriteEvent(map[string]string{"type": "target", "agent_id": b.AgentID, "display_name": b.DisplayName})
	for event := range ch {
		sse.WriteEvent(event)
	}
}
