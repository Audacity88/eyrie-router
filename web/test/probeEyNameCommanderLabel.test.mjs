import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import ts from "typescript";
import { renderToStaticMarkup } from "react-dom/server";
import { projectMembers } from "../src/lib/agentNames.ts";

const moduleURL = source => `data:text/javascript;base64,${Buffer.from(source).toString("base64")}`;
async function loadModule(path, overrides = {}) {
  const url = new URL(path, import.meta.url);
  const source = await readFile(url, "utf8");
  const compiled = ts.transpileModule(source, {
    fileName: url.pathname,
    compilerOptions: { module: ts.ModuleKind.ESNext, jsx: ts.JsxEmit.ReactJSX },
  }).outputText.replace(/from "([^"]+)"/g, (_, name) => {
    const target = overrides[name] || (name.startsWith(".") ? new URL(`${name}.ts`, url).href : import.meta.resolve(name));
    return `from ${JSON.stringify(target)}`;
  });
  return import(moduleURL(compiled));
}

const header = await loadModule("../src/components/chat/MessageHeader.tsx");
const { MessageRow } = await loadModule("../src/components/chat/MessageRow.tsx", {
  "./MessageHeader": moduleURL(`export const roleLabel=${header.roleLabel.toString()}; export const roleColor=()=>"";`),
  "./ToolCallCard": moduleURL(`export const ToolRunCard=()=>null; export const groupPartsIntoRuns=()=>[];`),
});
const { ProjectChat } = await loadModule("../src/components/ProjectChat.tsx", {
  react: moduleURL(`export const useState=initial=>{const index=globalThis.__commanderLabelState++; return [globalThis.__commanderLabelOverrides.has(index)?globalThis.__commanderLabelOverrides.get(index):initial,()=>{}]};
    export const useEffect=()=>{}; export const useRef=initial=>({current:initial}); export const useCallback=fn=>fn; export const useMemo=fn=>fn();`),
  "../lib/DataContext": moduleURL(`export const useData=()=>globalThis.__commanderLabelData;`),
  "../lib/api": moduleURL(`export const fetchProjectChat=()=>{},streamProjectChat=()=>{},stopProjectChat=()=>{},projectChatStatus=()=>{};`),
  "../lib/useAutoScroll": moduleURL(`export const useAutoScroll=()=>({ref:{current:null}});`),
  "../lib/useAgentMetrics": moduleURL(`export const recordLatency=()=>{},recordUsage=()=>{};`),
  "./ChatPanel": moduleURL(`export const MessageRow=props=>globalThis.__commanderLabelMessageRow(props);`),
  "./NativeApprovals": moduleURL(`export const NativeApprovals=()=>null;`),
  "./chat/ChatError": moduleURL(`export const ChatError=()=>null;`),
  "./chat/StreamingIndicator": moduleURL(`export const StreamingIndicator=()=>null;`),
  "./chat/MessageHeader": moduleURL(`export const roleLabel=${header.roleLabel.toString()}; export const roleColor=()=>"";`),
});
globalThis.__commanderLabelMessageRow = MessageRow;

function visit(node) {
  if (Array.isArray(node)) return node.flatMap(visit);
  if (!node?.props) return [];
  return [node, ...visit(node.props.children)];
}
const message = (id, sender, role) => ({ id, sender, role, content: id, timestamp: "2026-10-11T00:00:00Z" });
const trigger = message("commander-trigger", "eyrie", "commander");
const system = message("system-note", "eyrie", "system");

function renderChat({ nativeName = "eyrie", runtimeID = "id-captain", messages = [trigger, system], streaming } = {}) {
  const agent = { name: nativeName, instance_id: runtimeID, display_name: "Captain A", framework: "codex", alive: true, status: { model: "model-a" } };
  const instance = { id: runtimeID, name: nativeName, display_name: "Captain A", framework: "codex", model: "model-a", status: "running" };
  const participants = projectMembers({ id: "project", orchestrator_id: runtimeID, role_agent_ids: [] }, [instance], [agent]);
  globalThis.__commanderLabelData = { agents: [agent], instances: [instance], backendDown: false };
  globalThis.__commanderLabelState = 0;
  globalThis.__commanderLabelOverrides = new Map([[0, messages]]);
  if (streaming) {
    for (const [index, value] of [[2, true], [4, streaming.sender], [5, streaming.role], [8, [{ kind: "text", content: "reply" }]]]) {
      globalThis.__commanderLabelOverrides.set(index, value);
    }
  }
  return visit(ProjectChat({ projectId: "project", participants }));
}
const rows = nodes => nodes.filter(node => node.props.msg).map(node => node.props.msg);
const streamingHeader = nodes => nodes.find(node => node.props.parts && node.props.header)?.props.header;

test("commander triggers and system notes cannot borrow an agent's visible name or subtitle", () => {
  for (const identity of [{ nativeName: "eyrie" }, { nativeName: "native-captain", runtimeID: "eyrie" }]) {
    const messages = rows(renderChat(identity));
    assert.deepEqual(messages.map(msg => [msg.id, msg.display_name, msg.display_subtitle]), [
      [trigger.id, undefined, undefined], [system.id, undefined, undefined],
    ]);
    for (const msg of messages) {
      const html = renderToStaticMarkup(MessageRow({ msg, expanded: true }));
      assert.match(html, /eyrie:/);
      assert.doesNotMatch(html, /Captain A|codex|model-a/);
    }
  }
});

test("saved and streaming participant replies still use configured names and subtitles", () => {
  for (const [sender, role] of [["eyrie", "captain"], ["eyrie", "talon"], ["id-captain", "captain"], ["id-captain", "commander"], ["id-captain", "agent"]]) {
    const reply = message("agent-reply", sender, role);
    const saved = rows(renderChat({ messages: [reply] }))[0];
    assert.equal(saved.display_name, "Captain A");
    assert.equal(saved.display_subtitle, "codex · model-a");
    const nodes = renderChat({ messages: [reply, trigger, system], streaming: { sender, role } });
    assert.deepEqual(rows(nodes).map(msg => msg.id), [trigger.id, system.id]);
    const html = renderToStaticMarkup(streamingHeader(nodes));
    assert.match(html, /Captain A:/);
    assert.match(html, /codex · model-a/);
  }
});

test("streaming cannot relabel or hide reserved messages that share a sender string", () => {
  for (const role of ["captain", "talon", "commander", "system"]) {
    const nodes = renderChat({ streaming: { sender: "eyrie", role } });
    assert.deepEqual(rows(nodes).map(msg => msg.id), [trigger.id, system.id]);
    const html = renderToStaticMarkup(streamingHeader(nodes));
    if (role === "commander" || role === "system") {
      assert.match(html, /eyrie:/);
      assert.doesNotMatch(html, /Captain A|codex|model-a/);
    } else {
      assert.match(html, /Captain A:/);
      assert.match(html, /codex · model-a/);
    }
  }
});

test("user messages cannot borrow participant subtitles from a matching native name", () => {
  const msg = rows(renderChat({ nativeName: "user", messages: [message("user-message", "user", "user")] }))[0];
  assert.equal(msg.display_name, undefined);
  assert.equal(msg.display_subtitle, undefined);
  assert.match(renderToStaticMarkup(MessageRow({ msg, expanded: true })), /you:/);
});
