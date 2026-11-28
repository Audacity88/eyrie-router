import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";

// Run the actual chat render, click handler and API with local fixtures only.
const mocks = {
  react: `export const useState = (...a) => globalThis.__chatFixture.useState(...a);
    export const useRef = (...a) => globalThis.__chatFixture.useRef(...a);
    export const useEffect = (...a) => globalThis.__chatFixture.useEffect(...a);
    export const useCallback = f => f; export const useMemo = f => f();`,
  "react/jsx-runtime": 'export const Fragment = "fragment"; export const jsx = (type, props, key) => ({type, props, key}); export const jsxs = jsx;',
  "lucide-react": 'export const Send = "send-icon";',
  "../lib/DataContext": 'export const useData = () => ({agents: [], instances: [], backendDown: globalThis.__chatFixture.backendDown});',
  "../lib/useAutoScroll": 'export const useAutoScroll = () => ({ref: null});',
  "../lib/useAgentMetrics": 'export const recordLatency = () => {}; export const recordUsage = () => {};',
  "../lib/api": `export const fetchProjectChat = async () => globalThis.__chatFixture.messages;
    export const projectChatStatus = async () => ({streaming: globalThis.__chatFixture.background});
    export const stopProjectChat = async () => {};
    export const streamProjectChat = (...a) => {globalThis.__chatFixture.calls.push(a); return new AbortController();};`,
  "./ChatPanel": 'export const MessageRow = "message-row";',
  "./chat/ChatError": 'export const ChatError = "chat-error";',
  "./chat/StreamingIndicator": 'export const StreamingIndicator = "streaming-indicator";',
  "./chat/MessageHeader": 'export const roleLabel = () => "fixture"; export const roleColor = () => "fixture";',
};
const bundle = await build({
  stdin: {contents: 'export { ProjectChat } from "./src/components/ProjectChat"; export { streamProjectChat as realStream } from "./src/lib/api";', resolveDir: new URL("..", import.meta.url).pathname},
  bundle: true, write: false, format: "esm", platform: "browser", jsx: "automatic",
  plugins: [{name: "chat-fixtures", setup(b) {
    b.onResolve({filter: /.*/}, ({path}) => path in mocks ? {path, namespace: "fixture"} : undefined);
    b.onLoad({filter: /.*/, namespace: "fixture"}, ({path}) => ({contents: mocks[path]}));
  }}],
});
const {ProjectChat, realStream} = await import(`data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0].text).toString("base64")}`);
const marker = "[cut off: exchange time limit]";
const cut = {exchange_timed_out: true, id: "cut-1", sender: "fixture", role: "talon", content: `partial work\n\n${marker}`, timestamp: "2026-10-10T01:00:00Z"};
function nodes(n) {
  if (Array.isArray(n)) return n.flatMap(nodes);
  if (!n || typeof n !== "object") return [];
  return [n, ...nodes(n.props?.children)];
}
function fixture(messages, {background = false} = {}) {
  const slots = [], effects = [];
  let index = 0, firstRender = true;
  const f = {
    calls: [], messages, background, backendDown: false,
    useState(initial) {
      const at = index++;
      if (!(at in slots)) slots[at] = initial;
      return [slots[at], next => {slots[at] = typeof next === "function" ? next(slots[at]) : next;}];
    },
    useRef(initial) {const at = index++; return slots[at] ??= {current: initial};},
    useEffect(effect, deps) {
      // Execute mount/load only. Polling, DOM and auto-start stay inert.
      if (firstRender && deps?.length === 2 && deps[0] === "project-fixture") effects.push(effect);
    },
    render() {
      globalThis.__chatFixture = f; index = 0;
      const tree = ProjectChat({projectId: "project-fixture", participants: []});
      firstRender = false; return tree;
    },
    buttons() {return nodes(f.render()).filter(n => n.type === "button" && n.props.children === "Continue");},
    async load() {f.render(); effects.forEach(e => e()); await new Promise(resolve => setImmediate(resolve));},
    stopTimer() {for (const s of slots) if (s?.current && typeof s.current === "object" && "_onTimeout" in s.current) clearTimeout(s.current);},
  };
  return f;
}

