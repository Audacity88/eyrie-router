import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { execFileSync } from 'node:child_process';
import test from 'node:test';
import ts from 'typescript';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { MAX_TABLE_CELLS, parseMarkdownBlocks } from '../src/lib/markdownBlocks.ts';

// Exercise the actual TSX renderer without emitting files or adding a loader.
const sourceURL = new URL('../src/lib/safeMarkdown.tsx', import.meta.url);
const source = readFileSync(sourceURL, 'utf8');
const compiled = ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2020, jsx: ts.JsxEmit.ReactJSX },
}).outputText.replace(/from "([^"]+)"/g, (_, name) => `from ${JSON.stringify(
  name.startsWith('.') ? new URL(`${name}.ts`, sourceURL).href : import.meta.resolve(name),
)}`);
const { SafeMarkdown, renderInline } = await import(`data:text/javascript;base64,${Buffer.from(compiled).toString('base64')}`);
const render = text => renderToStaticMarkup(createElement(SafeMarkdown, { text }));
const table = '| Priority | Pick | Why |\n|---|---|---|\n| Speed | **Fast** | Low latency |\n| Quality | **Careful** | More reasoning |';

test('frunPolish: Cyclops table has three columns and preserves inline cell data', () => {
  assert.deepEqual(parseMarkdownBlocks(table), [{
    kind: 'table', align: [null, null, null], header: ['Priority', 'Pick', 'Why'],
    rows: [['Speed', '**Fast**', 'Low latency'], ['Quality', '**Careful**', 'More reasoning']],
  }]);
});

test('frunPolish: optional outer pipes and all alignments', () => {
  for (const delimiter of [':--- | ---: | :---: | ---', '| :--- | ---: | :---: | --- |']) {
    const [block] = parseMarkdownBlocks(`Left | Right | Center | Default\n${delimiter}\na | b | c | d`);
    assert.equal(block.kind, 'table');
    assert.deepEqual(block.align, ['left', 'right', 'center', null]);
  }
  assert.match(render('a | b | c\n:- | -: | :-:\nx | y | z'), /text-align:center/);
});

test('frunPolish: delimiter accepts one or more dashes, including short aligned cells', () => {
  const [block] = parseMarkdownBlocks('a | b | c | d\n- | :- | -: | :-:\nx | y | z | w');
  assert.equal(block.kind, 'table');
  assert.deepEqual(block.align, [null, 'left', 'right', 'center']);
});

test('frunPolish: short rows are padded and extra cells are discarded', () => {
  const [block] = parseMarkdownBlocks('a | b | c\n- | - | -\n1 | 2\n3 | 4 | 5 | 6\n|');
  assert.deepEqual(block.rows, [['1', '2', ''], ['3', '4', '5'], ['', '', '']]);
});

test('frunPolish: escaped pipes and matched single or multiple backtick spans stay in cells', () => {
  const [block] = parseMarkdownBlocks('A \\| B | `x|y` | ``a`|b``\n--- | --- | ---\nleft \\| right | `p|q` | ``r|s``');
  assert.deepEqual(block.header, ['A | B', '`x|y`', '``a`|b``']);
  assert.deepEqual(block.rows, [['left | right', '`p|q`', '``r|s``']]);
  assert.match(render('A | B\n- | -\n``a`|b`` | `c|d`'), /<code[^>]*>a`\|b<\/code>/);
});

test('frunPolish: backslashes inside code do not escape its closing backtick', () => {
  const [block] = parseMarkdownBlocks('A | B\n- | -\n`a\\` | value');
  assert.deepEqual(block.rows, [['`a\\`', 'value']]);
});

test('frunPolish: unmatched ticks do not swallow subsequent table separators', () => {
  assert.deepEqual(parseMarkdownBlocks('A | B\n- | -\n`open | value')[0].rows, [['`open', 'value']]);
});

test('frunPolish: escaped trailing pipe is cell content, not an outer separator', () => {
  const [block] = parseMarkdownBlocks('A | B\n- | -\nx | y\\|');
  assert.deepEqual(block.rows, [['x', 'y|']]);
});

test('frunPolish: headers without valid matching delimiters remain paragraphs', () => {
  for (const text of ['a | b', 'a | b\n-- | nope', 'a | b\n---', 'a | b\n--- | --- | ---', 'a | b\n-:- | -', 'a | b\n: | -']) {
    assert.deepEqual(parseMarkdownBlocks(text), [{ kind: 'paragraph', text: text.replaceAll('\n', ' ') }]);
  }
});

test('frunPolish: table ends at a paragraph, blank line or existing block marker', () => {
  for (const suffix of ['Next paragraph.', '\nNext paragraph.', '# Next', '- list | item']) {
    const blocks = parseMarkdownBlocks(`a | b\n--- | ---\nx | y\n${suffix}`);
    assert.equal(blocks[0].kind, 'table');
    assert.deepEqual(blocks[0].rows, [['x', 'y']]);
    assert.equal(blocks.length, 2);
  }
  assert.deepEqual(parseMarkdownBlocks('Intro\na | b\n- | -').map(b => b.kind), ['paragraph', 'table']);
});

test('frunPolish: partial streamed markdown renders every prefix without throwing', () => {
  const text = "**Waiting for bold**\n\n" + table + "\n\n```\npartial code";
  for (let end = 0; end <= text.length; end++) {
    assert.doesNotThrow(() => render(text.slice(0, end)));
  }
  assert.equal(parseMarkdownBlocks('| Priority | Pick |')[0].kind, 'paragraph');
  assert.equal(parseMarkdownBlocks('| Priority | Pick |\n|---|')[0].kind, 'paragraph');
  assert.equal(parseMarkdownBlocks('| Priority | Pick |\n|---|---|')[0].kind, 'table');
  assert.match(render('**unfinished'), /unfinished/);
});

