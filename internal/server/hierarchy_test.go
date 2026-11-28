package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func externalCaptainFixture(t *testing.T) (*Server, *project.Project, project.TargetBinding) {
	t.Helper()
	s, p := projectWriteFixture(t)
	b := serverTargetFixture()
	b.ProjectID, b.Runtime, b.Origin = p.ID, "external", "track-only"
	b.AuthorAliases = []string{"outside-captain"}
	if _, err := s.projectStore.SetTargetBindings(p.ID, p.Revision, []project.TargetBinding{b}, nil); err != nil {
		t.Fatal(err)
	}
	p, err := s.projectStore.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	return s, p, p.TargetBindings[0]
}

func TestHierarchyResolvesExternalCaptainBinding(t *testing.T) {
	s, p, b := externalCaptainFixture(t)
	for _, ref := range []string{b.AgentID, "OUTSIDE-CAPTAIN"} {
		p.OrchestratorID = ref
		if err := s.projectStore.Save(*p); err != nil {
			t.Fatal(err)
		}
		p, _ = s.projectStore.Get(p.ID)
		w := httptest.NewRecorder()
		s.handleGetHierarchy(w, httptest.NewRequest("GET", "/api/hierarchy", nil))
		var tree HierarchyTree
		if err := json.Unmarshal(w.Body.Bytes(), &tree); err != nil {
			t.Fatal(err)
		}
		if w.Code != http.StatusOK || len(tree.Projects) != 1 || tree.Projects[0].Captain == nil {
			t.Fatalf("hierarchy missing captain: %d %s", w.Code, w.Body.String())
		}
		captain := tree.Projects[0].Captain
		if captain.ID != b.AgentID || captain.Name != b.RuntimeAlias || captain.DisplayName != b.DisplayName ||
			captain.Framework != "external" || captain.ProjectID != p.ID ||
			captain.HierarchyRole != instance.RoleCaptain || captain.Status != instance.StatusRunning {
			t.Fatalf("wrong captain projection: %+v", captain)
		}
		instances, err := s.instanceStore.List()
		if err != nil || len(instances) != 0 {
			t.Fatalf("external captain created an instance: %+v %v", instances, err)
		}
	}
}

func TestExternalCaptainBriefingSkipsDiscoveryAndStartup(t *testing.T) {
	s, p, b := externalCaptainFixture(t)
	p.OrchestratorID = b.AuthorAliases[0]
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	disc := discovery.Result{Agents: []discovery.AgentResult{
		{Agent: adapter.DiscoveredAgent{Name: p.OrchestratorID, Framework: "codex"}, Alive: true},
	}}
	if got := resolveProjectParticipants(p, disc, nil); len(got) != 0 {
		t.Fatalf("external captain selected an adapter participant: %+v", got)
	}
	// Nil config and instance store make accidental discovery/startup fail.
	s.instanceStore = nil
	r := httptest.NewRequest("POST", "/captain/brief", nil)
	r.SetPathValue("id", p.ID)
	w := httptest.NewRecorder()
	s.handleBriefCaptain(w, r)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") ||
		!strings.Contains(w.Body.String(), `"skipped":true`) ||
		!strings.Contains(w.Body.String(), `"reason":"externally-woken"`) ||
		!strings.Contains(w.Body.String(), `"type":"done"`) {
		t.Fatalf("briefing did not skip: %d %s", w.Code, w.Body.String())
	}
	// The background path must re-fetch a changed assignment after its delay.
	p.OrchestratorID = "stale-instance"
	s.ensureCaptainBriefing(p, true)
	messages, err := s.chatStore.Messages(p.ID, 0)
	if err != nil || len(messages) != 0 {
		t.Fatalf("background briefing attempted delivery: %+v %v", messages, err)
	}
}

