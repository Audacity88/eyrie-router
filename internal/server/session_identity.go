package server

import (
	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
)

// sessionAgent normalizes both URL forms before filtering or hiding sessions.
// Legacy records move only when the native name resolves to this exact agent.
func (s *Server) sessionAgent(disc discovery.Result, ref string) (*adapter.DiscoveredAgent, error) {
	ar, err := disc.Find(ref)
	if err != nil {
		return nil, err
	}
	d := &ar.Agent
	if s.hidden != nil {
		if legacy, err := disc.Find(d.Name); err == nil && discovery.AgentID(legacy.Agent) == discovery.AgentID(*d) {
			if err := s.hidden.MigrateAgent(d.Name, discovery.AgentID(*d)); err != nil {
				return nil, err
			}
		}
	}
	return d, nil
}
