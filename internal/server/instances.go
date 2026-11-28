package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/Audacity88/eyrie-router/internal/persona"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func (s *Server) handleListInstances(w http.ResponseWriter, r *http.Request) {
	store := s.instanceStore
	instances, err := store.List()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if instances == nil {
		instances = []instance.Instance{}
	}
	writeJSON(w, http.StatusOK, instances)
}

func (s *Server) handleGetInstance(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	store := s.instanceStore
	inst, err := store.Get(id)
	if err != nil {
		if errors.Is(err, instance.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, inst)
}

func (s *Server) handleCreateInstance(w http.ResponseWriter, r *http.Request) {
	s.createInstance(w, r, instance.NewProvisioner(s.instanceStore).Provision)
}

func (s *Server) createInstance(w http.ResponseWriter, r *http.Request, provision func(instance.CreateRequest, *persona.Persona) (*instance.Instance, error)) {
	var req instance.CreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	store := s.instanceStore

	// Look up persona if specified
	var pers *persona.Persona
	if req.PersonaID != "" {
		ps, err := persona.NewStore()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to open persona store: " + err.Error()})
			return
		}
		pers, err = ps.Get(req.PersonaID)
		if err != nil {
			if errors.Is(err, persona.ErrNotFound) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			} else {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load persona: " + err.Error()})
			}
			return
		}
	}

	// Populate project context on the request so the provisioner can
	// include project info in identity templates (TemplateContext).
	linkCaptain := req.HierarchyRole == instance.RoleCaptain && req.ProjectID != ""
	var expectedCaptainID string
	if req.ProjectID != "" {
		if s.projectStore == nil && linkCaptain {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "project store unavailable for captain link"})
			return
		}
		if projStore := s.projectStore; projStore != nil {
			proj, pErr := projStore.Get(req.ProjectID)
			if pErr != nil && linkCaptain {
				status := http.StatusInternalServerError
				if errors.Is(pErr, project.ErrNotFound) {
					status = http.StatusNotFound
				}
				writeJSON(w, status, map[string]string{"error": "failed to load project for captain link: " + pErr.Error()})
				return
			}
			if pErr == nil {
				req.ProjectName = proj.Name
				req.ProjectGoal = proj.Goal
				req.ProjectDescription = proj.Description
				expectedCaptainID = proj.OrchestratorID
			}
		}
	}

	inst, err := provision(req, pers)
	if err != nil {
		// Validation errors get 400; others get 500
		if errors.Is(err, instance.ErrNameExists) ||
			errors.Is(err, instance.ErrRequiredField) ||
			errors.Is(err, instance.ErrUnsupportedFramework) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		} else {
			slog.Error("instance provisioning failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to provision instance"})
		}
		return
	}

	unlock, lockErr := s.lockCodexLifecycle(inst.Framework, inst.ID)
	if lockErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": lockErr.Error()})
		return
	}
	defer unlock()

	// Link before auto-start. Metadata is already discoverable, so Codex
	// rollback must also stop any concurrent explicit start before deletion.
	// Never retry a stale captain value.
	if linkCaptain {
		if err := s.projectStore.LinkCaptain(req.ProjectID, expectedCaptainID, inst.ID); err != nil {
			slog.Warn("failed to auto-link captain to project", "project", req.ProjectID, "instance", inst.ID, "error", err)
			status := http.StatusInternalServerError
			if errors.Is(err, project.ErrConflict) {
				status = http.StatusConflict
			}
			response := map[string]any{"error": "failed to link captain: " + err.Error(), "instance_id": inst.ID, "captain_linked": false}
			var cleanupErr error
			if inst.Framework == adapter.FrameworkCodex {
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
				cleanupErr = s.stopInstanceBeforeDelete(stopCtx, *inst, manager.ExecuteWithConfig)
				stopCancel()
			}
			if cleanupErr == nil {
				cleanupErr = store.Delete(inst.ID)
			}
			if cleanupErr != nil && !errors.Is(cleanupErr, instance.ErrNotFound) {
				slog.Error("failed to clean up unlinked captain", "instance", inst.ID, "error", cleanupErr)
				status = http.StatusInternalServerError
				response["cleanup"] = "failed"
				response["recovery"] = "Instance files may remain and were not auto-started. Restore filesystem access and inspect the instance directory. Use DELETE /api/instances/" + inst.ID + " if metadata remains; otherwise remove the remaining directory before retrying creation."
			} else {
				response["cleanup"] = "deleted"
				response["recovery"] = "New instance removed without auto-start. Reload the project before retrying creation."
			}
			writeJSON(w, status, response)
			return
		}
	}

	// Auto-start if requested
	var autoStartErr error
	var autoStartPersistFailed bool
	if req.AutoStart != nil && *req.AutoStart {
		statusBeforeStart := inst.Status
		startCtx, startCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer startCancel()
		var startAgent adapter.Agent

		if err := s.checkGenericLifecycle(adapter.DiscoveredAgent{InstanceID: inst.ID, ConfigPath: inst.ConfigPath}, manager.ActionStart); err != nil {
			autoStartErr = err
		} else if inst.Framework == adapter.FrameworkEmbedded || inst.Framework == adapter.FrameworkCodex {
			// Embedded and Codex App Server agents are started by calling the
			// adapter directly; neither has a persistent framework gateway.
			// Resolve Codex by the provisioned ID, even if its name has changed.
			// Embedded still uses its cached discovery adapter.
			agent, findErr := s.findInstanceLifecycleAgent(startCtx, *inst)
			if findErr != nil {
				autoStartErr = fmt.Errorf("finding %s adapter: %w", inst.Framework, findErr)
			} else {
				startAgent = agent
				autoStartErr = agent.Start(startCtx)
			}
		} else {
			var env []string
			if s.vault != nil {
				env = s.vault.EnvSlice()
			}
			autoStartErr = manager.ExecuteWithConfigEnv(startCtx, inst.Framework, inst.ConfigPath, manager.ActionStart, env)
		}

		if autoStartErr != nil {
			slog.Warn("auto-start failed", "instance", inst.Name, "error", autoStartErr)
			inst.Status = instance.StatusError
		} else if inst.Framework == adapter.FrameworkEmbedded || inst.Framework == adapter.FrameworkCodex {
			// These adapters do not run external daemons; Start() validates readiness.
			inst.Status = instance.StatusRunning
		} else {
			// External frameworks: set to "starting", discovery will confirm "running"
			inst.Status = instance.StatusStarting
		}
		if err := store.UpdateStatus(inst.ID, inst.Status); err != nil {
			slog.Warn("failed to persist auto-start status", "instance", inst.Name, "error", err)
			// A readiness-only Start can open in-memory admission before the
			// status write. Restore the hold and tear down any admitted turn
			// before reporting failure. Keep the provisioned metadata for retry.
			if startAgent != nil {
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
				stopErr := startAgent.Stop(stopCtx)
				stopCancel()
				if stopErr != nil {
					slog.Error("failed to stop unpersisted auto-start", "instance", inst.ID, "error", stopErr)
				}
			}
			// Provisioning succeeded even though start could not be persisted.
			// Finish roster/context/event updates for the retained instance,
			// using its persisted status, before returning the lifecycle error.
			inst.Status = statusBeforeStart
			autoStartPersistFailed = true
		}

		// Auto-pair ZeroClaw instances so WebSocket chat works
		if inst.Framework == adapter.FrameworkZeroClaw && autoStartErr == nil && !autoStartPersistFailed {
			go autoPairZeroClaw(inst.Name, inst.Port)
		}
	}

	// Auto-add talon to project roster
	if req.HierarchyRole == "talon" && req.ProjectID != "" {
		if projStore := s.projectStore; projStore != nil {
			if pErr := projStore.AddAgent(req.ProjectID, inst.ID); pErr != nil {
				slog.Warn("failed to auto-add talon to project", "project", req.ProjectID, "error", pErr)
			}
		}
	}

	// Write/refresh PROJECT.md for all project agents and inject a system
	// message so the chat log records the structural change.
	if inst.ProjectID != "" {
		s.refreshProjectContext(inst.ProjectID)
		creator := inst.CreatedBy
		if creator == "" {
			creator = "user"
		}
		s.injectSystemMessage(inst.ProjectID, fmt.Sprintf("%s created %s (%s, :%d)", creator, inst.Name, inst.Framework, inst.Port))
	}

	// Publish event for real-time UI updates
	if inst.ProjectID != "" {
		s.events.Publish(ProjectEvent{
			Type:      "agent_created",
			ProjectID: inst.ProjectID,
			Agent:     inst.Name,
			AgentRole: string(inst.HierarchyRole),
			Detail:    fmt.Sprintf("%s created (%s, :%d)", inst.DisplayName, inst.Framework, inst.Port),
			Data:      inst,
			Timestamp: time.Now(),
		})
	}

	if autoStartPersistFailed {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist instance lifecycle"})
		return
	}
	if req.AutoStart != nil && *req.AutoStart && inst.Status == instance.StatusError {
		writeJSON(w, http.StatusCreated, map[string]any{
			"instance": inst,
			"warning":  fmt.Sprintf("auto-start failed: %v", autoStartErr),
		})
		return
	}
	writeJSON(w, http.StatusCreated, inst)
}

