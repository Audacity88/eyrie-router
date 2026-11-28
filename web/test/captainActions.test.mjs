import assert from "node:assert/strict";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { build } from "esbuild";

const bundle = await build({
  stdin: {
    contents: `
      export { createElement } from "react";
      export { renderToStaticMarkup } from "react-dom/server.node";
      export { CaptainActionPreview } from "./src/components/CaptainActionPanel.tsx";
      export { default as CaptainActionPanel } from "./src/components/CaptainActionPanel.tsx";
      export * from "./src/lib/captainActions.ts";
    `,
    resolveDir: fileURLToPath(new URL("../", import.meta.url)),
  },
  bundle: true, write: false, format: "esm", platform: "node",
  banner: { js: `import { createRequire } from "node:module"; const require = createRequire(${JSON.stringify(import.meta.url)});` },
});
const {
  createElement, renderToStaticMarkup, CaptainActionPreview, CaptainActionPanel,
  fetchCaptainActions, draftCaptainAction, decideCaptainAction, dispatchCaptainAction,
  canDecideCaptainAction, canDispatchCaptainAction, createCaptainRequestId,
} = await import(`data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0].text).toString("base64")}`);

const action = (state = "requested", overrides = {}) => ({
  request_id: "request-1", approval_id: "approval-1", actor: "eyrie",
  project: "fixture-project", target: "fixture-captain", action: "project.captain.message",
  payload_hash: "a".repeat(64), message: "Review the fixture plan.\n<untrusted reply>",
  approval_state: state, expires_at: "2099-01-01T00:00:00Z", outcome: "not_dispatched",
  ...overrides,
});
const render = (a, disabled = false) => renderToStaticMarkup(createElement(CaptainActionPreview, {
  action: a, disabled, onDecision() {}, onDispatch() {},
}));
const disabledButton = (html, label) => new RegExp(`<button[^>]*disabled=""[^>]*>${label}</button>`).test(html);

test("project's captain panel renders without randomUUID and creates fallback IDs only when needed", () => {
  const original = Object.getOwnPropertyDescriptor(globalThis, "crypto");
  const crypto = globalThis.crypto;
  let randomCalls = 0;
  Object.defineProperty(globalThis, "crypto", {
    configurable: true,
    value: {
      getRandomValues(bytes) {
        randomCalls++;
        return crypto.getRandomValues(bytes);
      },
    },
  });
  try {
    const html = renderToStaticMarkup(createElement(CaptainActionPanel, {
      project: "fixture-project", target: "fixture-captain", paused: false,
    }));
    assert.ok(html.includes("Captain message approval"));
    assert.ok(html.includes("Live use is disabled"));
    assert.equal(randomCalls, 0, "render must not mint a request ID");
    const first = createCaptainRequestId();
    const second = createCaptainRequestId();
    assert.match(first, /^[0-9a-f]{32}$/);
    assert.match(second, /^[0-9a-f]{32}$/);
    assert.notEqual(first, second);
    assert.equal(randomCalls, 2);
  } finally {
    if (original) Object.defineProperty(globalThis, "crypto", original);
    else delete globalThis.crypto;
  }
});

test("preview displays exact project, target, actor, binding and message without interpreting content", () => {
  const html = render(action());
  for (const value of ["Project scope", "fixture-project", "Target captain", "fixture-captain",
    "Actor", "eyrie", "project.captain.message", "a".repeat(64), "approval-1", "2099-01-01",
    "Review the fixture plan.", "&lt;untrusted reply&gt;", "Replies cannot approve or trigger another action"]) {
    assert.ok(html.includes(value), `Missing ${value}`);
  }
  assert.ok(!disabledButton(html, "Approve exact message"));
  assert.ok(!disabledButton(html, "Deny"));
  assert.ok(disabledButton(html, "Send approved message"));
});

test("only pending unexpired drafts permit decisions and only approved unexpired drafts permit dispatch", () => {
  const now = Date.parse("2026-10-10T00:00:00Z");
  for (const state of ["requested", "approved", "denied", "expired", "consumed", "unknown"]) {
    assert.equal(canDecideCaptainAction(action(state), now), state === "requested");
    assert.equal(canDispatchCaptainAction(action(state), now), state === "approved");
    const html = render(action(state));
    assert.equal(disabledButton(html, "Approve exact message"), state !== "requested");
    assert.equal(disabledButton(html, "Send approved message"), state !== "approved");
  }
  for (const expires_at of ["2026-10-10T00:00:00Z", "invalid", "2026-10-09T00:00:00Z"]) {
    assert.equal(canDecideCaptainAction(action("requested", { expires_at }), now), false);
    assert.equal(canDispatchCaptainAction(action("approved", { expires_at }), now), false);
  }
  for (const label of ["Approve exact message", "Deny", "Send approved message"]) {
    assert.ok(disabledButton(render(action("approved"), true), label));
  }
});

test("consumed action shows the decision and stable outcome receipt; live panel starts disabled", () => {
  const html = render(action("consumed", { receipt_id: "approval-1", outcome: "delivered", decided_by: "Operator" }));
  for (const value of ["consumed", "Operator", "delivered", "Receipt", "approval-1", "Delivery does not confirm task success"]) {
    assert.ok(html.includes(value));
  }
  const panel = renderToStaticMarkup(createElement(CaptainActionPanel, { project: "fixture-project", target: "fixture-captain", paused: false }));
  assert.ok(panel.includes("Live use is disabled until Operator selects the captain and authorizes the action"));
  assert.ok(!panel.includes("Preview and request approval"));
});

test("API requests carry exact payloads, typed decisions and stable retry IDs", async () => {
  const original = globalThis.fetch;
  const calls = [];
  globalThis.fetch = async (url, init) => {
    calls.push({ url, init });
    return new Response(JSON.stringify(action()), { status: 200 });
  };
  try {
    await fetchCaptainActions("fixture-project");
    await draftCaptainAction("fixture-project", "request-1", "fixture-captain", " exact message\n");
    await draftCaptainAction("fixture-project", "request-1", "fixture-captain", " exact message\n");
    await decideCaptainAction(action(), "approve");
    await decideCaptainAction(action(), "deny");
    await dispatchCaptainAction(action("approved"));
    assert.equal(calls[0].init.method, "GET");
    assert.equal(calls[0].init.cache, "no-store");
    assert.equal(calls[1].init.body, calls[2].init.body);
    assert.deepEqual(JSON.parse(calls[1].init.body), { request_id: "request-1", target: "fixture-captain", message: " exact message\n" });
    assert.deepEqual(JSON.parse(calls[3].init.body), { decision: "approve", via: "local-ui" });
    assert.deepEqual(JSON.parse(calls[4].init.body), { decision: "deny", via: "local-ui" });
    assert.deepEqual(JSON.parse(calls[5].init.body), { target: "fixture-captain", message: action().message });
    assert.ok(calls[5].url.endsWith("/approval-1/dispatch"));
    globalThis.fetch = async () => new Response("untrusted failure text", { status: 409 });
    await assert.rejects(dispatchCaptainAction(action()), /Refresh its status before retrying/);
  } finally { globalThis.fetch = original; }
});
