import type { AgentInfo } from "./types";

export function agentRef(agent: Pick<AgentInfo, "name" | "instance_id">): string {
  return agent.instance_id || agent.name;
}

// Native names remain usable for old links only when they identify one agent.
// Display names and approved registry/guest aliases are separate identities.
export function findAgentByRef(agents: AgentInfo[], ref: string | undefined): AgentInfo | undefined {
  if (!ref) return undefined;
  const matches = agents.filter((agent) => agentRef(agent) === ref || agent.name === ref);
  return matches.length === 1 ? matches[0] : undefined;
}
