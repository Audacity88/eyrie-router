// picker: how the page states cost, timing and the ranker. Pure functions
// so web/test can check the wording.

export interface MetaLike {
  cost_usd: number | null;
  cost_at_least_usd?: number;
  unpriced_calls?: number;
  latency_ms: number;
  model?: string;
  ranker_label?: string;
}

/** Cost as measured for this answer, never as a promise. A total appears
 *  only when every call was priced; a partial total says it is a minimum. */
export function costText(m: MetaLike | undefined): string {
  if (!m) return "";
  if (m.cost_usd != null) return `cost $${m.cost_usd.toFixed(3)} for this answer`;
  if (m.cost_at_least_usd != null) {
    const n = m.unpriced_calls ?? 0;
    return `cost at least $${m.cost_at_least_usd.toFixed(3)} (${n} call${n === 1 ? "" : "s"} not priced)`;
  }
  return "cost unknown";
}

/** Elapsed time for this answer, labelled as this run's, not a guarantee. */
export function timingText(m: MetaLike | undefined): string {
  if (!m) return "";
  return `took ${(m.latency_ms / 1000).toFixed(1)} s this time`;
}

/** The ranker that actually wrote the answer. */
export function rankerText(m: MetaLike | undefined): string {
  return m?.ranker_label || m?.model || "";
}

/** The full answer failed after a quick estimate arrived: keep the
 *  estimate on screen and say why the full answer is missing. */
export function fullAnswerFailure(msg: string, haveQuick: boolean): string {
  const base = haveQuick
    ? "Showing the quick estimate only. The full answer failed: "
    : "The picker failed: ";
  return base + msg;
}

/** Report a failed full answer, unless this request was superseded. The
 *  preview gets a bounded moment to land first; the abort signal is checked
 *  again after that wait, so an older request that fails late never writes
 *  its error over a newer request's answer (picker review). */
export async function reportFullAnswerFailure(opts: {
  error: unknown;
  signal: AbortSignal;
  quickDone: Promise<unknown>;
  haveQuick: () => boolean;
  setErr: (msg: string) => void;
  waitMs?: number;
}): Promise<void> {
  if (opts.signal.aborted) return;
  let timer: ReturnType<typeof setTimeout> | undefined;
  await Promise.race([
    opts.quickDone,
    new Promise((r) => {
      timer = setTimeout(r, opts.waitMs ?? 5000);
    }),
  ]);
  if (timer !== undefined) clearTimeout(timer);
  if (opts.signal.aborted) return;
  const msg = opts.error instanceof Error ? opts.error.message : String(opts.error);
  opts.setErr(fullAnswerFailure(msg, opts.haveQuick()));
}
