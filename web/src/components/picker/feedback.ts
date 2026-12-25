import type { Pick, Priority } from "./pickerApi";
import { asJSON } from "./pickerApi.ts";

export interface FeedbackRequest {
  answer_id: string;
  priority: Priority;
  chosen_offering: string;
  rationale: string;
  author: string;
  visibility: "private" | "team";
  preview_hash?: string;
}

export interface FeedbackRecord extends FeedbackRequest {
  id: string;
  task_id?: string;
  original_offering: string;
  kind: "user_preference";
  at?: string;
}

export interface FeedbackPreview {
  record: FeedbackRecord;
  preview_hash: string;
  audience: string;
}

export function alternativePicks(picks: Pick[]): Pick[] {
  return picks.slice(1).filter((p) => p.offering !== picks[0]?.offering &&
    ["ready", "needs_plan", "needs_setup"].includes(p.status));
}

// Retain exactly what was previewed, rather than rebuilding from editable UI.
export function confirmedFeedback(p: FeedbackPreview): FeedbackRequest {
  const r = p.record;
  return { answer_id: r.answer_id, priority: r.priority, chosen_offering: r.chosen_offering,
    rationale: r.rationale, author: r.author, visibility: r.visibility, preview_hash: p.preview_hash };
}

export async function previewFeedback(req: FeedbackRequest): Promise<FeedbackPreview> {
  return asJSON(await fetch("/api/picker/feedback/preview", {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(req),
  }));
}

export async function saveFeedback(p: FeedbackPreview): Promise<FeedbackRecord> {
  return asJSON(await fetch("/api/picker/feedback/save", {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(confirmedFeedback(p)),
  }));
}

export async function fetchFeedback(answerId: string, audience: "team" | "dan"): Promise<FeedbackRecord[]> {
  return asJSON(await fetch(`/api/picker/feedback/${encodeURIComponent(answerId)}?audience=${audience}`));
}
