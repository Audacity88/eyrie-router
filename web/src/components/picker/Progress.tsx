import type { CallStat, PickerResponse, RankerOption } from "./pickerApi";

export type Phase = "options" | "quick" | "full";

function secs(ms: number | undefined) {
  return ms == null ? "" : `${(ms / 1000).toFixed(1)} s`;
}

function tok(n: number) {
  return n >= 1000 ? `${(n / 1000).toFixed(1)}k` : String(n);
}

function call(
  res: PickerResponse | null,
  purpose: string,
): CallStat | undefined {
  return res?.meta.calls?.find((c) => c.purpose === purpose);
}

function classifierLabel(res: PickerResponse | null) {
  const c = res?.meta.classifier ?? "";
  if (c.startsWith("fast-scorer:")) return { name: "Fast Scorer", version: c.slice(12) };
  if (c.startsWith("llm:"))
    return {
      name: c.includes("haiku") ? "Claude Haiku" : c.slice(4),
      version: "",
    };
  return { name: "Fast Scorer", version: "" };
}

function Step({
  state,
  children,
}: {
  state: "done" | "run" | "wait" | "skip";
  children: React.ReactNode;
}) {
  return (
    <div className={`step ${state}`}>
      <span className="mark">
        {state === "done" ? (
          "✓"
        ) : state === "run" ? (
          <span className="spin sm" />
        ) : state === "skip" ? (
          "–"
        ) : (
          "○"
        )}
      </span>
      <span className="txt">{children}</span>
    </div>
  );
}

/**
 * What the picker is doing, step by step, with the real model calls:
 * the options considered, fast scorer reading and scoring, then the ranker
 * writing the reasons. Stays on the page after the answer as a record.
 */
export function Progress({
  phase,
  loading,
  quick,
  full,
  options,
  elapsed,
  rankers,
  ranker,
  onRanker,
  cached,
  picked,
}: {
  phase: Phase;
  loading: boolean;
  quick: PickerResponse | null;
  full: PickerResponse | null;
  options: { offerings: number; models: string[] };
  elapsed: number;
  rankers: RankerOption[];
  ranker: string;
  onRanker: (id: string) => void;
  cached: boolean;
  picked: Set<string>;
}) {
  const src = full ?? quick;
  const cls = call(src, "classify");
  const prev = call(quick, "preview");
  const ranks =
    full?.meta.calls?.filter((c) => c.purpose.startsWith("rank")) ?? [];
  const rankMS = ranks.reduce((a, c) => a + c.latency_ms, 0);
  const rankIn = ranks.reduce((a, c) => a + c.input_tokens, 0);
  const rankCost = ranks.reduce((a, c) => a + (c.cost_usd ?? 0), 0);
  const { name: clsName, version: clsVer } = classifierLabel(src);
  const rankerLabel =
    full?.meta.ranker_label ??
    rankers.find((r) => r.id === ranker)?.label ??
    full?.meta.model ??
    "the ranking model";
  const nModels = src?.meta.candidate_models ?? options.models.length;
  const nOffs = src?.meta.candidates ?? options.offerings;
  const shownModels = options.models.slice(0, 14);
  const more = options.models.length - shownModels.length;
  const fastDone = !!quick || (!!full && !loading);
  const fullDone = !!full && !loading;

  return (
    <div className="progress">
      {cached && (
        <div className="saved">
          Saved answer from{" "}
          {full ? new Date(full.meta.generated_at).toLocaleTimeString() : ""}
        </div>
      )}
      <Step state="done">
        <b>{nOffs}</b> ways to run <b>{nModels}</b> models fit what you chose
        <div className="opts-list">
          {shownModels.map((m) => (
            <span key={m} className={`opt${picked.has(m) ? " picked" : ""}`}>
              {m}
            </span>
          ))}
          {more > 0 && <span className="opt more">+{more} more</span>}
        </div>
      </Step>
      <Step state={fastDone || cls ? "done" : "run"}>
        <b className="brand">{clsName}</b>
        {clsVer && <span className="ver">{clsVer}</span>} reads the task
        {src && src.read_as.types.length > 0 && (
          <>
            {" "}
            as{" "}
            {src.read_as.types.map((t) => (
              <code key={t}>{t}</code>
            ))}
          </>
        )}
        {cls && <span className="t"> · {secs(cls.latency_ms)}</span>}
      </Step>
      <Step state={quick ? "done" : fullDone ? "skip" : "run"}>
        <b className="brand">Fast Scorer</b> scores the {nModels} models for fit
        {prev ? (
          <span className="t">
            {" "}
            · {secs(prev.latency_ms)} · quick estimate below
          </span>
        ) : fullDone ? (
          <span className="t"> · not needed</span>
        ) : null}
      </Step>
      <Step state={fullDone ? "done" : phase === "options" ? "wait" : "run"}>
        <b className="brand">{rankerLabel}</b>{" "}
        {fullDone
          ? "wrote the reasons and checked each claim against the evidence"
          : "writes the reasons and checks each claim against the evidence"}
        {fullDone ? (
          <span className="t">
            {" "}
            · {secs(rankMS)} · {tok(rankIn)} tokens read
            {ranks.every((c) => c.cost_usd != null)
              ? ` · $${rankCost.toFixed(3)}`
              : " · cost not reported"}
            {ranks.length > 1 ? " · one retry to fix unsourced claims" : ""}
          </span>
        ) : loading ? (
          <span className="t"> · {elapsed}s</span>
        ) : null}
        {rankers.length > 1 && (
          <label className="ranker">
            {" "}
            · model:{" "}
            <select
              value={ranker}
              onChange={(e) => onRanker(e.target.value)}
              disabled={loading}
            >
              {rankers.map((r) => (
                <option key={r.id} value={r.id}>
                  {r.label} ({r.note})
                </option>
              ))}
            </select>
          </label>
        )}
      </Step>
    </div>
  );
}