test("cut-off replies show Continue; complete, user and system messages do not", async () => {
  const f = fixture([{...cut, id: "done", sender: "other", content: "finished"}, {...cut, id: "user", role: "user"}, cut, {...cut, id: "system", role: "system"}]);
  await f.load();
  assert.equal(f.buttons().length, 1);
  assert.equal(f.calls.length, 0, "loading must not resume");
  const click = f.buttons()[0].props.onClick;
  click(); click();
  assert.equal(f.calls.length, 1, "rapid repeat click must not dispatch again");
  assert.equal(f.calls[0][0], "project-fixture");
  assert.equal(f.calls[0][3], cut.id);
  assert.equal(f.buttons()[0].props.disabled, true);
  f.calls[0][2]({type: "message", message: {...cut, id: "trigger", role: "user", continue_message_id: cut.id, content: "resume"}});
  f.calls[0][2]({type: "done"});
  assert.equal(f.buttons().length, 0, "accepted continuation stays consumed even without a reply");
  f.stopTimer();
});
test("the latest cut-off reply shows Continue after system notices and consumes only an accepted continuation", async () => {
  for (const accepted of [
    {...cut, continuation_used: true},
    {...cut, id: "trigger", role: "user", continue_message_id: cut.id, content: "resume"},
  ]) {
    const f = fixture([cut, {...cut, id: "system", role: "system"}]);
    await f.load();
    assert.equal(f.buttons().length, 1);
    assert.equal(f.calls.length, 0, "loading must not resume");
    const click = f.buttons()[0].props.onClick;
    click(); click();
    assert.equal(f.calls.length, 1, "rapid repeat click must not dispatch again");
    assert.equal(f.calls[0][0], "project-fixture");
    assert.equal(f.calls[0][3], cut.id);
    assert.equal(f.buttons()[0].props.disabled, true);
    f.calls[0][2]({type: "message", message: accepted});
    f.calls[0][2]({type: "done"});
    assert.equal(f.buttons().length, 0, "accepted continuation stays consumed even without a reply");
    f.stopTimer();
  }
});

test("Continue cannot send while busy in the background or offline", async () => {
  for (const options of [{background: true}, {}]) {
    const f = fixture([cut], options); await f.load();
    if (!options.background) f.backendDown = true;
    assert.equal(f.buttons()[0].props.disabled, true);
    f.buttons()[0].props.onClick(); assert.equal(f.calls.length, 0);
  }
});

test("streamed cutoff becomes a visible stored reply with Continue", async () => {
  const f = fixture([cut]); await f.load(); f.buttons()[0].props.onClick();
  const event = f.calls[0][2];
  event({type: "message", message: {...cut, continuation_used: true}});
  event({type: "agent_event", sender: "fixture", role: "talon", event: {type: "delta", content: "more partial work"}});
  event({type: "message", message: {...cut, id: "cut-2"}});
  event({type: "done"});
  assert.equal(f.buttons().length, 1);
  f.buttons()[0].props.onClick();
  assert.equal(f.calls[1][3], "cut-2");
  f.calls[1][2]({type: "done"});
  f.stopTimer();
});

test("only the latest non-system conversation turn can show Continue in log order", async () => {
  for (const role of ["captain", "talon", "commander"]) {
    for (const content of ["finished", `new partial\n\n${marker}`]) {
      for (const sender of [cut.sender, "other"]) {
        const latest = {...cut, id: "latest", sender, role, content, timestamp: "2026-10-09T01:00:00Z"};
        const f = fixture([cut, latest, {...cut, id: "notice", role: "system"}]);
        await f.load();
        const buttons = f.buttons();
        assert.equal(buttons.length, content === "finished" ? 0 : 1);
        if (buttons.length) {
          buttons[0].props.onClick();
          assert.equal(f.calls[0][3], latest.id, "timestamp sorting must not revive a superseded reply");
          f.calls[0][2]({type: "done"});
        }
        f.stopTimer();
      }
    }
  }
  for (const later of [
    {...cut, id: "new-task", role: "user", content: "new task"},
    {...cut, id: "external-task", role: "external", content: "new task"},
    {...cut, id: "anonymous", sender: ""},
    {...cut, id: "trigger", role: "user", continue_message_id: cut.id, content: "resume"},
    {...cut, id: "other-trigger", role: "user", continue_message_id: "other", content: "resume"},
    {...cut, id: "legacy", role: "user", content: "Your previous reply was cut off by the exchange time limit. Please resume the unfinished work in this same session from where you stopped."},
  ]) {
    const f = fixture([cut, later, {...cut, id: "notice", role: "system"}]); await f.load();
    assert.equal(f.buttons().length, 0, `${later.id} must invalidate the old cutoff`);
  }
  for (const notice of [
    {...cut, id: "notice", role: "system", continue_message_id: cut.id},
    {...cut, id: "legacy-notice", role: "system", content: "Your previous reply was cut off by the exchange time limit. Please resume the unfinished work in this same session from where you stopped."},
  ]) {
    const f = fixture([cut, notice]); await f.load();
    assert.equal(f.buttons().length, 1, "system notices must not consume the cutoff");
  }
});

