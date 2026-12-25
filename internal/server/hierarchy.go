package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/Audacity88/eyrie-router/internal/project"
)

// CommanderInfo represents the commander. Since Phase 5, the commander
// is Eyrie itself — a built-in LLM loop, not a separate agent instance.
// This struct is still used in the hierarchy response for UI display.
type CommanderInfo struct {
	Name          string `json:"name"`
	DisplayName   string `json:"display_name"`
	Status        string `json:"status"`
	HierarchyRole string `json:"hierarchy_role"`
}

// builtInCommander returns the static commander info for Eyrie itself.
func builtInCommander() *CommanderInfo {
	return &CommanderInfo{
		Name:          "eyrie",
		DisplayName:   "Eyrie",
		Status:        "running",
		HierarchyRole: "commander",
	}
}

// HierarchyTree is the full tree response: commander → projects → agents.
type HierarchyTree struct {
	Commander *CommanderInfo `json:"commander,omitempty"`
	Projects    []ProjectTree    `json:"projects"`
}

type ProjectTree struct {
	Project      project.Project     `json:"project"`
	Captain *instance.Instance  `json:"captain,omitempty"`
	Talons       []instance.Instance `json:"talons"`
}

func (s *Server) handleGetHierarchy(w http.ResponseWriter, r *http.Request) {
	instStore := s.instanceStore
	projStore := s.projectStore

	instances, err := instStore.List()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list instances: " + err.Error()})
		return
	}
	projects, err := projStore.List()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list projects: " + err.Error()})
		return
	}

	// Build instance lookup
	instByID := make(map[string]instance.Instance, len(instances))
	for _, inst := range instances {
		instByID[inst.ID] = inst
	}

	commander := builtInCommander()

	// Build project trees
	var trees []ProjectTree
	for _, p := range projects {
		tree := ProjectTree{
			Project:    p,
			Talons: []instance.Instance{},
		}
		if p.OrchestratorID != "" {
			tree.Captain = resolveCaptainInstance(&p, instByID)
		}
		for _, aid := range p.RoleAgentIDs {
			if a, ok := instByID[aid]; ok {
				tree.Talons = append(tree.Talons, a)
			}
		}
		trees = append(trees, tree)
	}
	if trees == nil {
		trees = []ProjectTree{}
	}

	writeJSON(w, http.StatusOK, HierarchyTree{
		Commander: commander,
		Projects:    trees,
	})
}

// handleGetCommander returns the commander info. Since Phase 5 this is
// always the built-in Eyrie commander — no discovery or file lookup.
// Kept as a separate endpoint because the frontend polls it independently
// of the full hierarchy tree.
func (s *Server) handleGetCommander(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"commander": builtInCommander()})
}


// handleBriefCaptain sends a project-scoped briefing to a captain agent.
// POST /api/projects/{id}/captain/brief
func (s *Server) handleBriefCaptain(w http.ResponseWriter, r *http.Request) {
	s.briefCaptain(w, r, s.runDiscovery, discovery.NewAgent, manager.ExecuteWithConfigEnv)
}

