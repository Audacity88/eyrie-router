import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";
import { manualPreview } from "../src/components/picker/handoff.ts";

const offering = {
  id: "fixture-model@claude-web",
  model: { id: "fixture-model", name: "Fixture model", maker: "Fixture" },
  harness: { id: "claude-web", name: "Claude web", kind: "web" },
  surface: "web", access: { api: false }, dispatch: { mode: "handoff" },
};
const pick = {
  offering: offering.id, status: "ready", why: "Fixture reason", basis: [],
  watch_out: "Fixture limitation", scores: { quality: 3, price: 3, speed: 3, privacy: 1 },
};
const text = { task: "Private fixture task with ?task=value & fragment #text", fullPrompt: null };

test("known destinations never encode the task, model or catalog data", () => {
  for (const [id, url] of [
    ["claude-web", "https://claude.ai/"], ["chatgpt-web", "https://chatgpt.com/"],
    ["grok-web", "https://grok.com/"], ["gemini-web", "https://gemini.google.com/"],
  ]) {
    const p = manualPreview({ ...offering, harness: { ...offering.harness, id } }, pick, text);
    assert.equal(p.url, url);
    assert.equal(new URL(p.url).search, "");
    assert.equal(new URL(p.url).hash, "");
    assert.equal(p.task, text.task);
    assert.equal(p.model, offering.model.name);
    assert.ok(p.limitations.includes(pick.watch_out));
    assert.match(p.limitations.join(" "), /does not run.*confirm completion/);
  }
});

test("manual and unavailable automation stay manual; unknown destinations cannot open", () => {
  for (const dispatch of [undefined, { mode: "manual" }, { mode: "eyrie", adapter: "missing" }]) {
    const p = manualPreview({ ...offering, dispatch }, { ...pick, status: "unavailable" }, text);
    assert.ok(p);
    assert.match(p.limitations.join(" "), /unavailable/);
    assert.match(p.limitations.join(" "), /manual handoff/);
  }
  for (const id of ["unknown-web", "toString", "https://example.invalid/?task=fixture"]) {
    assert.equal(manualPreview({ ...offering, harness: { ...offering.harness, id } }, pick, text).url, null);
  }
  assert.equal(manualPreview({ ...offering, surface: "desktop" }, pick, text).url, null);
  assert.equal(manualPreview({ ...offering, dispatch: { mode: "eyrie", adapter: "codex" } }, pick, text), null);
  assert.equal(manualPreview(undefined, pick, text), null);
  assert.equal(manualPreview(offering, pick, null), null);
  assert.equal(manualPreview(offering, pick, { task: " " }), null);
  assert.equal(manualPreview(offering, pick, { task: "Sentence", fullPrompt: "Full fixture prompt\nNext line" }).task, "Full fixture prompt\nNext line");
});

// Run the real TSX handlers with a minimal hook/element fixture. No browser,
// clipboard, network, service, adapter, or live account is used.
const bundle = await build({
  stdin: {
    contents: 'export { ManualHandoff } from "./src/components/picker/ManualHandoff"; export { PickCard } from "./src/components/picker/Results";',
    resolveDir: new URL("..", import.meta.url).pathname,
  },
  bundle: true, write: false, format: "esm", platform: "browser", jsx: "automatic",
  plugins: [{
    name: "fixture-react",
    setup(b) {
      b.onResolve({ filter: /^react(?:\/jsx-runtime)?$/ }, (args) => ({ path: args.path, namespace: "fixture" }));
      b.onLoad({ filter: /.*/, namespace: "fixture" }, ({ path }) => ({ contents: path === "react"
        ? 'export const useState = (...args) => globalThis.__handoffFixture.useState(...args); export const useRef = (...args) => globalThis.__handoffFixture.useRef(...args); export const useEffect = () => {};'
        : 'export const Fragment = "fragment"; export const jsx = (type, props, key) => ({type, props, key}); export const jsxs = jsx;',
      }));
    },
  }],
});
const { ManualHandoff, PickCard } = await import(`data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0].text).toString("base64")}`);

function nodes(node) {
  if (Array.isArray(node)) return node.flatMap(nodes);
  if (!node || typeof node !== "object") return [];
  return [node, ...nodes(node.props?.children)];
}
function content(node) {
  if (Array.isArray(node)) return node.map(content).join("");
  if (node == null || typeof node === "boolean") return "";
  return typeof node === "object" ? content(node.props?.children) : String(node);
}
function button(tree, label) {
  const node = nodes(tree).find((n) => n.type === "button" && content(n) === label);
  assert.ok(node, label);
  return node;
}
function fixture(preview = manualPreview(offering, pick, text), copy = async () => {}) {
  const slots = [];
  let index = 0;
  const effects = [];
  const hooks = {
    useState(initial) {
      const at = index++;
      if (!(at in slots)) slots[at] = initial;
      return [slots[at], (next) => { slots[at] = typeof next === "function" ? next(slots[at]) : next; }];
    },
    useRef(initial) {
      const at = index++;
      return slots[at] ??= { current: initial };
    },
  };
  globalThis.__handoffFixture = hooks;
  const originalWindow = globalThis.window;
  const originalNavigator = Object.getOwnPropertyDescriptor(globalThis, "navigator");
  globalThis.window = { open: (...args) => effects.push(["open", ...args]) };
  Object.defineProperty(globalThis, "navigator", { configurable: true, value: {
    clipboard: { writeText: (value) => { effects.push(["copy", value]); return copy(); } },
  } });
  return {
    effects,
    render() { index = 0; return ManualHandoff({ preview }); },
    restore() {
      if (originalWindow === undefined) delete globalThis.window;
      else globalThis.window = originalWindow;
      if (originalNavigator) Object.defineProperty(globalThis, "navigator", originalNavigator);
      else delete globalThis.navigator;
      delete globalThis.__handoffFixture;
    },
  };
}