func TestCaptainResolutionPreservesBindingsAndLegacyInstances(t *testing.T) {
	b := serverTargetFixture()
	b.MachineID, _ = os.Hostname()
	p := &project.Project{ID: b.ProjectID, OrchestratorID: b.AgentID, TargetBindings: []project.TargetBinding{b}}
	inst := instance.Instance{ID: b.RuntimeInstanceID, Name: b.RuntimeAlias, Framework: b.Runtime, ConfigPath: "/tmp/right/config.json", Status: instance.StatusStopped}
	instances := map[string]instance.Instance{inst.ID: inst}
	if got := resolveCaptainInstance(p, instances); got == nil || got.ID != inst.ID || got.Status != inst.Status {
		t.Fatalf("managed binding not resolved: %+v", got)
	}
	disc := discovery.Result{Agents: []discovery.AgentResult{
		{Agent: adapter.DiscoveredAgent{Name: b.AgentID, Framework: "codex", InstanceID: "wrong", ConfigPath: "/tmp/wrong/config.json"}, Alive: true},
		{Agent: adapter.DiscoveredAgent{Name: b.RuntimeAlias, Framework: "codex", InstanceID: b.RuntimeInstanceID, ConfigPath: "/tmp/right/config.json"}, Alive: true},
	}}
	if got, err := resolveCaptainAgent(p, disc, nil); err != nil || got.Agent.InstanceID != b.RuntimeInstanceID {
		t.Fatalf("captain binding used name fallback: %+v %v", got, err)
	}
	duplicate := b
	duplicate.AgentID = "other"
	duplicate.AuthorAliases = []string{b.AgentID}
	p.TargetBindings = append(p.TargetBindings, duplicate)
	if got := resolveCaptainInstance(p, instances); got != nil {
		t.Fatalf("ambiguous binding resolved: %+v", got)
	}
	if _, err := resolveCaptainAgent(p, disc, nil); err != project.ErrTargetAmbiguous {
		t.Fatalf("ambiguous binding used legacy fallback: %v", err)
	}
	p.TargetBindings, p.OrchestratorID = nil, inst.ID
	if got := resolveCaptainInstance(p, instances); got == nil || got.ID != inst.ID {
		t.Fatalf("legacy instance lost: %+v", got)
	}
	for _, ref := range []string{inst.ID, inst.Name} {
		p.OrchestratorID = ref
		if got, err := resolveCaptainAgent(p, disc, nil); err != nil || got.Agent.InstanceID != inst.ID {
			t.Fatalf("legacy reference %q lost: %+v %v", ref, got, err)
		}
	}
}

func TestCaptainResolutionRejectsDuplicateNativeNames(t *testing.T) {
	s, p := projectWriteFixture(t)
	inst := instance.Instance{ID: "legacy-managed", Name: "zeroclaw", Framework: "embedded"}
	if err := s.instanceStore.Save(inst); err != nil {
		t.Fatal(err)
	}
	disc := discovery.Result{Agents: []discovery.AgentResult{
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", InstanceID: "discovered-one"}, Alive: true},
		{Agent: adapter.DiscoveredAgent{Name: "zeroclaw", InstanceID: "discovered-two"}, Alive: true},
	}}
	for _, ref := range []string{inst.Name, inst.ID} {
		p.OrchestratorID = ref
		if _, err := resolveCaptainAgent(p, disc, s.instanceStore); !errors.Is(err, discovery.ErrAgentAmbiguous) {
			t.Fatalf("duplicate captain name routed via %q: %v", ref, err)
		}
	}
	for _, id := range []string{"discovered-one", "discovered-two"} {
		p.OrchestratorID = id
		got, err := resolveCaptainAgent(p, disc, nil)
		if err != nil || got.Agent.InstanceID != id {
			t.Fatalf("stable captain ID %q lost: %+v, %v", id, got, err)
		}
	}
	p.OrchestratorID = "missing"
	if _, err := resolveCaptainAgent(p, disc, nil); !errors.Is(err, project.ErrTargetMissing) {
		t.Fatalf("missing captain did not retain auto-start eligibility: %v", err)
	}
	p.OrchestratorID = inst.ID
	disc.Agents = disc.Agents[:1]
	if _, err := resolveCaptainAgent(p, disc, s.instanceStore); !errors.Is(err, project.ErrTargetMissing) {
		t.Fatalf("missing managed ID routed to a different stable ID: %v", err)
	}
	disc.Agents[0].Agent.InstanceID = ""
	if got, err := resolveCaptainAgent(p, disc, s.instanceStore); err != nil || got.Agent.Name != inst.Name {
		t.Fatalf("unambiguous legacy record lost: %+v, %v", got, err)
	}
}
