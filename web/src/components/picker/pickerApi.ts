import type { DispatchInfo } from "./dispatch";
// Types and calls for the model picker API (docs/picker/README.md section 3).

export type Priority = "balanced" | "quality" | "price" | "speed" | "privacy";
export type ScoreDim = Exclude<Priority, "balanced">;
export const PRIORITIES: { id: Priority; hint: string }[] = [
  { id: "balanced", hint: "Best all-round fit: quality first, cost and speed count" },
  { id: "quality", hint: "Best result, whatever it costs" },
  { id: "price", hint: "Cheapest that does the job well enough" },
  { id: "speed", hint: "Fastest answer" },
  { id: "privacy", hint: "Data stays on my machine where possible" },
];

export interface PickerRequest {
  task_id?: string;
  task: string;
  full_prompt: string | null;
  surfaces: string[];
  only_plans: string[] | null;
  have_plans?: string[];
  ranker?: string;
  models: string[] | null;
  priority: Priority;
  audience: "team" | "operator";
}

export interface Basis {
  kind: "team_note" | "relayed" | "own_data" | "team_usage" | "benchmark" | "judgement" | "workflow_lesson";
  text: string;
  refs: string[];
  date: string | null;
}

export interface Pick {
  offering: string;
  status: "ready" | "needs_plan" | "needs_setup" | "unavailable";
  why: string;
  basis: Basis[];
  watch_out: string | null;
  scores: Record<ScoreDim, number>;
  tied_with?: string[];
}

export interface CallStat {
  purpose: string;
  model: string;
  input_tokens: number;
  output_tokens: number;
  cost_usd: number | null;
  latency_ms: number;
}

export interface PickerResponse {
  live_agents?: LiveAgent[];
  answer_id?: string;
  read_as: { summary: string; types: string[] };
  rankings: Record<Priority, Pick[]>;
  conflicts: Conflict[];
  offerings?: Record<string, Offering>;
  ruled_out: { offering: string; reason: string }[];
  meta: {
    catalog_updated: string;
    observations_used: number;
    model: string;
    generated_at: string;
    classifier?: string;
    calls?: CallStat[];
    cost_usd: number | null;
    /** Some calls priced, some not: the priced part (a minimum). */
    cost_at_least_usd?: number;
    unpriced_calls?: number;
    latency_ms: number;
    dropped?: string[];
    relabelled?: string[];
    preview?: boolean;
    ranker_label?: string;
    candidates?: number;
    candidate_models?: number;
  };
}

export interface LiveAgent {
  agent_id: string;
  project_id: string;
  runtime_instance_id: string;
  display_name: string;
  runtime: string;
  offering_id?: string;
  model: string;
  model_name: string;
  harness: string;
  harness_name: string;
  state: "ready" | "busy" | "unreachable" | "unmapped";
  reason?: string;
}

export interface Offering {
  live_agents?: LiveAgent[];
  id: string;
  model: { id: string; name: string; maker: string };
  harness: { id: string; name: string; kind: string };
  surface: string;
  access: {
    plans?: string[];
    plan_prices?: Record<string, number | null>;
    api: boolean;
    local?: Record<string, unknown> | null;
  };
  /** How a pick gets run (PK-D3); absent means manual. */
  dispatch?: DispatchInfo;
}

export interface CatalogView {
  live_agents?: LiveAgent[];
  updated: string;
  surfaces: string[];
  plans: string[];
  models: { id: string; name: string; maker: string; surfaces: string[] }[];
  offerings: Offering[];
  rankers?: RankerOption[];
}

export interface RankerOption {
  id: string;
  label: string;
  note: string;
}

// BACKEND_DOWN is shown when an /api/picker answer isn't JSON: with the Go
// backend down, the Vite dev server answers 200 with its HTML page, and a
// proxy error page is HTML too (review #581 a).
export const BACKEND_DOWN =
  "The Eyrie backend isn't answering (got a non-JSON reply). Start it with `make dev` and reload.";

export async function asJSON<T>(res: Response): Promise<T> {
  const text = await res.text();
  let body: unknown = null;
  let parsed = false;
  try {
    body = text ? JSON.parse(text) : null;
    parsed = text !== "";
  } catch {
    // fall through with raw text
  }
  if (!res.ok) {
    if (!parsed) throw new Error(BACKEND_DOWN);
    const msg = body && typeof body === "object" && "error" in body ? String((body as { error: unknown }).error) : "";
    throw new Error(msg || `HTTP ${res.status}`);
  }
  if (!parsed) throw new Error(BACKEND_DOWN);
  return body as T;
}

export async function fetchPickerCatalog(): Promise<CatalogView> {
  return asJSON<CatalogView>(await fetch("/api/picker/catalog"));
}

export async function recommend(req: PickerRequest, signal?: AbortSignal): Promise<PickerResponse> {
  return asJSON<PickerResponse>(
    await fetch("/api/picker/recommend", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(req),
      signal,
    }),
  );
}

export const SURFACE_LABELS: Record<string, string> = {
  web: "Website",
  desktop: "Desktop app",
  cli: "CLI / coding agent",
  api: "API",
  local: "On my machine",
};

export const SCORE_DIMS: ScoreDim[] = ["quality", "price", "speed", "privacy"];

/** Cheapest paid plan with a published price, e.g. "Claude Pro ($20/mo)". */
export function cheapestPlan(o: Offering | undefined): string | null {
  const pp = o?.access.plan_prices ?? {};
  let best: [string, number] | null = null;
  for (const p of o?.access.plans ?? []) {
    const v = pp[p];
    if (v == null || v === 0) continue;
    if (!best || v < best[1]) best = [p, v];
  }
  if (best) return `${best[0]} ($${best[1]}/mo)`;
  return o?.access.plans?.[0] ?? null;
}

export function hasFreePlan(o: Offering | undefined): boolean {
  const pp = o?.access.plan_prices ?? {};
  return (o?.access.plans ?? []).some((p) => pp[p] === 0);
}

/** Pseudo-plan for the team's TrueFoundry gateway (picker.PlanTFY). */
export const TFY_PLAN = "TrueFoundry gateway (team)";

export interface Conflict {
  text: string;
  refs: string[];
  models?: string[];
}

/** Jev's quick estimate (no reasons); resolves in a few seconds. */
export async function preview(req: PickerRequest, signal?: AbortSignal): Promise<PickerResponse> {
  const r = await fetch("/api/picker/preview", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
    signal,
  });
  return asJSON<PickerResponse>(r);
}
