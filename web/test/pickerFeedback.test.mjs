import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createRequire } from "node:module";
import { alternativePicks, confirmedFeedback, fetchFeedback, previewFeedback, saveFeedback } from "../src/components/picker/feedback.ts";

test("alternatives exclude the original, blocked and unknown statuses", () => {
  assert.deepEqual(alternativePicks([
    { offering: "original", status: "ready" },
    { offering: "blocked", status: "unavailable" },
    { offering: "alternative", status: "needs_setup" },
    { offering: "other", status: "needs_plan" },
    { offering: "original", status: "ready" },
    { offering: "invalid", status: "unknown" },
  ]).map((p) => p.offering), ["alternative", "other"]);
  assert.deepEqual(alternativePicks([]), []);
});

test("saving sends exactly the confirmed feedback and no task text, output or verdict", async (t) => {
  const p = { preview_hash: "hash", audience: "Team view", record: {
    id: "stable", answer_id: "answer-1", task_id: "task-ref", priority: "quality",
    original_offering: "original", chosen_offering: "alternative", rationale: "fits better",
    author: "Dan", visibility: "team", kind: "user_preference", at: "today",
  } };
  const expected = { answer_id: "answer-1", priority: "quality", chosen_offering: "alternative",
    rationale: "fits better", author: "Dan", visibility: "team", preview_hash: "hash" };
  assert.deepEqual(confirmedFeedback(p), expected);
  const calls = [];
  t.mock.method(globalThis, "fetch", async (url, options) => {
    calls.push({ url, options });
    return new Response(JSON.stringify(url.endsWith("preview") ? p : url.endsWith("save") ? p.record : [p.record]));
  });
  const preview = await previewFeedback({ ...expected, preview_hash: undefined });
  assert.equal(calls.length, 1, "preview must not save or dispatch");
  await saveFeedback(preview);
  await saveFeedback(preview);
  assert.deepEqual(JSON.parse(calls[1].options.body), expected);
  assert.equal(calls[1].options.body, calls[2].options.body, "retry must retain the same identity and hash");
  const items = await fetchFeedback("answer-1", "team");
  assert.equal(items[0].kind, "user_preference", "Dan's name must not turn a preference into his verdict");
  assert.equal(calls[3].url, "/api/picker/feedback/answer-1?audience=team");
  assert.ok(calls.every(({ url }) => url.startsWith("/api/picker/feedback/")));
});

test("feedback errors remain fixed API messages", async (t) => {
  t.mock.method(globalThis, "fetch", async () => new Response(JSON.stringify({ error: "feedback changed; preview again before saving" }), { status: 409 }));
  await assert.rejects(saveFeedback({ record: {}, preview_hash: "old" }), /preview again/);
});