test('frunPolish: existing headings, paragraphs, fences, lists and quotes survive extraction', () => {
  assert.deepEqual(parseMarkdownBlocks('# Head\n\ntext\n\n```ts\nx < y\n```\n- one\n* two\n\n1. first\n2. second\n> a\n> b'), [
    { kind: 'heading', level: 1, text: 'Head' }, { kind: 'paragraph', text: 'text' },
    { kind: 'code', text: 'x < y' }, { kind: 'list', ordered: false, items: ['one', 'two'] },
    { kind: 'list', ordered: true, items: ['first', 'second'] }, { kind: 'quote', text: 'a b' },
  ]);
  for (const separator of ['\r\n', '\r', '\u2028', '\u2029', '\u0085', '\v', '\f']) {
    assert.equal(parseMarkdownBlocks(`a | b${separator}- | -`)[0].kind, 'table');
  }
});

test('frunPolish: tables render inline emphasis, code and safe links in bordered scroll containers', () => {
  const html = render('A | B\n- | -\n**bold** *italic* _also_ `code` | [site](https://example.com)');
  for (const expected of ['overflow-x-auto', 'border-border', '<table', '<thead>', '<tbody>', '<strong>bold</strong>', '<em>italic</em>', '<em>also</em>', '>code</code>', 'target="_blank"', 'rel="noopener noreferrer"']) {
    assert.ok(html.includes(expected), expected);
  }
});

test('frunPolish: HTML stays literal in blocks, cells, code and link labels', () => {
  const payload = '<img src=x onerror="alert(1)"><script>alert(2)</script>';
  assert.deepEqual(parseMarkdownBlocks(payload), [{ kind: 'paragraph', text: payload }]);
  for (const text of [payload, `A | B\n- | -\n${payload} | ok`, "```\n" + payload + "\n```", `[${payload}](https://example.com)`]) {
    const html = render(text);
    assert.ok(html.includes('&lt;img'));
    assert.doesNotMatch(html, /<(?:img|script)\b/);
  }
});

test('frunPolish: only HTTP and HTTPS links become anchors with safe new-tab attributes', () => {
  for (const url of ['https://example.com', 'http://example.com']) {
    const html = render(`[site](${url})`);
    assert.match(html, /<a .*target="_blank" rel="noopener noreferrer"/);
  }
  for (const url of ['javascript:alert', 'data:text/html,boom', 'file:///tmp/test', '//example.com', '/relative']) {
    assert.doesNotMatch(render(`[site](${url})`), /<a\b/);
  }
});

test('frunPolish: adversarial 200 KB inputs parse and render inline in under one second each', () => {
  for (const pattern of ['|', '*[|', '[', '`', '`**[|']) {
    const text = pattern.repeat(Math.ceil(204800 / pattern.length)).slice(0, 204800);
    const start = performance.now();
    parseMarkdownBlocks(text);
    renderInline(text);
    const elapsed = performance.now() - start;
    assert.ok(elapsed < 1000, `${pattern}: ${elapsed.toFixed(1)}ms`);
  }
});

test('frunPolish: 200 KB multiline ragged table falls back without quadratic cell expansion', () => {
  const columns = 4000;
  const raw = [Array(columns).fill('header').join('|'), Array(columns).fill('---').join('|'),
    ...Array(12000).fill('|')].join('\n');
  const text = 'x'.repeat(204800 - raw.length) + raw;
  const start = performance.now();
  assert.deepEqual(parseMarkdownBlocks(text), [{ kind: 'code', text }]);
  const html = render(text);
  assert.match(html, /^<div[^>]*><pre\b/);
  assert.doesNotMatch(html, /<(?:table|th|td)\b/);
  const elapsed = performance.now() - start;
  assert.ok(elapsed < 1000, `multiline parse and render: ${elapsed.toFixed(1)}ms`);
});

