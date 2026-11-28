import assert from "node:assert/strict";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { build } from "esbuild";

// Render the actual TSX view with the existing build dependency. No browser,
// DOM test dependency, or live service is needed for these fixture checks.
const bundle = await build({
  stdin: {
    contents: `
      export { createElement } from "react";
      export { renderToStaticMarkup } from "react-dom/server.node";
      export { AgentStatusView } from "./src/components/AgentStatusPage.tsx";
      export { fetchAgentsStatus } from "./src/lib/api.ts";
      export { createStatusSource, initialStatusSnapshot, watchStatusSource } from "./src/lib/agentStatus.ts";
    `,
    resolveDir: fileURLToPath(new URL("../", import.meta.url)),
  },
  bundle: true, write: false, format: "esm", platform: "node",
  banner: { js: `import { createRequire } from "node:module"; const require = createRequire(${JSON.stringify(import.meta.url)});` },
});
const {
  createElement, renderToStaticMarkup, AgentStatusView, fetchAgentsStatus,
  createStatusSource, initialStatusSnapshot, watchStatusSource,
} = await import(`data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0].text).toString("base64")}`);

const time = "2026-10-09T09:00:00Z";
const target = (state = "running", overrides = {}) => ({
  name: "worker", display_name: "Worker", framework: "codex", runtime: "codex",
  origin: "managed", runtime_instance_id: "instance-1", alive: true, busy: state === "running",
  state, stale: false, current_task: "runtime turn in progress", session_id: "session-1",
  attempt_id: "attempt-1", last_progress_at: time,
  capabilities: [{ agent_id: "agent-1", project_id: "project-1", offering_id: "offering-1", state: "busy" }],
  ...overrides,
});
const snapshot = (agents, overrides = {}) => ({
  agents, observedAt: Date.parse(time), stale: false, loading: false, error: null, ...overrides,
});
const render = (value, paused = false) => renderToStaticMarkup(createElement(AgentStatusView, {
  snapshot: value, paused, onRefresh() {},
}));
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};
const settle = () => new Promise((resolve) => setImmediate(resolve));

test("fixture execution states render identity, task and explicit progress without transcript or actions", () => {
  for (const [state, label] of [
    ["idle", "Idle"], ["running", "Running"], ["offline", "Offline"],
    ["awaiting_approval", "Waiting for approval"], ["failed", "Failed"],
    ["unknown", "Unknown"], ["new_server_state", "Unknown"],
  ]) {
    const html = render(snapshot([target(state, {
      approval_state: "pending", transcript: "excluded transcript marker", prompt: "excluded prompt marker",
    })]));
    for (const value of [label, "Worker", "worker", "codex", "managed", "instance-1",
      "runtime turn in progress", "Last progress", "session-1", "attempt-1", "agent-1", "project-1", "offering-1"]) {
      assert.ok(html.includes(value), `${state}: missing ${value}`);
    }
    assert.ok(!html.includes("excluded transcript marker") && !html.includes("excluded prompt marker"));
    assert.ok(!html.includes("<a "), "approval state alone must not create an action link");
    assert.ok(html.includes("Task ID") && html.includes("Not reported"), "session identity must not become a task ID");
  }
});

test("fixture receipts remain distinct from execution and task success", () => {
  for (const [state, label] of [
    ["queued", "Queued"], ["leased", "Queued (leased)"], ["dispatching", "Waiting for delivery"],
    ["delivered", "Delivered"], ["handled", "Handled"], ["dead", "Failed delivery"], ["unknown", "Unknown delivery"],
  ]) {
    const html = render(snapshot([target("unknown", {
      mailbox_receipt: { request_id: "request-1", attempt_id: "receipt-attempt-1", state,
        queued_at: time, delivered_at: state === "delivered" || state === "handled" ? time : undefined,
        handled_at: state === "handled" ? time : undefined },
    })]));
    for (const value of [label, "Unknown", "request-1", "receipt-attempt-1", "Queued at", "Delivered at", "Handled at",
      "do not confirm task success"]) assert.ok(html.includes(value), `${state}: missing ${value}`);
  }
});

