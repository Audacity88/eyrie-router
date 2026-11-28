export interface CaptainAction {
  request_id: string;
  approval_id: string;
  actor: string;
  project: string;
  target: string;
  action: string;
  payload_hash: string;
  message: string;
  approval_state: "requested" | "approved" | "denied" | "expired" | "consumed";
  expires_at: string;
  decided_by?: string;
  outcome: string;
  receipt_id?: string;
}

export interface CaptainActionsSnapshot {
  enabled: boolean;
  actions: CaptainAction[];
}

export function createCaptainRequestId(): string {
  if (typeof crypto.randomUUID === "function") return crypto.randomUUID();
  const bytes = new Uint8Array(16);
  crypto.getRandomValues(bytes);
  return Array.from(bytes, (byte) => byte.toString(16).padStart(2, "0")).join("");
}

async function request<T>(project: string, suffix = "", body?: object): Promise<T> {
  const res = await fetch(`/api/projects/${encodeURIComponent(project)}/captain-actions${suffix}`, {
    method: body ? "POST" : "GET",
    headers: body ? { "Content-Type": "application/json" } : undefined,
    body: body ? JSON.stringify(body) : undefined,
    cache: "no-store",
    signal: AbortSignal.timeout(body ? 130_000 : 10_000),
  });
  if (!res.ok) throw new Error("Captain action refused or unavailable. Refresh its status before retrying.");
  return res.json();
}

export const fetchCaptainActions = (project: string) => request<CaptainActionsSnapshot>(project);
export const draftCaptainAction = (project: string, requestId: string, target: string, message: string) =>
  request<CaptainAction>(project, "", { request_id: requestId, target, message });
export const decideCaptainAction = (action: CaptainAction, decision: "approve" | "deny") =>
  request<CaptainAction>(action.project, `/${encodeURIComponent(action.approval_id)}/decision`, { decision, via: "local-ui" });
export const dispatchCaptainAction = (action: CaptainAction) =>
  request<CaptainAction>(action.project, `/${encodeURIComponent(action.approval_id)}/dispatch`, {
    target: action.target, message: action.message,
  });

export function canDecideCaptainAction(action: CaptainAction, now = Date.now()): boolean {
  return action.approval_state === "requested" && Date.parse(action.expires_at) > now;
}

export function canDispatchCaptainAction(action: CaptainAction, now = Date.now()): boolean {
  return action.approval_state === "approved" && Date.parse(action.expires_at) > now;
}
