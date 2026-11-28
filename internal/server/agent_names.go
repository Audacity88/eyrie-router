package server

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/project"
)

// Handles are visible chat names only. Stored IDs, runtime names and approved
// registry/guest aliases remain separate and are never renamed here.
// Must match parseMentions: sentence punctuation cannot end a handle.
const mentionTrailingPunctuation = ".,!?;:"

func mentionSlug(name string) string {
	return strings.TrimRight(strings.ToLower(strings.Join(strings.Fields(name), "-")), mentionTrailingPunctuation)
}

func agentHandle(a adapter.DiscoveredAgent) string {
	if handle := mentionSlug(a.DisplayName); handle != "" {
		return handle
	}
	return mentionSlug(a.Name)
}

func (p projectParticipant) handle() string {
	a := p.agent
	if a.Name == "" {
		a.Name = p.name
	}
	return agentHandle(a)
}

func (p projectParticipant) matches(mention string) bool {
	if mention == "" {
		return false
	}
	if strings.EqualFold(mention, p.handle()) || strings.EqualFold(mention, p.name) || strings.EqualFold(mention, p.agent.Name) || strings.EqualFold(mention, p.role) {
		return true
	}
	for _, alias := range agentOwnNames(p.agent) {
		if strings.EqualFold(mention, alias) {
			return true
		}
	}
	return false
}

// A role, native name or normalized visible handle must identify one member.
// Count all matches before excluding the last speaker, so a collision never
// turns into a seemingly unique forwarding target.
func mentionedParticipant(participants []projectParticipant, mention string) (int, error) {
	index := -1
	for i, p := range participants {
		if p.matches(mention) {
			if index >= 0 {
				return -1, fmt.Errorf("ambiguous @%s: multiple participants match; use an instance ID", mention)
			}
			index = i
		}
	}
	return index, nil
}

// Internal listener/expect keys are server-resolved runtime identities.
// An absent owner must never be replaced by a native or visible alias.
func chatReferenceParticipant(participants []projectParticipant, ref string) (int, error) {
	index := -1
	for i, p := range participants {
		if p.name == ref {
			if index >= 0 {
				return -1, fmt.Errorf("ambiguous chat identity")
			}
			index = i
		}
	}
	return index, nil
}

func agentHandles(disc discovery.Result) map[string]string {
	handles := make(map[string]string)
	for _, ar := range disc.Agents {
		if _, err := disc.Find(ar.Agent.Name); err == nil {
			handles[ar.Agent.Name] = agentHandle(ar.Agent)
		}
		if _, err := disc.Find(discovery.AgentID(ar.Agent)); err == nil {
			handles[discovery.AgentID(ar.Agent)] = agentHandle(ar.Agent)
		}
	}
	return handles
}

func handleOr(handles map[string]string, name string) string {
	if h := handles[name]; h != "" {
		return h
	}
	return name
}

// IDs are resolved through the roster, never inferred from a display name.
func defaultRespondent(proj *project.Project, participants []projectParticipant, disc discovery.Result, store *instance.Store) *projectParticipant {
	// Older project files can retain a removed member. Fall back to the
	// captain without resolving that stale reference as a name or alias.
	if proj.DefaultRespondentID != "" && proj.HasMember(proj.DefaultRespondentID) {
		// Roster references can be approved author aliases. Resolve through
		// the same binding map as captain discovery before comparing IDs.
		binding, err := participantRosterTarget(proj, proj.DefaultRespondentID)
		if err != nil && !errors.Is(err, project.ErrTargetMissing) {
			return nil
		}
		var runtime *discovery.AgentResult
		if binding == nil {
			runtime, err = disc.Find(proj.DefaultRespondentID)
			if errors.Is(err, discovery.ErrAgentNotFound) && store != nil {
				if inst, lookupErr := store.Get(proj.DefaultRespondentID); lookupErr == nil {
					runtime, err = disc.Find(inst.Name)
					if runtime != nil && runtime.Agent.InstanceID != "" && runtime.Agent.InstanceID != inst.ID {
						return nil
					}
				}
			}
			if err != nil || runtime == nil {
				return nil
			}
		}
		for i := range participants {
			if binding != nil {
				if participants[i].binding != nil && participants[i].binding.AgentID == binding.AgentID {
					return &participants[i]
				}
				continue
			}
			// Legacy worker roster entries may use the runtime ID/name. They
			// retain the binding discovered for that worker, never a captain's
			// native-name fallback or a shadow of an approved target reference.
			if discovery.AgentID(participants[i].agent) == discovery.AgentID(runtime.Agent) && (participants[i].binding == nil || participants[i].role == "talon") {
				return &participants[i]
			}
		}
		return nil
	}
	for i := range participants {
		if participants[i].role == "captain" {
			return &participants[i]
		}
	}
	return nil
}

func (p projectParticipant) Handle() string { return p.handle() }
