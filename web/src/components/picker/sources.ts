// picker: the task source index as shown on the page. Pure helpers so
// web/test can check them.

export interface TaskSource {
  task_id: string;
  ref?: string;
  kind: "run_trace" | "evidence";
  agents?: string[];
  harness?: string;
  state: "ingested" | "pending" | "unsupported" | "denied";
  visibility: "team" | "private";
  note?: string;
  link?: string;
}

export interface TaskSources {
  task_id: string;
  request_id?: string;
  title?: string;
  sources: TaskSource[];
  rejected?: string[];
  fixture?: boolean;
}

export async function fetchTaskSources(taskId: string, audience: string): Promise<TaskSources | null> {
  const q = audience === "dan" ? "?audience=dan" : "";
  const r = await fetch(`/api/picker/sources/${encodeURIComponent(taskId)}${q}`);
  if (r.status === 404) return null;
  if (!r.ok) throw new Error(`sources ${r.status}`);
  return r.json();
}

const STATE_LABEL: Record<TaskSource["state"], string> = {
  ingested: "in Nessie",
  pending: "not in Nessie yet",
  unsupported: "Nessie doesn't ingest this harness",
  denied: "not shared with you",
};

const HARNESS_LABEL: Record<string, string> = {
  codex: "Codex",
  "claude-code": "Claude Code",
  cursor: "Cursor",
  "claude-ai": "claude.ai",
  chatgpt: "ChatGPT",
  gemini: "Gemini",
  perplexity: "Perplexity",
  "claude-cowork": "Claude Cowork",
  zeroclaw: "ZeroClaw",
};

export interface SourceRow {
  key: string;
  kind: "Run trace" | "Evidence";
  who: string;
  where: string;
  state: string;
  link: string | null; // only for ingested, permitted entries
}

/** Rows in display order: run traces, then evidence. A link is offered only
 *  when the server set one; the page never builds one from a ref. */
export function sourceRows(ts: TaskSources): SourceRow[] {
  return ts.sources.map((s, i) => ({
    key: s.ref || `row-${i}`,
    kind: s.kind === "run_trace" ? "Run trace" : "Evidence",
    who: s.agents && s.agents.length ? s.agents.join(", ") : s.kind === "evidence" ? "cited by the pick" : "",
    where: s.harness ? HARNESS_LABEL[s.harness] ?? s.harness : "",
    state: STATE_LABEL[s.state] ?? s.state,
    link: s.state === "ingested" && s.link ? s.link : null,
  }));
}

/** One-line summary, e.g. "2 agents in 2 harnesses · 1 piece of evidence · 3 not available". */
export function sourcesSummary(ts: TaskSources): string {
  const traces = ts.sources.filter((s) => s.kind === "run_trace");
  const agents = new Set(traces.flatMap((s) => s.agents ?? []));
  const harnesses = new Set(traces.map((s) => s.harness).filter(Boolean));
  const evidence = ts.sources.filter((s) => s.kind === "evidence").length;
  const off = ts.sources.filter((s) => s.state !== "ingested").length;
  const parts = [
    `${agents.size} agent${agents.size === 1 ? "" : "s"} in ${harnesses.size} harness${harnesses.size === 1 ? "" : "es"}`,
    `${evidence} piece${evidence === 1 ? "" : "s"} of evidence`,
  ];
  if (off) parts.push(`${off} not available`);
  return parts.join(" · ");
}

/** What the panel stores: the result of one load, tagged with the task and
 *  audience it was for. */
export interface SourcesLoad {
  key: string;
  data?: TaskSources | null; // null = no index for this task
  error?: string;
}

export function sourcesKey(taskId: string, audience: string): string {
  return `${audience === "dan" ? "dan" : "team"}|${taskId}`;
}

/** The view for the current task and audience. A stored load for another
 *  task or audience (an earlier one still on screen while the next fetch
 *  runs, or a late reply) is treated as loading, so stale rows or errors
 *  are never shown, including after a Dan-to-team switch. */
export function currentSources(
  stored: SourcesLoad | null,
  taskId: string,
  audience: string,
): { state: "loading" } | { state: "error"; error: string } | { state: "none" } | { state: "ok"; data: TaskSources } {
  if (!stored || stored.key !== sourcesKey(taskId, audience)) return { state: "loading" };
  if (stored.error !== undefined) return { state: "error", error: stored.error };
  if (!stored.data) return { state: "none" };
  return { state: "ok", data: stored.data };
}
