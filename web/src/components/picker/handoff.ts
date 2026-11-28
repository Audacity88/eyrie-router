import type { AnswerText } from "./ask";
import { dispatchBadge } from "./dispatch.ts";
import type { Offering, Pick } from "./pickerApi";

// Fixed entry points only. Never derive a URL from task text, model names,
// catalog notes, source links, credentials, or query parameters.
const WEB_DESTINATIONS = new Map([
  ["claude-web", "https://claude.ai/"],
  ["chatgpt-web", "https://chatgpt.com/"],
  ["grok-web", "https://grok.com/"],
  ["gemini-web", "https://gemini.google.com/"],
]);

export interface ManualPreview {
  destination: string;
  url: string | null;
  model: string;
  task: string;
  limitations: string[];
}

/** Preparing a review has no clipboard, navigation, dispatch or receipt effects. */
export function manualPreview(
  offering: Offering | undefined,
  pick: Pick,
  text: AnswerText | null | undefined,
): ManualPreview | null {
  if (!offering || offering.live_agents?.length || dispatchBadge(offering).mode === "eyrie" || !text) return null;
  const task = text.fullPrompt || text.task;
  if (!task.trim()) return null;
  const url = offering.surface === "web"
    ? WEB_DESTINATIONS.get(offering.harness.id) ?? null
    : null;
  return {
    destination: offering.harness.name,
    url,
    model: offering.model.name,
    task,
    limitations: [
      "This is a manual handoff. Eyrie does not run the task, see the result, or confirm completion.",
      "Select the chosen model and paste the task yourself. Your account, plan and the app determine model availability.",
      "Review the task for sensitive information before copying it to another app. Opening the app sends no task text.",
      ...(pick.status !== "ready" ? [`Picker availability: ${pick.status}. Resolve access or setup yourself.`] : []),
      ...(!url ? ["No web destination is configured. Open the destination yourself."] : []),
      ...(offering.dispatch?.note ? [offering.dispatch.note] : []),
      ...(pick.watch_out ? [pick.watch_out] : []),
    ],
  };
}
