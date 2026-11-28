package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/discovery"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/manager"
	"github.com/Audacity88/eyrie-router/internal/project"
	"github.com/google/uuid"
)

// captainTarget preserves legacy instance/name references when no binding exists.
// Invalid or ambiguous bindings must never fall back to an unrelated instance.
func captainTarget(proj *project.Project) (*project.TargetBinding, error) {
	b, err := participantRosterTarget(proj, proj.OrchestratorID)
	if errors.Is(err, project.ErrTargetMissing) {
		return nil, nil
	}
	return b, err
}

// Runtime IDs in older rosters still reserve their binding even when a
// different runtime publishes that ID as its native name.
func participantRosterTarget(proj *project.Project, ref string) (*project.TargetBinding, error) {
	b, err := proj.ResolveTarget(ref)
	if err != nil && !errors.Is(err, project.ErrTargetMissing) {
		return b, err
	}
	for _, target := range proj.TargetBindings {
		if ref == "" || target.RuntimeInstanceID != ref {
			continue
		}
		resolved, err := proj.ResolveTarget(target.AgentID)
		if err != nil {
			return nil, err
		}
		if b != nil && b.AgentID != resolved.AgentID {
			return nil, project.ErrTargetAmbiguous
		}
		b = resolved
	}
	if b == nil {
		return nil, project.ErrTargetMissing
	}
	return b, nil
}

func resolveCaptainAgent(proj *project.Project, disc discovery.Result, instStore *instance.Store) (*discovery.AgentResult, error) {
	b, err := captainTarget(proj)
	if err != nil {
		return nil, err
	}
	if b != nil {
		if b.ExternallyWoken() {
			return nil, nil
		}
		if err := checkCaptainExecution(*b, false); err != nil {
			return nil, err
		}
		return resolveBoundRuntime(*b, disc)
	}
	return resolveLegacyProjectAgent(proj.OrchestratorID, disc, instStore)
}

// Exact instance IDs stay pinned, including stopped records. Legacy names
// prefer a live runtime, but multiple live matches must fail closed.
func findProjectRuntime(disc discovery.Result, ref string) (*discovery.AgentResult, error) {
	exact := discovery.Result{}
	live := discovery.Result{}
	for _, ar := range disc.Agents {
		if ref != "" && ar.Agent.InstanceID == ref {
			exact.Agents = append(exact.Agents, ar)
		}
		if ar.Agent.Name == ref && ar.Alive {
			live.Agents = append(live.Agents, ar)
		}
	}
	if len(exact.Agents) > 0 {
		return disc.Find(ref)
	}
	if len(live.Agents) > 0 {
		return live.Find(ref)
	}
	return disc.Find(ref)
}

// Bindings are resolved before this legacy path. Exact IDs take precedence over
// names. A missing stored ID may diagnose ambiguous names, but cannot select a
// different stable ID. Only old non-UUID records without runtime IDs can fall
// back to their stored name.
func resolveLegacyProjectAgent(ref string, disc discovery.Result, instStore *instance.Store) (*discovery.AgentResult, error) {
	if ref == "" {
		return nil, project.ErrTargetMissing
	}
	var found *discovery.AgentResult
	for i := range disc.Agents {
		if disc.Agents[i].Agent.InstanceID == ref {
			if found != nil {
				return nil, errors.Join(project.ErrTargetAmbiguous, discovery.ErrAgentAmbiguous)
			}
			found = &disc.Agents[i]
		}
	}
	if found != nil {
		return found, nil
	}
	_, uuidErr := uuid.Parse(ref)
	if instStore != nil {
		if inst, err := instStore.Get(ref); err == nil {
			found, err := findProjectRuntime(disc, inst.Name)
			if errors.Is(err, discovery.ErrAgentAmbiguous) {
				return nil, errors.Join(project.ErrTargetAmbiguous, err)
			}
			if err == nil && uuidErr != nil && found.Agent.InstanceID == "" {
				return found, nil
			}
			return nil, project.ErrTargetMissing
		}
	}
	if uuidErr == nil {
		return nil, project.ErrTargetMissing
	}
	found, err := findProjectRuntime(disc, ref)
	if errors.Is(err, discovery.ErrAgentNotFound) {
		return nil, project.ErrTargetMissing
	}
	if errors.Is(err, discovery.ErrAgentAmbiguous) {
		return nil, errors.Join(project.ErrTargetAmbiguous, err)
	}
	return found, err
}

func checkCaptainExecution(b project.TargetBinding, launch bool) error {
	machineID, err := os.Hostname()
	if err != nil {
		return err
	}
	return b.CheckExecution(machineID, launch)
}

func checkCaptainDispatch(ctx context.Context, b project.TargetBinding, agent adapter.Agent) error {
	if err := checkCaptainExecution(b, false); err != nil {
		return err
	}
	return checkTargetAdapter(ctx, b, agent)
}

// Check metadata before constructing an adapter or starting any process.
func checkCaptainInstance(b project.TargetBinding, inst *instance.Instance) error {
	if inst == nil || b.Origin != "managed" || inst.ID != b.RuntimeInstanceID ||
		inst.Name != b.RuntimeAlias || inst.Framework != b.Runtime || inst.ConfigPath == "" ||
		(b.ConfigPath != "" && filepath.Clean(config.ExpandHome(inst.ConfigPath)) != filepath.Clean(b.ConfigPath)) {
		return fmt.Errorf("%w: managed instance no longer matches the binding", project.ErrTargetBlocked)
	}
	return nil
}