test("stale progress, disconnected snapshots, missing evidence and empty inventory are visible", () => {
  const html = render(snapshot([target("running", {
    stale: true, last_progress_at: undefined, reason: "no_recent_explicit_progress",
  })]));
  assert.ok(html.includes("Stale progress") && html.includes("The task may still be running"));
  assert.ok(html.includes("No receipt reported") && html.includes("Not reported"));
  const disconnected = render(snapshot([target()], { stale: true, error: "Status unavailable. Retrying the latest snapshot." }));
  assert.ok(disconnected.includes("Stale snapshot") && disconnected.includes("last known observations"));
  assert.ok(disconnected.includes("Worker") && disconnected.includes("Running"));
  assert.ok(render(snapshot([target()]), true).includes("Status refresh paused"));
  assert.ok(render(snapshot([])).includes("No targets reported"));
  assert.ok(render(initialStatusSnapshot).includes("Waiting for the first status snapshot"));
});

test("reload starts with a canonical snapshot; failed refresh retains it; reconnect replaces it", async () => {
  let published;
  let clock = 1000;
  let read = async () => [target()];
  const source = createStatusSource((signal) => read(signal), (value) => { published = value; }, initialStatusSnapshot, () => clock);
  const loading = source.refresh();
  assert.equal(published.agents, null);
  await loading;
  assert.equal(published.agents[0].state, "running");
  read = async () => { throw new Error("network unavailable"); };
  await source.refresh();
  assert.equal(published.stale, true);
  assert.equal(published.agents[0].state, "running");
  read = async () => [target("idle", { runtime_instance_id: "instance-2", attempt_id: undefined })];
  clock = 2000;
  await source.refresh(true);
  assert.equal(published.stale, false);
  assert.equal(published.error, null);
  assert.equal(published.observedAt, clock);
  assert.equal(published.agents[0].runtime_instance_id, "instance-2");
  assert.equal(published.agents[0].attempt_id, undefined);
  source.dispose();
  const retained = published;
  const resumed = createStatusSource(async () => { throw new Error("still unavailable"); },
    (value) => { published = value; }, retained);
  await resumed.refresh(true);
  assert.equal(published.agents, retained.agents, "resuming paused polling retains the previous snapshot");
  assert.equal(published.stale, true);
  resumed.dispose();
});

test("reconnect rejects old in-flight responses and disposal stops late updates", async () => {
  const reads = [];
  let published;
  const source = createStatusSource((signal) => {
    const read = { ...deferred(), signal };
    reads.push(read);
    return read.promise;
  }, (value) => { published = value; });
  const first = source.refresh();
  const reconnect = source.refresh(true);
  assert.equal(reads[0].signal.aborted, true);
  reads[1].resolve([target("idle")]);
  await reconnect;
  const canonical = published;
  reads[0].resolve([target("running")]);
  await first;
  assert.equal(published, canonical);
  const late = source.refresh();
  source.dispose();
  assert.equal(reads[2].signal.aborted, true);
  reads[2].resolve([]);
  await late;
  assert.equal(published.agents, canonical.agents);
});

test("an offline browser loads and polls a reachable local backend and recovers from actual request failures", async () => {
  const browser = new EventTarget();
  const page = new EventTarget();
  browser.navigator = { onLine: false };
  page.visibilityState = "visible";
  let poll;
  browser.setInterval = (callback) => { poll = callback; return 1; };
  browser.clearInterval = () => {};
  let calls = 0;
  let reachable = true;
  let published;
  const source = createStatusSource(async () => {
    calls++;
    if (!reachable) throw new Error("local backend unavailable");
    return [target("running", { attempt_id: `attempt-${calls}` })];
  }, (value) => { published = value; });
  const stop = watchStatusSource(source, browser, page);
  try {
    await settle();
    assert.equal(calls, 1, "opening the page offline must request a snapshot");
    for (let tick = 0; tick < 4; tick++) {
      poll();
      await settle();
      assert.equal(calls, tick + 2);
      assert.equal(published.agents[0].attempt_id, `attempt-${calls}`);
      assert.equal(published.stale, false);
    }
    reachable = false;
    poll();
    await settle();
    assert.equal(published.stale, true);
    assert.equal(published.agents[0].attempt_id, "attempt-5");
    reachable = true;
    poll();
    await settle();
    assert.equal(published.agents[0].attempt_id, "attempt-7");
    assert.equal(published.stale, false);
    assert.equal(published.error, null);
    assert.equal(browser.navigator.onLine, false);
  } finally {
    stop();
  }
});

