import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import ts from "typescript";
import { renderToStaticMarkup } from "react-dom/server";

const moduleURL = (source) => `data:text/javascript;base64,${Buffer.from(source).toString("base64")}`;
const reactURL = import.meta.resolve("react");
// Load actual TS/TSX modules in memory, substituting only app/browser state.
async function loadModule(path, overrides = {}) {
  const url = new URL(path, import.meta.url);
  const source = await readFile(url, "utf8");
  const compiled = ts.transpileModule(source, {
    fileName: url.pathname,
    compilerOptions: { module: ts.ModuleKind.ESNext, jsx: ts.JsxEmit.ReactJSX },
  }).outputText.replace(/from "([^"]+)"/g, (_, specifier) => {
    const target = overrides[specifier] || (specifier.startsWith(".") ? new URL(`${specifier}.ts`, url).href : import.meta.resolve(specifier));
    return `from ${JSON.stringify(target)}`;
  });
  return import(moduleURL(compiled));
}

const metrics = await loadModule("../src/lib/useAgentMetrics.ts");
const agents = [
  { name: "zeroclaw", display_name: "Same Name", instance_id: "discovered-one", framework: "zeroclaw", alive: true, port: 42617 },
  { name: "zeroclaw", display_name: "Same Name", instance_id: "discovered-two", framework: "zeroclaw", alive: true, port: 42618 },
];
const metric = (latencies, totalCost = 0, lastUpdated = "2026-10-01") => ({ latencies, inputTokens: [10], outputTokens: [20], totalCost, lastUpdated });
function storage(initial = {}) {
  const entries = new Map([["eyrie-agent-metrics", JSON.stringify(initial)]]);
  globalThis.localStorage = { getItem: key => entries.get(key) ?? null, setItem: (key, value) => entries.set(key, value), removeItem: key => entries.delete(key) };
}

test("metric writers merge legacy records once and normalize both route forms", () => {
  const unique = [agents[0]];
  storage({ zeroclaw: metric([100], 1), "discovered-one": metric([200], 2, "2026-10-02") });
  assert.deepEqual(metrics.readMetrics(unique)["discovered-one"].latencies, [100, 200]);
  metrics.recordLatency("zeroclaw", 300, unique);
  metrics.recordUsage("discovered-one", 30, 40, 0.5, unique);
  const got = metrics.readMetrics(unique);
  assert.equal(got.zeroclaw, undefined);
  assert.deepEqual(got["discovered-one"].latencies, [100, 200, 300]);
  assert.deepEqual(got["discovered-one"].inputTokens, [10, 10, 30]);
  assert.equal(got["discovered-one"].totalCost, 3.5);
  assert.deepEqual(metrics.readMetrics(unique), got);
  assert.equal(metrics.latencyPercentiles("discovered-one").p90, 300);
});

test("ambiguous old metric names are not attributed to either instance", () => {
  storage({ zeroclaw: metric([999], 9) });
  metrics.recordLatency("zeroclaw", 100, agents);
  metrics.recordLatency("discovered-one", 100, agents);
  metrics.recordLatency("discovered-two", 200, agents);
  const got = metrics.readMetrics(agents);
  assert.deepEqual(got.zeroclaw.latencies, [999]);
  assert.deepEqual(got["discovered-one"].latencies, [100]);
  assert.deepEqual(got["discovered-two"].latencies, [200]);
});

const router = moduleURL(`import {createElement} from ${JSON.stringify(reactURL)};
  export const Link = ({to, children, ...props}) => createElement("a", {...props, href:to}, children);
  export const useParams = () => ({id:"zeroclaw"});
  export const useNavigate = () => path => globalThis.__identityNav.push(path);`);
const appState = moduleURL(`export const useData = () => ({agents:globalThis.__identityAgents, loading:false, backendDown:false, refresh:()=>{}});`);

test("comparison JSX reads stable metrics and links both duplicate names", async () => {
  globalThis.__identityAgents = agents;
  globalThis.__identityMetrics = metrics;
  storage({ "discovered-one": metric([123], 1), "discovered-two": metric([456], 2) });
  const { default: Compare } = await loadModule("../src/components/AgentCompare.tsx", {
    "react-router-dom": router, "../lib/DataContext": appState,
    "../lib/useAgentMetrics": moduleURL(`export const useAgentMetrics = agents => ({metrics:globalThis.__identityMetrics.readMetrics(agents), reset:()=>{}});
      export const latencyPercentiles = name => globalThis.__identityMetrics.latencyPercentiles(name);`),
    "../lib/useLatencyThresholds": moduleURL(`export const useLatencyThresholds = () => ({thresholds:{warn:12000,error:24000}}); export const latencyColor = () => "";`),
  });
  const html = renderToStaticMarkup(Compare());
  for (const fragment of ['href="/agents/discovered-one"', 'href="/agents/discovered-two"', "123ms", "456ms", "$1.0000", "$2.0000"]) assert.ok(html.includes(fragment), fragment);
});

