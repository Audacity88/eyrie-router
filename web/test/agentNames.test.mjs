import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import ts from "typescript";
const moduleURL = source => `data:text/javascript;base64,${Buffer.from(source).toString("base64")}`;
const agentNamesURL = moduleURL(ts.transpileModule(
  await readFile(new URL("../src/lib/agentNames.ts", import.meta.url), "utf8"),
  {compilerOptions:{module:ts.ModuleKind.ESNext,target:ts.ScriptTarget.ES2020}},
).outputText);
const { agentDisplayNames, agentSubtitle, mentionHandle, projectMembers, captainCandidates, findProjectAgent, projectRoleInstances } = await import(agentNamesURL);

const dead = { name: "zeroclaw", display_name: "old", instance_id: "discovered-dead", framework: "zeroclaw", alive: false, commander_capable: true };
const live = { ...dead, display_name: "fable", instance_id: "discovered-live", alive: true };
const captain = { id: "managed-captain", name: "lead", display_name: "Lead", hierarchy_role: "captain", framework: "codex", status: "stopped" };

test("legacy captain names and sender labels prefer the live duplicate in either order", () => {
  for (const agents of [[dead, live], [live, dead]]) {
    assert.equal(findProjectAgent(agents, "zeroclaw"), live);
    const labels = agentDisplayNames(agents, []);
    assert.equal(labels.get("zeroclaw"), "fable");
    assert.equal(labels.get("discovered-live"), "fable");
    assert.equal(labels.get("discovered-dead"), "old");
  }
});

test("explicit instance IDs stay pinned to the chosen stopped runtime", () => {
  assert.equal(findProjectAgent([live, dead], "discovered-dead"), dead);
  assert.equal(findProjectAgent([dead, live], "discovered-live"), live);
  assert.equal(findProjectAgent([dead, live], "discovered-missing"), undefined);
});

test("a stopped duplicate cannot supply a display name to an unnamed live record", () => {
  const unnamed = { ...live, display_name: "" };
  assert.equal(agentDisplayNames([unnamed, dead], []).has("zeroclaw"), false);
  assert.equal(agentDisplayNames([unnamed, dead], []).get("discovered-live"), "zeroclaw");
});

test("managed names cannot overwrite a live discovered sender label", () => {
  const managed = { ...captain, name: "zeroclaw", display_name: "Managed" };
  const names = agentDisplayNames([live], [managed]);
  assert.equal(names.get("zeroclaw"), "fable");
  assert.equal(names.get(managed.id), "Managed");
});

test("captain choices require live commander capability and stable discovered identity", () => {
  const agents = [dead, live, { ...live, instance_id: "incapable", commander_capable: false }, { ...live, instance_id: undefined }];
  const candidates = captainCandidates([captain], agents);
  assert.deepEqual(candidates.map((c) => [c.orchestratorId, c.label, c.discovered]), [
    ["managed-captain", "Lead", false], ["discovered-live", "fable", true],
  ]);
});

test("same-name live runtimes remain separate stable-ID choices; managed duplicates are omitted", () => {
  const second = { ...live, instance_id: "discovered-second" };
  const provisioned = { ...live, instance_id: captain.id, name: captain.name };
  const candidates = captainCandidates([captain], [live, second, live, provisioned]);
  assert.deepEqual(candidates.map((c) => c.orchestratorId), [captain.id, live.instance_id, second.instance_id]);
});

test("role roster resolves instance IDs and legacy names, without the captain or unrelated talons", () => {
  const one = { id: "one-id", name: "one", hierarchy_role: "talon" };
  const two = { id: "two-id", name: "two", hierarchy_role: "talon" };
  const unrelated = { id: "other-id", name: "other", hierarchy_role: "talon" };
  const project = { orchestrator_id: captain.id, role_agent_ids: [captain.id, "one-id", "two"] };
  assert.deepEqual(projectRoleInstances(project, [captain, one, two, unrelated]), [one, two]);
});

test("mention choices resolve both inventories and deduplicate by runtime identity", () => {
  const talon = { id: "talon-id", name: "worker", display_name: "Worker" };
  const project = { orchestrator_id: live.instance_id, role_agent_ids: [live.instance_id, "zeroclaw", talon.id, talon.name] };
  assert.deepEqual(projectMembers(project, [talon], [dead, live]).map((m) => ({ id: m.route, name: m.display, role: m.role })), [
    { id: live.instance_id, name: "fable", role: "captain" }, { id: talon.id, name: "Worker", role: "talon" },
  ]);
});

