import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import ts from 'typescript';
import { commanderUnavailable, normalizeCommanderHistory } from '../src/lib/commanderAvailability.ts';

test('frunPolish: non-array history normalizes to zero messages without affecting availability', () => {
  for (const history of [null, undefined, {}, 'not an array', 0]) {
    assert.deepEqual(normalizeCommanderHistory(history), []);
    assert.equal(commanderUnavailable(true, 'mount-ok'), false);
  }
  const messages = [{role:'assistant', content:'Hello'}];
  assert.equal(normalizeCommanderHistory(messages), messages);
});

for (const event of ['mount-ok', 'keys-changed-ok', 'poll-ok', 'stream-ok']) {
  test(`frunPolish: ${event} clears unavailable`, () => {
    assert.equal(commanderUnavailable(true, event), false);
    assert.equal(commanderUnavailable(false, event), false);
  });
}
for (const event of ['mount-fail', 'keys-changed-fail', 'poll-fail', 'stream-fail-unavailable']) {
  test(`frunPolish: ${event} sets unavailable`, () => {
    assert.equal(commanderUnavailable(false, event), true);
    assert.equal(commanderUnavailable(true, event), true);
  });
}
test('frunPolish: aborted requests preserve either availability state', () => {
  for (const state of [false, true]) assert.equal(commanderUnavailable(state, 'aborted'), state);
});

test('frunPolish: mount without keys, save, successful stream, delete all keys', () => {
  let unavailable = false;
  for (const [event, expected] of [['mount-fail', true], ['keys-changed-ok', false], ['stream-ok', false], ['keys-changed-fail', true]]) {
    unavailable = commanderUnavailable(unavailable, event);
    assert.equal(unavailable, expected);
  }
});

