import assert from "node:assert/strict";
import test from "node:test";
import { PREVIEW_UNAVAILABLE_MESSAGE, quickPreviewNotice } from "../src/components/picker/preview.ts";
import { preview } from "../src/components/picker/pickerApi.ts";

test("FRUNSetup preview credentials render as an info note while ranking continues", () => {
  assert.deepEqual(quickPreviewNotice(new Error(PREVIEW_UNAVAILABLE_MESSAGE)), {
    kind: "info",
    message: "Quick preview needs a configured Jev endpoint (EYRIE_PICKER_JEV_URL) and TFY_API_KEY. The full ranking below still works.",
  });
});

test("FRUNSetup preview supports the old server message without showing its jargon", () => {
  assert.deepEqual(quickPreviewNotice(new Error("preview needs Jev (TFY key)")), {
    kind: "info", message: PREVIEW_UNAVAILABLE_MESSAGE,
  });
});

test("FRUNSetup unrelated preview errors do not claim that credentials are missing", () => {
  assert.equal(quickPreviewNotice(new Error("network unavailable")), null);
  assert.equal(quickPreviewNotice(new DOMException("Aborted", "AbortError")), null);
  assert.equal(quickPreviewNotice(PREVIEW_UNAVAILABLE_MESSAGE)?.kind, "info");
});

test("FRUNSetup preview API preserves the server unavailable message for info rendering", async () => {
  const originalFetch = globalThis.fetch;
  try {
    globalThis.fetch = async (url, options) => {
      assert.equal(url, "/api/picker/preview");
      assert.equal(options.method, "POST");
      return new Response(JSON.stringify({ error: PREVIEW_UNAVAILABLE_MESSAGE }), {
        status: 503, headers: { "Content-Type": "application/json" },
      });
    };
    await assert.rejects(preview({ task: "Classify a task" }), (error) => {
      assert.deepEqual(quickPreviewNotice(error), { kind: "info", message: PREVIEW_UNAVAILABLE_MESSAGE });
      return true;
    });
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("FRUNSetup preview API still returns successful previews", async () => {
  const originalFetch = globalThis.fetch;
  const answer = { rankings: {}, meta: { preview: true } };
  try {
    globalThis.fetch = async () => new Response(JSON.stringify(answer), { status: 200 });
    assert.deepEqual(await preview({ task: "Classify a task" }), answer);
  } finally {
    globalThis.fetch = originalFetch;
  }
});