func (s *Server) briefCaptain(w http.ResponseWriter, r *http.Request,
	discover func(context.Context) discovery.Result,
	newAgent func(adapter.DiscoveredAgent) adapter.Agent,
	execute func(context.Context, string, string, manager.LifecycleAction, []string) error) {
	projectID := r.PathValue("id")

	// Load project
	store := s.projectStore
	proj, err := store.Get(projectID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		return
	}
	if proj.OrchestratorID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "project has no captain assigned"})
		return
	}

	binding, err := captainTarget(proj)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if binding != nil && binding.ExternallyWoken() {
		sse, err := NewSSEWriter(w)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		sse.WriteEvent(map[string]any{"type": "done", "content": "", "skipped": true, "reason": "externally-woken"})
		return
	}

	if binding != nil {
		if err := checkCaptainExecution(*binding, false); err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
	}

	// Find the captain agent — auto-start if it's a stopped managed instance.
	disc := discover(r.Context())
	found, resolveErr := resolveCaptainAgent(proj, disc, s.instanceStore)
	if resolveErr != nil && !errors.Is(resolveErr, project.ErrTargetMissing) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": resolveErr.Error()})
		return
	}
	if found == nil || !found.Alive {
		// Try to auto-start if it's a provisioned instance. instanceStore
		// is guaranteed non-nil post-NewServer — matches handleGetHierarchy /
		// handleGetCommander / handleSetCommander, which also skip the guard.
		instStore := s.instanceStore
		{
			captainID := proj.OrchestratorID
			if binding != nil {
				captainID = ""
				if binding.Origin == "managed" {
					captainID = binding.RuntimeInstanceID
				}
			}
			if inst, getErr := instStore.Get(captainID); getErr == nil {
				unlock, lockErr := s.lockCodexLifecycle(inst.Framework, inst.ID)
				if lockErr != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": lockErr.Error()})
					return
				}
				defer unlock()
				slog.Info("auto-starting captain for briefing", "instance", inst.Name)
				// Codex's adapter owns turn admission; the manager is a no-op.
				// External framework starts still need vault environment variables.
				var startErr error
				if binding != nil {
					if err := checkCaptainExecution(*binding, true); err != nil {
						writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
						return
					}
					if err := checkCaptainInstance(*binding, inst); err != nil {
						writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
						return
					}
					launchAgent := adapter.DiscoveredAgent{
						Name: inst.Name, Framework: inst.Framework, InstanceID: inst.ID,
						ConfigPath: inst.ConfigPath, Host: "127.0.0.1", Port: inst.Port, Token: inst.AuthToken,
					}
					if found != nil {
						if filepath.Clean(config.ExpandHome(found.Agent.ConfigPath)) != filepath.Clean(config.ExpandHome(inst.ConfigPath)) {
							writeJSON(w, http.StatusConflict, map[string]string{"error": "managed instance no longer matches the discovered config"})
							return
						}
						launchAgent = found.Agent
					}
					var environment func() []string
					if s.vault != nil {
						environment = s.vault.EnvSlice
					}
					startErr = launchCaptainTarget(r.Context(), *binding, inst, newAgent(launchAgent), environment, execute)
				} else if lifecycleViaAdapter(inst.Framework) {
					startErr = newAgent(adapter.DiscoveredAgent{
						Name: inst.Name, Framework: inst.Framework, InstanceID: inst.ID,
						ConfigPath: inst.ConfigPath,
					}).Start(r.Context())
				} else {
					if err := s.checkGenericLifecycle(adapter.DiscoveredAgent{InstanceID: inst.ID, ConfigPath: inst.ConfigPath}, manager.ActionStart); err != nil {
						writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
						return
					}
					var env []string
					if s.vault != nil {
						env = s.vault.EnvSlice()
					}
					startErr = execute(r.Context(), inst.Framework, inst.ConfigPath, manager.ActionStart, env)
				}
				if errors.Is(startErr, project.ErrTargetBlocked) {
					writeJSON(w, http.StatusConflict, map[string]string{"error": startErr.Error()})
					return
				}
				if startErr != nil {
					slog.Warn("failed to auto-start captain", "instance", inst.Name, "error", startErr)
					writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "captain is stopped and failed to start: " + startErr.Error()})
					return
				}
				status := instance.StatusStarting
				if lifecycleViaAdapter(inst.Framework) {
					// Start validates Codex readiness synchronously. A binary
					// discovery probe cannot confirm a lifecycle transition.
					status = instance.StatusRunning
				}
				if err := instStore.UpdateStatus(inst.ID, status); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist instance lifecycle"})
					return
				}
				// Release before discovery polling and the briefing stream.
				unlock()
				// Wait for agent to become reachable (poll discovery)
				for attempt := 0; attempt < 10; attempt++ {
					select {
					case <-time.After(time.Second):
					case <-r.Context().Done():
						writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "request cancelled while waiting for captain to start"})
						return
					}
					disc = discover(r.Context())
					found, resolveErr = resolveCaptainAgent(proj, disc, s.instanceStore)
					if resolveErr != nil && !errors.Is(resolveErr, project.ErrTargetMissing) {
						writeJSON(w, http.StatusConflict, map[string]string{"error": resolveErr.Error()})
						return
					}
					if found != nil && found.Alive {
						if status != instance.StatusRunning {
							if err := instStore.UpdateStatus(inst.ID, instance.StatusRunning); err != nil {
								writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist instance lifecycle"})
								return
							}
						}
						break
					}
					found = nil
				}
			}
		}
		if found == nil || !found.Alive {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "captain agent not found or not running"})
			return
		}
	}

	agent := newAgent(found.Agent)
	briefing := composeCaptainBriefing(proj)

	sse, err := NewSSEWriter(w)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	// resetExisting=true: always re-brief the captain (project context may have changed)
	agentName := proj.OrchestratorID
	if err := streamCaptainBriefing(r.Context(), binding, agent, agentName, briefing, sse); err != nil {
		sse.WriteError(err.Error())
	}
}

func composeCaptainBriefing(proj *project.Project) string {
	text, err := renderBriefing("captain-general.md", BriefingContext{
		ProjectName: proj.Name,
		ProjectID:   proj.ID,
		Goal:        proj.Goal,
		Description: proj.Description,
		AgentName:   proj.OrchestratorID,
	})
	if err != nil {
		slog.Warn("failed to render captain briefing template", "error", err)
		return fmt.Sprintf("You are the Captain of the %q project.", proj.Name)
	}
	return text
}

