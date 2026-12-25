package server

import (
	"context"
	"net"
	"net/http"
	"sort"

	"github.com/Audacity88/eyrie-router/internal/picker"
	"github.com/Audacity88/eyrie-router/internal/project"
)

type pickerLiveAnswer struct {
	*picker.FeedbackRecommendationResponse
	LiveAgents []picker.LiveAgent             `json:"live_agents,omitempty"`
	Offerings  map[string]picker.LiveOffering `json:"offerings,omitempty"`
}

func (s *Server) allowPickerLivePeer(w http.ResponseWriter, r *http.Request) bool {
	if s.projectStore == nil {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	if err != nil || ip == nil || !ip.IsLoopback() {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "loopback peer required"})
		return false
	}
	return true
}

// pickerLiveSource attaches observations without changing the shared engine.
func (s *Server) pickerLiveSource() picker.LiveSource {
	if s.projectStore == nil {
		return nil
	}
	return func(ctx context.Context, cat *picker.LiveCatalog) error {
		views, bindings, err := s.agentStatusSnapshot(ctx)
		if err != nil {
			return err
		}
		projectPickerAgents(cat, bindings, views)
		return nil
	}
}

func projectPickerAgents(cat *picker.LiveCatalog, bindings []project.TargetBinding, views []agentStatusView) {
	cat.LiveAgents = nil
	counts := map[string]int{}
	for _, b := range bindings {
		counts[b.ProjectID+"\x00"+b.AgentID]++
	}
	for i := range cat.Offerings {
		cat.Offerings[i].LiveAgents = nil
	}
	for _, b := range bindings {
		a := picker.LiveAgent{AgentID: b.AgentID, ProjectID: b.ProjectID,
			RuntimeInstanceID: b.RuntimeInstanceID, DisplayName: b.DisplayName, Runtime: b.Runtime,
			OfferingID: b.OfferingID, Model: b.ConfigModel, ModelName: b.ConfigModel,
			Harness: b.Runtime, HarnessName: b.Runtime, State: "unmapped", Reason: "offering_unmapped"}
		idx := -1
		for i, o := range cat.Offerings {
			if o.ID == b.OfferingID {
				if idx != -1 {
					idx = -2
					break
				}
				idx = i
			}
		}
		if b.Validate(b.ProjectID) != nil || counts[b.ProjectID+"\x00"+b.AgentID] != 1 {
			a.Reason = "target_binding_invalid_or_ambiguous"
		} else if idx >= 0 && b.ModelMapping.State == "mapped" {
			o := &cat.Offerings[idx]
			runtime := ""
			switch picker.EyrieAdapters[o.Harness.ID] {
			case "codex":
				runtime = "codex"
			case "zeroclaw-acp":
				runtime = "zeroclaw"
			}
			_, mapping := project.MapConfigModel(b.Runtime, b.ConfigModel, b.OfferingID,
				[]project.CatalogOffering{{ID: o.ID, Runtime: runtime, Model: o.Model.ID, ConfigAliases: o.Model.Aliases}})
			switch {
			case runtime == "" || runtime != b.Runtime:
				a.State, a.Reason = "unreachable", "runtime_unsupported"
			case mapping.State != "mapped" || mapping.Model != b.ModelMapping.Model:
				a.Reason = "catalog_model_mismatch"
			default:
				a.Model, a.ModelName, a.Harness, a.HarnessName = o.Model.ID, o.Model.Name, o.Harness.ID, o.Harness.Name
				a.State, a.Reason = "unreachable", "runtime_not_observed"
				matches := 0
				for _, v := range views {
					if v.Runtime != b.Runtime || v.Name != b.RuntimeAlias || (b.Origin == "managed" && v.RuntimeInstanceID != b.RuntimeInstanceID) {
						continue
					}
					for _, c := range v.Capabilities {
						if c.AgentID != b.AgentID || c.ProjectID != b.ProjectID || c.OfferingID != b.OfferingID {
							continue
						}
						matches++
						a.State, a.Reason = c.State, c.Reason
						if a.State == "ready" && (!v.Alive || v.Busy || v.State != "idle") {
							a.State, a.Reason = "unreachable", "runtime_not_idle"
						}
						if a.State != "ready" && a.State != "busy" && a.State != "unreachable" && a.State != "unmapped" {
							a.State, a.Reason = "unreachable", "execution_state_unknown"
						}
					}
				}
				if matches > 1 {
					a.State, a.Reason = "unmapped", "runtime_ambiguous"
				}
				if b.Origin == "track-only" {
					a.State, a.Reason = "unreachable", "runtime_track_only"
				}
				o.LiveAgents = append(o.LiveAgents, a)
			}
		}
		cat.LiveAgents = append(cat.LiveAgents, a)
	}
	// Unregistered discoveries remain explicit. A visible name is never
	// promoted to a project agent ID, model mapping or dispatch target.
	for _, v := range views {
		bound := false
		for _, c := range v.Capabilities {
			for _, b := range bindings {
				if c.AgentID == b.AgentID && c.ProjectID == b.ProjectID {
					bound = true
				}
			}
		}
		if bound {
			continue
		}
		name := v.DisplayName
		if name == "" {
			name = v.Name
		}
		cat.LiveAgents = append(cat.LiveAgents, picker.LiveAgent{DisplayName: name,
			Runtime: v.Runtime, RuntimeInstanceID: v.RuntimeInstanceID,
			Harness: v.Runtime, HarnessName: v.Runtime, State: "unmapped",
			Reason: "target_binding_missing_or_ambiguous"})
	}
	// Choose an eligible idle agent for a combination before busy/offline ones.
	order := func(as []picker.LiveAgent) {
		rank := map[string]int{"ready": 0, "busy": 1, "unreachable": 2, "unmapped": 3}
		sort.SliceStable(as, func(i, j int) bool { return rank[as[i].State] < rank[as[j].State] })
	}
	order(cat.LiveAgents)
	for i := range cat.Offerings {
		order(cat.Offerings[i].LiveAgents)
	}
}