test("mention choices require a stable ID and preserve distinct IDs with the same display label", () => {
  const other = { ...live, instance_id: "discovered-other" };
  const legacy = { name: "legacy", display_name: "Legacy", alive: true };
  const project = { role_agent_ids: [live.instance_id, other.instance_id, legacy.name] };
  assert.deepEqual(projectMembers(project, [], [live, other, legacy]).map((m) => ({ id: m.route, name: m.display, role: m.role })), [
    { id: live.instance_id, name: "fable", role: "talon" },
    { id: other.instance_id, name: "fable", role: "talon" },
  ]);
});

test("ambiguous live names refuse legacy captain lookup while stable sender labels stay distinct", () => {
  const second = { ...live, instance_id: "discovered-second", display_name: "other" };
  assert.equal(findProjectAgent([dead, live, second], "zeroclaw"), undefined);
  assert.equal(findProjectAgent([dead, live, second], second.instance_id), second);
  const labels = agentDisplayNames([dead, live, second], []);
  assert.equal(labels.has("zeroclaw"), false);
  assert.equal(labels.get(live.instance_id), "fable");
  assert.equal(labels.get(second.instance_id), "other");
});

test("ID/name collisions refuse captain lookup", () => {
  const collision = { ...live, name: live.instance_id, instance_id: "other" };
  assert.equal(findProjectAgent([live, collision], live.instance_id), undefined);
});

test("native sender aliases cannot overwrite another runtime's stable label", () => {
  const shadow = { ...live, name: live.instance_id, display_name: "Shadow", instance_id: "shadow-id" };
  const managed = { ...captain, name: live.instance_id, display_name: "Managed shadow" };
  for (const roster of [[live, shadow], [shadow, live]]) {
    const names = agentDisplayNames(roster, [managed]);
    assert.equal(names.get(live.instance_id), "fable");
    assert.equal(names.get(shadow.instance_id), "Shadow");
    assert.equal(names.get(managed.id), "Managed shadow");
  }
});

const agents = [
  {name:"native-captain", instance_id:"id-captain", display_name:"Captain A", framework:"codex", alive:true, status:{model:"model-a"}},
  {name:"native-worker", instance_id:"id-worker", display_name:"Riley", framework:"zeroclaw", alive:true},
];
const project = {id:"project", orchestrator_id:"id-captain", role_agent_ids:["id-worker","id-captain"]};

test("configured names supply one display name and mention handle while IDs remain distinct", () => {
  assert.equal(mentionHandle("  Captain   A  "), "captain-a");
  const members = projectMembers(project, [], agents);
  assert.deepEqual(members.map(m => [m.id,m.name,m.display,m.handle]), [
    ["id-captain","native-captain","Captain A","captain-a"],
    ["id-worker","native-worker","Riley","riley"],
  ]);
  assert.equal(members[0].subtitle,"codex · model-a");
  assert.equal(members[0].route,"id-captain");
  assert.equal(agentSubtitle("codex"),"codex");
});

test("generated handles survive the server parser's sentence punctuation rules", () => {
  for (const suffix of [".", ",", "!", "?", ";", ":", ".!?;:"]) {
    const handle = mentionHandle(`  Riley Jr${suffix}  `);
    assert.equal(handle, "riley-jr");
    assert.equal(handle.replace(/[.,!?;:]+$/, ""), handle);
  }
  const member = projectMembers(project, [], [{...agents[0],display_name:"."},agents[1]])[0];
  assert.equal(member.handle, "native-captain");
  assert.equal(member.display, ".");
});

test("managed display names override discovery without changing references", () => {
  const instances = [{id:"id-captain",name:"native-captain",display_name:"Captain B",framework:"codex",model:"configured-model",status:"running"}];
  const member = projectMembers(project,instances,agents)[0];
  assert.equal(member.display,"Captain B");
  assert.equal(member.handle,"captain-b");
  assert.equal(member.id,"id-captain");
  assert.equal(agentDisplayNames(agents,instances).get("native-captain"),"Captain B");
});

test("ambiguous native names are omitted and display names never resolve project references", () => {
  const duplicates = agents.map(a => ({...a,name:"same-native",display_name:"Same Display"}));
  assert.equal(agentDisplayNames(duplicates,[]).has("same-native"),false);
  assert.equal(agentDisplayNames(duplicates,[]).get("id-captain"),"Same Display");
  assert.deepEqual(projectMembers({...project,orchestrator_id:"same-native",role_agent_ids:[]},[],duplicates),[]);
  assert.deepEqual(projectMembers({...project,orchestrator_id:"Captain A",role_agent_ids:[]},[],agents),[]);
});

