import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";
import { fileURLToPath } from "node:url";

const bundle = await build({ stdin: { contents: `
 export { createElement } from "react";
 export { renderToStaticMarkup } from "react-dom/server.node";
 export { NativeApprovalCards, reconcileApprovalPrompts, postApprovalDecision } from "./src/components/NativeApprovals.tsx";
`, resolveDir: fileURLToPath(new URL("../", import.meta.url)) }, bundle: true, write: false, format: "esm", platform: "node",
 banner: { js: `import { createRequire } from "node:module"; const require = createRequire(${JSON.stringify(import.meta.url)});` } });
const { createElement, renderToStaticMarkup, NativeApprovalCards, reconcileApprovalPrompts, postApprovalDecision } = await import(`data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0].text).toString("base64")}`);
const prompt = (options, state = "requested") => ({ request: { agent: "fixture", summary: "run a command", command: "echo <fixture>", options, session_scope: "The grant lasts for the Codex session." }, record: { ID: "approval-1", State: state, ExpiresAt: "2099-01-01T00:00:00Z" } });
const render = (prompts, busy = "") => renderToStaticMarkup(createElement(NativeApprovalCards, { prompts, busy, decide() {} }));
test("approval card exposes only offered decisions and explains session scope", () => {
 const once = render([prompt(["approve", "deny"])]);
 assert.match(once, /Approve once/); assert.match(once, /Deny/); assert.doesNotMatch(once, /Approve for session/);
 assert.match(once, /echo &lt;fixture&gt;/);
 const session = render([prompt(["approve_session", "deny"])]);
 assert.match(session, /Approve for session/); assert.match(session, /The grant lasts for the Codex session/); assert.doesNotMatch(session, /Approve once/);
});
test("ended approvals have no actions and pending submission disables actions", () => {
 assert.doesNotMatch(render([prompt(["approve"], "consumed")]), /<button/);
 assert.match(render([prompt(["approve", "deny"])], "approval-1"), /disabled/);
 const expired = prompt(["approve"]); expired.record.ExpiresAt = "2000-01-01T00:00:00Z";
 assert.match(render([expired]), /Expired/);
 assert.doesNotMatch(render([expired]), /<button/);
});

test("expiry stays visible after removal and stale polls cannot revive it", () => {
 const expired = prompt(["approve", "deny"]); expired.record.ExpiresAt = "2000-01-01T00:00:00Z";
 const previous = reconcileApprovalPrompts([expired], []);
 assert.equal(previous.length, 1); assert.equal(previous[0].record.State, "expired");
 const stale = prompt(["approve", "deny"]);
 const next = reconcileApprovalPrompts(previous, [stale]);
 assert.match(render(next), /Expired/); assert.doesNotMatch(render(next), /<button/);
 const unknown = prompt(["approve"]); unknown.record.ExpiresAt = "invalid";
 assert.match(render([unknown]), /Expired/); assert.doesNotMatch(render([unknown]), /<button/);
 assert.match(render([prompt(["approve"], "expired")]), /Expired/);
});

test("permissions approval states turn-wide scope instead of promising a single operation", () => {
 const permissions = prompt(["approve", "approve_session", "deny"]);
 permissions.request.kind = "permissions";
 const html = render([permissions]);
 assert.match(html, /Approve for this turn/);
 assert.match(html, /subsequent operations for the rest of this turn/);
 assert.match(html, /Approve for session/);
 assert.doesNotMatch(html, /Approve once/);
 assert.match(html, /confirmation with your macOS account/);
 assert.match(html, /Match approval approval-1 in the confirmation prompt/);
 for (const kind of ["command", "file_change"]) {
  const operation = prompt(["approve", "deny"]); operation.request.kind = kind;
  const one = render([operation]);
  assert.match(one, /Approve once/); assert.doesNotMatch(one, /Approve for this turn/);
 }
});

const statePrompt = (action = "projectstate.set_owners") => ({
 kind: "state",
 record: { id: "state-approval-1", project: "project-one", target: "projectstate:state", action,
  actor: "requester-bot", summary: '<img src=x onerror="alert(1)"> [click](https://evil.example)',
  created_at: "2026-11-02T00:00:00Z", expires_at: "2099-01-01T00:00:00Z", state: "requested" },
});

test("state item renders untrusted summary as plain text and names its scope", () => {
 const html = render([statePrompt()]);
 assert.match(html, /State approval: Change owners/);
 assert.match(html, /Project: project-one/);
 assert.match(html, /Target: projectstate:state/);
 assert.match(html, /Requester: requester-bot/);
 assert.match(html, /&lt;img src=x onerror=&quot;alert\(1\)&quot;&gt;/);
 assert.match(html, /\[click\]\(https:\/\/evil\.example\)/);
 assert.doesNotMatch(html, /<img|<a\s|<script/);
 assert.match(html, />Approve<|>Approve<\/button>/);
 assert.match(html, />Deny<|>Deny<\/button>/);
 assert.match(html, /Expires /);
 assert.doesNotMatch(html, /Approve once|Approve for session/);
 assert.match(render([statePrompt("projectstate.mark_decided")]), /Mark decision decided/);
 assert.match(render([prompt(["approve"]), statePrompt()]), /run a command/);
 assert.match(render([statePrompt()], "state-approval-1"), /disabled/);
});

test("state items retain observed expiry and ended items have no actions", () => {
 for (const state of ["denied", "approved", "consumed"]) {
  const item = statePrompt(); item.record.state = state;
  assert.doesNotMatch(render([item]), /<button/);
 }
 const stale = statePrompt();
 const expired = statePrompt(); expired.record.expires_at = "2000-01-01T00:00:00Z";
 const previous = reconcileApprovalPrompts([expired], []);
 assert.equal(previous[0].record.state, "expired");
 const next = reconcileApprovalPrompts(previous, [stale]);
 assert.equal(next.length, 1);
 assert.match(render(next), /Expired/);
 assert.doesNotMatch(render(next), /<button/);
 const invalid = statePrompt(); invalid.record.expires_at = "invalid";
 assert.match(render([invalid]), /Expired/);
 assert.doesNotMatch(render([invalid]), /<button/);
});

test("state decisions post approve and deny to the encoded project approval route", async () => {
 const calls = [];
 const fetcher = async (url, init) => { calls.push({ url, init }); return { ok: true }; };
 for (const decision of ["approve", "deny"]) {
  const response = await postApprovalDecision("project /?", "approval /?", decision, fetcher);
  assert.equal(response.ok, true);
 }
 assert.deepEqual(calls, ["approve", "deny"].map((decision) => ({
  url: "/api/projects/project%20%2F%3F/approvals/approval%20%2F%3F",
  init: { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ decision }) },
 })));
});