test("the rendered form previews before saving and limits a private answer's audience", async (t) => {
  const dir = await mkdtemp(join(tmpdir(), "picker-feedback-ui-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const outfile = join(dir, "render.cjs");
  await build({
    stdin: { contents: `
      import { createElement } from "react";
      import { renderToStaticMarkup } from "react-dom/server";
      import { AlternativeFeedback } from "./src/components/picker/AlternativeFeedback";
      export function render(props) { return renderToStaticMarkup(createElement(AlternativeFeedback, props)); }
    `, resolveDir: new URL("..", import.meta.url).pathname },
    bundle: true, platform: "node", format: "cjs", jsx: "automatic", outfile,
  });
  const { render } = createRequire(import.meta.url)(outfile);
  const props = { answerId: "answer-1", priority: "quality", offerings: new Map(),
    picks: [{ offering: "original", status: "ready" }, { offering: "alternative", status: "needs_setup" }, { offering: "blocked", status: "unavailable" }] };
  const privateForm = render({ ...props, audience: "dan" });
  assert.match(privateForm, /Preview feedback/);
  assert.doesNotMatch(privateForm, />Save feedback</, "save requires an explicit preview first");
  assert.match(privateForm, /value="private"/);
  assert.doesNotMatch(privateForm, /value="team"/);
  assert.doesNotMatch(privateForm, /value="original"|value="blocked"/);
  assert.match(privateForm, /User preferences are separate from Dan/);
  assert.match(render({ ...props, audience: "team" }), /value="team"/);
});

test("private save can be reopened on the same answer and is hidden on returning to team", async (t) => {
  const dir = await mkdtemp(join(tmpdir(), "picker-feedback-flow-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const outfile = join(dir, "flow.cjs");
  // Exercise the component's handlers and effects with controlled hook state.
  // JSX still uses React; no DOM dependency or live service is needed.
  await build({
    stdin: { contents: `
      export { AlternativeFeedback } from "./src/components/picker/AlternativeFeedback";
      export { attachHooks } from "picker-test-hooks";
    `, resolveDir: new URL("..", import.meta.url).pathname },
    bundle: true, platform: "node", format: "cjs", jsx: "automatic", outfile,
    plugins: [{ name: "controlled-hooks", setup(builder) {
      builder.onResolve({ filter: /^(react|picker-test-hooks)$/ }, (args) => {
        if (args.path === "picker-test-hooks" || args.importer.endsWith("/AlternativeFeedback.tsx")) {
          return { path: "hooks", namespace: "controlled-hooks" };
        }
      });
      builder.onLoad({ filter: /.*/, namespace: "controlled-hooks" }, () => ({ contents: `
        let hooks;
        export function attachHooks(value) { hooks = value; }
        export function useState(value) { return hooks.useState(value); }
        export function useEffect(effect, deps) { return hooks.useEffect(effect, deps); }
      ` }));
    } }],
  });
  const { AlternativeFeedback, attachHooks } = createRequire(import.meta.url)(outfile);
  let slots = [], cursor = 0, pending = [];
  attachHooks({
    useState(initial) {
      const at = cursor++;
      slots[at] ??= { value: initial };
      return [slots[at].value, (value) => {
        slots[at].value = typeof value === "function" ? value(slots[at].value) : value;
      }];
    },
    useEffect(effect, deps) {
      const at = cursor++, prev = slots[at];
      if (!prev || deps.some((value, i) => value !== prev.deps[i])) {
        pending.push(() => {
          prev?.cleanup?.();
          slots[at] = { deps, cleanup: effect() };
        });
      }
    },
  });
  const unmount = () => { slots.forEach((slot) => slot.cleanup?.()); slots = []; };
  t.after(unmount);
  const props = { answerId: "original-answer", priority: "quality", audience: "team", offerings: new Map(),
    picks: [{ offering: "original", status: "ready" }, { offering: "alternative", status: "ready" }] };
  const render = () => {
    cursor = 0; pending = [];
    const tree = AlternativeFeedback(props);
    pending.forEach((effect) => effect());
    return tree;
  };
  const nodes = (tree) => Array.isArray(tree) ? tree.flatMap(nodes) : tree && typeof tree === "object" && tree.props
    ? [tree, ...nodes(tree.props.children)] : [];
  const text = (tree) => Array.isArray(tree) ? tree.map(text).join("") : tree && typeof tree === "object" && tree.props
    ? text(tree.props.children) : typeof tree === "string" ? tree : "";
  const button = (tree, label) => {
    const found = nodes(tree).find((node) => node.type === "button" && text(node) === label);
    assert.ok(found, `missing button ${label}`);
    assert.ok(!found.props.disabled, `${label} is disabled`);
    return found;
  };
  const settle = () => new Promise((resolve) => setImmediate(resolve));
  const calls = [];
  let record = null;
  t.mock.method(globalThis, "fetch", async (url, options) => {
    calls.push({ url, options });
    if (url.endsWith("/preview")) {
      const req = JSON.parse(options.body);
      return new Response(JSON.stringify({ preview_hash: "hash", audience: "Dan's private view",
        record: { ...req, id: "stable-record", original_offering: "original", kind: "user_preference" } }));
    }
    if (url.endsWith("/save")) {
      record = { ...JSON.parse(options.body), id: "stable-record", original_offering: "original", kind: "user_preference" };
      return new Response(JSON.stringify(record));
    }
    assert.match(url, /^\/api\/picker\/feedback\/original-answer\?audience=(team|dan)$/);
    return new Response(JSON.stringify(url.endsWith("audience=dan") && record ? [record] : []));
  });
  let tree = render(); await settle(); tree = render();
  nodes(tree).find((node) => node.type === "input").props.onChange({ target: { value: "Example" } });
  nodes(tree).find((node) => node.type === "textarea").props.onChange({ target: { value: "private rationale sentinel" } });
  tree = render(); button(tree, "Preview feedback").props.onClick();
  await settle(); tree = render(); button(tree, "Save feedback").props.onClick();
  await settle(); tree = render();
  assert.equal(record.visibility, "private", "default visibility must stay private");
  assert.doesNotMatch(text(tree), /User preference: alternative/);
  assert.match(text(tree), /open private feedback for this answer/);

  // Reopen the cached answer with fresh UI state, as after leaving the page.
  unmount(); tree = render(); await settle(); tree = render();
  assert.doesNotMatch(text(tree), /private rationale sentinel/);
  button(tree, "View private feedback for this answer").props.onClick();
  tree = render(); await settle(); tree = render();
  assert.match(text(tree), /User preference: alternative/);
  assert.match(text(tree), /private rationale sentinel/);
  button(tree, "Return to team feedback").props.onClick();
  tree = render();
  assert.doesNotMatch(text(tree), /private rationale sentinel/, "hide private rows before the team fetch finishes");
  await settle(); tree = render();
  assert.doesNotMatch(text(tree), /private rationale sentinel/);
  assert.ok(calls.every(({ url }) => url.startsWith("/api/picker/feedback/")), "view changes must not rerank or dispatch");
  assert.equal(calls.filter(({ url }) => url.endsWith("/save")).length, 1);
});
