import type { AgentInfo, AgentInstance, Project } from "./types";

/** Legacy names prefer a live record. Instance IDs always select exactly that record. */
export function findAgentByName(agents: AgentInfo[], name: string): AgentInfo | undefined {
  const matches = agents.filter((a) => a.name === name);
  const live = matches.filter((a) => a.alive);
  const eligible = live.length ? live : matches;
  return eligible.length === 1 ? eligible[0] : undefined;
}

export function findProjectAgent(agents: AgentInfo[], ref: string): AgentInfo | undefined {
  if (agents.some((a) => a.instance_id === ref)) {
    const matches = agents.filter((a) => a.instance_id === ref || a.name === ref);
    return matches.length === 1 ? matches[0] : undefined;
  }
  return findAgentByName(agents, ref);
}

export function mentionHandle(display: string): string {
  return display.trim().split(/\s+/).join("-").toLowerCase().replace(/[.,!?;:]+$/, "");
}

export function agentSubtitle(framework: string, model?: string): string {
  return [framework, model].filter(Boolean).join(" · ");
}

// Stable sender IDs keep historical labels; legacy names prefer one live owner.
export function agentDisplayNames(agents: AgentInfo[], instances: AgentInstance[]): Map<string, string> {
  const names = new Map<string, string>();
  const identities = new Set([...agents.map((a) => a.instance_id), ...instances.map((i) => i.id)]);
  for (const a of agents) {
    if (a.instance_id) names.set(a.instance_id, a.display_name?.trim() || a.name);
  }
  for (const name of new Set(agents.map((a) => a.name))) {
    if (identities.has(name)) continue;
    const a = findAgentByName(agents, name);
    if (a?.display_name?.trim()) names.set(name, a.display_name.trim());
    else if (a && agents.filter((candidate) => candidate.name === name).length === 1) names.set(name, name);
  }
  for (const i of instances) {
    names.set(i.id, i.display_name?.trim() || i.name);
    const discovered = findAgentByName(agents, i.name);
    if (!identities.has(i.name) && instances.filter((candidate) => candidate.name === i.name).length === 1 &&
        (discovered?.instance_id === i.id || !agents.some((a) => a.name === i.name))) {
      names.set(i.name, i.display_name?.trim() || i.name);
    }
  }
  return names;
}

export interface CaptainCandidate {
  orchestratorId: string;
  label: string;
  name: string;
  framework: string;
  running: boolean;
  discovered: boolean;
  instance?: AgentInstance;
}

/** Discovered picks require the stable instance ID supplied by EY-ID1. */
export function captainCandidates(instances: AgentInstance[], agents: AgentInfo[]): CaptainCandidate[] {
  const out: CaptainCandidate[] = instances
    .filter((i) => i.hierarchy_role === "captain")
    .map((i) => ({
      orchestratorId: i.id, label: i.display_name || i.name, name: i.name,
      framework: i.framework, running: i.status === "running", discovered: false, instance: i,
    }));
  const seen = new Set(instances.map((i) => i.id));
  for (const a of agents) {
    if (!a.alive || !a.commander_capable || !a.instance_id || seen.has(a.instance_id)) continue;
    seen.add(a.instance_id);
    out.push({
      orchestratorId: a.instance_id, label: a.display_name || a.name, name: a.name,
      framework: a.framework, running: true, discovered: true,
    });
  }
  return out;
}

export function projectRoleInstances(project: Pick<Project, "orchestrator_id" | "role_agent_ids" | "target_bindings"> & { id?: string }, instances: AgentInstance[]): AgentInstance[] {
  const resolve = (ref: string) => {
    const bindings = (project.target_bindings ?? []).filter((b) => b.agent_id === ref || b.runtime_instance_id === ref || b.author_aliases?.some((a) => a.toLowerCase() === ref.toLowerCase()));
    if (bindings.length > 1) return undefined;
    const runtime = bindings[0]?.runtime_instance_id || ref;
    const matches = instances.filter((i) => i.id === runtime || (!bindings.length && i.name === runtime));
    return matches.length === 1 ? matches[0] : undefined;
  };
  const captain = resolve(project.orchestrator_id || "");
  const roles = new Set((project.role_agent_ids ?? []).map(resolve).filter((i) => i != null).map((i) => i.id));
  return instances.filter((i) => i.id !== captain?.id &&
    (roles.has(i.id) || (project.id != null && i.project_id === project.id && i.hierarchy_role === "talon")));
}

export interface ProjectMember {
  // Roster reference for the project setting, separate from the visible name.
  id: string;
  name: string;
  role: "captain" | "talon";
  display: string;
  handle: string;
  subtitle: string;
  route: string;
  running: boolean;
}

export function projectMembers(project: Pick<Project, "orchestrator_id" | "role_agent_ids" | "target_bindings">, instances: AgentInstance[], agents: AgentInfo[]): ProjectMember[] {
  const names = agentDisplayNames(agents, instances);
  const members: ProjectMember[] = [];
  const add = (ref: string, role: ProjectMember["role"]) => {
    const bindings = (project.target_bindings ?? []).filter((b) => b.agent_id === ref || b.runtime_instance_id === ref || b.author_aliases?.some((alias) => alias.toLowerCase() === ref.toLowerCase()));
    if (bindings.length > 1) return;
    const binding = bindings[0];
    const runtimeRef = binding?.runtime_instance_id || ref;
    const instanceMatches = instances.filter((i) => i.id === runtimeRef || (!binding && i.name === ref));
    if (instanceMatches.length > 1) return;
    const instance = instanceMatches[0];
    let agentMatches = agents.filter((a) => a.instance_id === runtimeRef || (!binding && (a.name === ref || (instance && (a.instance_id ? a.instance_id === instance.id : a.name === instance.name)))));
    // An exact ID stays pinned. Only legacy native references prefer live peers.
    if (!binding && !instance && !agents.some((a) => a.instance_id === runtimeRef)) {
      const live = agentMatches.filter((a) => a.alive);
      if (live.length) agentMatches = live;
    }
    if (agentMatches.length > 1) return;
    const agent = agentMatches[0];
    const name = instance?.name || agent?.name;
    if (binding && ((instance && (instance.name !== binding.runtime_alias || instance.framework !== binding.runtime)) || (agent && (agent.name !== binding.runtime_alias || agent.framework !== binding.runtime)))) return;
    const route = instance?.id || agent?.instance_id;
    if (!name || !route || members.some((m) => m.route === route)) return;
    const display = names.get(instance?.id || agent?.instance_id || name) || name;
    members.push({
      id: ref, name, role, display, handle: mentionHandle(display) || mentionHandle(name),
      subtitle: agentSubtitle(instance?.framework || agent?.framework || "", agent?.status?.model || instance?.model),
      route,
      running: agent?.alive ?? instance?.status === "running",
    });
  };
  if (project.orchestrator_id) add(project.orchestrator_id, "captain");
  for (const ref of project.role_agent_ids ?? []) add(ref, "talon");
  return members;
}