test("review and cancel have no effects; copy and open require their displayed clicks", async () => {
  const f = fixture();
  try {
    const initial = f.render();
    button(initial, "Review manual handoff…").props.onClick();
    let tree = f.render();
    for (const value of [offering.harness.name, offering.model.name, text.task, "https://claude.ai/", pick.watch_out]) {
      assert.ok(content(tree).includes(value), value);
    }
    assert.deepEqual(f.effects, []);
    button(tree, "Cancel").props.onClick();
    assert.equal(content(f.render()), "Review manual handoff…");
    assert.deepEqual(f.effects, []);
    button(f.render(), "Review manual handoff…").props.onClick();
    tree = f.render();
    button(tree, "Confirm and copy task").props.onClick();
    await new Promise((resolve) => setImmediate(resolve));
    assert.deepEqual(f.effects, [["copy", text.task]]);
    assert.match(content(f.render()), /Task copied.*Eyrie has not run it/);
    button(f.render(), "Confirm and open destination").props.onClick();
    assert.deepEqual(f.effects[1], ["open", "https://claude.ai/", "_blank", "noopener,noreferrer"]);
    assert.match(content(f.render()), /Opening requested/);
    assert.doesNotMatch(content(f.render()), /task completed|receipt|Eyrie executed/i);
  } finally { f.restore(); }
});

test("failed copy reports failure and pending copy cannot run twice", async () => {
  let rejectCopy;
  const f = fixture(undefined, () => new Promise((_, reject) => { rejectCopy = reject; }));
  try {
    button(f.render(), "Review manual handoff…").props.onClick();
    const copy = button(f.render(), "Confirm and copy task");
    copy.props.onClick();
    copy.props.onClick();
    assert.equal(f.effects.length, 1);
    assert.equal(button(f.render(), "Copying…").props.disabled, true);
    rejectCopy(new Error("Fixture clipboard denied"));
    await new Promise((resolve) => setImmediate(resolve));
    assert.match(content(f.render()), /Could not copy/);
    assert.doesNotMatch(content(f.render()), /Task copied/);
    button(f.render(), "Cancel").props.onClick();
    button(f.render(), "Review manual handoff…").props.onClick();
    assert.doesNotMatch(content(f.render()), /Could not copy/);
  } finally { f.restore(); }
});

test("unknown destination offers copy only and its open handler has no effect", () => {
  const f = fixture({ ...manualPreview(offering, pick, text), url: null });
  try {
    button(f.render(), "Review manual handoff…").props.onClick();
    const open = button(f.render(), "Confirm and open destination");
    assert.equal(open.props.disabled, true);
    open.props.onClick();
    assert.deepEqual(f.effects, []);
  } finally { f.restore(); }
});

test("pick cards offer handoff only for full answers and reset review for a new answer or offering", () => {
  const props = { p: pick, rank: 0, off: offering, have: new Set(), tiedTop: false, conflicts: [], phase: "full", handoffText: text, answerId: "answer-1" };
  const handoff = (overrides) => nodes(PickCard({ ...props, ...overrides })).filter((n) => n.type === ManualHandoff);
  assert.equal(handoff({}).length, 1);
  assert.equal(handoff({ phase: "quick" }).length, 0);
  assert.equal(handoff({ handoffText: null }).length, 0);
  assert.equal(handoff({ off: { ...offering, dispatch: { mode: "eyrie", adapter: "codex" } } }).length, 0);
  assert.notEqual(handoff({})[0].key, handoff({ answerId: "answer-2" })[0].key);
  assert.notEqual(handoff({})[0].key, handoff({ p: { ...pick, offering: "other" } })[0].key);
  const send = { text, priority: "balanced", answerId: "answer-1" };
  for (const dispatch of [{ mode: "handoff" }, { mode: "manual" }, { mode: "eyrie", adapter: "missing" }]) {
    const tree = PickCard({ ...props, send, off: { ...offering, dispatch } });
    assert.equal(nodes(tree).filter((n) => n.type?.name === "SendToWorkbench").length, 0);
    assert.equal(nodes(tree).filter((n) => n.type === ManualHandoff).length, 1);
  }
});

test("private and shared lessons keep the workflow label and source ref", () => {
  for (const kind of ["workflow_lesson", "own_data"]) {
    const refs = ["manual:lesson-source", "lesson:example"];
    if (kind === "own_data") refs.push("own:workflow:lesson:example");
    const tree = PickCard({
      p: { ...pick, basis: [{ kind, text: "A workflow tip.", refs, date: "2026-10-10" }] },
      rank: 0, off: offering, have: new Set(), tiedTop: false, conflicts: [], phase: "full",
    });
    const shown = nodes(tree).map((n) => n.props?.text).filter(Boolean);
    assert.ok(shown.includes("Workflow context:"));
    assert.ok(shown.includes("2026-10-10 [manual:lesson-source]"));
    assert.ok(!shown.includes("Your usage:"));
  }
});
