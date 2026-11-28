import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import ts from 'typescript';

const moduleURL = (source) => `data:text/javascript;base64,${Buffer.from(source).toString('base64')}`;
const hooksURL = moduleURL(`
  export const useState = initial => globalThis.__frunKeysHooks.useState(initial);
  export const useEffect = () => {};
  export const useMemo = fn => fn();
`);
const overrides = {
  react: hooksURL,
  '../lib/DataContext': moduleURL('export const useData = () => ({backendDown:false});'),
  './BackendStoppedState': moduleURL('export default () => null;'),
};
const modules = new Map();

// Run the actual component handlers and transport code. Only React state,
// browser time and fetch are faked; API imports are never replaced by stubs.
function loadURL(url) {
  if (modules.has(url.href)) return modules.get(url.href);
  const source = readFileSync(url, 'utf8');
  const compiled = ts.transpileModule(source, {
    fileName: url.pathname,
    compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2020, jsx: ts.JsxEmit.ReactJSX },
  }).outputText.replace(/from "([^"]+)"/g, (_, name) => {
    const target = overrides[name] ?? (name.startsWith('.')
      ? loadURL(new URL(`${name}.ts`, url))
      : import.meta.resolve(name));
    return `from ${JSON.stringify(target)}`;
  });
  const result = moduleURL(compiled);
  modules.set(url.href, result);
  return result;
}

const { default: ApiKeyForm } = await import(loadURL(new URL('../src/components/ApiKeyForm.tsx', import.meta.url)));
const { default: ApiKeysSection } = await import(loadURL(new URL('../src/components/ApiKeysSection.tsx', import.meta.url)));
const fakeKey = 'sk-or-v1-' + 'x'.repeat(48);
const savedKey = { provider: 'openrouter', masked_key: 'sk-or-v1-…xxxx', has_key: true };

function visit(node) {
  if (Array.isArray(node)) return node.flatMap(visit);
  if (!node?.props) return [];
  return [node, ...visit(node.props.children)];
}

function form(t, path) {
  const state = [];
  let cursor = 0;
  t.after(() => { delete globalThis.__frunKeysHooks; });
  globalThis.__frunKeysHooks = {
    useState(initial) {
      const index = cursor++;
      if (!(index in state)) {
        state[index] = path === 'onboarding' ? initial
          : index === 0 ? (path === 'update' ? [savedKey] : [])
          : index === 1 ? false : initial;
      }
      return [state[index], value => { state[index] = typeof value === 'function' ? value(state[index]) : value; }];
    },
  };
  let changed = 0;
  const render = () => {
    cursor = 0;
    return visit(path === 'onboarding'
      ? ApiKeyForm({ provider: 'openrouter', onSaved: () => changed++ })
      : ApiKeysSection({ onChanged: () => changed++ }));
  };
  let nodes = render();
  if (path === 'update') {
    nodes.find(node => node.props['aria-label'] === 'Update openrouter key').props.onClick();
    nodes = render();
  } else if (path === 'add') {
    nodes.find(node => node.type === 'select').props.onChange({ target: { value: 'openrouter' } });
    nodes = render();
  }
  nodes.find(node => node.type === 'input').props.onChange({ target: { value: fakeKey } });
  nodes = render();
  const button = nodes.find(node => node.type === 'button' && node.props.children === 'update')
    ?? nodes.find(node => node.type === 'button' && node.props.disabled === false && !node.props['aria-label']);
  assert.ok(button, `${path} save button`);
  return { submit: () => button.props.onClick(), render, changed: () => changed };
}

function mockBrowser(t, delay, error) {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  t.mock.method(AbortSignal, 'timeout', milliseconds => {
    const controller = new AbortController();
    setTimeout(() => controller.abort(new DOMException('Timed out', 'TimeoutError')), milliseconds);
    return controller.signal;
  });
  t.mock.method(globalThis, 'fetch', (url, init) => {
    if (url === '/api/keys') return Promise.resolve(Response.json([savedKey]));
    assert.equal(url, '/api/keys/openrouter');
    assert.equal(init.method, 'PUT');
    assert.deepEqual(JSON.parse(init.body), { key: fakeKey, skip_validation: false });
    return new Promise((resolve, reject) => {
      const abort = () => reject(init.signal.reason);
      if (init.signal.aborted) return abort();
      init.signal.addEventListener('abort', abort, { once: true });
      setTimeout(() => {
        init.signal.removeEventListener('abort', abort);
        resolve(Response.json(error ? { error } : { ...savedKey, valid: true, verified: true }, {
          status: error ? 400 : 200,
        }));
      }, delay);
    });
  });
  const previousWindow = globalThis.window;
  globalThis.window = new EventTarget();
  t.after(() => {
    if (previousWindow === undefined) delete globalThis.window;
    else globalThis.window = previousWindow;
  });
}

for (const path of ['onboarding', 'add', 'update']) {
  for (const delay of [11_000, 29_000]) {
    test(`FRUNKeys ${path} accepts validation after ${delay / 1000}s`, async t => {
      mockBrowser(t, delay);
      const ui = form(t, path);
      const pending = ui.submit();
      t.mock.timers.tick(delay);
      await pending;
      assert.equal(ui.changed(), 1, 'slow success must reach the UI success callback');
      assert.equal(ui.render().find(node => node.type === 'input').props.value, '', 'saved key is cleared');
    });
  }

  test(`FRUNKeys ${path} shows provider error after both validation probes time out`, async t => {
    const error = 'key validation failed: could not reach OpenRouter to check the key (timeout/network): try again';
    mockBrowser(t, 30_000, error);
    const ui = form(t, path);
    const pending = ui.submit();
    t.mock.timers.tick(30_000);
    await pending;
    assert.equal(ui.changed(), 0);
    assert.ok(ui.render().some(node => node.props.children === error), 'server validation message reaches the UI');
    assert.equal(ui.render().find(node => node.type === 'input').props.value, fakeKey, 'failed validation retains input for retry');
  });

  test(`FRUNKeys ${path} still stops an unresponsive key request`, async t => {
    mockBrowser(t, 60_000);
    const ui = form(t, path);
    const pending = ui.submit();
    t.mock.timers.tick(40_000);
    await pending;
    assert.equal(ui.changed(), 0);
    assert.ok(ui.render().some(node => typeof node.props.children === 'string'
      && /OpenRouter.*try again/.test(node.props.children)), 'browser deadline gives a provider-specific retry message');
  });
}
