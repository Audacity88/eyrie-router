// Commander chat panel — persistent right-side panel for talking to Eyrie.
//
// Visible on all routes. Expand/collapse state persists via localStorage.
// Streams from POST /api/commander/chat (SSE), rehydrates from
// GET /api/commander/history on mount. Tool-call events render inline
// as collapsible cards. Confirm-tier tool calls pause the turn and show
// an approve/deny widget. Context-window usage bar updates from each
// `done` event. Memory drawer lists entries from GET /api/commander/memory.

import { useCallback, useEffect, useRef, useState } from "react";
import {
  MessageSquare,
  PanelRightClose,
  PanelRightOpen,
  Send,
  Loader2,
  Brain,
  ChevronDown,
  ChevronRight,
  Trash2,
  Check,
  X,
} from "lucide-react";
import {
  streamCommanderChat,
  confirmCommanderAction,
  fetchCommanderHistory,
  fetchCommanderStatus,
  revokeCommanderAlways,
  clearCommanderHistory,
  fetchCommanderMemory,
} from "../lib/api";
import type {
  CommanderEvent,
  CommanderHistoryMessage,
  CommanderStatus,
  MemoryEntry,
} from "../lib/types";
import { useAutoScroll } from "../lib/useAutoScroll";
import { KEYS_CHANGED_EVENT, COMMANDER_PREFILL_EVENT } from "../lib/events";
import { useData } from "../lib/DataContext";
import ChiefChat from "./ChiefChat";
import { SafeMarkdown } from "../lib/safeMarkdown";
import { commanderUnavailable, normalizeCommanderHistory } from "../lib/commanderAvailability";

// ── Types ────────────────────────────────────────────────────────────

interface ToolCallEntry {
  id: string;
  name: string;
  args: Record<string, unknown>;
  output?: string;
  error?: boolean;
  done: boolean;
}

interface ConfirmEntry {
  id: string;
  tool: string;
  args: Record<string, unknown>;
  summary: string;
  status: "pending" | "approved" | "denied";
  always?: boolean;
}

/** One piece of an assistant turn, kept in arrival order so text, tool
 *  calls and approvals interleave the way they happened (a continuation
 *  turn after an approval appends below the approval, not above it). */
type Segment =
  | { kind: "text"; text: string }
  | { kind: "tool"; tc: ToolCallEntry }
  | { kind: "confirm"; c: ConfirmEntry }
  | { kind: "auto"; tool: string; summary: string };

/** A rendered chat item — either a full message or a streaming delta. */
interface ChatItem {
  role: "user" | "assistant";
  content: string;
  /** Text, tool calls and approvals in order (live turns and history). */
  segments?: Segment[];
}

function parseArgs(raw: string): Record<string, unknown> {
  try {
    const v = JSON.parse(raw || "{}");
    return v && typeof v === "object" ? v : {};
  } catch {
    return { raw };
  }
}

/** Rebuild the panel from stored history so a reload looks like the live
 *  view: one commander item per turn, tool calls as cards with their
 *  results (not raw JSON text), and still-open approvals as cards. */
function historyToItems(history: CommanderHistoryMessage[], status: CommanderStatus | null): ChatItem[] {
  let items: ChatItem[] = [];
  for (const m of history) {
    if (m.role === "user") {
      items.push({ role: "user", content: m.content });
    } else if (m.role === "assistant") {
      if (m.content) items = pushSegment(items, { kind: "text", text: m.content });
      for (const tc of m.tool_calls || []) {
        items = pushSegment(items, {
          kind: "tool",
          tc: { id: tc.id, name: tc.function.name, args: parseArgs(tc.function.arguments), done: false },
        });
      }
    } else if (m.role === "tool") {
      const isErr = m.content.startsWith("error:");
      items = mapSegments(items, (sg) =>
        sg.kind === "tool" && sg.tc.id === m.tool_call_id
          ? { kind: "tool", tc: { ...sg.tc, output: m.content, error: isErr, done: true } }
          : sg,
      );
    }
  }
  const pending = status?.pending || [];
  items = items.map((item) => {
    if (!item.segments) return item;
    const segs: Segment[] = [];
    for (const sg of item.segments) {
      if (sg.kind === "tool" && !sg.tc.done) {
        const pa = pending.find((p) => p.tool_call_id === sg.tc.id);
        segs.push(sg);
        if (pa) {
          segs.push({ kind: "confirm", c: { id: pa.id, tool: pa.tool, args: pa.args, summary: pa.summary, status: "pending" } });
        } else if (!status?.running) {
          // No result, no open approval, nothing running: it will never finish.
          segs[segs.length - 1] = { kind: "tool", tc: { ...sg.tc, done: true, error: true, output: "(no result recorded: expired, denied or interrupted)" } };
        }
        continue;
      }
      segs.push(sg);
    }
    return { ...item, segments: segs };
  });
  return items;
}