func launchCaptainTarget(ctx context.Context, b project.TargetBinding, inst *instance.Instance, agent adapter.Agent,
	environment func() []string, execute func(context.Context, string, string, manager.LifecycleAction, []string) error) error {
	if err := checkCaptainExecution(b, true); err != nil {
		return err
	}
	if err := checkCaptainInstance(b, inst); err != nil {
		return err
	}
	return launchTarget(ctx, b, inst.ConfigPath, agent, environment, execute)
}

// Match identity separately from metadata so drift still reaches preflight.
func participantRuntimeMatches(b project.TargetBinding, a adapter.DiscoveredAgent) bool {
	if a.InstanceID != "" && a.InstanceID == b.RuntimeInstanceID {
		return true
	}
	if b.Origin == "managed" {
		return false
	}
	if discovery.ManagedInstance(a) || b.ConfigPath == "" ||
		discovery.CanonicalConfigPath(a.ConfigPath) != discovery.CanonicalConfigPath(b.ConfigPath) {
		return false
	}
	return !strings.HasPrefix(b.RuntimeInstanceID, "discovered-") || a.InstanceID == b.RuntimeInstanceID
}

// participantTarget also guards roster and mid-chat lookup paths that could
// otherwise rediscover a bound participant as an unbound agent.
func participantTarget(proj *project.Project, p projectParticipant) (*project.TargetBinding, error) {
	if p.binding != nil {
		return p.binding, nil
	}
	b, err := captainTarget(proj)
	if err != nil {
		return nil, err
	}
	if b != nil && participantRuntimeMatches(*b, p.agent) {
		return b, nil
	}
	var found *project.TargetBinding
	for _, target := range proj.TargetBindings {
		if target.Role != "worker" || !participantRuntimeMatches(target, p.agent) {
			continue
		}
		if found != nil {
			return nil, project.ErrTargetAmbiguous
		}
		found, err = proj.ResolveTarget(target.AgentID)
		if err != nil {
			return nil, err
		}
	}
	return found, nil
}

func participantSessionIdentity(proj *project.Project, p projectParticipant) *adapter.ChatSessionIdentity {
	b, err := participantTarget(proj, p)
	if err != nil {
		return nil
	}
	session := &adapter.ChatSessionIdentity{
		Runtime: p.agent.Framework, RuntimeInstanceID: p.agent.InstanceID,
		RuntimeAlias: p.agent.Name, ConfigPath: p.agent.ConfigPath,
		Host: p.agent.Host, Port: p.agent.Port, NativeSessionID: proj.ID,
	}
	if b != nil {
		session.Runtime, session.RuntimeInstanceID, session.RuntimeAlias = b.Runtime, b.RuntimeInstanceID, b.RuntimeAlias
		session.MachineID, session.AgentID = b.MachineID, b.AgentID
		session.NativeSessionID, session.NativeThreadID = b.NativeSessionID, b.NativeThreadID
	}
	return session
}

func sendParticipantWithContext(ctx context.Context, proj *project.Project, p projectParticipant, agent adapter.Agent, m adapter.ContextMessage) (<-chan adapter.ChatEvent, error) {
	b, err := participantTarget(proj, p)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return sendWithContext(ctx, agent, m, proj.ID)
	}
	if err := checkCaptainExecution(*b, false); err != nil {
		return nil, err
	}
	if _, err := resolveBoundRuntime(*b, discovery.Result{Agents: []discovery.AgentResult{{Agent: p.agent}}}); err != nil {
		return nil, err
	}
	if err := checkTargetAdapter(ctx, *b, agent); err != nil {
		return nil, err
	}
	ch, err := sendWithContext(targetDispatchContext(ctx, *b), agent, m, b.NativeSessionID)
	return ch, targetDispatchError(err)
}

func streamCaptainBriefing(ctx context.Context, binding *project.TargetBinding, agent adapter.Agent, name, briefing string, sse *SSEWriter) error {
	if binding == nil {
		return streamBriefing(ctx, agent, name, "eyrie-captain-briefing", briefing, sse, true)
	}
	if err := checkCaptainDispatch(ctx, *binding, agent); err != nil {
		return err
	}
	ch, err := agent.StreamMessage(targetDispatchContext(ctx, *binding), briefing, binding.NativeSessionID)
	if err != nil {
		return targetDispatchError(err)
	}
	sse.WriteEvent(map[string]string{"type": "session", "session_key": binding.NativeSessionID})
	for ev := range ch {
		sse.WriteEvent(ev)
	}
	return sse.WriteDone()
}

func sendCaptainBriefing(ctx context.Context, binding *project.TargetBinding, agent adapter.Agent, briefing string) error {
	session := "eyrie-captain-briefing"
	if binding != nil {
		if err := checkCaptainDispatch(ctx, *binding, agent); err != nil {
			return err
		}
		session = binding.NativeSessionID
		ctx = targetDispatchContext(ctx, *binding)
	}
	_, err := agent.SendMessage(ctx, briefing, session)
	return targetDispatchError(err)
}

func resolveCaptainInstance(proj *project.Project, instances map[string]instance.Instance) *instance.Instance {
	b, err := captainTarget(proj)
	if err != nil {
		return nil
	}
	id := proj.OrchestratorID
	if b != nil {
		if b.ExternallyWoken() {
			// A display projection only, never persisted or sent to the manager.
			return &instance.Instance{
				ID: b.AgentID, Name: b.RuntimeAlias, DisplayName: b.DisplayName,
				Framework: b.Runtime, ProjectID: proj.ID, HierarchyRole: instance.RoleCaptain,
				Status: instance.StatusRunning,
			}
		}
		id = b.RuntimeInstanceID
	}
	if inst, ok := instances[id]; ok {
		if b != nil && b.Origin == "managed" {
			if err := checkCaptainInstance(*b, &inst); err != nil {
				return nil
			}
		}
		return &inst
	}
	return nil
}
