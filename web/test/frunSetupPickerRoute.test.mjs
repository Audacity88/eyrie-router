import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";

// Render App's actual route tree with inert children and hooks. No backend,
// polling, approval request or worker is started by this fixture.
const bundle = await build({
  entryPoints: [new URL("../src/App.tsx", import.meta.url).pathname],
  bundle: true, write: false, format: "esm", platform: "browser", jsx: "automatic",
  define: { "import.meta.env.DEV": "false" },
  plugins: [{ name: "app-route-fixture", setup(b) {
    b.onResolve({ filter: /.*/ }, (args) => args.kind === "entry-point" ? undefined : { path: args.path, namespace: "fixture" });
    b.onLoad({ filter: /.*/, namespace: "fixture" }, ({ path }) => {
      if (path === "react") return { contents: `
        export const useState = (v) => [typeof v === "function" ? v() : v, () => {}];
        export const useRef = (v) => ({current: v}); export const useEffect = () => {};` };
      if (path === "react/jsx-runtime") return { contents:
        'export const Fragment = "fragment"; export const jsx = (type, props) => ({type, props}); export const jsxs = jsx;' };
      if (path === "react-router-dom") return { contents: `
        export const Routes = "Routes", Route = "Route", Navigate = "Navigate", Link = "Link";
        export const useLocation = () => ({pathname: globalThis.__frunSetupRoute, search: "?approval_id=fixture"});
        export const useNavigate = () => () => {}; export const useParams = () => ({});` };
      if (path === "lucide-react") return { contents: 'export const Play = "Play", Power = "Power", RefreshCw = "RefreshCw";' };
      if (path.endsWith("/DataContext")) return { contents: `
        export const DataProvider = "DataProvider";
        export const useData = () => ({agents: [], error: null, backendDown: false, backendPollingPaused: false});` };
      if (path.endsWith("/agentIdentity")) return { contents: "export const agentRef = () => ''; export const findAgentByRef = () => null;" };
      if (path.endsWith("/format")) return { contents: "export const formatUptime = () => ''; export const formatBytes = () => '';" };
      if (path.endsWith("/api")) return { contents: "export const fetchDevBackendStatus = () => {}; export const startDevBackend = () => {}; export const stopDevBackend = () => {};" };
      if (path.endsWith("/useFont")) return { contents: "export const useFont = () => {};" };
      if (path.endsWith("/useTheme")) return { contents: "export const useTheme = () => {};" };
      if (path.endsWith("/useBackendStartMode")) return { contents: "export const useBackendStartMode = () => ({mode: 'binary'});" };
      if (path.endsWith("/WorkerApprovalPage")) return { contents: 'export const WorkerApprovalPage = "WorkerApprovalPage";' };
      return { contents: `export default ${JSON.stringify(path.split("/").at(-1))};` };
    });
  } }],
});
const { default: App } = await import(`data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0].text).toString("base64")}`);
function nodes(node) {
  if (Array.isArray(node)) return node.flatMap(nodes);
  if (!node || typeof node !== "object") return [];
  return [node, ...nodes(node.props?.children)];
}

test("FRUNSetup picker route keeps dashboard navigation visible", () => {
  try {
    globalThis.__frunSetupRoute = "/picker";
    const app = App();
    assert.equal(app.type, "DataProvider");
    const content = app.props.children.type();
    assert.ok(nodes(content).some((node) => node.type === "Sidebar"));
    const route = nodes(content).find((node) => node.type === "Route" && node.props.path === "/picker");
    assert.equal(route?.props.element.type, "PickerPage");
    globalThis.__frunSetupRoute = "/picker/approval";
    assert.equal(App().type, "WorkerApprovalPage");
    assert.equal(App().props.approvalID, "fixture");
  } finally {
    delete globalThis.__frunSetupRoute;
  }
});
