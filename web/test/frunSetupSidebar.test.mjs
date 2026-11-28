import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";
import { modelPickerItem, sidebarItemActive } from "../src/lib/sidebarItems.ts";

test("FRUNSetup sidebar links to the model picker with active-state matching", () => {
  assert.deepEqual(modelPickerItem, { path: "/picker", label: "model picker" });
  assert.equal(sidebarItemActive("/picker", modelPickerItem.path), true);
  assert.equal(sidebarItemActive("/picker/approval", modelPickerItem.path), true);
  assert.equal(sidebarItemActive("/personas", modelPickerItem.path), false);
  assert.equal(sidebarItemActive("/picker-other", modelPickerItem.path), false);
});

const bundle = await build({
  stdin: {
    contents: 'export { default as Sidebar } from "./src/components/Sidebar";',
    resolveDir: new URL("..", import.meta.url).pathname,
  },
  bundle: true, write: false, format: "esm", platform: "browser", jsx: "automatic",
  plugins: [{ name: "sidebar-fixture", setup(b) {
    b.onResolve({ filter: /^(react|react\/jsx-runtime|react-router-dom|lucide-react)$|\/DataContext$/ },
      (args) => ({ path: args.path, namespace: "fixture" }));
    b.onLoad({ filter: /.*/, namespace: "fixture" }, ({ path }) => {
      if (path === "react") return { contents: `
        export const useState = (v) => [typeof v === "function" ? v() : v, () => {}];
        export const useMemo = (f) => f(); export const useCallback = (f) => f;
        export const useRef = (v) => ({current: v}); export const useEffect = () => {};` };
      if (path === "react/jsx-runtime") return { contents:
        'export const Fragment = "fragment"; export const jsx = (type, props) => ({type, props}); export const jsxs = jsx;' };
      if (path === "react-router-dom") return { contents: `
        export const Link = "Link"; export const useLocation = () => ({pathname: globalThis.__frunSetupPath});
        export const useNavigate = () => () => {};` };
      if (path.endsWith("/DataContext")) return { contents:
        "export const useData = () => ({agents: [], projects: [], instances: [], pendingActions: {}, backendDown: false, backendPollingPaused: false});" };
      return { contents: ["BarChart3", "Bird", "Briefcase", "Bot", "ChevronDown", "ChevronRight", "Crown", "LayoutDashboard", "Layers", "Network", "Settings", "SlidersHorizontal", "Users", "Wind", "Minus", "Plus", "RotateCcw"]
        .map((name) => `export const ${name} = ${JSON.stringify(name)};`).join("\n") };
    });
  } }],
});
const ui = await import(`data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0].text).toString("base64")}`);
function nodes(node) {
  if (Array.isArray(node)) return node.flatMap(nodes);
  if (!node || typeof node !== "object") return [];
  return [node, ...nodes(node.props?.children)];
}

test("FRUNSetup rendered sidebar marks the picker link active only on picker routes", () => {
  try {
    for (const pathname of ["/picker", "/settings"]) {
      globalThis.__frunSetupPath = pathname;
      const all = nodes(ui.Sidebar());
      const link = all.find((node) => node.type === "Link" && node.props.to === "/picker");
      assert.ok(link);
      assert.equal(link.props["aria-current"], pathname === "/picker" ? "page" : undefined);
      assert.equal(link.props.className.includes("text-accent"), pathname === "/picker");
      assert.ok(nodes(link).some((node) => node.type === "SlidersHorizontal"));
    }
  } finally {
    delete globalThis.__frunSetupPath;
  }
});