function segText(segs: Segment[] | undefined): string {
  return (segs || []).map((sg) => (sg.kind === "text" ? sg.text : "")).join("");
}

/** Append a segment to the last assistant item, creating it if needed. */
function pushSegment(prev: ChatItem[], seg: Segment): ChatItem[] {
  const copy = [...prev];
  const last = copy[copy.length - 1];
  if (last?.role === "assistant") {
    const segs: Segment[] = [...(last.segments || (last.content ? [{ kind: "text" as const, text: last.content }] : []))];
    const tail = segs[segs.length - 1];
    if (seg.kind === "text" && tail?.kind === "text") {
      segs[segs.length - 1] = { kind: "text", text: tail.text + seg.text };
    } else {
      segs.push(seg);
    }
    copy[copy.length - 1] = { ...last, segments: segs, content: segText(segs) };
  } else {
    copy.push({ role: "assistant", content: seg.kind === "text" ? seg.text : "", segments: [seg] });
  }
  return copy;
}

/** Update segments of every item via fn (tool results, approval status). */
function mapSegments(prev: ChatItem[], fn: (sg: Segment) => Segment): ChatItem[] {
  return prev.map((item) => (item.segments ? { ...item, segments: item.segments.map(fn) } : item));
}

interface ContextUsage {
  tokens: number;
  window: number;
}

// ── Component ────────────────────────────────────────────────────────

const STORAGE_KEY = "eyrie-commander-chat-expanded";
const TARGET_KEY = "eyrie-chat-target";

type ChatTarget = "commander" | "chief";

interface Props {
  /** Current onboarding phase — drives context-aware greeting + chips. */
  phase?: string;
}

