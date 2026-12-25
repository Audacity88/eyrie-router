import assert from "node:assert/strict";
import test from "node:test";

import { sourceRows, sourcesSummary } from "../src/components/picker/sources.ts";

const ts = {
  task_id: "demo-task-1",
  fixture: true,
  sources: [
    { task_id: "demo-task-1", ref: "nessie:1", kind: "run_trace", agents: ["planner-agent"], harness: "claude-code", state: "ingested", visibility: "team", link: "https://nessielabs.com/n/1" },
    { task_id: "demo-task-1", ref: "nessie:2", kind: "run_trace", agents: ["worker-agent", "reviewer-agent"], harness: "codex", state: "ingested", visibility: "team", link: "https://nessielabs.com/n/2" },
    { task_id: "demo-task-1", ref: "nessie:3", kind: "run_trace", agents: ["cursor-agent"], harness: "cursor", state: "pending", visibility: "team" },
    { task_id: "demo-task-1", kind: "run_trace", harness: "claude-code", state: "denied", visibility: "private" },
    { task_id: "demo-task-1", ref: "nessie:6", kind: "evidence", agents: [], state: "ingested", visibility: "team", link: "https://nessielabs.com/n/6" },
  ],
};

test("traces and evidence keep their own labels", () => {
  const rows = sourceRows(ts);
  assert.deepEqual(rows.map((r) => r.kind), ["Run trace", "Run trace", "Run trace", "Run trace", "Evidence"]);
  assert.equal(rows[4].who, "cited by the pick");
  assert.equal(rows[1].who, "worker-agent, reviewer-agent");
  assert.equal(rows[0].where, "Claude Code");
});

test("only ingested rows with a server link are clickable", () => {
  const rows = sourceRows(ts);
  assert.equal(rows[0].link, "https://nessielabs.com/n/1");
  assert.equal(rows[2].link, null);
  assert.equal(rows[2].state, "not in Nessie yet");
  assert.equal(rows[3].link, null);
  assert.equal(rows[3].state, "not shared with you");
  // A pending row that somehow carries a link still isn't offered.
  const odd = sourceRows({ ...ts, sources: [{ ...ts.sources[2], link: "https://nessielabs.com/n/3" }] });
  assert.equal(odd[0].link, null);
});

test("summary counts agents, harnesses, evidence and unavailable rows", () => {
  assert.equal(sourcesSummary(ts), "4 agents in 3 harnesses · 1 piece of evidence · 2 not available");
});

import { currentSources, sourcesKey } from "../src/components/picker/sources.ts";

test("rows from another task are not shown while the next one loads", () => {
  const stored = { key: sourcesKey("task-a", "team"), data: ts };
  assert.equal(currentSources(stored, "task-a", "team").state, "ok");
  assert.equal(currentSources(stored, "task-b", "team").state, "loading");
});

test("an old error does not survive a switch to another task", () => {
  const stored = { key: sourcesKey("task-a", "team"), error: "sources 500" };
  assert.equal(currentSources(stored, "task-a", "team").state, "error");
  assert.equal(currentSources(stored, "task-b", "team").state, "loading");
});

test("Dan's view is not shown after switching to the team view", () => {
  const stored = { key: sourcesKey("demo-task-1", "dan"), data: ts };
  assert.equal(currentSources(stored, "demo-task-1", "team").state, "loading");
  assert.equal(currentSources(stored, "demo-task-1", "dan").state, "ok");
});

test("no index is its own state", () => {
  assert.equal(currentSources({ key: sourcesKey("x", "team"), data: null }, "x", "team").state, "none");
  assert.equal(currentSources(null, "x", "team").state, "loading");
});
