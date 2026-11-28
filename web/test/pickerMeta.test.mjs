import assert from "node:assert/strict";
import test from "node:test";

import { costText, fullAnswerFailure, rankerText, timingText } from "../src/components/picker/meta.ts";

test("a total cost is shown only when every call was priced", () => {
  assert.equal(costText({ cost_usd: 0.0123, latency_ms: 1 }), "cost $0.012 for this answer");
  assert.equal(
    costText({ cost_usd: null, cost_at_least_usd: 0.002, unpriced_calls: 1, latency_ms: 1 }),
    "cost at least $0.002 (1 call not priced)",
  );
  assert.equal(costText({ cost_usd: null, cost_at_least_usd: 0.002, unpriced_calls: 2, latency_ms: 1 }).includes("2 calls"), true);
  assert.equal(costText({ cost_usd: null, latency_ms: 1 }), "cost unknown");
});

test("unknown cost is never shown as $0", () => {
  assert.doesNotMatch(costText({ cost_usd: null, unpriced_calls: 3, latency_ms: 1 }), /\$0/);
});

test("timing is this run's, not a promise", () => {
  assert.equal(timingText({ cost_usd: null, latency_ms: 8456 }), "took 8.5 s this time");
});

test("the ranker shown is the one that ran", () => {
  assert.equal(rankerText({ cost_usd: null, latency_ms: 1, model: "google/gemini-3.8-flash", ranker_label: "Gemini 3.8 Flash" }), "Gemini 3.8 Flash");
  assert.equal(rankerText({ cost_usd: null, latency_ms: 1, model: "fake" }), "fake");
});

test("a failed full answer keeps the quick estimate and says so", () => {
  assert.match(fullAnswerFailure("No ranking model is set up", true), /^Showing the quick estimate only/);
  assert.match(fullAnswerFailure("boom", false), /^The picker failed: boom/);
});

import { reportFullAnswerFailure } from "../src/components/picker/meta.ts";

test("a request superseded during the preview wait writes no error", async () => {
  const ac = new AbortController();
  let release;
  const quickDone = new Promise((r) => (release = r));
  const errs = [];
  const p = reportFullAnswerFailure({ error: new Error("old failure"), signal: ac.signal, quickDone, haveQuick: () => false, setErr: (m) => errs.push(m), waitMs: 1000 });
  ac.abort(); // a newer request starts while this one waits
  release();
  await p;
  assert.deepEqual(errs, []);
});

test("an already-aborted request writes no error", async () => {
  const ac = new AbortController();
  ac.abort();
  const errs = [];
  await reportFullAnswerFailure({ error: new Error("x"), signal: ac.signal, quickDone: Promise.resolve(), haveQuick: () => true, setErr: (m) => errs.push(m) });
  assert.deepEqual(errs, []);
});

test("a live request reports, keeping the quick estimate if it landed", async () => {
  const ac = new AbortController();
  const errs = [];
  let quick = false;
  const quickDone = Promise.resolve().then(() => { quick = true; });
  await reportFullAnswerFailure({ error: new Error("No ranking model is set up"), signal: ac.signal, quickDone, haveQuick: () => quick, setErr: (m) => errs.push(m) });
  assert.equal(errs.length, 1);
  assert.match(errs[0], /^Showing the quick estimate only/);
});

test("the preview wait is bounded", async () => {
  const ac = new AbortController();
  const errs = [];
  const t0 = Date.now();
  await reportFullAnswerFailure({ error: "boom", signal: ac.signal, quickDone: new Promise(() => {}), haveQuick: () => false, setErr: (m) => errs.push(m), waitMs: 50 });
  assert.ok(Date.now() - t0 < 1000);
  assert.deepEqual(errs, ["The picker failed: boom"]);
});