test("a later participant reply or user task invalidates the old cutoff", async () => {
  // These cases mirror TestContinuationSenderLatestConversationTurn.
  for (const later of [
    {...cut, id: "reply", sender: "other", content: "finished"},
    {...cut, id: "user", sender: "operator", role: "user", content: "new task"},
    {...cut, id: "external", role: "external", content: "new task"},
    {...cut, id: "other-trigger", role: "user", continue_message_id: "other", content: "resume"},
    {...cut, id: "user-cutoff", sender: "operator", role: "user"},
    {...cut, id: "missing-sender", sender: ""},
  ]) {
    const f = fixture([cut, later, {...cut, id: "system", role: "system"}]); await f.load();
    assert.equal(f.buttons().length, 0, `later ${later.id} must invalidate the cutoff`);
    assert.equal(f.calls.length, 0);
  }
  const latest = {...cut, id: "other-cutoff", sender: "other"};
  const f = fixture([cut, latest]); await f.load();
  assert.equal(f.buttons().length, 1, "another sender's cutoff supersedes the old cutoff too");
  f.buttons()[0].props.onClick();
  assert.equal(f.calls[0][3], latest.id);
  f.calls[0][2]({type: "done"}); f.stopTimer();
});

test("reloaded continuation triggers keep the previous cutoff consumed", async () => {
  for (const trigger of [
    {...cut, id: "trigger", role: "user", continue_message_id: cut.id, content: "resume"},
    {...cut, id: "legacy", role: "user", content: "Your previous reply was cut off by the exchange time limit. Please resume the unfinished work in this same session from where you stopped."},
  ]) {
    const f = fixture([cut, trigger]); await f.load();
    assert.equal(f.buttons().length, 0, `later ${trigger.id} must invalidate the cutoff`);
    assert.equal(f.calls.length, 0);
  }
});

test("non-agent replies and cutoffs without a sender cannot continue", async () => {
  for (const reply of [
    {...cut, content: "finished"},
    {...cut, role: "user"},
    {...cut, role: "system"},
    {...cut, role: "external"},
    {...cut, sender: ""},
  ]) {
    const f = fixture([reply]); await f.load();
    assert.equal(f.buttons().length, 0);
  }
});

test("echoing the cutoff marker without a server deadline never offers Continue", async () => {
  for (const exchange_timed_out of [undefined, false]) {
    const completed = {...cut, exchange_timed_out};
    const f = fixture([completed]); await f.load();
    assert.equal(f.buttons().length, 0);
    assert.equal(f.calls.length, 0);
    // A completed reply received through SSE must also hide the action.
    draft(f, "new work"); composer(f).button.props.onClick();
    f.calls[0][2]({type: "message", message: {...completed, id: "echo"}});
    f.calls[0][2]({type: "done"});
    assert.equal(f.buttons().length, 0);
    f.stopTimer();
  }
});

test("a complete SSE reply supersedes an old cutoff before polling", async () => {
  const f = fixture([cut]); await f.load();
  draft(f, "new work"); composer(f).button.props.onClick();
  f.calls[0][2]({type: "message", message: {...cut, id: "complete", content: "finished"}});
  f.calls[0][2]({type: "done"});
  assert.equal(f.buttons().length, 0);
  f.stopTimer();
});

test("replaying an earlier reply preserves the latest cutoff in log order", async () => {
  const earlier = {...cut, continuation_used: true};
  const latest = {...cut, id: "latest"};
  const f = fixture([earlier, latest]); await f.load();
  f.buttons()[0].props.onClick();
  f.calls[0][2]({type: "message", message: earlier});
  f.calls[0][2]({type: "done"});
  assert.equal(f.buttons().length, 1, "replayed replies must not supersede the latest cutoff");
  f.buttons()[0].props.onClick();
  assert.equal(f.calls[1][3], latest.id);
  f.calls[1][2]({type: "done"}); f.stopTimer();
});

test("two-agent SSE handoffs retain one completed reply with its tool parts", async () => {
  for (const firstEvent of ["delta", "tool_start"]) {
    const f = fixture([{...cut, sender: "captain", role: "captain"}]); await f.load();
    try {
      draft(f, "new work"); composer(f).button.props.onClick();
      const event = f.calls[0][2];
      const captain = {id: "captain-reply", sender: "captain", role: "captain", content: "handoff to @talon", timestamp: "2026-10-10T01:01:00Z",
        parts: [{type: "tool_call", name: "read", output: "read result"}, {type: "text", text: "handoff to @talon"}]};
      event({type: "agent_event", sender: "captain", role: "captain", event: {type: "tool_start", tool: "read"}});
      event({type: "agent_event", sender: "captain", role: "captain", event: {type: "tool_result", tool: "read", output: "read result"}});
      event({type: "agent_event", sender: "captain", role: "captain", event: {type: "delta", content: captain.content}});
      event({type: "agent_event", sender: "captain", role: "captain", event: {type: "done", content: captain.content}});
      event({type: "message", message: captain});
      assert.equal(f.buttons().length, 0, "the complete reply must supersede the cutoff before polling");
      event({type: "agent_event", sender: "talon", role: "talon", event: {type: firstEvent, content: "working", tool: "read"}});
      const replies = () => nodes(f.render()).filter(n => n.type === "message-row" && n.props.msg.sender === "captain" && n.props.msg.content === captain.content);
      assert.equal(replies().length, 1, "handoff must not flush a synthetic copy of the completed reply");
      assert.equal(replies()[0].props.msg.id, captain.id);
      assert.deepEqual(replies()[0].props.msg.parts, captain.parts);
      // Replayed canonical events must also keep one reply during the handoff.
      event({type: "message", message: captain});
      assert.equal(replies().length, 1);
      const active = nodes(f.render()).find(n => n.type === "streaming-indicator");
      assert.ok(active, "replaying the captain reply must preserve the talon stream");
      assert.equal(active.props.parts[0].kind, firstEvent === "delta" ? "text" : "tool");
      event({type: "message", message: {...captain, id: "talon-reply", sender: "talon", role: "talon", content: "finished"}});
      event({type: "done"});
      assert.equal(replies().length, 1, "completion must not revive a synthetic copy");
    } finally {f.stopTimer();}
  }
});

