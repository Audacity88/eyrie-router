import type { LiveAgent } from "./pickerApi";
import { liveAgentText } from "./live";

export function LiveAgents({ agents }: { agents: LiveAgent[] }) {
  if (!agents.length) return null;
  return (
    <details className="combo">
      <summary>Existing agents, status at request time</summary>
      <ul>
        {agents.map((a, i) => (
          <li key={`${a.project_id}|${a.agent_id}|${i}`}>
            {liveAgentText(a)}
          </li>
        ))}
      </ul>
      <p>Status only. No agent is started or sent work.</p>
    </details>
  );
}