test("stable project references retain both members sharing a native name", () => {
  const duplicates = agents.map(a => ({...a,name:"default"}));
  for (const managed of [false, true]) {
    const instances = managed ? duplicates.map(a => ({id:a.instance_id,name:a.name,display_name:a.display_name,framework:a.framework,status:"running"})) : [];
    const members = projectMembers(project,instances,duplicates);
    assert.deepEqual(members.map(m => [m.id,m.route,m.display,m.handle]), [
      ["id-captain","id-captain","Captain A","captain-a"],
      ["id-worker","id-worker","Riley","riley"],
    ]);
    assert.equal(members[0].subtitle,"codex · model-a");
    assert.equal(members[1].subtitle,"zeroclaw");
  }
});

test("bound roster IDs and approved aliases select runtime IDs without native-name guesses", () => {
  const duplicates = agents.map(a => ({...a,name:"default"}));
  const bindings = duplicates.map((a,i) => ({agent_id:`bound-${i}`,runtime_instance_id:a.instance_id,runtime_alias:a.name,runtime:a.framework,author_aliases:[`approved-${i}`]}));
  for (const ref of ["bound-1","APPROVED-1","id-worker"]) {
    const boundProject = {...project,orchestrator_id:"bound-0",role_agent_ids:[ref,"bound-1"],target_bindings:bindings};
    const members = projectMembers(boundProject,[],duplicates);
    assert.deepEqual(members.map(m => [m.id,m.route,m.display]), [
      ["bound-0","id-captain","Captain A"], [ref,"id-worker","Riley"],
    ]);
    const shadow = {...agents[0],name:"id-worker",instance_id:"unrelated-runtime"};
    assert.equal(projectMembers(boundProject,[],[shadow,...duplicates]).length,2);
  }
  const ambiguousBindings = bindings.map(b => ({...b,author_aliases:["approved"]}));
  assert.deepEqual(projectMembers({...project,orchestrator_id:"approved",role_agent_ids:[],target_bindings:ambiguousBindings},[],duplicates),[]);
  const shadow = {...agents[0],name:"id-worker",instance_id:"unrelated-runtime"};
  assert.equal(projectMembers(project,[],[shadow,...duplicates]).length,1,"legacy ID/name collision refuses the worker");
});

async function loadProjectChat() {
  const source = await readFile(new URL("../src/components/ProjectChat.tsx",import.meta.url),"utf8");
  const compiled = ts.transpileModule(source, {compilerOptions:{module:ts.ModuleKind.ESNext,jsx:ts.JsxEmit.ReactJSX}}).outputText;
  const overrides = {
    "../lib/agentNames": agentNamesURL,
    react: moduleURL(`export const useState = initial => {const i=globalThis.__nameState++;return [i===1?globalThis.__nameInput:i===10?true:i===11?globalThis.__nameFilter:initial,value=>{globalThis.__nameUpdates.set(i,value)}]};
      export const useEffect=()=>{};export const useRef=initial=>({current:initial});export const useCallback=fn=>fn;export const useMemo=fn=>fn();`),
    "../lib/DataContext": moduleURL(`export const useData=()=>({agents:globalThis.__nameAgents,instances:[],backendDown:false});`),
    "../lib/api": moduleURL(`export const fetchProjectChat=()=>{},streamProjectChat=()=>{},stopProjectChat=()=>{},projectChatStatus=()=>{};`),
    "../lib/useAutoScroll": moduleURL(`export const useAutoScroll=()=>({ref:{current:null}});`),
    "../lib/useAgentMetrics": moduleURL(`export const recordLatency=()=>{},recordUsage=()=>{};`),
    "./ChatPanel": moduleURL(`export const MessageRow=()=>null;`),
    "./NativeApprovals": moduleURL(`export const NativeApprovals=()=>null;`),
    "./chat/ChatError": moduleURL(`export const ChatError=()=>null;`),
    "./chat/StreamingIndicator": moduleURL(`export const StreamingIndicator=()=>null;`),
    "./chat/MessageHeader": moduleURL(`export const roleLabel=()=>"",roleColor=()=>"";`),
  };
  return import(moduleURL(compiled.replace(/from "([^"]+)"/g,(_,name)=>{
    const target=overrides[name] || (name.startsWith(".")?new URL(`../src/components/${name}.ts`,import.meta.url).href:import.meta.resolve(name));
    return `from ${JSON.stringify(target)}`;
  })));
}
function visit(node) {
  if(Array.isArray(node))return node.flatMap(visit);
  if(!node?.props)return [];
  return [node,...visit(node.props.children)];
}
test("actual @-list click and keyboard insert the configured handle", async () => {
  for (const [display,filter,handle,sharedNative] of [["Captain A","cap","captain-a",false],["Riley Jr.","riley","riley-jr",false],["Captain A","","captain-a",true]]) {
    const roster = [{...agents[0],display_name:display},agents[1]].map(a => sharedNative ? {...a,name:"default"} : a);
    globalThis.__nameAgents=roster;
    globalThis.__nameInput=`@${filter}`;
    globalThis.__nameFilter=filter;
    globalThis.__nameState=0;
    globalThis.__nameUpdates=new Map();
    const {ProjectChat}=await loadProjectChat();
    const tree=ProjectChat({projectId:"project",participants:projectMembers(project,[],roster)});
    const nodes=visit(tree);
    const option=nodes.find(node=>node.type==="button" && visit(node).some(child=>child.props.children===display));
    assert.ok(option,"configured name appears in @-list");
    if (sharedNative) {
      const options = nodes.filter(node=>node.type==="button" && ["id-captain","id-worker"].includes(node.key));
      assert.deepEqual(options.map(node=>node.key),["id-captain","id-worker"],"both mention rows have distinct stable keys");
    }
    option.props.onClick();
    assert.equal(globalThis.__nameUpdates.get(1),`@${handle} `);
    globalThis.__nameUpdates.clear();
    const input=nodes.find(node=>node.type==="textarea");
    input.props.onKeyDown({key:"Enter",shiftKey:false,preventDefault(){}});
    assert.equal(globalThis.__nameUpdates.get(1),`@${handle} `);
  }
});

