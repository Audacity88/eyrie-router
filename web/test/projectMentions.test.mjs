import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import test from "node:test";
import { build } from "esbuild";

const mocks = {
  react: `export const useState = (v) => globalThis.__mentionFixture.state(v); export const useEffect = () => {}; export const useCallback = (f) => f; export const useRef = (v) => ({current:v}); export const useMemo = (f) => f();`,
  "react/jsx-runtime": `export const jsx = (type,props) => ({type,props}); export const jsxs = jsx; export const Fragment = "fragment";`,
  "lucide-react": `export const Send = "icon";`,
  "./ChatPanel": `export const MessageRow = "message";`,
  "./chat/ChatError": `export const ChatError = "error";`,
  "./chat/StreamingIndicator": `export const StreamingIndicator = "streaming";`,
  "./chat/MessageHeader": `export const roleLabel = (r) => r; export const roleColor = () => "";`,
  "../lib/api": `export const fetchProjectChat = async () => []; export const projectChatStatus = async () => ({streaming:false}); export const stopProjectChat = async () => {}; export const streamProjectChat = () => { throw Error("unexpected dispatch during selection"); };`,
  "../lib/useAutoScroll": `export const useAutoScroll = () => ({ref:{current:null}});`,
  "../lib/DataContext": `export const useData = () => ({agents:[],instances:[],backendDown:false});`,
  "../lib/useAgentMetrics": `export const recordLatency = () => {}; export const recordUsage = () => {};`,
};
const bundle = await build({
  stdin: { contents: `export { ProjectChat } from "./src/components/ProjectChat.tsx"; export { projectMembers } from "./src/lib/agentNames.ts";`, resolveDir: fileURLToPath(new URL("../", import.meta.url)) },
  bundle:true, write:false, format:"esm", platform:"node", jsx:"automatic",
  plugins:[{name:"mention-fixtures",setup(build) {
    build.onResolve({filter:/.*/}, (args) => Object.hasOwn(mocks,args.path) ? {path:args.path,namespace:"fixture"} : undefined);
    build.onLoad({filter:/.*/,namespace:"fixture"}, (args) => ({contents:mocks[args.path]}));
  }}],
});
const { ProjectChat, projectMembers } = await import(`data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0].text).toString("base64")}`);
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

for (const collision of ["none", "display", "native", "role"]) {
for (const selection of ["click", "Enter", "Tab"]) {
  test(`mention autocomplete selects the second talon using ${selection} with ${collision} collision`, () => {
    const agents = [
      {name:"one",display_name:"First worker",instance_id:"discovered-one",alive:true},
      {name:"two",display_name:"Second worker",instance_id:"discovered-two",alive:true},
    ];
    if (collision === "display") agents[0].display_name = agents[1].display_name;
    if (collision === "native") agents[0].name = "second-worker";
    if (collision === "role") agents[1].display_name = "talon";
    const participants = projectMembers({role_agent_ids:agents.map(a => a.instance_id)}, [], agents);
    const slots = [];
    let cursor = 0;
    globalThis.__mentionFixture = {state(initial) {
      const i = cursor++;
      if (!(i in slots)) slots[i] = initial;
      return [slots[i],v => {slots[i] = typeof v === "function" ? v(slots[i]) : v;}];
    }};
    const render = () => {cursor = 0; return ProjectChat({projectId:"fixture-project",participants});};
    const textarea = tree => nodes(tree).find(n => n.type === "textarea");
    let tree = render();
    textarea(tree).props.onChange({target:{value:"hello @talon",style:{},scrollHeight:20}});
    tree = render();
    const choices = nodes(tree).filter(n => n.type === "button" && nodes(n).some(child => child.type === "span" && text(child).includes("talon")));
    assert.deepEqual(choices.map(n => text(n.props.children[0])), agents.map(a => a.display_name));
    if (selection === "click") {
      choices[1].props.onClick();
    } else {
      textarea(tree).props.onKeyDown({key:"ArrowDown",preventDefault(){}});
      tree = render();
      textarea(tree).props.onKeyDown({key:selection,preventDefault(){}});
    }
    tree = render();
    assert.equal(textarea(tree).props.value, collision === "none" ? "hello @second-worker " : "hello @discovered-two ");
    assert.equal(nodes(tree).some(n => n.type === "button" && text(n).includes("worker")), false);
  });
}
}