test("framework table and newly created instance links select stable IDs", async () => {
  globalThis.__identityAgents = agents;
  globalThis.__identityNav = [];
  globalThis.__identityState = 0;
  const hooks = moduleURL(`export const useState = initial => {const index=globalThis.__identityState++; return [index === 0 ? {name:"ZeroClaw", installed:true, configured:true, config_fields:[]} : index === 8 ? true : initial, ()=>{}];};
    export const useRef = initial => ({current:initial}); export const useEffect = ()=>{}; export const useCallback = fn => fn;`);
  const blank = moduleURL(`export default () => null; export const AddAgentDialog = () => null;`);
  const icons = moduleURL(`export const ArrowLeft=()=>null, ExternalLink=()=>null, Download=()=>null, Settings=()=>null, Terminal=()=>null, RefreshCw=()=>null, ChevronRight=()=>null, Search=()=>null, Trash2=()=>null, RotateCcw=()=>null, Plus=()=>null;`);
  const { default: Framework } = await loadModule("../src/components/FrameworkDetail.tsx", {
    "react": hooks, "react-router-dom": router, "lucide-react": icons, "../lib/DataContext": appState,
    "../lib/api": moduleURL(`export const getFrameworkDetail = async () => ({});`),
    "./Terminal": blank, "./ConfigFieldsForm": blank, "./AddAgentDialog": blank, "./BackendStoppedState": blank,
  });
  function visit(node) {
    if (Array.isArray(node)) return node.flatMap(visit);
    if (!node?.props) return [];
    return [node, ...visit(node.props.children)];
  }
  const nodes = visit(Framework());
  const rows = nodes.filter(node => node.type === "tr" && node.props.onClick);
  assert.equal(rows.length, 2);
  rows.forEach(row => row.props.onClick());
  assert.deepEqual(globalThis.__identityNav, ["/agents/discovered-one/chat", "/agents/discovered-two/chat"]);
  assert.notEqual(rows[0].key, rows[1].key);
  const dialog = nodes.find(node => node.props.onCreated);
  assert.ok(dialog, "new agent dialog");
  dialog.props.onCreated({id:"new-instance", name:"zeroclaw"});
  assert.equal(globalThis.__identityNav.at(-1), "/agents/new-instance/chat");
});

test("active project stream records a newly provisioned participant before roster refresh", async () => {
  storage();
  globalThis.__identityAgents = [agents[0]];
  globalThis.__identityState = 0;
  globalThis.__identityMetrics = metrics;
  const hooks = moduleURL(`export const useState = initial => [globalThis.__identityState++ === 1 ? "start" : initial, ()=>{}];
    export const useRef = initial => ({current:initial}); export const useEffect = ()=>{};
    export const useCallback = fn => fn; export const useMemo = fn => fn();`);
  const blank = moduleURL(`export const MessageRow=()=>null, ChatError=()=>null, StreamingIndicator=()=>null;`);
  const { ProjectChat } = await loadModule("../src/components/ProjectChat.tsx", {
    "react": hooks,
    "lucide-react": moduleURL(`export const Send = () => null;`),
    "../lib/DataContext": moduleURL(`export const useData = () => ({agents:globalThis.__identityAgents, instances:[], backendDown:false});`),
    "../lib/api": moduleURL(`export const fetchProjectChat=async()=>[], stopProjectChat=()=>{}, projectChatStatus=()=>{};
      export const streamProjectChat = (_project, _text, callback) => {globalThis.__identityStream=callback; return {abort(){}};};`),
    "../lib/useAgentMetrics": moduleURL(`export const recordLatency = (...args) => globalThis.__identityMetrics.recordLatency(...args);
      export const recordUsage = (...args) => globalThis.__identityMetrics.recordUsage(...args);`),
    "../lib/useAutoScroll": moduleURL(`export const useAutoScroll=()=>({ref:{current:null}});`),
    "./ChatPanel": blank, "./chat/ChatError": blank, "./chat/StreamingIndicator": blank,
    "./NativeApprovals": moduleURL(`export const NativeApprovals=()=>null;`),
    "./chat/MessageHeader": moduleURL(`export const roleLabel=()=>"", roleColor=()=>"";`),
  });
  function visit(node) {
    if (Array.isArray(node)) return node.flatMap(visit);
    if (!node?.props) return [];
    return [node, ...visit(node.props.children)];
  }
  const tree = ProjectChat({projectId:"project", participants:[]});
  const input = visit(tree).find(node => node.type === "textarea");
  input.props.onKeyDown({key:"Enter", shiftKey:false, preventDefault(){}});
  assert.equal(typeof globalThis.__identityStream, "function");
  // The new worker does not exist in either the initial or current UI roster.
  const sender = {type:"agent_event", sender:"new-worker", sender_instance_id:"new-instance", role:"talon"};
  try {
    globalThis.__identityStream({...sender, event:{type:"delta", content:"reply"}});
    globalThis.__identityStream({...sender, event:{type:"done", input_tokens:30, output_tokens:40, cost_usd:0.5}});
  } finally {
    globalThis.__identityStream({type:"done"}); // Cancel the component's response timer.
  }
  const got = metrics.readMetrics([...agents, {name:"new-worker", instance_id:"new-instance"}]);
  assert.equal(got["new-instance"].latencies.length, 1);
  assert.deepEqual(got["new-instance"].inputTokens, [30]);
  assert.deepEqual(got["new-instance"].outputTokens, [40]);
  assert.equal(got["new-instance"].totalCost, 0.5);
  assert.equal(got["new-worker"], undefined);
});
