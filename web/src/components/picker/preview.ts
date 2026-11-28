export const PREVIEW_UNAVAILABLE_MESSAGE =
  "Quick preview needs a configured Jev endpoint (EYRIE_PICKER_JEV_URL) and TFY_API_KEY. The full ranking below still works.";

// Preview is optional. Missing credentials are information about that step,
// while the independent full ranking request continues.
export function quickPreviewNotice(error: unknown): { kind: "info"; message: string } | null {
  const message = error instanceof Error ? error.message : String(error);
  if (message === PREVIEW_UNAVAILABLE_MESSAGE || message === "preview needs Jev (TFY key)") {
    return { kind: "info", message: PREVIEW_UNAVAILABLE_MESSAGE };
  }
  return null;
}
