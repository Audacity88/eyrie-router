// safeMarkdown.tsx — minimal markdown → React elements for chief replies.
//
// WHY no library and no innerHTML: chief replies arrive over the public
// bridge, so they are untrusted. This renderer only ever creates React
// elements from text, so any HTML in a reply shows as literal text. Links
// are kept only for http(s) and open in a new tab with noopener.
//
// Supported: headings (#..###), paragraphs, fenced code, - / * / 1. lists,
// GFM tables, > quotes, **bold**, *italic* / _italic_, `code`, [text](https://...).

import type React from "react";
import { memo } from "react";
import { parseMarkdownBlocks } from "./markdownBlocks";

function safeHref(href: string): string | null {
  try {
    const u = new URL(href);
    return u.protocol === "https:" || u.protocol === "http:" ? u.toString() : null;
  } catch {
    return null;
  }
}

// Inline parsing is a single left-to-right scan, not a regex: chief replies
// are untrusted, and backtracking regexes over unmatched brackets are
// quadratic. Each opener looks for its closer within MAX_SPAN characters
// (an unclosed opener costs at most MAX_SPAN), and nested emphasis is
// parsed at most MAX_DEPTH deep, so the total work is O(n * MAX_SPAN).
const MAX_SPAN = 512;
const MAX_DEPTH = 4;

/** Index of `closer` in text[from, from+MAX_SPAN), or -1. Searches only
 *  that window (never the rest of the text), so an unclosed opener costs
 *  O(MAX_SPAN), not O(n). */
function findClose(text: string, from: number, closer: string): number {
  const window = text.slice(from, from + MAX_SPAN);
  const at = window.indexOf(closer);
  return at < 0 ? -1 : from + at;
}

export function renderInline(text: string, keyBase = "i", depth = 0): React.ReactNode[] {
  const out: React.ReactNode[] = [];
  let plain = "";
  let k = 0;
  const flush = () => {
    if (plain) out.push(plain);
    plain = "";
  };
  let i = 0;
  while (i < text.length) {
    const c = text[i];
    const key = `${keyBase}-${k}`;
    if (c === "`") {
      let after = i + 1;
      while (text[after] === "`") after++;
      const marker = text.slice(i, after);
      const window = text.slice(after, after + MAX_SPAN);
      let offset = window.indexOf(marker);
      while (offset >= 0 && (text[after + offset - 1] === "`" || text[after + offset + marker.length] === "`")) {
        offset = window.indexOf(marker, offset + marker.length);
      }
      const end = offset < 0 ? -1 : after + offset;
      if (end > after) {
        flush();
        out.push(<code key={key} className="rounded bg-bg px-1 font-mono text-[11px]">{text.slice(after, end)}</code>);
        k++;
        i = end + marker.length;
        continue;
      }
      // Consume an unmatched run together, including very long runs.
      plain += marker;
      i = after;
      continue;
    } else if (c === "*" && text[i + 1] === "*" && depth < MAX_DEPTH) {
      const end = findClose(text, i + 2, "**");
      if (end > i + 2) {
        flush();
        out.push(<strong key={key}>{renderInline(text.slice(i + 2, end), key, depth + 1)}</strong>);
        k++;
        i = end + 2;
        continue;
      }
    } else if ((c === "*" || c === "_") && depth < MAX_DEPTH && text[i + 1] && !/\s/.test(text[i + 1]) && text[i + 1] !== c) {
      const end = findClose(text, i + 1, c);
      if (end > i + 1) {
        flush();
        out.push(<em key={key}>{renderInline(text.slice(i + 1, end), key, depth + 1)}</em>);
        k++;
        i = end + 1;
        continue;
      }
    } else if (c === "[") {
      const mid = findClose(text, i + 1, "](");
      if (mid > i + 1 && !text.slice(i + 1, mid).includes("[")) {
        const end = findClose(text, mid + 2, ")");
        const href = end > mid + 2 ? text.slice(mid + 2, end) : "";
        if (href && !/\s/.test(href)) {
          flush();
          const label = text.slice(i + 1, mid);
          const safe = safeHref(href);
          out.push(
            safe ? (
              <a key={key} href={safe} target="_blank" rel="noopener noreferrer" className="text-accent underline">
                {label}
              </a>
            ) : (
              <span key={key}>{label}</span>
            ),
          );
          k++;
          i = end + 1;
          continue;
        }
      }
    }
    plain += c;
    i++;
  }
  flush();
  return out;
}

/** Memoised because chat timers re-render stored replies. */
export const SafeMarkdown = memo(function SafeMarkdown({ text }: { text: string }) {
  const blocks = parseMarkdownBlocks(text).map((block, b) => {
    const key = `b${b}`;
    switch (block.kind) {
      case "heading":
        return <div key={key} className={block.level === 1 ? "text-sm font-semibold" : "text-xs font-semibold"}>{renderInline(block.text, key)}</div>;
      case "code":
        return <pre key={key} className="overflow-x-auto rounded bg-bg p-2 font-mono text-[11px] whitespace-pre">{block.text}</pre>;
      case "list": {
        const items = block.items.map((item, n) => <li key={`${key}-${n}`}>{renderInline(item, `${key}-${n}`)}</li>);
        return block.ordered
          ? <ol key={key} className="list-decimal pl-4 space-y-0.5">{items}</ol>
          : <ul key={key} className="list-disc pl-4 space-y-0.5">{items}</ul>;
      }
      case "quote":
        return <blockquote key={key} className="border-l-2 border-border pl-2 text-text-muted">{renderInline(block.text, key)}</blockquote>;
      case "table":
        return (
          <div key={key} className="max-w-full overflow-x-auto">
            <table className="w-full border-collapse text-[11px]">
              <thead><tr>{block.header.map((cell, c) => (
                <th key={c} scope="col" style={{ textAlign: block.align[c] ?? "left" }} className="border border-border bg-bg px-2 py-1 font-semibold">
                  {renderInline(cell, `${key}-h${c}`)}
                </th>
              ))}</tr></thead>
              <tbody>{block.rows.map((row, r) => <tr key={r}>{row.map((cell, c) => (
                <td key={c} style={{ textAlign: block.align[c] ?? "left" }} className="border border-border px-2 py-1 align-top">
                  {renderInline(cell, `${key}-${r}-${c}`)}
                </td>
              ))}</tr>)}</tbody>
            </table>
          </div>
        );
      case "paragraph":
        return <p key={key}>{renderInline(block.text, key)}</p>;
    }
  });
  return <div className="min-w-0 max-w-full space-y-1.5 text-xs text-text break-words">{blocks}</div>;
});