test("API sends only the stored reply id and preserves project_busy", async () => {
  const original = globalThis.fetch;
  let sent;
  globalThis.fetch = async (url, init) => {
    sent = {url, init};
    return new Response(JSON.stringify({error: "busy", code: "project_busy"}), {status: 409});
  };
  try {
    const result = await new Promise(resolve => realStream("project-fixture", "", resolve, cut.id));
    assert.equal(sent.url, "/api/projects/project-fixture/chat");
    assert.deepEqual(JSON.parse(sent.init.body), {continue_message_id: cut.id});
    assert.deepEqual(result, {type: "error", error: "busy", code: "project_busy"});
  } finally {globalThis.fetch = original;}
});

function composer(f) {
  const tree = nodes(f.render());
  return {
    input: tree.find(n => n.type === "textarea"),
    button: tree.find(n => n.type === "button" && nodes(n.props.children).some(child => child.type === "send-icon")),
  };
}
function draft(f, value) {
  composer(f).input.props.onChange({target: {value, style: {}, scrollHeight: 20}});
}

test("busy and offline submissions preserve the draft for clicks and Enter", async () => {
  for (const background of [true, false]) {
    const f = fixture([cut], {background}); await f.load();
    if (!background) f.backendDown = true;
    draft(f, "keep this draft");
    const c = composer(f);
    assert.equal(c.button.props.disabled, true);
    c.button.props.onClick();
    c.input.props.onKeyDown({key: "Enter", shiftKey: false, preventDefault() {}});
    assert.equal(composer(f).input.props.value, "keep this draft");
    assert.equal(f.calls.length, 0);
    assert.equal(nodes(f.render()).some(n => n.type === "message-row" && n.props.msg.id.startsWith("optimistic-")), false);
  }
});

test("accepted submission clears only its draft; rejected stale clicks keep the next draft", async () => {
  const f = fixture([cut]); await f.load();
  draft(f, "first draft");
  const c = composer(f);
  c.input.props.onKeyDown({key: "Enter", shiftKey: false, preventDefault() {}});
  assert.equal(f.calls.length, 1);
  assert.equal(f.calls[0][1], "first draft");
  assert.equal(composer(f).input.props.value, "");
  draft(f, "next draft");
  const pending = composer(f);
  assert.equal(pending.button.props.disabled, true);
  pending.button.props.onClick();
  pending.input.props.onKeyDown({key: "Enter", shiftKey: false, preventDefault() {}});
  assert.equal(composer(f).input.props.value, "next draft");
  assert.equal(f.calls.length, 1);
  // A handler captured before the state update must refuse a duplicate too.
  c.button.props.onClick();
  assert.equal(composer(f).input.props.value, "next draft");
  assert.equal(f.calls.length, 1);
  f.calls[0][2]({type: "done"});
  composer(f).button.props.onClick();
  assert.equal(f.calls.length, 2);
  assert.equal(f.calls[1][1], "next draft");
  assert.equal(composer(f).input.props.value, "");
  f.calls[1][2]({type: "done"}); f.stopTimer();
});

test("used replies stay unavailable after loading stored chat", async () => {
  const f = fixture([{...cut, continuation_used: true}]);
  await f.load();
  assert.equal(f.buttons().length, 0);
  assert.equal(f.calls.length, 0);
});

test("refused continuation keeps the unused reply available", async () => {
  const f = fixture([cut]); await f.load(); f.buttons()[0].props.onClick();
  f.calls[0][2]({type: "error", error: "busy", code: "project_busy"});
  assert.equal(f.buttons().length, 1);
  assert.equal(f.buttons()[0].props.disabled, false);
  f.stopTimer();
});
