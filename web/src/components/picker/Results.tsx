import type {
  Basis,
  CatalogView,
  Conflict,
  Offering,
  Pick,
  PickerResponse,
  Priority,
} from "./pickerApi";
import {
  PRIORITIES,
  SCORE_DIMS,
  GATEWAY_PLAN,
  cheapestPlan,
  hasFreePlan,
} from "./pickerApi";
import { costText, rankerText, timingText } from "./meta";
import { dispatchBadge, environmentText } from "./dispatch";
import { RunCodexWorker } from "./RunCodexWorker";
import { ManualHandoff } from "./ManualHandoff";
import { manualPreview } from "./handoff";
import type { AnswerText } from "./ask";
import type { Phase } from "./Progress";
import { Scramble } from "./Scramble";
import { LiveAgents } from "./LiveAgents";
import { AlternativeFeedback } from "./AlternativeFeedback";

const BASIS_LABEL: Record<Basis["kind"], string> = {
  team_note: "Team note",
  relayed: "Second-hand (a teammate relaying a claim)",
  own_data: "Your usage",
  team_usage: "Team usage",
  benchmark: "Benchmark",
  workflow_lesson: "Workflow context",
  judgement: "Picker's judgement",
};

const STATUS_LABEL: Record<Pick["status"], string> = {
  ready: "ready",
  needs_plan: "needs a plan",
  needs_setup: "needs setup",
  unavailable: "not available",
};

// Placeholder lines, so a card keeps its shape until the full answer
// fills it in (the text then resolves into the real content).
const PH_WHY =
  "The reasons for this pick are being written and will appear here.";
const PH_BASIS = [
  "Checking seed opinions and notes…",
  "Checking public benchmarks and pricing…",
];
const PH_WATCH = "Anything to watch out for will appear here.";
const PH_NAME = "Ranking the options…";

function dots(n: number) {
  const k = Math.max(0, Math.min(5, n | 0));
  return "●".repeat(k) + "○".repeat(5 - k);
}

function statusText(p: Pick, o: Offering | undefined, have: Set<string>) {
  if (p.status === "ready") {
    if (o?.access.local) {
      const host =
        typeof o.access.local.host === "string" ? o.access.local.host : "";
      return host && host !== "laptop"
        ? `ready · installed on ${host}`
        : "ready · installed";
    }
    const mine = (o?.access.plans ?? []).find((x) => have.has(x));
    if (mine) return `ready · on your ${mine}`;
    if (o?.access.api && have.has(GATEWAY_PLAN))
      return "ready · via configured API gateway";
    if (hasFreePlan(o)) return "ready · free plan";
    return "ready";
  }
  if (p.status === "needs_plan") {
    const plan = cheapestPlan(o);
    return plan ? `needs ${plan} or higher` : "needs a plan";
  }
  if (p.status === "needs_setup") {
    if (o?.access.local) return "needs a download";
    if (o?.access.api) return "needs an API key";
  }
  return STATUS_LABEL[p.status] ?? p.status;
}

function refsText(refs: string[]) {
  return refs.length === 1 ? refs[0] : `${refs.length} sources`;
}

/** One answer slot. The same card instance shows the skeleton, the quick
 *  estimate and the full answer, so only its content changes. */