test("captain cards, hierarchy and start actions retain stable IDs with shared names", async () => {
  const source = await readFile(new URL("../src/components/ProjectDetail.tsx", import.meta.url), "utf8");
  const compiled = ts.transpileModule(source, {compilerOptions:{module:ts.ModuleKind.ESNext,jsx:ts.JsxEmit.ReactJSX}}).outputText;
  const blank = moduleURL(`export const SetCaptainDialog=()=>null, AddAgentDialog=()=>null, ProjectChat=()=>null, ProjectHierarchy=()=>null;`);
  const overrides = {
    "../lib/agentNames": agentNamesURL,
    react: moduleURL(`export const useState=initial=>[initial,()=>{}];export const useEffect=()=>{};
      export const useRef=initial=>({current:initial===false?true:initial});export const useCallback=fn=>fn;`),
    "react-router-dom": moduleURL(`export const useParams=()=>({id:"project"});export const useNavigate=()=>path=>globalThis.__nameNav.push(path);`),
    "../lib/agentIdentity": moduleURL(ts.transpileModule(
      await readFile(new URL("../src/lib/agentIdentity.ts", import.meta.url), "utf8"),
      {compilerOptions:{module:ts.ModuleKind.ESNext,target:ts.ScriptTarget.ES2020}},
    ).outputText),
    "../lib/DataContext": moduleURL(`export const useData=()=>globalThis.__nameData;`),
    "../lib/api": moduleURL(`export const deleteProject=()=>{},resetProject=()=>{},createReviewTask=()=>{},fetchReviewTasks=()=>{},runReviewTask=()=>{},fetchReviewTaskArtifacts=()=>{},updateProject=()=>{};
      export const agentAction=async(id,action)=>{globalThis.__nameActions.push([id,action]);throw new Error("fixture stops polling")};export const instanceAction=agentAction;
      export const launchProjectTarget=async(project,id)=>{globalThis.__nameActions.push([project,id,"launch"]);throw new Error("binding rejected")};`),
    "./CaptainActionPanel": moduleURL(`export default ()=>null;`), "./SetCaptainDialog": blank, "./AddAgentDialog": blank, "./ProjectChat": blank, "./ProjectHierarchy": blank,
  };
  const {default: ProjectDetail} = await import(moduleURL(compiled.replace(/from "([^"]+)"/g, (_, name) => {
    const target = overrides[name] || (name.startsWith(".") ? new URL(`../src/components/${name}.ts`, import.meta.url).href : import.meta.resolve(name));
    return `from ${JSON.stringify(target)}`;
  })));
  const roster = agents.map((agent, i) => ({...agent, name:"same-native", display_name:"Same Display", instance_id:`id-${i}`, alive:false}));
  for (const [managed,boundRef] of [[true,"bound-captain"],[false,"bound-captain"],[true,"APPROVED-CAPTAIN"],[false,"id-0"],[true,null],[false,null]]) {
    const bound = !!boundRef;
    const shadow = {...roster[1], name:"id-0", instance_id:"shadow-id"};
    globalThis.__nameNav = [];
    globalThis.__nameActions = [];
    globalThis.__nameData = {
      agents:bound ? [shadow,...roster] : roster, projects:[{...project,orchestrator_id:boundRef || "id-0",role_agent_ids:[],target_bindings:bound ? [{agent_id:"bound-captain",runtime_instance_id:"id-0",runtime_alias:"same-native",runtime:"codex",author_aliases:["approved-captain"],machine_id:"foreign-machine",origin:"discovered",model_mapping:{state:"unmapped"}}] : []}],
      instances:managed ? [{id:"id-0",name:"same-native",display_name:"Same Display",framework:"codex",model:"model-a",project_id:bound ? "other-project" : "project",status:"stopped"}] : [],
      loading:false, backendDown:false, refresh:()=>{},
    };
    const nodes = visit(ProjectDetail());
    const hierarchy = nodes.find(node => node.props.captain);
    assert.equal(hierarchy.props.captain.name, "Same Display");
    hierarchy.props.captain.onClick();
    if (managed) {
      nodes.find(node => node.props.instance?.id === "id-0").props.onClick();
      assert.deepEqual(globalThis.__nameNav, ["/agents/id-0/chat", "/agents/id-0/chat"]);
    } else {
      assert.deepEqual(globalThis.__nameNav, ["/agents/id-0/chat"]);
    }
    const start = nodes.find(node => node.type === "button" && node.props.children === "start");
    assert.ok(start, "stopped captain offers a start action");
    await start.props.onClick();
    assert.deepEqual(globalThis.__nameActions, bound ? [["project", "bound-captain", "launch"]] : [["id-0", "start"]], "rejected bound launch never falls back to a generic start");
    assert.ok(nodes.some(node => node.type === "span" && node.props.children === "Same Display"));

    // The bulk action must retain bindings for captain and worker alike.
    const data = globalThis.__nameData;
    data.instances.push({id:"id-1",name:"same-native",framework:"zeroclaw",project_id:"project",hierarchy_role:"talon",status:"stopped"});
    data.projects[0].role_agent_ids = ["id-1"];
    data.projects[0].target_bindings.push({agent_id:"bound-worker",runtime_instance_id:"id-1",runtime_alias:"same-native",runtime:"zeroclaw"});
    globalThis.__nameActions = [];
    const all = visit(ProjectDetail()).find(node => node.type === "button" && node.props.children === "start all");
    assert.ok(all);
    await all.props.onClick();
    assert.deepEqual(globalThis.__nameActions, [bound ? ["project", "bound-captain", "launch"] : ["id-0", "start"], ["project", "bound-worker", "launch"]]);

    data.projects[0].target_bindings.push({...data.projects[0].target_bindings.at(-1),agent_id:"ambiguous-worker"});
    globalThis.__nameActions = [];
    const worker = visit(ProjectDetail()).filter(node => node.type === "button" && node.props.children === "start")[1];
    await worker.props.onClick();
    assert.deepEqual(globalThis.__nameActions, [], "ambiguous bindings cannot pick an arbitrary target or start generically");
  }
});

