export const PREVIEW_UNAVAILABLE_MESSAGE =
  "Quick preview needs a fast scorer endpoint (EYRIE_PICKER_FAST_SCORER_URL). The full ranking below still works.";

// Preview is optional. Missing credentials are information about that step,
// while the independent full ranking request continues.
export function quickPreviewNotice(error: unknown): { kind: "info"; message: string } | null {
  const message = error instanceof Error ? error.message : String(error);
  if (message === PREVIEW_UNAVAILABLE_MESSAGE || message === "preview needs fast scorer") {
    return { kind: "info", message: PREVIEW_UNAVAILABLE_MESSAGE };
  }
  return null;
}
