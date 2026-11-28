package server

import (
	"errors"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
)

func TestSessionIdentityNormalizesRouteForms(t *testing.T) {
	s := &Server{}
	disc := discovery.Result{Agents: []discovery.AgentResult{{Agent: adapter.DiscoveredAgent{Name: "native", InstanceID: "stable"}}}}
	for _, ref := range []string{"native", "stable"} {
		d, err := s.sessionAgent(disc, ref)
		if err != nil || discovery.AgentID(*d) != "stable" {
			t.Fatalf("route %s: %v", ref, err)
		}
	}
	disc.Agents = append(disc.Agents, discovery.AgentResult{Agent: adapter.DiscoveredAgent{Name: "native", InstanceID: "other"}})
	if _, err := s.sessionAgent(disc, "native"); !errors.Is(err, discovery.ErrAgentAmbiguous) {
		t.Fatal("duplicate legacy name resolved")
	}
	if d, err := s.sessionAgent(disc, "stable"); err != nil || d.InstanceID != "stable" {
		t.Fatal("duplicate native names prevented explicit identity lookup")
	}
}