export default function CommanderChat({ phase }: Props) {
  const { backendPollingPaused } = useData();
  const [expanded, setExpanded] = useState(() => {
    try {
      const saved = localStorage.getItem(STORAGE_KEY);
      return saved === null ? true : saved === "true";
    } catch {
      return true;
    }
  });
  const [target, setTarget] = useState<ChatTarget>(() => {
    try {
      return localStorage.getItem(TARGET_KEY) === "chief" ? "chief" : "commander";
    } catch {
      return "commander";
    }
  });
  useEffect(() => {
    try { localStorage.setItem(TARGET_KEY, target); } catch { /* private mode */ }
  }, [target]);
  const [items, setItems] = useState<ChatItem[]>([]);
  const [input, setInput] = useState("");
  const [streaming, setStreaming] = useState(false);
  const [contextUsage, setContextUsage] = useState<ContextUsage | null>(null);
  const [memories, setMemories] = useState<MemoryEntry[]>([]);
  const [memoryOpen, setMemoryOpen] = useState(false);
  const [unavailable, setUnavailable] = useState(false);
  // A turn still running server-side after a reload (no stream attached).
  const [reattached, setReattached] = useState(false);
  const [alwaysAllowed, setAlwaysAllowed] = useState<string[]>([]);

  const { ref: scrollRef } = useAutoScroll([items]);
  const inputRef = useRef<HTMLTextAreaElement>(null);
  const controllerRef = useRef<AbortController | null>(null);
  const availabilityRequestRef = useRef<{ controller: AbortController; pending: boolean } | null>(null);

  useEffect(() => {
    try { localStorage.setItem(STORAGE_KEY, String(expanded)); } catch { /* private mode */ }
  }, [expanded]);

  // ── Shared rehydration logic ──────────────────────────────────────

  /** A newer probe, key mutation or successful stream supersedes older
   * requests. Capture each controller locally so stale failures cannot
   * overwrite current availability, even when the transport ignores abort. */
  const rehydrate = useCallback(async (source: "mount" | "keys-changed" | "poll" = "poll", refresh = true, background = false) => {
    if (backendPollingPaused) return;
    // A slow probe must finish rather than being cancelled on every tick.
    if (background && availabilityRequestRef.current?.pending && !availabilityRequestRef.current.controller.signal.aborted) return;
    availabilityRequestRef.current?.controller.abort();
    const ac = new AbortController();
    const request = { controller: ac, pending: true };
    availabilityRequestRef.current = request;
    try {
      let history: CommanderHistoryMessage[];
      try {
        history = normalizeCommanderHistory(await fetchCommanderHistory());
      } catch (error) {
        const aborted = ac.signal.aborted || (error instanceof Error && error.name === "AbortError");
        setUnavailable(prev => commanderUnavailable(prev, aborted ? "aborted" : `${source}-fail`));
        return;
      }
      if (ac.signal.aborted) return;
      setUnavailable(prev => commanderUnavailable(prev, `${source}-ok`));
      if (!refresh) return;
      const status = await fetchCommanderStatus().catch(() => null);
      if (ac.signal.aborted) return;
      // Don't clobber a live stream's in-progress segments.
      if (!controllerRef.current || controllerRef.current.signal.aborted) {
        setItems(historyToItems(history, status));
        if (status?.running) {
          setStreaming(true);
          setReattached(true);
        }
      }
      if (status) setAlwaysAllowed(status.always_allowed || []);
      fetchCommanderMemory().then(mem => { if (!ac.signal.aborted) setMemories(mem); }).catch(() => {});
    } catch {
      // History conversion and advisory refresh failures say nothing about
      // saved keys. Preserve the current items and successful availability.
    } finally {
      request.pending = false;
    }
  }, [backendPollingPaused]);

  useEffect(() => {
    void rehydrate("mount");
    return () => { availabilityRequestRef.current?.controller.abort(); };
  }, [rehydrate]);

  // Key mutations notify the panel from every page, even while collapsed.
  useEffect(() => {
    const handler = () => { void rehydrate("keys-changed"); };
    window.addEventListener(KEYS_CHANGED_EVENT, handler);
    return () => { window.removeEventListener(KEYS_CHANGED_EVENT, handler); };
  }, [rehydrate]);

  // Fast recovery while unavailable, slower checks for later key deletion.
  useEffect(() => {
    if (backendPollingPaused) return;
    const id = setInterval(() => { void rehydrate("poll", unavailable, true); }, unavailable ? 5_000 : 15_000);
    return () => { clearInterval(id); };
  }, [unavailable, rehydrate, backendPollingPaused]);

  // After a reload mid-turn there is no stream to tell us when the turn
  // ends, so poll status and rehydrate once it stops running.
  useEffect(() => {
    if (!reattached || backendPollingPaused) return;
    let cancelled = false;
    const id = setInterval(async () => {
      try {
        const st = await fetchCommanderStatus();
        if (cancelled) return;
        if (!st.running) {
          setReattached(false);
          setStreaming(false);
          await rehydrate();
        } else if (st.pending.length > 0) {
          await rehydrate();
        }
      } catch { /* next tick */ }
    }, 3_000);
    return () => { cancelled = true; clearInterval(id); };
  }, [reattached, backendPollingPaused, rehydrate]);

  // ── SSE event handler ──────────────────────────────────────────────

  const handleEvent = useCallback((event: CommanderEvent) => {
    if (event.type === "delta" || event.type === "message" || event.type === "done") {
      availabilityRequestRef.current?.controller.abort();
      setUnavailable(prev => commanderUnavailable(prev, "stream-ok"));
    }
    switch (event.type) {
      case "delta":
        setItems((prev) => pushSegment(prev, { kind: "text", text: event.text }));
        break;

      case "tool_call":
        setItems((prev) =>
          pushSegment(prev, { kind: "tool", tc: { id: event.id, name: event.name, args: event.args, done: false } }),
        );
        break;

      case "tool_result":
        setItems((prev) =>
          mapSegments(prev, (sg) =>
            sg.kind === "tool" && sg.tc.id === event.id
              ? { kind: "tool", tc: { ...sg.tc, output: event.output, error: event.error, done: true } }
              : sg,
          ),
        );
        break;

      case "confirm_required":
        setItems((prev) =>
          pushSegment(prev, {
            kind: "confirm",
            c: { id: event.id, tool: event.tool, args: event.args, summary: event.summary, status: "pending" },
          }),
        );
        break;

      case "auto_approved":
        setItems((prev) => pushSegment(prev, { kind: "auto", tool: event.tool, summary: event.summary }));
        break;

      case "message":
        // Finalize. Deltas already placed the text in order, so leave the
        // segments alone unless the final content disagrees with what
        // streamed (a dropped delta); never collapse text into one block.
        setItems((prev) => {
          const last = prev[prev.length - 1];
          if (last?.role !== "assistant") return prev;
          const segs = last.segments || [];
          const streamed = segText(segs);
          if (streamed === event.content || streamed.endsWith(event.content)) return prev;
          if (event.content.startsWith(streamed)) {
            return pushSegment(prev, { kind: "text", text: event.content.slice(streamed.length) });
          }
          const copy = [...prev];
          copy[copy.length - 1] = {
            ...last,
            content: event.content,
            segments: [...segs.filter((sg) => sg.kind !== "text"), { kind: "text", text: event.content }],
          };
          return copy;
        });
        break;

      case "done":
        setStreaming(false);
        if (event.context_tokens && event.context_window) {
          setContextUsage({ tokens: event.context_tokens, window: event.context_window });
        }
        // Refresh memory (the commander may have used remember/forget)
        fetchCommanderMemory().then(setMemories).catch(() => {});
        break;

      case "error":
        // The stream failed, but the server turn may still be running
        // (dropped connection): let the status poll decide when to re-enable send.
        if (/^commander unavailable\b/i.test(event.error)) {
          availabilityRequestRef.current?.controller.abort();
          setUnavailable(prev => commanderUnavailable(prev, "stream-fail-unavailable"));
          setStreaming(false);
          setReattached(false);
        } else {
          setReattached(true);
        }
        setItems((prev) => pushSegment(prev, { kind: "text", text: `\n\n**Error:** ${event.error}` }));
        break;
    }
  }, []);

  useEffect(() => {
    if (!backendPollingPaused) return;
    controllerRef.current?.abort();
    setStreaming(false);
    availabilityRequestRef.current?.controller.abort();
  }, [backendPollingPaused]);

  // ── Actions ────────────────────────────────────────────────────────

  const send = useCallback(() => {
    const msg = input.trim();
    if (!msg || streaming || backendPollingPaused) return;
    setInput("");
    setItems((prev) => [...prev, { role: "user", content: msg }]);
    setStreaming(true);
    const ac = streamCommanderChat(msg, event => { if (!ac.signal.aborted) handleEvent(event); });
    controllerRef.current = ac;
  }, [input, streaming, backendPollingPaused, handleEvent]);

  const handleConfirm = useCallback((id: string, approved: boolean, always?: boolean) => {
    if (backendPollingPaused) return;
    let key = "";
    // Update the confirmation entry status
    setItems((prev) =>
      mapSegments(prev, (sg) => {
        if (sg.kind === "confirm" && sg.c.id === id) {
          key = alwaysKey(sg.c.tool, sg.c.args);
          return { kind: "confirm", c: { ...sg.c, status: approved ? ("approved" as const) : ("denied" as const), always } };
        }
        return sg;
      }),
    );
    if (approved && always && key) setAlwaysAllowed((prev) => (prev.includes(key) ? prev : [...prev, key].sort()));
    // Abort any existing controller before starting a new one
    controllerRef.current?.abort();
    // Stream the continuation turn
    setReattached(false);
    setStreaming(true);
    const ac = confirmCommanderAction(id, approved, event => { if (!ac.signal.aborted) handleEvent(event); }, undefined, always);
    controllerRef.current = ac;
  }, [backendPollingPaused, handleEvent]);

  const handleRevokeAlways = useCallback(async (tool: string) => {
    try {
      setAlwaysAllowed(await revokeCommanderAlways(tool));
    } catch { /* silent */ }
  }, []);

  const handleClear = useCallback(async () => {
    if (backendPollingPaused) return;
    try {
      await clearCommanderHistory();
      setItems([]);
      setContextUsage(null);
    } catch { /* silent */ }
  }, [backendPollingPaused]);

  // Stop only detaches this view: the server turn keeps running (and a
  // wait=true exchange keeps waiting). Keep send disabled and poll status
  // until the server says the turn ended, so a second turn can't start.
  const stop = useCallback(() => {
    controllerRef.current?.abort();
    setReattached(true);
  }, []);

  /** Pre-fill the chat input (used by "ask commander" CTAs). */
  const prefill = useCallback((text: string) => {
    // "Ask commander" actions target the commander: switch back to it if
    // the Chief tab is showing, or the prefilled input would be unmounted.
    setTarget("commander");
    setInput(text);
    if (!expanded) setExpanded(true);
    // Two frames: one for the target switch to mount the commander input.
    requestAnimationFrame(() => requestAnimationFrame(() => inputRef.current?.focus()));
  }, [expanded]);

  // Listen for prefill events dispatched by other components (avoids
  // prop-drilling through every layer).
  useEffect(() => {
    const handler = (e: Event) => {
      const detail = (e as CustomEvent<string>).detail;
      if (detail) prefill(detail);
    };
    window.addEventListener(COMMANDER_PREFILL_EVENT, handler);
    return () => window.removeEventListener(COMMANDER_PREFILL_EVENT, handler);
  }, [prefill]);

  // ── Collapsed strip ────────────────────────────────────────────────

  // Abort any in-flight SSE stream on unmount so handleEvent doesn't
  // try to setState on an unmounted component.
  useEffect(() => {
    return () => { controllerRef.current?.abort(); };
  }, []);

  if (!expanded) {
    return (
      <button
        onClick={() => setExpanded(true)}
        aria-label="expand commander chat"
        aria-expanded={false}
        className="flex w-11 shrink-0 cursor-pointer flex-col items-center gap-2 border-l border-border bg-surface py-4 hover:bg-surface-hover transition-colors focus-visible:outline focus-visible:outline-2 focus-visible:outline-accent"
        title="expand commander chat"
      >
        <PanelRightOpen className="h-4 w-4 text-text-muted" />
        <span className="text-[9px] text-text-muted [writing-mode:vertical-rl] rotate-180">
          commander
        </span>
      </button>
    );
  }

  // ── Context-aware chips ────────────────────────────────────────────

  const chips = getChips(phase);

  // ── Expanded panel ─────────────────────────────────────────────────

  const usagePct = contextUsage && contextUsage.window > 0
    ? Math.round((contextUsage.tokens / contextUsage.window) * 100)
    : null;

  return (
    <div className="flex w-[380px] shrink-0 flex-col border-l border-border bg-surface">
      {/* Header */}
      <div className="flex items-center gap-2 border-b border-border px-3 py-2">
        <MessageSquare className="h-3.5 w-3.5 text-purple" />
        <div className="flex flex-1 items-center gap-1" role="tablist" aria-label="chat target">
          {(["commander", "chief"] as const).map((t) => (
            <button
              key={t}
              role="tab"
              aria-selected={target === t}
              onClick={() => setTarget(t)}
              className={`rounded px-1.5 py-0.5 text-xs font-semibold transition-colors ${
                target === t ? "bg-surface-hover text-text" : "text-text-muted hover:text-text"
              }`}
              title={t === "chief" ? "talk to the chief (same as Workbench)" : "talk to the Eyrie commander"}
            >
              {t === "chief" ? "Chief" : "commander"}
            </button>
          ))}
        </div>

        {target === "commander" && (<>
        {/* Memory badge */}
        {memories.length > 0 && (
          <button
            onClick={() => setMemoryOpen(!memoryOpen)}
            className="flex items-center gap-1 rounded px-1.5 py-0.5 text-[10px] text-text-muted hover:bg-surface-hover transition-colors"
            title="commander memory"
          >
            <Brain className="h-3 w-3" />
            {memories.length}
          </button>
        )}

        {/* Context usage bar */}
        {usagePct !== null && (
          <div
            className="h-1.5 w-12 rounded-full bg-border overflow-hidden"
            title={`${contextUsage!.tokens.toLocaleString()} / ${contextUsage!.window.toLocaleString()} tokens (${usagePct}%)`}
          >
            <div
              className={`h-full rounded-full transition-all ${
                usagePct > 80 ? "bg-red" : usagePct > 50 ? "bg-yellow" : "bg-green"
              }`}
              style={{ width: `${Math.min(usagePct, 100)}%` }}
            />
          </div>
        )}

        {/* Tools set to always-approve (until Eyrie restarts); click to revoke */}
        {alwaysAllowed.map((t) => (
          <button
            key={t}
            onClick={() => handleRevokeAlways(t)}
            className="flex items-center gap-0.5 rounded border border-yellow/30 bg-yellow/5 px-1.5 py-0.5 text-[9px] text-yellow hover:bg-yellow/10"
            title={`${t} runs without asking until Eyrie restarts. Click to ask again.`}
          >
            auto: {t.length > 28 ? t.slice(0, 28) + "…" : t} <X className="h-2.5 w-2.5" />
          </button>
        ))}

        {/* Clear history */}
        <button
          onClick={handleClear}
          className="text-text-muted hover:text-red transition-colors"
          title="clear chat history"
        >
          <Trash2 className="h-3 w-3" />
        </button>

        </>)}

        {/* Collapse */}
        <button
          onClick={() => setExpanded(false)}
          className="text-text-muted hover:text-text transition-colors"
          title="collapse panel"
        >
          <PanelRightClose className="h-3.5 w-3.5" />
        </button>
      </div>

      {target === "chief" ? <ChiefChat /> : (<>
      {/* Memory drawer */}
      {memoryOpen && memories.length > 0 && (
        <div className="border-b border-border bg-bg px-3 py-2 max-h-48 overflow-y-auto">
          <div className="text-[10px] font-medium uppercase tracking-wider text-text-muted mb-1">
            memory ({memories.length})
          </div>
          <div className="space-y-1">
            {memories.map((m) => (
              <div key={m.key} className="text-[10px]">
                <span className="font-medium text-purple">{m.key}</span>
                <span className="text-text-muted">: </span>
                <span className="text-text-secondary">{m.value}</span>
              </div>
            ))}
          </div>
        </div>
      )}

      {/* Unavailable — nudge toward Phase 0 setup */}
      {unavailable && (
        <div className="border-b border-border bg-bg px-3 py-2 text-[10px] text-text-muted">
          Add an API key in the <span className="font-medium text-text">commander</span> phase to get started.
        </div>
      )}

      {/* Messages */}
      <div ref={scrollRef} className="flex-1 overflow-y-auto px-3 py-3 space-y-3">
        {/* Greeting when empty */}
        {items.length === 0 && !unavailable && (
          <div className="text-xs text-text-muted space-y-2">
            <p>
              Welcome to Eyrie! I'll be your commander — I can help you
              pick a framework, walk through installs, or explain any of the steps.
            </p>
            <p>
              If you're not sure where to start, ZeroClaw is a solid default:
              fast, sandboxed, and works with OpenRouter.
            </p>
          </div>
        )}

        {items.map((item, i) => (
          <div key={i}>
            {/* Role label */}
            <div className={`text-[10px] font-medium mb-0.5 ${
              item.role === "user" ? "text-accent" : "text-purple"
            }`}>
              {item.role === "user" ? "you" : "commander"}
            </div>

            {/* Content: live turns render segments in arrival order */}
            {item.segments ? (
              item.segments.map((sg, j) =>
                sg.kind === "text" ? (
                  <SafeMarkdown key={`t${j}`} text={sg.text.replace(/^\n+/, "")} />
                ) : sg.kind === "tool" ? (
                  <ToolCallCard key={sg.tc.id} tc={sg.tc} />
                ) : sg.kind === "auto" ? (
                  <div key={`a${j}`} className="mt-1 text-[10px] text-yellow">
                    auto-approved: {sg.summary}
                  </div>
                ) : (
                  <ConfirmCard key={sg.c.id} entry={sg.c} onConfirm={handleConfirm} />
                ),
              )
            ) : item.role === "assistant" ? (
              <SafeMarkdown text={item.content} />
            ) : (
              <div className="text-xs text-text whitespace-pre-wrap">{item.content}</div>
            )}
          </div>
        ))}

        {/* Streaming indicator */}
        {streaming && (
          <div className="flex items-center gap-2 text-[10px] text-text-muted">
            <Loader2 className="h-3 w-3 animate-spin" />
            {reattached ? (
              <span>checking the server: send unlocks when its turn ends...</span>
            ) : (
              <>
                <span>thinking...</span>
                <button onClick={stop} className="text-text-muted hover:text-red transition-colors">
                  stop
                </button>
              </>
            )}
          </div>
        )}
      </div>

      {/* Suggestion chips (hidden when unavailable) */}
      {!unavailable && items.length === 0 && chips.length > 0 && (
        <div className="flex flex-wrap gap-1.5 px-3 pb-2">
          {chips.map((chip) => (
            <button
              key={chip}
              onClick={() => { setInput(chip); inputRef.current?.focus(); }}
              className="rounded-full border border-purple/30 bg-purple/5 px-2.5 py-1 text-[10px] text-purple hover:bg-purple/10 transition-colors"
            >
              {chip}
            </button>
          ))}
        </div>
      )}

      {/* Input */}
      <div className="border-t border-border px-3 py-2">
        <div className="flex items-end gap-2">
          <textarea
            ref={inputRef}
            value={input}
            aria-label="Message the commander"
            onChange={(e) => setInput(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !e.shiftKey) {
                e.preventDefault();
                send();
              }
            }}
            disabled={unavailable || backendPollingPaused}
            placeholder={backendPollingPaused ? "backend is stopped" : unavailable ? "set up an API key first" : "ask the commander..."}
            rows={1}
            className="flex-1 resize-none rounded border border-border bg-bg px-2 py-1.5 text-xs text-text placeholder:text-text-muted focus:border-accent focus:outline-none disabled:opacity-40 disabled:cursor-not-allowed"
          />
          <button
            onClick={send}
            disabled={unavailable || backendPollingPaused || !input.trim() || streaming}
            className="rounded bg-purple px-2 py-1.5 text-white transition-colors hover:bg-purple/80 disabled:opacity-30"
          >
            <Send className="h-3 w-3" />
          </button>
        </div>
      </div>
      </>)}
    </div>
  );
}