test("browser offline, online and visibility events retain stale data until refetch completes", async () => {
  const browser = new EventTarget();
  const page = new EventTarget();
  browser.navigator = { onLine: true };
  page.visibilityState = "visible";
  let poll;
  browser.setInterval = (callback) => { poll = callback; return 1; };
  browser.clearInterval = (id) => { assert.equal(id, 1); };
  let read = async () => [target()];
  let calls = 0;
  let published;
  const source = createStatusSource((signal) => { calls++; return read(signal); }, (value) => { published = value; });
  const stop = watchStatusSource(source, browser, page);
  await settle();
  assert.equal(calls, 1);
  const offline = deferred();
  read = () => offline.promise;
  browser.navigator.onLine = false;
  browser.dispatchEvent(new Event("offline"));
  poll();
  assert.equal(calls, 2);
  assert.equal(published.stale, true);
  assert.equal(published.agents[0].state, "running");
  offline.resolve([target("idle")]);
  await settle();
  assert.equal(published.stale, false);
  assert.equal(published.agents[0].state, "idle");
  const reconnect = deferred();
  read = () => reconnect.promise;
  browser.navigator.onLine = true;
  browser.dispatchEvent(new Event("online"));
  assert.equal(published.stale, true);
  reconnect.resolve([target("failed")]);
  await settle();
  assert.equal(published.stale, false);
  assert.equal(published.agents[0].state, "failed");
  page.visibilityState = "hidden";
  page.dispatchEvent(new Event("visibilitychange"));
  poll();
  assert.equal(calls, 3);
  assert.equal(published.stale, true);
  page.visibilityState = "visible";
  page.dispatchEvent(new Event("visibilitychange"));
  await settle();
  assert.equal(calls, 4);
  stop();
  browser.dispatchEvent(new Event("online"));
  assert.equal(calls, 4);
});

test("slow polling is not repeatedly cancelled and old snapshots become stale", async () => {
  let published;
  let clock = 1000;
  const pending = deferred();
  let calls = 0;
  const source = createStatusSource(() => { calls++; return pending.promise; },
    (value) => { published = value; }, snapshot([target()], { observedAt: clock }), () => clock);
  const first = source.refresh();
  clock += 46_000;
  await source.refresh();
  assert.equal(calls, 1);
  assert.equal(published.stale, true);
  pending.resolve([target("idle")]);
  await first;
  assert.equal(published.stale, false);
  source.dispose();
});

test("expired cursor refetches a full uncached snapshot once; other failures remain failures", async (t) => {
  const original = globalThis.fetch;
  t.after(() => { globalThis.fetch = original; });
  const calls = [];
  globalThis.fetch = async (url, init) => {
    calls.push({ url, init });
    return calls.length === 1 ? Response.json({ code: "cursor_expired" }, { status: 410 }) : Response.json([target()]);
  };
  assert.equal((await fetchAgentsStatus(new AbortController().signal))[0].state, "running");
  assert.equal(calls.length, 2);
  assert.ok(calls.every(({ url, init }) => url === "/api/agents/status" && init.cache === "no-store"));
  globalThis.fetch = async () => Response.json({ code: "cursor_expired" }, { status: 409 });
  await assert.rejects(fetchAgentsStatus(new AbortController().signal), /HTTP 409/);
  globalThis.fetch = async () => Response.json({ error: "excluded error body" }, { status: 503 });
  await assert.rejects(fetchAgentsStatus(new AbortController().signal), /HTTP 503/);
  globalThis.fetch = async () => Response.json([target("running", { capabilities: [null] })]);
  await assert.rejects(fetchAgentsStatus(new AbortController().signal), /invalid response/);
});