const moduleURL = source => `data:text/javascript;base64,${Buffer.from(source).toString('base64')}`;
const hooksURL = moduleURL(`
  export const useState = value => globalThis.__frunPolishChat.hooks.useState(value);
  export const useRef = value => globalThis.__frunPolishChat.hooks.useRef(value);
  export const useEffect = (fn, deps) => globalThis.__frunPolishChat.hooks.useEffect(fn, deps);
  export const useCallback = (fn, deps) => globalThis.__frunPolishChat.hooks.useCallback(fn, deps);
`);
const apiNames = ['streamCommanderChat', 'confirmCommanderAction', 'fetchCommanderHistory', 'fetchCommanderStatus', 'revokeCommanderAlways', 'clearCommanderHistory', 'fetchCommanderMemory'];
const overrides = {
  react: hooksURL,
  '../lib/api': moduleURL(apiNames.map(name => `export const ${name} = (...args) => globalThis.__frunPolishChat.api.${name}(...args);`).join('\n')),
  '../lib/DataContext': moduleURL('export const useData = () => ({backendPollingPaused: globalThis.__frunPolishChat.paused});'),
  '../lib/useAutoScroll': moduleURL('export const useAutoScroll = () => ({ref:{current:null}});'),
  '../lib/safeMarkdown': moduleURL('export const SafeMarkdown = () => null;'),
  './ChiefChat': moduleURL('export default () => null;'),
};
async function loadComponent(path, extraOverrides = {}) {
  const url = new URL(`../src/components/${path}.tsx`, import.meta.url);
  const code = ts.transpileModule(readFileSync(url, 'utf8'), {
    compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2020, jsx: ts.JsxEmit.ReactJSX },
  }).outputText.replace(/from "([^"]+)"/g, (_, name) => `from ${JSON.stringify(extraOverrides[name] ?? overrides[name] ?? (
    name.startsWith('.') ? new URL(`${name}.ts`, url).href : import.meta.resolve(name)
  ))}`);
  return (await import(moduleURL(code))).default;
}
const CommanderChat = await loadComponent('CommanderChat');
const CommanderPhase = await loadComponent('phases/CommanderPhase', {
  '../../lib/api': overrides['../lib/api'],
  '../ApiKeysSection': moduleURL('export default () => null;'),
});

function visit(node) {
  if (Array.isArray(node)) return node.flatMap(visit);
  if (!node?.props) return [];
  return [node, ...visit(node.props.children)];
}
function deferred() {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}
function harness(t, component = CommanderChat) {
  const slots = [];
  let cursor = 0;
  let pending = [];
  const intervals = new Map();
  let timer = 0;
  const previous = { window: globalThis.window, localStorage: globalThis.localStorage };
  globalThis.window = new EventTarget();
  globalThis.localStorage = { getItem: () => null, setItem: () => {} };
  t.mock.method(globalThis, 'setInterval', (fn, delay) => { const id = ++timer; intervals.set(id, {fn, delay}); return id; });
  t.mock.method(globalThis, 'clearInterval', id => { intervals.delete(id); });
  const same = (a, b) => a && b && a.length === b.length && a.every((value, i) => Object.is(value, b[i]));
  const h = {
    paused: false,
    stream: null,
    api: {
      fetchCommanderHistory: async () => [], fetchCommanderStatus: async () => ({running:false, pending:[]}),
      fetchCommanderMemory: async () => [], revokeCommanderAlways: async () => [], clearCommanderHistory: async () => {},
      streamCommanderChat(_message, handler) { h.stream = handler; return new AbortController(); },
      confirmCommanderAction(_id, _approved, handler) { h.stream = handler; return new AbortController(); },
    },
    hooks: {
      useState(initial) {
        const i = cursor++;
        if (!slots[i]) slots[i] = {value: typeof initial === 'function' ? initial() : initial};
        return [slots[i].value, value => { slots[i].value = typeof value === 'function' ? value(slots[i].value) : value; }];
      },
      useRef(initial) { const i = cursor++; return (slots[i] ??= {current:initial}); },
      useCallback(fn, deps) {
        const i = cursor++;
        if (!same(slots[i]?.deps, deps)) slots[i] = {fn, deps};
        return slots[i].fn;
      },
      useEffect(fn, deps) {
        const i = cursor++;
        if (!same(slots[i]?.deps, deps)) {
          const old = slots[i];
          slots[i] = {deps};
          pending.push(() => { old?.cleanup?.(); slots[i].cleanup = fn(); });
        }
      },
    },
    render() {
      cursor = 0;
      const nodes = visit(component({ phase:'frameworks' }));
      const effects = pending; pending = []; effects.forEach(fn => fn());
      return nodes;
    },
    async settle() { for (let i = 0; i < 8; i++) await Promise.resolve(); return h.render(); },
    input() { return h.render().find(n => n.type === 'textarea'); },
    note() { return h.render().some(n => JSON.stringify(n.props.children)?.includes('Add an API key in the ')); },
    keysChanged() { window.dispatchEvent(new Event('eyrie-keys-changed')); },
    poll() { const health = [...intervals.values()].find(v => [5000, 15000].includes(v.delay)); assert.ok(health); health.fn(); },
  };
  globalThis.__frunPolishChat = h;
  t.after(() => {
    slots.forEach(slot => slot?.cleanup?.());
    delete globalThis.__frunPolishChat;
    for (const [name, value] of Object.entries(previous)) {
      if (value === undefined) delete globalThis[name]; else globalThis[name] = value;
    }
  });
  return h;
}
const missingKeys = () => Promise.reject(new Error('Failed to fetch commander history: Service Unavailable'));

test('frunPolish: onboarding treats null history as healthy with zero messages', async t => {
  const h = harness(t, CommanderPhase);
  h.api.fetchCommanderHistory = async () => null;
  h.render(); await h.settle();
  assert.ok(h.render().some(n => n.props.children === 'Eyrie is your commander'));
  h.render().find(n => n.type === 'button' && n.props.children.some?.(child => child === 'settings')).props.onClick();
  assert.ok(h.render().some(n => Array.isArray(n.props.children)
    && n.props.children[0] === 0 && n.props.children[1] === ' messages'));
});

for (const path of ['mount', 'poll', 'keys-changed']) {
  test(`frunPolish: successful null history on ${path} is available with zero messages`, async t => {
    const h = harness(t);
    if (path !== 'mount') {
      h.api.fetchCommanderHistory = missingKeys;
      h.render(); await h.settle();
      assert.equal(h.note(), true);
    }
    h.api.fetchCommanderHistory = async () => null;
    if (path === 'mount') h.render();
    else if (path === 'poll') h.poll();
    else h.keysChanged();
    await h.settle();
    assert.equal(h.note(), false);
    assert.equal(h.input().props.disabled, false);
    assert.equal(h.input().props.placeholder, 'ask the commander...');
    assert.equal(h.render().filter(n => n.type.name === 'SafeMarkdown').length, 0);
    assert.equal(h.render().filter(n => n.props.className?.includes('whitespace-pre-wrap')).length, 0);
  });

  test(`frunPolish: history conversion failures on ${path} cannot mark keys unavailable`, async t => {
    const h = harness(t);
    if (path !== 'mount') {
      h.api.fetchCommanderHistory = missingKeys;
      h.render(); await h.settle();
    }
    h.api.fetchCommanderHistory = async () => [{role:'assistant', tool_calls:[{function:null}]}];
    if (path === 'mount') h.render();
    else if (path === 'poll') h.poll();
    else h.keysChanged();
    await h.settle();
    assert.equal(h.note(), false);
    assert.equal(h.input().props.disabled, false);
  });
}

test('frunPolish: actual panel clears note and input on save, restores setup on deletion', async t => {
  const h = harness(t);
  h.api.fetchCommanderHistory = missingKeys;
  h.render(); await h.settle();
  assert.equal(h.input().props.disabled, true);
  assert.equal(h.input().props.placeholder, 'set up an API key first');
  assert.equal(h.note(), true);
  h.api.fetchCommanderHistory = async () => [];
  h.keysChanged(); await h.settle();
  assert.equal(h.input().props.disabled, false);
  assert.equal(h.input().props.placeholder, 'ask the commander...');
  assert.equal(h.note(), false);
  assert.ok(h.render().some(n => n.type === 'button' && typeof n.props.children === 'string' && n.props.children.includes('framework')));
  h.api.fetchCommanderHistory = missingKeys;
  h.keysChanged(); await h.settle();
  assert.equal(h.input().props.disabled, true);
  assert.equal(h.note(), true);
});

test('frunPolish: actual unavailable health poll recovers without a key event', async t => {
  const h = harness(t);
  h.api.fetchCommanderHistory = missingKeys;
  h.render(); await h.settle();
  h.api.fetchCommanderHistory = async () => [];
  h.poll(); await h.settle();
  assert.equal(h.input().props.disabled, false);
});

test('frunPolish: successful healthy poll and stream supersede older failed requests', async t => {
  const h = harness(t);
  const mount = deferred();
  h.api.fetchCommanderHistory = () => mount.promise;
  h.render();
  h.api.fetchCommanderHistory = async () => [];
  h.keysChanged(); await h.settle();
  mount.reject(new Error('old mount failure')); await h.settle();
  assert.equal(h.input().props.disabled, false);
  const poll = deferred();
  h.api.fetchCommanderHistory = () => poll.promise;
  h.poll();
  h.input().props.onChange({target:{value:'hello'}});
  h.input().props.onKeyDown({key:'Enter', shiftKey:false, preventDefault(){}});
  h.stream({type:'delta', text:'**Hello**'});
  poll.reject(new Error('old poll failure')); await h.settle();
  assert.equal(h.input().props.disabled, false);
});

test('frunPolish: rapid key changes ignore superseded failure and success', async t => {
  const h = harness(t);
  h.render(); await h.settle();
  const old = deferred();
  h.api.fetchCommanderHistory = () => old.promise;
  h.keysChanged();
  h.api.fetchCommanderHistory = missingKeys;
  h.keysChanged(); await h.settle();
  old.resolve([]); await h.settle();
  assert.equal(h.input().props.disabled, true);
  const stale = deferred();
  h.api.fetchCommanderHistory = () => stale.promise;
  h.keysChanged();
  h.api.fetchCommanderHistory = async () => [];
  h.keysChanged(); await h.settle();
  stale.reject(new Error('superseded')); await h.settle();
  assert.equal(h.input().props.disabled, false);
});

test('frunPolish: stream success clears prior unavailable and explicit unavailable errors restore it', async t => {
  const h = harness(t);
  h.render(); await h.settle();
  h.input().props.onChange({target:{value:'hello'}});
  h.input().props.onKeyDown({key:'Enter', shiftKey:false, preventDefault(){}});
  h.api.fetchCommanderHistory = missingKeys;
  h.poll(); await h.settle();
  assert.equal(h.input().props.disabled, true);
  h.stream({type:'message', content:'Working'}); await h.settle();
  assert.equal(h.input().props.disabled, false);
  h.stream({type:'error', error:'commander unavailable — add an API key'}); await h.settle();
  assert.equal(h.input().props.disabled, true);
});

test('frunPolish: abort errors never set unavailable and paused probes cannot write stale results', async t => {
  const h = harness(t);
  h.api.fetchCommanderHistory = async () => { throw new DOMException('cancelled', 'AbortError'); };
  h.render(); await h.settle();
  assert.equal(h.note(), false);
  const poll = deferred();
  h.api.fetchCommanderHistory = () => poll.promise;
  h.poll();
  h.paused = true;
  h.render();
  poll.reject(new Error('backend stopped')); await h.settle();
  assert.equal(h.note(), false);
  assert.equal(h.input().props.placeholder, 'backend is stopped');
  h.api.fetchCommanderHistory = missingKeys;
  h.paused = false;
  h.render(); await h.settle();
  assert.equal(h.note(), true);
});

test('frunPolish: stopped stream callbacks are ignored', async t => {
  const h = harness(t);
  h.render(); await h.settle();
  h.input().props.onChange({target:{value:'hello'}});
  h.input().props.onKeyDown({key:'Enter', shiftKey:false, preventDefault(){}});
  const callback = h.stream;
  h.render().find(n => n.type === 'button' && n.props.children === 'stop').props.onClick();
  callback({type:'error', error:'commander unavailable'}); await h.settle();
  assert.equal(h.note(), false);
});

test('frunPolish: successful history clears the note without waiting for advisory status', async t => {
  const h = harness(t);
  h.api.fetchCommanderHistory = missingKeys;
  h.render(); await h.settle();
  const status = deferred();
  h.api.fetchCommanderHistory = async () => [];
  h.api.fetchCommanderStatus = () => status.promise;
  h.keysChanged(); await h.settle();
  assert.equal(h.input().props.disabled, false);
  status.resolve({running:false, pending:[]}); await h.settle();
});

test('frunPolish: actual history and live assistant text reach markdown while user text stays plain', async t => {
  const h = harness(t);
  h.api.fetchCommanderHistory = async () => [
    {role:'user', content:'**literal user text**'},
    {role:'assistant', content:'**assistant bold**'},
  ];
  h.render(); await h.settle();
  assert.ok(h.render().some(n => n.type === 'div' && n.props.children === '**literal user text**'));
  assert.ok(h.render().some(n => n.type.name === 'SafeMarkdown' && n.props.text === '**assistant bold**'));
  h.input().props.onChange({target:{value:'next'}});
  h.input().props.onKeyDown({key:'Enter', shiftKey:false, preventDefault(){}});
  h.stream({type:'delta', text:'| A | B |\n|---|---|'}); await h.settle();
  assert.ok(h.render().some(n => n.type.name === 'SafeMarkdown' && n.props.text.includes('| A | B |')));
});

test('frunPolish: a slow recovery probe survives subsequent health ticks', async t => {
  const h = harness(t);
  h.api.fetchCommanderHistory = missingKeys;
  h.render(); await h.settle();
  const slow = deferred();
  let requests = 0;
  h.api.fetchCommanderHistory = () => { requests++; return slow.promise; };
  h.poll(); h.poll(); h.poll();
  assert.equal(requests, 1, 'interval ticks must not continually supersede a slow check');
  slow.resolve([]); await h.settle();
  assert.equal(h.input().props.disabled, false);
  h.api.fetchCommanderHistory = async () => [];
  h.poll(); await h.settle();
  assert.equal(h.input().props.disabled, false);
});
