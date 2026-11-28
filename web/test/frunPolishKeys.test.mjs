import assert from 'node:assert/strict';
import { readFileSync, readdirSync } from 'node:fs';
import test from 'node:test';
import ts from 'typescript';

const moduleURL = source => `data:text/javascript;base64,${Buffer.from(source).toString('base64')}`;
const overrides = {
  react: moduleURL(`
    export const useState = initial => globalThis.__frunPolishKeys.useState(initial);
    export const useEffect = () => {};
    export const useMemo = fn => fn();
  `),
  '../lib/DataContext': moduleURL('export const useData = () => ({backendDown:false});'),
  './BackendStoppedState': moduleURL('export default () => null;'),
};
const modules = new Map();
function loadURL(url) {
  if (modules.has(url.href)) return modules.get(url.href);
  const source = readFileSync(url, 'utf8');
  const compiled = ts.transpileModule(source, {
    fileName: url.pathname,
    compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2020, jsx: ts.JsxEmit.ReactJSX },
  }).outputText.replace(/from "([^"]+)"/g, (_, name) => `from ${JSON.stringify(overrides[name] ?? (
    name.startsWith('.') ? loadURL(new URL(`${name}.ts`, url)) : import.meta.resolve(name)
  ))}`);
  const result = moduleURL(compiled);
  modules.set(url.href, result);
  return result;
}
const { default: ApiKeyForm } = await import(loadURL(new URL('../src/components/ApiKeyForm.tsx', import.meta.url)));
const { default: ApiKeysSection } = await import(loadURL(new URL('../src/components/ApiKeysSection.tsx', import.meta.url)));
const savedKey = { provider:'openrouter', masked_key:'masked', has_key:true };
function visit(node) {
  if (Array.isArray(node)) return node.flatMap(visit);
  if (!node?.props) return [];
  return [node, ...visit(node.props.children)];
}
function setup(t, path, fail = false) {
  const oldWindow = globalThis.window;
  globalThis.window = new EventTarget();
  window.confirm = () => true;
  let events = 0;
  window.addEventListener('eyrie-keys-changed', () => events++);
  let finishRefresh;
  const refresh = new Promise(resolve => { finishRefresh = () => resolve(Response.json([savedKey])); });
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    if (url === '/api/keys') return refresh;
    assert.equal(url, '/api/keys/openrouter');
    assert.equal(init.method, path === 'delete' ? 'DELETE' : 'PUT');
    if (init.method === 'PUT') assert.equal(JSON.parse(init.body).key, 'sk-or-v1-' + 'x'.repeat(48));
    return Response.json(fail ? {error:'rejected'} : {...savedKey, valid:true}, {status:fail ? 400 : 200});
  });
  const slots = [];
  let cursor = 0;
  globalThis.__frunPolishKeys = {
    useState(initial) {
      const i = cursor++;
      if (!(i in slots)) slots[i] = path === 'onboarding' ? initial
        : i === 0 ? (['update', 'delete'].includes(path) ? [savedKey] : []) : i === 1 ? false : initial;
      return [slots[i], value => { slots[i] = typeof value === 'function' ? value(slots[i]) : value; }];
    },
  };
  t.after(() => {
    delete globalThis.__frunPolishKeys;
    if (oldWindow === undefined) delete globalThis.window; else globalThis.window = oldWindow;
  });
  const render = () => { cursor = 0; return visit(path === 'onboarding' ? ApiKeyForm({provider:'openrouter'}) : ApiKeysSection({})); };
  let nodes = render();
  if (path === 'delete') {
    return { submit: () => nodes.find(n => n.props['aria-label'] === 'Remove openrouter key').props.onClick(), events: () => events, finishRefresh };
  }
  if (path === 'update') {
    nodes.find(n => n.props['aria-label'] === 'Update openrouter key').props.onClick(); nodes = render();
  } else if (path === 'add') {
    nodes.find(n => n.type === 'select').props.onChange({target:{value:'openrouter'}}); nodes = render();
  }
  nodes.find(n => n.type === 'input').props.onChange({target:{value:'sk-or-v1-' + 'x'.repeat(48)}}); nodes = render();
  const button = nodes.find(n => n.type === 'button' && n.props.children === 'update')
    ?? nodes.find(n => n.type === 'button' && n.props.disabled === false && !n.props['aria-label']);
  assert.ok(button);
  return { submit: () => button.props.onClick(), events: () => events, finishRefresh };
}
for (const path of ['onboarding', 'add', 'update', 'delete']) {
  test(`frunPolish: ${path} dispatches key change before masked-list refresh`, async t => {
    const h = setup(t, path);
    const pending = h.submit();
    for (let i = 0; i < 10; i++) await Promise.resolve();
    assert.equal(h.events(), 1);
    h.finishRefresh(); await pending;
    assert.equal(h.events(), 1);
  });
  test(`frunPolish: ${path} failure does not dispatch key change`, async t => {
    const h = setup(t, path, true);
    await h.submit();
    assert.equal(h.events(), 0);
    h.finishRefresh();
  });
}

test('frunPolish: all UI key mutation paths notify, including onboarding and Settings embeds', () => {
  const read = name => readFileSync(new URL(`../src/${name}`, import.meta.url), 'utf8');
  const form = read('components/ApiKeyForm.tsx');
  assert.match(form, /await setKey\(provider, value\);\s*window\.dispatchEvent\(new Event\(KEYS_CHANGED_EVENT\)\)/);
  const section = read('components/ApiKeysSection.tsx');
  assert.match(section, /const afterMutation = async[^]*?window\.dispatchEvent\(new Event\(KEYS_CHANGED_EVENT\)\);\s*await loadKeys\(\)/);
  for (const call of ['await setKey(newProvider, newKey)', 'await setKey(provider, editKey)', 'await deleteKey(provider)']) {
    const tail = section.slice(section.indexOf(call));
    assert.ok(section.includes(call), call);
    assert.match(tail.split('catch')[0], /await afterMutation\(/, call);
  }
  assert.match(read('components/SettingsPage.tsx'), /<ApiKeysSection\s*\/>/);
  assert.equal((read('components/phases/CommanderPhase.tsx').match(/<ApiKeysSection compact onChanged=/g) ?? []).length, 2);
  assert.match(read('components/FrameworkStepPanel.tsx'), /<ApiKeyForm/);
  const root = new URL('../src/', import.meta.url);
  const mutators = readdirSync(root, {recursive:true}).filter(name => /\.tsx$/.test(name)
    && /await (?:setKey|deleteKey)\(/.test(readFileSync(new URL(name, root), 'utf8')));
  assert.deepEqual(mutators.sort(), ['components/ApiKeyForm.tsx', 'components/ApiKeysSection.tsx']);
});

test('frunPolish: picker h1 and document title say Model Picker', () => {
  const picker = readFileSync(new URL('../src/pages/PickerPage.tsx', import.meta.url), 'utf8');
  assert.match(picker, /<h1 className="pk-title">Model Picker<\/h1>/);
  assert.match(picker, /document\.title = "Model Picker"/);
});
