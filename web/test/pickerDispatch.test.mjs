import assert from "node:assert/strict";
import test from "node:test";

import { dispatchBadge, environmentText } from "../src/components/picker/dispatch.ts";

const off = (over) => ({
  harness: { name: "Codex CLI", kind: "cli" },
  surface: "cli",
  access: { local: null },
  ...over,
});

test("eyrie with a known adapter says Eyrie can run it, and no more", () => {
  const b = dispatchBadge(off({ dispatch: { mode: "eyrie", adapter: "codex" } }));
  assert.equal(b.mode, "eyrie");
  assert.equal(b.text, "Eyrie can run this");
  assert.match(b.title, /Codex exec attempt/);
  assert.match(b.title, /scoped read-only worker approval/);
});

test("eyrie claimed without a known adapter is shown as manual", () => {
  for (const d of [{ mode: "eyrie" }, { mode: "eyrie", adapter: "cursor-cloud" }]) {
    const b = dispatchBadge(off({ dispatch: d }));
    assert.equal(b.mode, "manual", JSON.stringify(d));
    assert.equal(b.text, "run it yourself");
  }
});

test("missing offering or dispatch reads as manual, never runnable", () => {
  assert.equal(dispatchBadge(undefined).mode, "manual");
  assert.equal(dispatchBadge(off({})).mode, "manual");
  assert.equal(dispatchBadge(off({ dispatch: { mode: "bogus" } })).mode, "manual");
});

test("handoff badge", () => {
  const b = dispatchBadge(off({ surface: "web", dispatch: { mode: "handoff" } }));
  assert.equal(b.mode, "handoff");
  assert.match(b.title, /does not run it/);
});

test("environment names the surface and the local machine", () => {
  assert.equal(environmentText(off({})), "command line");
  assert.equal(environmentText(off({ surface: "web" })), "web app");
  assert.equal(environmentText(off({ surface: "local", access: { local: { host: "mini" } } })), "local · mini");
  assert.equal(environmentText(off({ surface: "local", access: { local: { host: "laptop" } } })), "local · this laptop");
  assert.equal(environmentText(undefined), "");
});