export function PickCard({
  p,
  rank,
  off,
  have,
  tiedTop,
  conflicts,
  phase,
  send,
  handoffText,
  answerId,
}: {
  p: Pick | null;
  rank: number;
  off: Offering | undefined;
  have: Set<string>;
  tiedTop: boolean;
  conflicts: Conflict[];
  phase: Phase;
  /** Set when sending to Workbench is offered (picker). */
  send?: { text: AnswerText; taskId?: string; priority: string; answerId: string };
  handoffText?: AnswerText | null;
  answerId?: string;
}) {
  const full = phase === "full" && !!p;
  const kicker = !p
    ? "Ranking"
    : !full
      ? rank === 0
        ? "Quick estimate"
        : "Or"
      : tiedTop
        ? "Tied for first"
        : rank === 0
          ? "Use this"
          : "Or";
  const name = p ? (off?.model.name ?? p.offering) : PH_NAME;
  const where = p ? `in ${off?.harness.name ?? "?"}` : "";
  const basis: {
    kind: string;
    label: string;
    text: string;
    tail: string;
    title?: string;
  }[] = full
    ? [
        ...p!.basis.map((b) => {
          const workflow =
            b.kind === "workflow_lesson" ||
            (b.kind === "own_data" &&
              b.refs.some((r) => r.startsWith("own:workflow:")));
          return {
            kind: b.kind,
            label:
              (workflow ? "Workflow context" : BASIS_LABEL[b.kind] ?? b.kind) + ":",
            text: b.text,
            tail:
              (b.date ? b.date + " " : "") +
              (b.refs.length ? `[${workflow ? b.refs[0] : refsText(b.refs)}]` : ""),
            title: b.refs.join("\n"),
          };
        }),
        ...conflicts.map((c) => ({
          kind: "conflict-in",
          label: "The evidence disagrees:",
          text: c.text,
          tail: `[${refsText(c.refs)}]`,
          title: c.refs.join("\n"),
        })),
      ]
    : PH_BASIS.map((t) => ({ kind: "ph-line", label: "", text: t, tail: "" }));
  const watch = full ? (p!.watch_out ?? "") : PH_WATCH;
  const handoff = full ? manualPreview(off, p!, handoffText) : null;

  return (
    <div className={rank === 0 || tiedTop ? "card top" : "card small"}>
      <div className="kicker">
        <Scramble text={kicker} />
      </div>
      <h3>
        <Scramble text={name} className={p ? "" : "ph"} />{" "}
        <span className="where">
          <Scramble text={where} delay={60} />
        </span>
        {p && (
          <span className={`pill ${p.status === "ready" ? "ready" : ""}`}>
            {statusText(p, off, have)}
          </span>
        )}
      </h3>
      {p && off && (
        <div className="combo" data-testid="pick-combo">
          <span title="Model">{off.model.name}</span>
          <span title="Harness">{off.harness.name}</span>
          <span title="Environment">{environmentText(off)}</span>
          {(() => {
            const b = dispatchBadge(off);
            return (
              <span className={`pill dispatch ${b.mode}`} title={b.title}>
                {b.text}
              </span>
            );
          })()}
        </div>
      )}
      {off?.live_agents && <LiveAgents agents={off.live_agents} />}
      <div className="why">
        <Scramble
          text={full ? p!.why : PH_WHY}
          delay={150}
          className={full ? "" : "ph"}
        />
      </div>
      <div className="basis">
        {basis.map((b, i) => (
          <div key={i} className={`b ${b.kind}`} title={b.title}>
            {b.label && (
              <strong>
                <Scramble text={b.label} delay={300 + i * 140} />
              </strong>
            )}
            <Scramble
              text={b.text}
              delay={300 + i * 140}
              className={full ? "" : "ph"}
            />
            {b.tail && (
              <span className="refs">
                <Scramble text={b.tail} delay={380 + i * 140} />
              </span>
            )}
          </div>
        ))}
      </div>
      {watch && (
        <div className={full ? "watch" : "watch ph-watch"}>
          <Scramble
            text={full ? `Watch out: ${watch}` : watch}
            delay={300 + basis.length * 140}
            className={full ? "" : "ph"}
          />
        </div>
      )}
      <div className="meta">
        {SCORE_DIMS.map((x) => (
          <span key={x}>
            {x[0].toUpperCase() + x.slice(1)} {p ? dots(p.scores[x]) : "○○○○○"}
          </span>
        ))}
      </div>
      {handoff && (
        <ManualHandoff key={`${answerId}|${p!.offering}`} preview={handoff} />
      )}
      {full && send && !off?.live_agents?.length && off?.harness.id === "codex-cli" && off.dispatch?.mode === "eyrie" && off.dispatch.adapter === "codex" && (
        <RunCodexWorker
          key={`worker|${send.answerId}|${send.priority}|${p!.offering}`}
          offering={p!.offering} model={off.model.id}
          prompt={send.text.fullPrompt || send.text.task}
          taskId={send.taskId} answerId={send.answerId}
        />
      )}
      {full && send && dispatchBadge(off).mode === "eyrie" && (
        
      )}
    </div>
  );
}

