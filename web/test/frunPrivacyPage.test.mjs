import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import ts from "typescript";
import { renderToStaticMarkup } from "react-dom/server";
import { commandRoomMeshEmptyText } from "../src/lib/commandRoomState.ts";

const moduleURL = (source) => `data:text/javascript;base64,${Buffer.from(source).toString("base64")}`;
// Substitute browser state while rendering the actual page and its helpers.
const hooks = moduleURL(`
  export const useState = initial => {
    const index = globalThis.__frunPrivacyStateIndex++;
    return [index === 0 ? globalThis.__frunPrivacyRoom : index === 2 ? false : initial, () => {}];
  };
  export const useRef = initial => ({current: initial});
  export const useEffect = () => {};
  export const useMemo = fn => fn();
  export const useCallback = fn => fn;
`);
const overrides = {
  react: hooks,
  "../lib/DataContext": moduleURL(`export const useData = () => ({backendDown:false, agents:[], projects:[], instances:[]});`),
  "../lib/api": moduleURL(`export const fetchCommandRoom=()=>{}, fetchHierarchy=()=>{}, streamCommandRoomDispatch=()=>{}, fetchMeshStatus=()=>{};`),
  "./StatusMetric": moduleURL(`export default () => null;`),
};
async function loadPage(name) {
  const url = new URL(`../src/components/${name}.tsx`, import.meta.url);
  const source = await readFile(url, "utf8");
  const compiled = ts.transpileModule(source, {
    fileName: url.pathname,
    compilerOptions: { module: ts.ModuleKind.ESNext, jsx: ts.JsxEmit.ReactJSX },
  }).outputText.replace(/^(import .*? from )"([^"]+)"/gm, (_, prefix, specifier) => {
    const target = overrides[specifier] || (specifier.startsWith(".") ? new URL(`${specifier}.ts`, url).href : import.meta.resolve(specifier));
    return `${prefix}${JSON.stringify(target)}`;
  });
  return (await import(moduleURL(compiled))).default;
}
const CommandRoomPage = await loadPage("CommandRoomPage");
const MeshStatusPage = await loadPage("MeshStatusPage");

function render(developmentMesh) {
  globalThis.__frunPrivacyStateIndex = 0;
  globalThis.__frunPrivacyRoom = { mesh: { available: false }, development_mesh: developmentMesh };
  return renderToStaticMarkup(CommandRoomPage());
}

test("FRUNPrivacy command room renders configuration guidance for missing and empty development roots", () => {
  for (const mesh of [undefined, { status: "available-empty", assignments: null, work_items: null, runtime_smokes: null, project_controls: null }]) {
    const html = render(mesh);
    assert.ok(html.includes(commandRoomMeshEmptyText));
    assert.ok(html.includes('role="status"'));
    assert.ok(!html.includes("loading command room"));
  }
});

test("FRUNPrivacy populated development import keeps its data visible", () => {
  const html = render({ assignments: [{ id: "test-assignment", title: "Fixture assignment", response_path: "/srv/mesh/reports/fixture.md" }] });
  assert.ok(html.includes("Fixture assignment"));
  assert.ok(html.includes("…/reports/fixture.md"));
  assert.ok(!html.includes(commandRoomMeshEmptyText));
});

test("FRUNPrivacy mesh status uses the generic path display for every source", () => {
  const root = "/srv/fixture/agent-mesh";
  globalThis.__frunPrivacyStateIndex = 0;
  globalThis.__frunPrivacyRoom = {
    available: true, root,
    inboxes: [{ recipient: "worker", path: `${root}/inboxes/worker.yaml`, notices: [], total: 0 }],
    reports: [{ path: `${root}/reports/report.md`, title: "Fixture report" }],
    commander_refs: [{ path: "/srv/fixture/Commander/Shared/notices/commander.yaml" }],
    latest_outbox: { id: "outbox", response: `${root}/responses/outbox.md` },
  };
  const html = renderToStaticMarkup(MeshStatusPage());
  for (const suffix of ["fixture/agent-mesh", "inboxes/worker.yaml", "reports/report.md", "notices/commander.yaml", "responses/outbox.md"]) {
    assert.ok(html.includes(`…/${suffix}`), suffix);
  }
  assert.ok(html.includes(`title="${root}"`), "full path remains available in the tooltip");
});
