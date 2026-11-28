import { asJSON } from "./pickerApi.ts";
import { pickerDecisionHeaders } from "./session.ts";

export interface WorkerTarget {
  project_id: string;
  project_name: string;
  agent_id: string;
  name: string;
}

export interface WorkerSelection {
  project_id: string;
  agent_id: string;
  offering_id: string;
  harness: "codex-exec";
  model: string;
  timeout_seconds: 120;
  worker: { request_id: string; task_id: string; attempt_id: string; workspace?: string; prompt: string; retry_of?: string };
}

export interface WorkerApproval {
  approval_id: string;
  payload_hash: string;
  state: "requested";
  expires_at: string;
  scope: {
    selection: WorkerSelection;
    project_revision: number;
    preflight: { harness: string; model: string; provider: string; workspace: string };
  };
}

async function post<T>(route: string, body: unknown, decision = false): Promise<T> {
  return asJSON<T>(await fetch(route, {
    method: "POST", credentials: "omit", redirect: "error",
    headers: { "Content-Type": "application/json", ...(decision ? pickerDecisionHeaders() : {}) }, body: JSON.stringify(body),
  }));
}

export async function workerTargets(offering: string): Promise<WorkerTarget[]> {
  return asJSON<WorkerTarget[]>(await fetch(`/api/picker/workers/targets?offering=${encodeURIComponent(offering)}`));
}

// Opens the trusted OS browser. This response carries no decision credential.
export function openWorkerApprovalSession(approval: WorkerApproval) {
  return post<{ state: string }>("/api/picker/workers/open-session", {
    selection: approval.scope.selection, approval_id: approval.approval_id, payload_hash: approval.payload_hash,
  });
}

export async function pendingWorkerApproval(approvalID: string): Promise<WorkerApproval> {
  if (!approvalID) throw new Error("Approval request ID is missing.");
  const pending = await asJSON<WorkerApproval>(await fetch(`/api/picker/workers/pending?approval_id=${encodeURIComponent(approvalID)}`, {
    credentials: "omit", redirect: "error", cache: "no-store", headers: pickerDecisionHeaders(),
  }));
  if (pending.approval_id !== approvalID) throw new Error("Approval request identity does not match this tab.");
  return pending;
}

// This records a request only. It never calls the worker launch route.
export function requestWorkerApproval(selection: WorkerSelection): Promise<WorkerApproval> {
  return post("/api/picker/workers/request", selection);
}

export function canApproveWorker(approval: WorkerApproval, typed: string, now = Date.now()): boolean {
  return approval.state === "requested" && typed === `approve ${approval.approval_id}` &&
    Date.parse(approval.expires_at) > now;
}

export function decideWorkerApproval(approval: WorkerApproval, decision: "approve" | "deny", typed: string) {
  if (decision === "approve" && !canApproveWorker(approval, typed)) {
    return Promise.reject(new Error("Type the exact unexpired approval."));
  }
  return post<{ attempt_id?: string; state?: string }>("/api/picker/workers/decide", {
    selection: approval.scope.selection, approval_id: approval.approval_id,
    payload_hash: approval.payload_hash, decision, typed,
  }, true);
}
