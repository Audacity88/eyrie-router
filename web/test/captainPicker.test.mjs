import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { fileURLToPath } from "node:url";
import test from "node:test";
import { build } from "esbuild";

// Run the real picker handlers with fixture inventories, hooks and APIs.
const mocks = {
  react: `export const useState = (v) => globalThis.__cpFixture.state(v); export const useEffect = () => {}; export const useCallback = (f) => f; export const useRef = (v) => ({current:v});`,
  "react/jsx-runtime": `export const jsx = (type,props) => ({type,props}); export const jsxs = jsx; export const Fragment = "fragment";`,
  "react-router-dom": `export const useNavigate = () => () => {};`,
  "lucide-react": `export const Plus = "icon", RefreshCw = "icon", Briefcase = "icon", ChevronRight = "icon";`,
  "../lib/useInstalledFrameworks": `export const useInstalledFrameworks = () => ({frameworks:[],loading:false});`,
  "../lib/DataContext": `export const useData = () => ({});`,
  "../lib/api": `export const fetchInstances = async () => globalThis.__cpFixture.inventory; export const fetchAgents = async () => [];
    export const createInstance = async () => { throw Error("unexpected provisioning"); };
    export const createProject = async () => ({id:"fixture-project"});
    export const updateProject = async (id,body) => { globalThis.__cpFixture.saved.push({id,body}); };
    export const streamCaptainBriefing = () => {}; export const instanceAction = async (id) => { globalThis.__cpFixture.inventory = globalThis.__cpFixture.inventory.map(i => i.id === id ? {...i,status:"running"} : i); }; export const deleteInstance = () => {};`,
};
const bundle = await build({
  stdin: { contents: `export { SetCaptainDialog } from "./src/components/SetCaptainDialog.tsx"; export { CreateProjectDialog } from "./src/components/ProjectListPage.tsx";`, resolveDir: fileURLToPath(new URL("../", import.meta.url)) },
  bundle:true, write:false, format:"esm", platform:"node", jsx:"automatic",
  plugins:[{name:"picker-fixtures",setup(build) {
    build.onResolve({filter:/.*/}, (args) => Object.hasOwn(mocks,args.path) ? {path:args.path,namespace:"fixture"} : undefined);
    build.onLoad({filter:/.*/,namespace:"fixture"}, (args) => ({contents:mocks[args.path]}));
    build.onLoad({filter:/ProjectListPage\.tsx$/}, async (args) => ({contents:await readFile(args.path,"utf8") + "\nexport { CreateProjectDialog };",loader:"tsx"}));
  }}],
});
const {SetCaptainDialog,CreateProjectDialog} = await import(`data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0].text).toString("base64")}`);
const live = {name:"zeroclaw",display_name:"fable",instance_id:"discovered-live",framework:"zeroclaw",alive:true,commander_capable:true};
function fixture(instances = [], agents = [live,{...live,alive:false,instance_id:"discovered-dead"}]) {
  let cursor=0, arrays=0;
  const slots=[];
  const value={saved:[],inventory:instances,reset:() => {cursor=0;},state(initial) {
    const i=cursor++;
    if (!(i in slots)) {
      if (Array.isArray(initial)) slots[i]=arrays++ === 0 ? instances : agents;
      else slots[i]=initial === "create" ? "existing" : initial === 1 ? 2 : initial;
    }
    return [slots[i],(v) => {slots[i]=typeof v === "function" ? v(slots[i]) : v;}];
  }};
  globalThis.__cpFixture=value;
  return value;
}
function nodes(tree) {
  if (Array.isArray(tree)) return tree.flatMap(nodes);
  if (!tree || typeof tree !== "object") return [];
  return [tree,...nodes(tree.props?.children)];
}
function text(tree) {
  if (Array.isArray(tree)) return tree.map(text).join("");
  if (!tree || typeof tree === "boolean") return "";
  return typeof tree === "object" ? text(tree.props?.children) : String(tree);
}
const buttons=(tree) => nodes(tree).filter((n) => n.type === "button");

test("set-captain picker labels a discovered agent and saves its stable ID",async () => {
  const f=fixture();
  const tree=SetCaptainDialog({projectId:"fixture-project",projectName:"Fixture",onDone(){},onClose(){}});
  const choices=buttons(tree).filter((b) => text(b).includes("fable"));
  assert.equal(choices.length,1);
  assert.match(text(choices[0]),/discovered/);
  await choices[0].props.onClick();
  assert.deepEqual(f.saved,[{id:"fixture-project",body:{orchestrator_id:"discovered-live"}}]);
});

test("create-project picker carries the discovered ID through selection and saving",async () => {
  const f=fixture();
  const props={onCreated(){},onClose(){}};
  let tree=CreateProjectDialog(props);
  const choices=buttons(tree).filter((b) => text(b).includes("fable"));
  assert.equal(choices.length,1);
  assert.match(text(choices[0]),/discovered/);
  choices[0].props.onClick();
  f.reset();
  tree=CreateProjectDialog(props);
  const save=buttons(tree).find((b) => text(b) === "create project");
  assert.equal(save.props.disabled,false);
  await save.props.onClick();
  assert.deepEqual(f.saved,[{id:"fixture-project",body:{orchestrator_id:"discovered-live"}}]);
});


test("starting a managed captain preserves the inventory that excludes managed talons from discovered choices",async () => {
  const captain = {id:"managed-lead",name:"lead",display_name:"Lead",framework:"codex",hierarchy_role:"captain",status:"stopped"};
  const worker = {id:"managed-worker",name:"worker",display_name:"Worker",framework:"codex",hierarchy_role:"talon",status:"running"};
  const managedWorker = {...live,instance_id:worker.id,name:worker.name,display_name:worker.display_name,framework:"codex"};
  const f = fixture([captain,worker],[live,managedWorker]);
  const props = {onCreated(){},onClose(){}};
  let tree = CreateProjectDialog(props);
  assert.equal(buttons(tree).some(b => text(b).includes("Worker")),false);
  const start = buttons(tree).find(b => text(b) === "start");
  assert.ok(start);
  await start.props.onClick();
  f.reset();
  tree = CreateProjectDialog(props);
  assert.equal(buttons(tree).some(b => text(b).includes("Worker")),false);
  assert.equal(buttons(tree).some(b => text(b).includes("fable")),true);
});
