import type { CommanderHistoryMessage } from "./types";

/** Older servers return null for a fresh or cleared conversation. A
 * successful history response still proves the commander is available. */
export function normalizeCommanderHistory(history: unknown): CommanderHistoryMessage[] {
  return Array.isArray(history) ? history : [];
}

/** One availability decision for every history probe and stream path.
 * Cancellations carry no evidence about the saved keys. */
export type AvailabilityEvent =
  | "mount-ok" | "mount-fail"
  | "keys-changed-ok" | "keys-changed-fail"
  | "poll-ok" | "poll-fail"
  | "stream-ok" | "stream-fail-unavailable"
  | "aborted";

export function commanderUnavailable(previous: boolean, event: AvailabilityEvent): boolean {
  switch (event) {
    case "mount-ok":
    case "keys-changed-ok":
    case "poll-ok":
    case "stream-ok":
      return false;
    case "mount-fail":
    case "keys-changed-fail":
    case "poll-fail":
    case "stream-fail-unavailable":
      return true;
    case "aborted":
      return previous;
  }
}