test('frunPolish: cell budget includes headers and padding, with literal fallback at overflow', () => {
  const atLimit = ['a | b', '- | -', ...Array(MAX_TABLE_CELLS / 2 - 1).fill('|')].join('\n');
  const [table] = parseMarkdownBlocks(atLimit);
  assert.equal(table.kind, 'table');
  assert.equal(table.header.length + table.rows.flat().length, MAX_TABLE_CELLS);

  const overflow = `${atLimit}\n| <script>**literal**</script> \\| |`;
  const blocks = parseMarkdownBlocks(`${overflow}\n\nAfterwards.\n\na | b\n- | -\nx | y`);
  assert.deepEqual(blocks.map(block => block.kind), ['code', 'paragraph', 'table']);
  assert.equal(blocks[0].text, overflow);
  const html = render(overflow);
  assert.ok(html.includes('&lt;script&gt;**literal**&lt;/script&gt; \\|'));
  assert.doesNotMatch(html, /<(?:table|script|strong)\b/);
});

test('frunPolish: a header alone cannot exceed the table cell budget', () => {
  const text = `${Array(MAX_TABLE_CELLS + 1).fill('h').join('|')}\n${Array(MAX_TABLE_CELLS + 1).fill('-').join('|')}`;
  assert.deepEqual(parseMarkdownBlocks(text), [{ kind: 'code', text }]);
  assert.doesNotMatch(render(text), /<(?:table|th|td)\b/);
});

test('frunPolish: many small tables share one reply-wide rendering budget', () => {
  const smallTable = 'a | b\n- | -\nx | y';
  const count = MAX_TABLE_CELLS / 4;
  const text = Array(count + 2).fill(smallTable).join('\n\n');
  const blocks = parseMarkdownBlocks(text);
  assert.equal(blocks.length, count + 2);
  assert.equal(blocks.filter(block => block.kind === 'table').length, count);
  assert.deepEqual(blocks.slice(count), Array(2).fill({ kind: 'code', text: smallTable }));
  const html = render(text);
  assert.equal([...html.matchAll(/<(?:th|td)\b/g)].length, MAX_TABLE_CELLS);
});

test('frunPolish: Commander uses SafeMarkdown for assistant segments and fallback, users stay plain', () => {
  const commander = readFileSync(new URL('../src/components/CommanderChat.tsx', import.meta.url), 'utf8');
  assert.match(commander, /import \{ SafeMarkdown \} from "\.\.\/lib\/safeMarkdown"/);
  assert.match(commander, /sg\.kind === "text" \? \(\s*<SafeMarkdown[^>]+text=\{sg\.text/);
  assert.match(commander, /item\.role === "assistant" \? \(\s*<SafeMarkdown text=\{item\.content\} \/>\s*\) : \(\s*<div[^>]+whitespace-pre-wrap[^>]*>\{item\.content\}<\/div>/);
});

test('frunPolish: commander render path never uses raw HTML rendering', () => {
  const root = new URL('../src/', import.meta.url);
  const violations = ['lib/safeMarkdown.tsx', 'lib/markdownBlocks.ts', 'components/CommanderChat.tsx'].filter(name =>
    /dangerouslySetInnerHTML|\.innerHTML\b/.test(readFileSync(new URL(name, root), 'utf8')));
  assert.deepEqual(violations, [], 'Raw HTML rendering is forbidden in the commander render path');
});

test('frunPolish: card diff adds no raw HTML rendering anywhere in web/src', () => {
  // Include uncommitted repairs and committed card work, while allowing the
  // pre-existing RichOutput renderer outside this card's scope.
  const diff = execFileSync('git', ['diff', '--no-ext-diff', '--unified=0',
    '0b9bb2f9c2c864f227b926fb5834d36b54de7c04', '--', 'web/src'], {
    cwd: new URL('../../', import.meta.url), encoding: 'utf8',
  });
  assert.doesNotMatch(diff, /^\+(?!\+\+).*?(?:dangerouslySetInnerHTML|\.innerHTML\b)/m);
});

test('frunPolish: safe renderer adds no dependency and retains bounded inline parsing', () => {
  assert.doesNotMatch(source, /from ["'](?!(?:react|\.\/markdownBlocks)["'])[^"']+["']/);
  assert.match(source, /const MAX_SPAN = 512/);
});