export function Results({
  res,
  phase,
  tab,
  onTab,
  catalog,
  stale,
  have,
  cached,
  onRerun,
  sendText,
  handoffText,
  taskId,
  answerId,
  audience = "team",
}: {
  res: PickerResponse | null;
  phase: Phase;
  tab: Priority;
  onTab: (t: Priority) => void;
  catalog: CatalogView | null;
  stale: boolean;
  have: Set<string>;
  cached: boolean;
  onRerun: () => void;
  /** The text the shown answer was made for, when sending is offered. */
  sendText?: AnswerText | null;
  /** Original task for the displayed answer, independent of Workbench sending. */
  handoffText?: AnswerText | null;
  /** Unique id of the answer on screen (minted when it arrived). */
  answerId?: string;
  taskId?: string;
  audience?: "team" | "dan";
}) {
  const offs = new Map((catalog?.offerings ?? []).map((o) => [o.id, o]));
  for (const [id, o] of Object.entries(res?.offerings ?? {})) offs.set(id, o);
  const picks: (Pick | null)[] = res
    ? (res.rankings[tab] ?? [])
    : [null, null, null];
  const full = phase === "full" && !!res;
  // A conflict goes on the first card whose model it concerns; the rest
  // stay above the cards.
  const placed = new Map<string, Conflict[]>();
  const loose: Conflict[] = [];
  if (full) {
    for (const c of res!.conflicts) {
      const at = picks.find(
        (p) =>
          p && (c.models ?? []).includes(offs.get(p.offering)?.model.id ?? ""),
      );
      if (at) placed.set(at.offering, [...(placed.get(at.offering) ?? []), c]);
      else loose.push(c);
    }
  }
  const first = picks[0];
  const topTie =
    full && first && first.tied_with?.length
      ? [first.offering, ...first.tied_with]
      : [];
  const ruled = new Map<string, string[]>();
  for (const r of res?.ruled_out ?? []) {
    const o = offs.get(r.offering);
    const key = `${o?.model.name ?? r.offering}: ${r.reason}`;
    ruled.set(key, [...(ruled.get(key) ?? []), o?.harness.name ?? r.offering]);
  }
  const readAs = full
    ? res!.read_as.summary
    : res
      ? "Quick estimate while the full answer is written."
      : "Reading the task…";
  const cost = costText(res?.meta);

  return (
    <section className={`results ${stale ? "stale" : ""}`}>
      <div className="tabs">
        {PRIORITIES.map((p) => (
          <button
            key={p.id}
            type="button"
            className={`tab ${tab === p.id ? "on" : ""}`}
            onClick={() => onTab(p.id)}
          >
            {p.id === "balanced" ? "Balanced" : `Best for ${p.id}`}
          </button>
        ))}
      </div>
      <div className="read">
        <Scramble text={readAs} className={full ? "" : "ph"} />
      </div>
      {loose.map((c, i) => (
        <div key={i} className="conflict" title={c.refs.join("\n")}>
          {c.text}
        </div>
      ))}
      {res && picks.length === 0 && (
        <div className="card">
          {tab === "privacy" ? (
            <>
              <h3>Nothing here keeps your data on your machines</h3>
              <div className="why">
                No local model fits this task well enough to rank, or "using"
                leaves out your own machines. The other rankings are all cloud
                services.
              </div>
            </>
          ) : (
            <>
              <h3>Nothing fits those limits</h3>
              <div className="why">Loosen "using" to see options.</div>
            </>
          )}
        </div>
      )}
      {topTie.length > 1 && (
        <div className="tie">
          {topTie.map((id) => offs.get(id)?.model.name ?? id).join(" and ")} are
          tied here: the evidence does not separate them. Try both on a small
          piece of your task.
        </div>
      )}
      {picks.map((p, i) => (
        <PickCard
          key={i}
          p={p}
          rank={i}
          off={p ? offs.get(p.offering) : undefined}
          have={have}
          tiedTop={!!p && topTie.includes(p.offering)}
          conflicts={p ? (placed.get(p.offering) ?? []) : []}
          phase={phase}
          handoffText={handoffText}
          answerId={answerId}
          send={
            full && sendText && answerId
              ? { text: sendText, taskId, priority: tab, answerId }
              : undefined
          }
        />
      ))}
      {full && ruled.size > 0 && (
        <details>
          <summary>{res!.ruled_out.length} ruled out</summary>
          <ul>
            {[...ruled.entries()].map(([k, where]) => (
              <li key={k}>
                {k} <span style={{ opacity: 0.7 }}>({where.join(", ")})</span>
              </li>
            ))}
          </ul>
        </details>
      )}
      {full && res!.answer_id && (
        <AlternativeFeedback
          key={`${res!.answer_id}|${tab}|${audience}`}
          answerId={res!.answer_id}
          priority={tab}
          picks={picks.filter((p): p is Pick => p !== null)}
          offerings={offs}
          audience={audience}
        />
      )}
      {full && (
        <div className="foot">
          Catalog updated {res!.meta.catalog_updated} ·{" "}
          {res!.meta.observations_used} pieces of evidence ·{" "}
          {timingText(res!.meta)} · {cost}
          {rankerText(res!.meta) && <> · written by {rankerText(res!.meta)}</>}
          {res!.meta.dropped && res!.meta.dropped.length > 0 && (
            <> · {res!.meta.dropped.length} unsupported pick(s) dropped</>
          )}
          {res!.meta.relabelled && res!.meta.relabelled.length > 0 && (
            <>
              {" "}
              · {res!.meta.relabelled.length} unsourced claim(s) shown as
              judgement
            </>
          )}
          {cached && (
            <>
              {" "}
              ·{" "}
              <button
                type="button"
                className="link"
                style={{ fontSize: 12 }}
                onClick={onRerun}
              >
                ask again
              </button>
            </>
          )}
        </div>
      )}
    </section>
  );
}