test("target launch API encodes binding IDs and preserves server refusals", async () => {
  const source = await readFile(new URL("../src/lib/api.ts", import.meta.url), "utf8");
  const compiled = ts.transpileModule(source, {compilerOptions:{module:ts.ModuleKind.ESNext}}).outputText;
  const sseURL = moduleURL(ts.transpileModule(
    await readFile(new URL("../src/lib/sse.ts", import.meta.url), "utf8"),
    {compilerOptions:{module:ts.ModuleKind.ESNext}},
  ).outputText);
  const {launchProjectTarget} = await import(moduleURL(compiled.replace('from "./sse"', `from ${JSON.stringify(sseURL)}`)));
  const originalFetch = globalThis.fetch;
  const calls = [];
  try {
    globalThis.fetch = async (url, init) => {
      calls.push([url, init.method]);
      return new Response(JSON.stringify({error:"target belongs to another machine"}), {status:409});
    };
    await assert.rejects(launchProjectTarget("project /", "bound /"), {message:"target belongs to another machine",status:409});
    assert.deepEqual(calls, [["/api/projects/project%20%2F/targets/bound%20%2F/launch", "POST"]]);
    globalThis.fetch = async () => new Response("{}", {status:200});
    await launchProjectTarget("project", "bound");
  } finally {
    globalThis.fetch = originalFetch;
  }
});