func (s *Server) handleUpdateInstance(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	store := s.instanceStore
	inst, err := store.Get(id)
	if err != nil {
		if errors.Is(err, instance.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}

	var update struct {
		Name        string `json:"name,omitempty"`
		DisplayName string `json:"display_name,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	unlock, lockErr := s.lockCodexLifecycle(inst.Framework, id)
	if lockErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": lockErr.Error()})
		return
	}
	defer unlock()
	if inst.Framework == adapter.FrameworkCodex {
		// Decode and lock acquisition can overlap a lifecycle action. Save
		// only a fresh snapshot so rename cannot undo Stop or recreate Delete.
		inst, err = store.Get(id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load instance metadata"})
			return
		}
	}

	inst, err = store.UpdateNames(id, update.Name, update.DisplayName)
	if err != nil {
		if errors.Is(err, instance.ErrNameExists) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "instance name \"" + update.Name + "\" already exists"})
		} else if errors.Is(err, instance.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, http.StatusOK, inst)
}

func (s *Server) handleDeleteInstance(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	store := s.instanceStore

	inst, err := store.Get(id)
	if err != nil {
		if errors.Is(err, instance.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		} else {
			slog.Error("failed to get instance for deletion", "id", id, "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get instance"})
		}
		return
	}

	unlock, lockErr := s.lockCodexLifecycle(inst.Framework, inst.ID)
	if lockErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": lockErr.Error()})
		return
	}
	defer unlock()

	// Stop first — use detached context so stop completes even if
	// the HTTP client disconnects during a slow shutdown.
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer stopCancel()
	if stopErr := s.stopInstanceBeforeDelete(stopCtx, *inst, manager.ExecuteWithConfig); stopErr != nil {
		slog.Warn("failed to stop instance before deletion", "instance", inst.Name, "framework", inst.Framework, "error", stopErr)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to stop instance before deletion"})
		return
	}

	// Clear any project references to this instance to avoid dangling refs
	if projStore := s.projectStore; projStore != nil {
		projects, pErr := projStore.List()
		if pErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list projects for instance cleanup"})
			return
		}
		if err := s.clearInstanceProjectReferences(projects, id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to clear project references"})
			return
		}
	}

	if err := store.Delete(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	// Publish events only after successful deletion
	if inst.ProjectID != "" {
		s.injectSystemMessage(inst.ProjectID, fmt.Sprintf("%s removed from project", inst.Name))
		s.refreshProjectContext(inst.ProjectID)
		s.events.Publish(ProjectEvent{
			Type:      "agent_removed",
			ProjectID: inst.ProjectID,
			Agent:     inst.Name,
			AgentRole: string(inst.HierarchyRole),
			Detail:    fmt.Sprintf("%s removed", inst.Name),
			Timestamp: time.Now(),
		})
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (s *Server) clearInstanceProjectReferences(projects []project.Project, instanceID string) error {
	for _, p := range projects {
		// Read current fields under the store lock, rather than saving a List
		// snapshot that may predate a captain replacement or binding edit.
		if err := s.projectStore.ClearInstanceReferences(p.ID, instanceID); err != nil && !errors.Is(err, project.ErrNotFound) {
			return err
		}
	}
	return nil
}

func (s *Server) handleInstanceAction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	action := r.PathValue("action")

	store := s.instanceStore
	inst, err := store.Get(id)
	if err != nil {
		if errors.Is(err, instance.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}

	var mgrAction manager.LifecycleAction
	switch action {
	case "start":
		mgrAction = manager.ActionStart
	case "stop":
		mgrAction = manager.ActionStop
	case "restart":
		mgrAction = manager.ActionRestart
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid action: " + action})
		return
	}
	if err := s.checkGenericLifecycle(adapter.DiscoveredAgent{InstanceID: inst.ID, ConfigPath: inst.ConfigPath}, mgrAction); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}

	unlock, lockErr := s.lockCodexLifecycle(inst.Framework, inst.ID)
	if lockErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": lockErr.Error()})
		return
	}
	defer unlock()

	execCtx, execCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer execCancel()

	if inst.Framework == adapter.FrameworkEmbedded || inst.Framework == adapter.FrameworkCodex {
		// Embedded/Codex agents have no separate framework daemon — delegate
		// to the adapter rather than calling the manager.
		agent, findErr := s.findInstanceLifecycleAgent(execCtx, *inst)
		if findErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("finding %s adapter: %v", inst.Framework, findErr)})
			return
		}
		var adapterErr error
		switch action {
		case "start":
			adapterErr = agent.Start(execCtx)
		case "stop":
			adapterErr = agent.Stop(execCtx)
		case "restart":
			adapterErr = agent.Restart(execCtx)
		}
		if adapterErr != nil {
			inst.Status = instance.StatusError
			if updateErr := store.UpdateStatus(inst.ID, instance.StatusError); updateErr != nil {
				slog.Warn("failed to persist error status", "instance", inst.ID, "error", updateErr)
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": adapterErr.Error()})
			return
		}
	} else {
		var env []string
		if s.vault != nil {
			env = s.vault.EnvSlice()
		}
		if err := manager.ExecuteWithConfigEnv(execCtx, inst.Framework, inst.ConfigPath, mgrAction, env); err != nil {
			// Persist the error status so the instance reflects the failure
			inst.Status = instance.StatusError
			if updateErr := store.UpdateStatus(inst.ID, instance.StatusError); updateErr != nil {
				slog.Warn("failed to persist error status", "instance", inst.ID, "error", updateErr)
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}

	// Update status — for embedded/Codex agents, Start() is synchronous so we
	// can set "running" directly. For external frameworks, use "starting" and
	// let discovery confirm "running" once the process is alive.
	newStatus := instance.StatusStarting
	if action == "stop" {
		newStatus = instance.StatusStopped
	}
	if (inst.Framework == adapter.FrameworkEmbedded || inst.Framework == adapter.FrameworkCodex) && action != "stop" {
		newStatus = instance.StatusRunning
	}
	if err := store.UpdateStatus(id, newStatus); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist instance lifecycle"})
		return
	}

	// Publish event for real-time UI updates
	if inst.ProjectID != "" {
		eventType := "agent_started"
		if action == "stop" {
			eventType = "agent_stopped"
		}
		s.events.Publish(ProjectEvent{
			Type:      eventType,
			ProjectID: inst.ProjectID,
			Agent:     inst.Name,
			AgentRole: string(inst.HierarchyRole),
			Detail:    fmt.Sprintf("%s %s", inst.Name, action),
			Timestamp: time.Now(),
		})
	}

	// Auto-pair ZeroClaw instances after start so WebSocket chat works.
	// Runs in background — doesn't block the HTTP response.
	if inst.Framework == adapter.FrameworkZeroClaw && action == "start" {
		go autoPairZeroClaw(inst.Name, inst.Port)
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": string(newStatus)})
}

// handleMigrateInstances applies config migrations to all provisioned instances.
// POST /api/instances/migrate
func (s *Server) handleMigrateInstances(w http.ResponseWriter, r *http.Request) {
	results, err := instance.MigrateAll()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, results)
}

// autoPairZeroClaw waits for a ZeroClaw gateway to become ready, fetches its
// pairing code, pairs, and stores the token. This gives provisioned instances
// authenticated WebSocket access for project chat streaming.
func autoPairZeroClaw(name string, port int) {
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	// WHY short-timeout client: http.DefaultClient has no timeout. If the
	// gateway hangs (accepts TCP but never responds), the goroutine blocks
	// indefinitely. 5s is generous for localhost health checks.
	client := &http.Client{Timeout: 5 * time.Second}

	// Wait for gateway to be ready (up to 15 seconds)
	var ready bool
	for i := 0; i < 30; i++ {
		time.Sleep(500 * time.Millisecond)
		resp, err := client.Get(baseURL + "/api/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 || resp.StatusCode == 401 {
				ready = true
				break
			}
		}
	}
	if !ready {
		slog.Warn("auto-pair: gateway not ready after 15s", "agent", name, "port", port)
		return
	}

	// Open token store once — used for both the "already paired?" check and
	// the final token save, avoiding a redundant second open.
	ts, err := config.NewTokenStore()
	if err != nil {
		slog.Warn("auto-pair: failed to open token store", "agent", name, "error", err)
		return
	}

	// Check if existing token is still valid. If the daemon was restarted,
	// the old token is stale and we need to re-pair.
	if tok := ts.Get(name); tok != "" {
		checkReq, reqErr := http.NewRequest("GET", baseURL+"/api/health", nil)
		if reqErr != nil {
			slog.Warn("auto-pair: failed to create health check request", "agent", name, "error", reqErr)
			return
		}
		checkReq.Header.Set("Authorization", "Bearer "+tok)
		checkResp, checkErr := client.Do(checkReq)
		if checkErr == nil {
			checkResp.Body.Close()
			// Only 2xx proves the token is accepted. Other statuses
			// (401, 500, 502, 503, ...) may be transient errors, so we
			// must re-pair rather than trust a potentially stale token.
			if checkResp.StatusCode >= 200 && checkResp.StatusCode < 300 {
				slog.Info("auto-pair: existing token valid, skipping", "agent", name)
				return
			}
		}
		slog.Info("auto-pair: existing token stale or unverifiable, re-pairing", "agent", name)
	}

	// Fetch pairing code. Try the existing code first; if unavailable
	// (already consumed or expired), generate a new one via the admin endpoint.
	code := fetchPairCode(client, baseURL, name)
	if code == "" {
		slog.Info("auto-pair: no pairing code available, skipping", "agent", name)
		return
	}

	// Exchange the code for a bearer token
	token := exchangePairCode(client, baseURL, code, name)
	if token == "" {
		return
	}

	if err := ts.Set(name, token); err != nil {
		slog.Warn("auto-pair: failed to save token", "agent", name, "error", err)
		return
	}

	slog.Info("auto-pair: success", "agent", name, "port", port)
}

// fetchPairCode tries to get a pairing code from the ZeroClaw gateway.
// First tries GET /admin/paircode (returns existing code). If that returns
// no code (consumed or expired), tries POST /admin/paircode/new to generate
// a fresh one. Returns "" if neither works.
func fetchPairCode(client *http.Client, baseURL, name string) string {
	// Try existing code
	resp, err := client.Get(baseURL + "/admin/paircode")
	if err != nil {
		slog.Warn("auto-pair: failed to fetch paircode", "agent", name, "error", err)
		return ""
	}
	defer resp.Body.Close()

	var pcResp struct {
		PairingCode *string `json:"pairing_code"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&pcResp); err != nil {
		slog.Warn("auto-pair: failed to decode paircode response", "agent", name, "error", err)
		return ""
	}
	if pcResp.PairingCode != nil && *pcResp.PairingCode != "" {
		return *pcResp.PairingCode
	}

	// No existing code — generate a new one
	newResp, err := client.Post(baseURL+"/admin/paircode/new", "application/json", nil)
	if err != nil {
		slog.Warn("auto-pair: failed to generate new paircode", "agent", name, "error", err)
		return ""
	}
	defer newResp.Body.Close()

	var newPcResp struct {
		PairingCode *string `json:"pairing_code"`
		Success     bool    `json:"success"`
	}
	if err := json.NewDecoder(newResp.Body).Decode(&newPcResp); err != nil {
		slog.Warn("auto-pair: failed to decode new paircode response", "agent", name, "error", err)
		return ""
	}
	if newPcResp.PairingCode != nil && *newPcResp.PairingCode != "" {
		return *newPcResp.PairingCode
	}
	return ""
}

// exchangePairCode exchanges a pairing code for a bearer token via POST /pair.
// Returns "" on failure (logs the reason).
func exchangePairCode(client *http.Client, baseURL, code, name string) string {
	pairReq, _ := http.NewRequest("POST", baseURL+"/pair", nil)
	pairReq.Header.Set("X-Pairing-Code", code)
	pairResp, err := client.Do(pairReq)
	if err != nil {
		slog.Warn("auto-pair: pair request failed", "agent", name, "error", err)
		return ""
	}
	defer pairResp.Body.Close()

	var tokenResp struct {
		Token  string `json:"token"`
		Paired bool   `json:"paired"`
	}
	if err := json.NewDecoder(pairResp.Body).Decode(&tokenResp); err != nil || tokenResp.Token == "" {
		slog.Warn("auto-pair: no token in pair response", "agent", name, "status", pairResp.StatusCode)
		return ""
	}
	return tokenResp.Token
}
