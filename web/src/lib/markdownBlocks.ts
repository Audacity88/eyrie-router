// Pure block parsing. Reply text stays data until React renders it.
export type Alignment = "left" | "center" | "right" | null;
export type MarkdownBlock =
  | { kind: "heading"; level: number; text: string }
  | { kind: "paragraph" | "code" | "quote"; text: string }
  | { kind: "list"; ordered: boolean; items: string[] }
  | { kind: "table"; align: Alignment[]; header: string[]; rows: string[][] };

// Include headers and padded cells, across all tables in a reply. Sparse
// rows must not multiply a small input into millions of React elements.
export const MAX_TABLE_CELLS = 4096;

/** Split only unescaped pipes outside matched backtick spans. Pre-indexing
 * matching runs avoids repeatedly scanning the suffix for unmatched ticks. */
function tableRow(line: string): { cells: string[]; hasPipe: boolean } {
  const text = line.trim();
  const runs: { start: number; end: number }[] = [];
  for (let i = 0; i < text.length; i++) {
    if (text[i] !== "`") continue;
    const start = i;
    while (text[i + 1] === "`") i++;
    runs.push({ start, end: i + 1 });
  }
  const next = new Map<number, number>();
  const closes = new Map<number, number>();
  for (let i = runs.length - 1; i >= 0; i--) {
    const run = runs[i];
    const length = run.end - run.start;
    const close = next.get(length);
    if (close !== undefined) closes.set(run.start, close);
    next.set(length, run.end);
  }
  const cells: string[] = [];
  let cell = "";
  let codeEnd = -1;
  let hasPipe = false;
  let lastPipe = -1;
  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    if (c === "\\" && (text[i + 1] === "|" || text[i + 1] === "\\")) {
      // Preserve escaped backslashes for the existing inline renderer.
      cell += text[i + 1] === "|" ? "|" : "\\\\";
      i++;
    } else if (c === "|" && i >= codeEnd) {
      cells.push(cell.trim());
      cell = "";
      hasPipe = true;
      lastPipe = i;
    } else {
      if (c === "`" && i >= codeEnd) codeEnd = closes.get(i) ?? -1;
      cell += c;
    }
  }
  cells.push(cell.trim());
  if (text.startsWith("|") && hasPipe) cells.shift();
  if (lastPipe === text.length - 1) cells.pop();
  return { cells, hasPipe };
}

function tableStart(lines: string[], i: number): Extract<MarkdownBlock, { kind: "table" }> | null {
  if (i + 1 >= lines.length || !lines[i].trim()) return null;
  // Avoid splitting ordinary paragraphs, particularly large streamed replies.
  if (!lines[i].includes("|") && !lines[i + 1].includes("|")) return null;
  const delimiter = tableRow(lines[i + 1]);
  if (!delimiter.cells.length || !delimiter.cells.every(cell => /^:?-+:?$/.test(cell))) return null;
  const header = tableRow(lines[i]);
  if ((!header.hasPipe && !delimiter.hasPipe) || header.cells.length !== delimiter.cells.length) return null;
  const align: Alignment[] = delimiter.cells.map(cell =>
    cell.startsWith(":") ? (cell.endsWith(":") ? "center" : "left") : (cell.endsWith(":") ? "right" : null),
  );
  return { kind: "table", align, header: header.cells, rows: [] };
}

function startsBlock(line: string): boolean {
  return line.startsWith("```") || /^#{1,3} \S/.test(line) || line.startsWith(">") || /^ *([-*]|\d+\.) +\S/.test(line);
}

export function parseMarkdownBlocks(text: string): MarkdownBlock[] {
  const lines = text.replace(/\r\n?|[\u2028\u2029\u0085\v\f]/g, "\n").split("\n");
  const blocks: MarkdownBlock[] = [];
  let remainingTableCells = MAX_TABLE_CELLS;
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    if (line.startsWith("```")) {
      const body: string[] = [];
      i++;
      while (i < lines.length && !lines[i].startsWith("```")) body.push(lines[i++]);
      if (i < lines.length) i++;
      blocks.push({ kind: "code", text: body.join("\n") });
      continue;
    }
    const heading = /^(#{1,3}) (\S.*)$/.exec(line);
    if (heading) {
      blocks.push({ kind: "heading", level: heading[1].length, text: heading[2] });
      i++;
      continue;
    }
    if (/^ *([-*]|\d+\.) +\S/.test(line)) {
      const ordered = /^ *\d+\./.test(line);
      const items: string[] = [];
      while (i < lines.length && /^ *([-*]|\d+\.) +\S/.test(lines[i])) {
        items.push(lines[i++].replace(/^ *([-*]|\d+\.) +/, ""));
      }
      blocks.push({ kind: "list", ordered, items });
      continue;
    }
    if (line.startsWith(">")) {
      const quote: string[] = [];
      while (i < lines.length && lines[i].startsWith(">")) quote.push(lines[i++].replace(/^>\s?/, ""));
      blocks.push({ kind: "quote", text: quote.join(" ") });
      continue;
    }
    if (!line.trim()) { i++; continue; }
    const table = tableStart(lines, i);
    if (table) {
      const start = i;
      let cells = table.header.length;
      let overBudget = cells > remainingTableCells;
      i += 2;
      while (i < lines.length && lines[i].trim() && !startsBlock(lines[i])) {
        const row = tableRow(lines[i]);
        if (!row.hasPipe) break;
        if (!overBudget) {
          cells += table.header.length;
          overBudget = cells > remainingTableCells;
          if (overBudget) table.rows = [];
          else table.rows.push(Array.from({ length: table.header.length }, (_, c) => row.cells[c] ?? ""));
        }
        i++;
      }
      if (overBudget) {
        // Preserve the whole table as literal text, including newlines and
        // escapes. Code blocks render text directly without per-cell or
        // inline-markup expansion. Keep scanning so later blocks survive.
        blocks.push({ kind: "code", text: lines.slice(start, i).join("\n") });
      } else {
        remainingTableCells -= cells;
        blocks.push(table);
      }
      continue;
    }
    const paragraph = [lines[i++]];
    while (i < lines.length && lines[i].trim() && !startsBlock(lines[i]) && !tableStart(lines, i)) paragraph.push(lines[i++]);
    blocks.push({ kind: "paragraph", text: paragraph.join(" ") });
  }
  return blocks;
}