// ── Sub-components ───────────────────────────────────────────────────

function ToolCallCard({ tc }: { tc: ToolCallEntry }) {
  const [open, setOpen] = useState(false);
  return (
    <div className="mt-1 rounded border border-border bg-bg text-[10px]">
      <button
        onClick={() => setOpen(!open)}
        className="flex w-full items-center gap-1.5 px-2 py-1 text-left"
      >
        {tc.done ? (
          tc.error ? (
            <X className="h-3 w-3 text-red shrink-0" />
          ) : (
            <Check className="h-3 w-3 text-green shrink-0" />
          )
        ) : (
          <Loader2 className="h-3 w-3 animate-spin text-blue shrink-0" />
        )}
        <span className="font-medium text-text flex-1 truncate">
          {tc.name}
          {tc.name === "send_to_project" && <SendStatus tc={tc} />}
        </span>
        {open ? <ChevronDown className="h-3 w-3 text-text-muted" /> : <ChevronRight className="h-3 w-3 text-text-muted" />}
      </button>
      {open && (
        <div className="border-t border-border px-2 py-1 space-y-1">
          <div className="text-text-muted">
            args: <code className="text-text-secondary">{JSON.stringify(tc.args)}</code>
          </div>
          {tc.output && (
            <div className="text-text-muted">
              result: <code className="text-text-secondary whitespace-pre-wrap break-all">{tc.output.length > 500 ? tc.output.slice(0, 500) + "..." : tc.output}</code>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

/** Mirrors commander.AlwaysKey: tool, plus project when the call names one. */
function alwaysKey(tool: string, args: Record<string, unknown>): string {
  return typeof args.project_id === "string" && args.project_id ? `${tool}:${args.project_id}` : tool;
}

/** For send_to_project: who it is waiting on, and afterwards who did not answer. */
function SendStatus({ tc }: { tc: ToolCallEntry }) {
  const to = Array.isArray(tc.args.to) ? (tc.args.to as unknown[]).map(String) : [];
  if (!tc.done) {
    if (!tc.args.wait) return null;
    const waitS = typeof tc.args.wait_s === "number" ? tc.args.wait_s : 30;
    return (
      <span className="ml-1 font-normal text-text-muted">
        · waiting up to {waitS}s{to.length > 1 ? " each" : ""} for {to.length ? to.join(", ") : "the routed agent (@mention or captain)"}
      </span>
    );
  }
  let noReply: string[] = [];
  let waitingOn: string[] = [];
  let stillRunning = false;
  try {
    const out = JSON.parse(tc.output || "{}");
    if (Array.isArray(out.no_reply)) noReply = out.no_reply.map(String);
    if (Array.isArray(out.waiting_on)) waitingOn = out.waiting_on.map(String);
    stillRunning = out.status === "still_running";
  } catch { /* not JSON */ }
  if (stillRunning) {
    return (
      <span className="ml-1 font-normal text-yellow">
        · stopped waiting{waitingOn.length ? ` for ${waitingOn.join(", ")}` : ""}; replies will land in the project chat
      </span>
    );
  }
  if (!noReply.length) return null;
  return <span className="ml-1 font-normal text-red">· no reply: {noReply.join(", ")}</span>;
}

function ConfirmCard({
  entry,
  onConfirm,
}: {
  entry: ConfirmEntry;
  onConfirm: (id: string, approved: boolean, always?: boolean) => void;
}) {
  const resolved = entry.status !== "pending";
  return (
    <div className={`mt-1 rounded border px-3 py-2 text-xs ${
      resolved
        ? entry.status === "approved"
          ? "border-green/30 bg-green/5"
          : "border-red/30 bg-red/5"
        : "border-yellow/30 bg-yellow/5"
    }`}>
      <div className="font-medium text-text">{entry.summary}</div>
      <div className="mt-0.5 text-[10px] text-text-muted">
        tool: {entry.tool}
        {Array.isArray(entry.args.to) && ` · to: ${(entry.args.to as unknown[]).join(", ")}`}
        {entry.args.wait === true && ` · wait ${typeof entry.args.wait_s === "number" ? entry.args.wait_s : 30}s`}
      </div>
      {/* Show the whole message, not the 80-char summary: what Dan approves is what gets sent. */}
      {typeof entry.args.message === "string" && entry.args.message.length > 80 && (
        <pre className="mt-1 max-h-40 overflow-y-auto whitespace-pre-wrap rounded border border-border bg-bg px-2 py-1 text-[10px] text-text-secondary">
          {entry.args.message}
        </pre>
      )}
      {resolved ? (
        <div className={`mt-1 text-[10px] font-medium ${
          entry.status === "approved" ? "text-green" : "text-red"
        }`}>
          {entry.status === "approved" ? (entry.always ? "approved (always, until restart)" : "approved") : "denied"}
        </div>
      ) : (
        <div className="mt-2 flex items-center gap-2">
          <button
            onClick={() => onConfirm(entry.id, true)}
            className="rounded bg-green/10 px-2.5 py-1 text-[10px] font-medium text-green hover:bg-green/20 transition-colors"
          >
            approve
          </button>
          <button
            onClick={() => onConfirm(entry.id, true, true)}
            className="rounded border border-yellow/30 px-2.5 py-1 text-[10px] font-medium text-yellow hover:bg-yellow/5 transition-colors"
            title={`Approve this and every later ${entry.tool} call${entry.args.project_id ? " to this project" : ""} until Eyrie restarts`}
          >
            always approve
          </button>
          <button
            onClick={() => onConfirm(entry.id, false)}
            className="rounded border border-red/30 px-2.5 py-1 text-[10px] font-medium text-red hover:bg-red/5 transition-colors"
          >
            deny
          </button>
        </div>
      )}
    </div>
  );
}

// ── Context-aware chips ──────────────────────────────────────────────

function getChips(phase?: string): string[] {
  switch (phase) {
    case "commander":
      return ["what can you do?", "what frameworks are available?"];
    case "frameworks":
      return ["what framework should I pick?", "what's an API key?", "help me install"];
    case "projects":
      return ["help me scope this project", "suggest talons for this goal", "what should the captain do?"];
    default:
      return ["what can you do?", "what's an API key?"];
  }
}
