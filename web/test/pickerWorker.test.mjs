import assert from "node:assert/strict";
import test from "node:test";
import { randomBytes } from "node:crypto";
import { canApproveWorker, decideWorkerApproval, requestWorkerApproval, openWorkerApprovalSession, pendingWorkerApproval } from "../src/components/picker/worker.ts";

const credential = randomBytes(32).toString("base64url");
globalThis.window = { localStorage: {
  getItem: () => JSON.stringify({ credential, expires_at: "2999-01-01T00:00:00Z" }),
  removeItem() {},
} };

const selection = { project_id: "project", agent_id: "worker", offering_id: "model@codex-cli", model: "model", harness: "codex-exec", timeout_seconds: 120,
  worker: { request_id: "request", task_id: "task", attempt_id: "attempt", prompt: "Read the fixture" } };
const approval = { approval_id: "scoped-id", payload_hash: "frozen-hash", state: "requested",
  expires_at: "2999-01-01T00:00:00Z", scope: { selection } };

test("a click requests approval without calling a launch route", async () => {
  const old = globalThis.fetch;
  const calls = [];
  globalThis.fetch = async (route, options) => {
    assert.equal(options.credentials, "omit");
    assert.equal(options.redirect, "error");
    assert.equal(options.headers["X-Eyrie-Picker-Decision"], route.endsWith("/decide") ? credential : undefined);
    calls.push({ route, body: JSON.parse(options.body) });
    return new Response(JSON.stringify(approval), { status: 201, headers: { "Content-Type": "application/json" } });
  };
  try {
    assert.deepEqual(await requestWorkerApproval(selection), approval);
    assert.deepEqual(calls, [{ route: "/api/picker/workers/request", body: selection }]);
  } finally { globalThis.fetch = old; }
});

test("approval requires the exact typed scope and an unexpired request", () => {
  assert.equal(canApproveWorker(approval, "approve scoped-id"), true);
  for (const text of ["approve", "approve another-id", " approve scoped-id", "approve scoped-id "]) {
    assert.equal(canApproveWorker(approval, text), false);
  }
  assert.equal(canApproveWorker({ ...approval, state: "denied" }, `approve ${approval.approval_id}`), false);
  assert.equal(canApproveWorker(approval, `approve ${approval.approval_id}`, Date.parse(approval.expires_at)), false);
});

test("typed approval submits the frozen selection; denial sends no approval", async () => {
  const old = globalThis.fetch;
  const calls = [];
  globalThis.fetch = async (route, options) => {
    assert.equal(options.credentials, "omit");
    assert.equal(options.redirect, "error");
    assert.equal(options.headers["X-Eyrie-Picker-Decision"], route.endsWith("/decide") ? credential : undefined);
    calls.push({ route, body: JSON.parse(options.body) });
    return new Response('{"state":"denied"}', { headers: { "Content-Type": "application/json" } });
  };
  try {
    await assert.rejects(decideWorkerApproval(approval, "approve", "approve"));
    assert.equal(calls.length, 0);
    await decideWorkerApproval(approval, "approve", `approve ${approval.approval_id}`);
    assert.deepEqual(calls[0].body, { selection, approval_id: approval.approval_id, payload_hash: approval.payload_hash, decision: "approve", typed: `approve ${approval.approval_id}` });
    await decideWorkerApproval(approval, "deny", "");
    assert.equal(calls[1].body.decision, "deny");
    assert.equal(calls[1].route, "/api/picker/workers/decide");
  } finally { globalThis.fetch = old; }
});

test("the browser handoff carries the frozen request and resumes it in the authenticated tab", async () => {
  const old = globalThis.fetch;
  const calls = [];
  globalThis.fetch = async (route, options) => {
    calls.push({ route, options });
    if (route === "/api/picker/workers/open-session") {
      assert.equal(options.headers["X-Eyrie-Picker-Decision"], undefined);
      return new Response('{"state":"browser_opened"}', { status: 202, headers: { "Content-Type": "application/json" } });
    }
    assert.equal(route, "/api/picker/workers/pending?approval_id=scoped-id");
    assert.equal(options.credentials, "omit");
    assert.equal(options.redirect, "error");
    assert.equal(options.headers["X-Eyrie-Picker-Decision"], credential);
    assert.equal(options.cache, "no-store");
    return new Response(JSON.stringify(approval), { headers: { "Content-Type": "application/json" } });
  };
  try {
    assert.deepEqual(await openWorkerApprovalSession(approval), { state: "browser_opened" });
    assert.deepEqual(JSON.parse(calls[0].options.body), {
      selection, approval_id: approval.approval_id, payload_hash: approval.payload_hash,
    });
    assert.deepEqual(await pendingWorkerApproval(approval.approval_id), approval);
    assert.equal(calls.length, 2);
    assert.equal(calls.some(({ route }) => route.includes("decide")), false);
  } finally { globalThis.fetch = old; }
});

test("two tabs fetch only their own approval ID after a shared session changes", async () => {
  const old = globalThis.fetch;
  const first = { ...approval, approval_id: "request-A" };
  const second = { ...approval, approval_id: "request-B" };
  const requests = [];
  globalThis.fetch = async (route) => {
    const id = new URL(route, "http://127.0.0.1:7200").searchParams.get("approval_id");
    requests.push(id);
    return new Response(JSON.stringify(id === first.approval_id ? first : second), { headers: { "Content-Type": "application/json" } });
  };
  try {
    for (const tab of [first, second, first, second]) {
      assert.deepEqual(await pendingWorkerApproval(tab.approval_id), tab);
    }
    assert.deepEqual(requests, ["request-A", "request-B", "request-A", "request-B"]);
    await assert.rejects(pendingWorkerApproval(""), /ID is missing/);
    assert.equal(requests.length, 4);
    await assert.rejects(pendingWorkerApproval("unpaired-id"), /identity does not match this tab/);
  } finally { globalThis.fetch = old; }
});
