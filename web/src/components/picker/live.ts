import type { LiveAgent } from "./pickerApi";

export function liveAgentText(a: LiveAgent): string {
  const reason = a.reason ? ` · ${a.reason.replace(/_/g, " ")}` : "";
  const project = a.project_id ? `project ${a.project_id}` : "no project binding";
  return `${a.display_name || a.agent_id} · ${a.model_name || "Model unavailable"} in ${a.harness_name || a.runtime} · ${a.state}${reason} · ${project}`;
}
