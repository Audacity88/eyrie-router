import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";
import { liveAgentText } from "../src/components/picker/live.ts";
import { dispatchBadge } from "../src/components/picker/dispatch.ts";
import { manualPreview } from "../src/components/picker/handoff.ts";

const agent = {
  agent_id: "stable-agent-id", project_id: "project-1", runtime_instance_id: "runtime-1",
  display_name: "Visible worker", runtime: "codex", model: "exact-model", model_name: "Exact model",
  harness: "codex-cli", harness_name: "Codex CLI", state: "ready",
};
const offering = {
  id: "exact-model@codex-cli", model: { id: "exact-model", name: "Exact model", maker: "Fixture" },
  harness: { id: "codex-cli", name: "Codex CLI", kind: "cli" }, surface: "cli", access: { api: true },
  dispatch: { mode: "eyrie", adapter: "codex" }, live_agents: [agent],
};

test("live target labels preserve display name, catalog combination and explicit states", () => {
  for (const state of ["ready", "busy", "unreachable", "unmapped"]) {
    const text = liveAgentText({ ...agent, state });
    assert.match(text, /Visible worker · Exact model in Codex CLI/);
    assert.ok(text.includes(state));
    assert.ok(text.includes("project project-1"));
    assert.ok(!text.includes("stable-agent-id"));
  }
  assert.match(liveAgentText({ ...agent, model_name: "", state: "unmapped", reason: "offering_unmapped" }), /Model unavailable.*unmapped.*offering unmapped/);
});

test("live observations offer no dispatch or manual handoff", () => {
  for (const state of ["ready", "busy", "unreachable", "unmapped"]) {
    const off = { ...offering, live_agents: [{ ...agent, state }] };
    const badge = dispatchBadge(off);
    assert.equal(badge.mode, "existing");
    assert.match(badge.title, /does not start or send work/);
    assert.equal(manualPreview(off, { status: "ready" }, { task: "fixture task" }), null);
  }
  assert.equal(dispatchBadge({ ...offering, live_agents: [] }).mode, "eyrie");
});

const bundle = await build({
  stdin: {
    contents: `export { PickCard } from "./src/components/picker/Results";
      export { LiveAgents } from "./src/components/picker/LiveAgents";
      export { RunCodexWorker } from "./src/components/picker/RunCodexWorker";
      export { SendToWorkbench } from "./src/components/picker/SendToWorkbench";
      export { ManualHandoff } from "./src/components/picker/ManualHandoff";`,
    resolveDir: new URL("..", import.meta.url).pathname,
  },
  bundle: true, write: false, format: "esm", platform: "browser", jsx: "automatic",
  plugins: [{ name: "fixture-react", setup(b) {
    b.onResolve({ filter: /^react(?:\/jsx-runtime)?$/ }, (args) => ({ path: args.path, namespace: "fixture" }));
    b.onLoad({ filter: /.*/, namespace: "fixture" }, ({ path }) => ({ contents: path === "react"
      ? "export const useState = () => {}; export const useRef = () => {}; export const useEffect = () => {};"
      : 'export const Fragment = "fragment"; export const jsx = (type, props, key) => ({type, props, key}); export const jsxs = jsx;',
    }));
  } }],
});
const ui = await import(`data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0].text).toString("base64")}`);
function nodes(node) {
  if (Array.isArray(node)) return node.flatMap(nodes);
  if (!node || typeof node !== "object") return [];
  return [node, ...nodes(node.props?.children)];
}

test("real pick card shows the existing target without worker, send or manual actions", () => {
  const pick = { offering: offering.id, status: "ready", why: "Fixture", basis: [], watch_out: null,
    scores: { quality: 4, price: 3, speed: 3, privacy: 1 } };
  const text = { task: "Fixture task", fullPrompt: null };
  const tree = ui.PickCard({ p: pick, rank: 0, off: offering, have: new Set(), tiedTop: false,
    conflicts: [], phase: "full", send: { text, priority: "balanced", answerId: "fixture-answer" }, handoffText: text });
  const all = nodes(tree);
  assert.ok(all.some((n) => n.type === ui.LiveAgents && n.props.agents[0].agent_id === agent.agent_id));
  for (const action of [ui.RunCodexWorker, ui.SendToWorkbench, ui.ManualHandoff]) {
    assert.ok(!all.some((n) => n.type === action));
  }
  const labels = nodes(ui.LiveAgents({ agents: [agent] })).filter((n) => n.type === "li");
  assert.equal(labels.length, 1);
  assert.equal(labels[0].props.children, liveAgentText(agent));
});
