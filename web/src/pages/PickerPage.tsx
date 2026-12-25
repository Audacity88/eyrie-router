import { useCallback, useEffect, useRef, useState } from "react";
import "../components/picker/picker.css";
import { reportFullAnswerFailure } from "../components/picker/meta";
import { quickPreviewNotice } from "../components/picker/preview";
import { SourcesPanel } from "../components/picker/SourcesPanel";
import { answerText, newAnswerId } from "../components/picker/ask";
import type {
  CatalogView,
  PickerRequest,
  PickerResponse,
  Priority,
} from "../components/picker/pickerApi";
import {
  PRIORITIES,
  GATEWAY_PLAN,
  fetchPickerCatalog,
  preview,
  recommend,
} from "../components/picker/pickerApi";
import {
  Popover,
  PriorityPopover,
  UsingPopover,
  usingSummary,
  type UsingState,
} from "../components/picker/Popovers";
import { Progress, type Phase } from "../components/picker/Progress";
import { LiveAgents } from "../components/picker/LiveAgents";
import { Results } from "../components/picker/Results";

// Example chips. Each carries the priority a person asking it would have.
const EXAMPLES: { label: string; text: string; priority: Priority }[] = [
  {
    label: "Design a landing page",
    text: "Design the UI for a new landing page and get mockups",
    priority: "quality",
  },
  {
    label: "500 quiz questions",
    text: "Generate 500 short quiz questions from a textbook chapter",
    priority: "price",
  },
  {
    label: "Email to parents",
    text: "Write a short, friendly email to parents about next week's field trip",
    priority: "speed",
  },
  {
    label: "Sensitive doc, stays local",
    text: "Rewrite a sensitive student-records document without it leaving my laptop",
    priority: "privacy",
  },
  {
    label: "Build a feature from a spec",
    text: "Implement a feature from a written spec with epics and stories",
    priority: "balanced",
  },
  {
    label: "Agent drives my Mac apps",
    text: "Have an agent fill in a form across three desktop apps on my Mac",
    priority: "balanced",
  },
  {
    label: "Tricky algorithm",
    text: "Work through a tricky algorithm problem",
    priority: "balanced",
  },
  {
    label: "Long research session",
    text: "Talk through a long research project over a two-hour session",
    priority: "balanced",
  },
];

const DEFAULT_SURFACES = ["web", "desktop", "cli", "local"];
const PLANS_KEY = "eyrie.picker.plans";
const RANKER_KEY = "eyrie.picker.ranker";
const CACHE_KEY = "eyrie.picker.cache.v1";
const CACHE_MAX = 40;
const PRIORITY_IDS = PRIORITIES.map((p) => p.id);

function loadPlans(): Set<string> {
  try {
    const stored = localStorage.getItem(PLANS_KEY);
    if (stored === null) return new Set([GATEWAY_PLAN]); // team default until changed
    const v = JSON.parse(stored);
    return new Set(
      Array.isArray(v) ? v.filter((x) => typeof x === "string") : [],
    );
  } catch {
    return new Set();
  }
}

// Answers are cached per exact request for this browser session, so
// switching between examples (or back) is instant. "ask again" re-runs.
// answerId: a random id minted when an answer arrives and stored with it,
// so a cached answer keeps its id and two answers never share one (picker).
type CacheEntry = { key: string; res: PickerResponse; answerId?: string };
function loadCache(): CacheEntry[] {
  try {
    const v = JSON.parse(sessionStorage.getItem(CACHE_KEY) ?? "[]");
    return Array.isArray(v) ? v : [];
  } catch {
    return [];
  }
}
function saveCache(entries: CacheEntry[]) {
  try {
    sessionStorage.setItem(
      CACHE_KEY,
      JSON.stringify(entries.slice(-CACHE_MAX)),
    );
  } catch {
    // storage full: keep the in-memory copy only
  }
}
function cacheKey(r: PickerRequest): string {
  const sort = (a: string[] | null | undefined) =>
    a ? [...a].sort() : (a ?? null);
  // Priority is left out: every answer carries all five rankings.
  return JSON.stringify({
    ...r,
    priority: undefined,
    surfaces: sort(r.surfaces),
    only_plans: sort(r.only_plans),
    models: sort(r.models),
    have_plans: sort(r.have_plans),
  });
}

// The offerings the request allows, from the catalog the page already has:
// shown at once, before any model call (the server's count replaces it).
function considered(catalog: CatalogView | null, req: PickerRequest) {
  if (!catalog) return { offerings: 0, models: [] };
  const surfaces = new Set(req.surfaces);
  const models = req.models ? new Set(req.models) : null;
  const only = req.only_plans ? new Set(req.only_plans) : null;
  const names = new Map<string, number>();
  let n = 0;
  for (const o of catalog.offerings) {
    if (!surfaces.has(o.surface)) continue;
    if (models && !models.has(o.model.id)) continue;
    if (
      only &&
      o.surface !== "local" &&
      !(o.access.plans ?? []).some((p) => only.has(p)) &&
      !(o.access.api && only.has(GATEWAY_PLAN))
    )
      continue;
    n++;
    names.set(o.model.name, (names.get(o.model.name) ?? 0) + 1);
  }
  return { offerings: n, models: [...names.keys()] };
}

function pickedNames(res: PickerResponse | null, tab: Priority): Set<string> {
  const out = new Set<string>();
  for (const p of res?.rankings[tab] ?? []) {
    const name = res?.offerings?.[p.offering]?.model.name;
    if (name) out.add(name);
  }
  return out;
}

/**
 * /picker: "I want to ___ using ___, and my priority is ___".
 * Standalone demo page (no Eyrie chrome); layout from docs/picker/mock.html.
 * ?audience=dan quotes private notes; ?task=&priority= prefill and run once.
 * ?task_id= shows that task's source index (picker) beside the results.
 * ?send=1 offers "Export pick" on agent-dispatchable picks (picker).
 */
export default function PickerPage() {
  const params = new URLSearchParams(window.location.search);
  const audience: "team" | "dan" =
    params.get("audience") === "dan" ? "dan" : "team";
  const initialTask = params.get("task") ?? "";
  const taskId = params.get("task_id") ?? "";
  const initialPrio = (PRIORITY_IDS.find((p) => p === params.get("priority")) ??
    "balanced") as Priority;

  const [catalog, setCatalog] = useState<CatalogView | null>(null);
  const [catalogErr, setCatalogErr] = useState<string | null>(null);
  const [task, setTask] = useState(initialTask);
  const [full, setFull] = useState(false);
  const [fullPrompt, setFullPrompt] = useState("");
  const [using, setUsing] = useState<UsingState>({
    surfaces: new Set(DEFAULT_SURFACES),
    payOnly: false,
    plans: loadPlans(),
    models: new Set(),
  });
  const [prio, setPrio] = useState<Priority>(initialPrio);
  const [tab, setTab] = useState<Priority>(initialPrio);
  const [open, setOpen] = useState<"using" | "prio" | null>(null);
  const [res, setRes] = useState<PickerResponse | null>(null);
  const [quick, setQuick] = useState<PickerResponse | null>(null); // fast preview while the full answer loads
  const [fromCache, setFromCache] = useState(false);
  const [phase, setPhase] = useState<Phase | null>(null);
  const [ranker, setRanker] = useState<string>(
    () => localStorage.getItem(RANKER_KEY) ?? "",
  );
  const [options, setOptions] = useState<{
    offerings: number;
    models: string[];
  }>({ offerings: 0, models: [] });
  const [loading, setLoading] = useState(false);
  const [elapsed, setElapsed] = useState(0);
  const [err, setErr] = useState<string | null>(null);
  const [previewNote, setPreviewNote] = useState<ReturnType<typeof quickPreviewNotice>>(null);
  const [dirty, setDirty] = useState(false);
  const usingBtn = useRef<HTMLButtonElement>(null);
  const prioBtn = useRef<HTMLButtonElement>(null);
  const taskInput = useRef<HTMLInputElement>(null);
  const abort = useRef<AbortController | null>(null);
  const cache = useRef<CacheEntry[]>(loadCache());
  const lastReq = useRef<PickerRequest | null>(null);
  // The request that produced the answer on screen (fresh or cached); the
  // ask sends its text, not whatever is in the box now (picker).
  const [answerReq, setAnswerReq] = useState<PickerRequest | null>(null);
  const [answerId, setAnswerId] = useState<string>("");

  useEffect(() => {
    document.title = "Model Picker";
    fetchPickerCatalog()
      .then((c) => {
        setCatalog(c);
        const rs = c.rankers ?? [];
        setRanker((r) => (rs.some((x) => x.id === r) ? r : (rs[0]?.id ?? "")));
        setUsing((u) => ({
          ...u,
          surfaces: new Set(
            c.surfaces.filter((s) => DEFAULT_SURFACES.includes(s)),
          ),
          models: new Set(c.models.map((m) => m.id)),
          plans: new Set([...u.plans].filter((p) => c.plans.includes(p))),
        }));
      })
      .catch((e: Error) => setCatalogErr(e.message));
  }, []);

  useEffect(() => {
    try {
      localStorage.setItem(PLANS_KEY, JSON.stringify([...using.plans]));
    } catch {
      // private mode: not remembered
    }
  }, [using.plans]);

  useEffect(() => {
    if (ranker) localStorage.setItem(RANKER_KEY, ranker);
  }, [ranker]);

  useEffect(() => {
    if (!loading) return;
    const t0 = Date.now();
    const id = window.setInterval(
      () => setElapsed(Math.round((Date.now() - t0) / 1000)),
      500,
    );
    return () => window.clearInterval(id);
  }, [loading]);

  const buildRequest = useCallback(
    (
      overrideTask?: string,
      overridePrio?: Priority,
      overrideRanker?: string,
    ): PickerRequest | null => {
      // A chip passes its text and means sentence mode, even if the
      // full-prompt box was open (state updates land after this call).
      const sentence = overrideTask !== undefined || !full;
      const t = (overrideTask ?? task).trim();
      const fp = sentence ? "" : fullPrompt.trim();
      if (!(sentence ? t : fp)) return null;
      const allModels = catalog
        ? using.models.size === catalog.models.length
        : true;
      const plans = [...using.plans];
      return {
        task: sentence ? t : "",
        full_prompt: fp || null,
        surfaces: using.surfaces.size ? [...using.surfaces] : DEFAULT_SURFACES,
        only_plans: using.payOnly ? plans : null,
        have_plans: plans.length ? plans : undefined,
        models: allModels || using.models.size === 0 ? null : [...using.models],
        priority: overridePrio ?? prio,
        audience,
        task_id: taskId || undefined,
        ...((catalog?.rankers?.length ?? 0) > 0
          ? { ranker: overrideRanker ?? ranker }
          : {}),
      };
    },
    [task, full, fullPrompt, catalog, using, prio, audience, ranker, taskId],
  );

  const run = useCallback(
    async (
      overrideTask?: string,
      overridePrio?: Priority,
      force = false,
      overrideRanker?: string,
    ) => {
      const req = buildRequest(overrideTask, overridePrio, overrideRanker);
      if (!req) {
        taskInput.current?.focus();
        return;
      }
      lastReq.current = req;
      setAnswerReq(null); // the next answer brings its own request
      setOptions(considered(catalog, req));
      const key = cacheKey(req);
      setErr(null);
      setPreviewNote(null);
      setDirty(false);
      setTab(req.priority);
      const hit = force ? undefined : cache.current.find((e) => e.key === key);
      if (hit) {
        abort.current?.abort();
        setLoading(false);
        setQuick(null);
        setRes(hit.res);
        setAnswerReq(req);
        // A cached answer from before answer ids existed gets one now, and
        // it is saved with the entry, so reopening it reuses the same id and
        // can't send a second ask (Codex #536 P2).
        if (!hit.answerId) {
          hit.answerId = newAnswerId();
          saveCache(cache.current);
        }
        setAnswerId(hit.answerId);
        setFromCache(true);
        setPhase("full");
        return;
      }
      abort.current?.abort();
      const ac = new AbortController();
      abort.current = ac;
      setLoading(true);
      setElapsed(0);
      setQuick(null);
      setRes(null);
      setFromCache(false);
      setPhase("options");
      // fast quick estimate shows until the full answer lands, and stays
      // if the full answer fails (picker).
      let gotQuick = false;
      const quickDone = preview(req, ac.signal)
        .then((p) => {
          if (!ac.signal.aborted) {
            gotQuick = true;
            setQuick(p);
            setPhase((ph) => (ph === "full" ? ph : "quick"));
          }
        })
        .catch((error: unknown) => {
          if (!ac.signal.aborted) setPreviewNote(quickPreviewNotice(error));
        });
      try {
        const r = await recommend(req, ac.signal);
        if (!ac.signal.aborted) {
          setRes(r);
          setAnswerReq(req);
          const aid = r.answer_id ?? newAnswerId();
          setAnswerId(aid);
          setPhase("full");
          setFromCache(false);
          cache.current = [
            ...cache.current.filter((e) => e.key !== key),
            { key, res: r, answerId: aid },
          ];
          saveCache(cache.current);
        }
      } catch (e) {
        // Waits briefly for the preview, then rechecks the abort signal, so a
        // superseded request never writes a stale error.
        await reportFullAnswerFailure({
          error: e,
          signal: ac.signal,
          quickDone,
          haveQuick: () => gotQuick,
          setErr,
        });
      } finally {
        if (abort.current === ac) setLoading(false);
      }
    },
    [buildRequest, catalog],
  );

  const autoRan = useRef(false);
  useEffect(() => {
    if (!initialTask || !catalog || autoRan.current) return;
    autoRan.current = true;
    void run(initialTask);
  }, [initialTask, catalog, run]);

  const closeUsing = useCallback(() => {
    setOpen(null);
    if (dirty && phase) void run();
  }, [dirty, phase, run]);

  function changeUsing(next: UsingState) {
    setUsing(next);
    setDirty(true);
  }

  function pickPrio(p: Priority) {
    setPrio(p);
    setTab(p); // every response carries all five rankings: no new request
    setOpen(null);
  }

  return (
    <div className="pk">
      <main>
        <h1 className="pk-title">Model Picker</h1>
        <div className="bar">
          Picks combine public benchmarks, catalog pricing, and optional seed opinions,
          published benchmarks, and the picker's labelled judgement.
        </div>

        <div className="sentence">
          I want to{" "}
          {full ? (
            <span className="blank static">do what this prompt says</span>
          ) : (
            <input
              ref={taskInput}
              className="blank"
              placeholder="build a feature from my spec"
              autoComplete="off"
              value={task}
              onChange={(e) => setTask(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") void run();
              }}
            />
          )}{" "}
          using{" "}
          <button
            ref={usingBtn}
            type="button"
            className="blank"
            onClick={() => (open === "using" ? closeUsing() : setOpen("using"))}
          >
            {usingSummary(using, catalog)}
          </button>
          , and my priority is{" "}
          <button
            ref={prioBtn}
            type="button"
            className="blank"
            onClick={() => setOpen(open === "prio" ? null : "prio")}
          >
            {prio}
          </button>
          .
          {open === "using" && (
            <Popover anchor={usingBtn.current} onClose={closeUsing}>
              <UsingPopover
                catalog={catalog}
                st={using}
                onChange={changeUsing}
              />
            </Popover>
          )}
          {open === "prio" && (
            <Popover
              anchor={prioBtn.current}
              onClose={() => setOpen(null)}
              width={320}
            >
              <PriorityPopover value={prio} onPick={pickPrio} />
            </Popover>
          )}
        </div>

        {full && (
          <textarea
            className="full"
            placeholder="Paste the whole prompt you'd give the model. The picker works out the task from it."
            value={fullPrompt}
            onChange={(e) => setFullPrompt(e.target.value)}
          />
        )}

        <div className="row">
          <button
            type="button"
            className="go"
            disabled={loading}
            onClick={() => void run()}
          >
            {loading ? "Picking…" : "Pick a model"}
          </button>
          <button type="button" className="link" onClick={() => setFull(!full)}>
            {full
              ? "Describe it in a sentence instead"
              : "Paste a full prompt instead"}
          </button>
        </div>

        <div className="examples">
          Try:{" "}
          {EXAMPLES.map((ex) => (
            <button
              key={ex.label}
              type="button"
              className="chip"
              onClick={() => {
                setFull(false);
                setTask(ex.text);
                setPrio(ex.priority);
                void run(ex.text, ex.priority);
              }}
            >
              {ex.label}
            </button>
          ))}
        </div>

        <LiveAgents agents={res?.live_agents ?? quick?.live_agents ?? catalog?.live_agents ?? []} />
        {catalogErr && (
          <div className="error">Could not load the catalog: {catalogErr}</div>
        )}
        {err && <div className="error">{err}</div>}
        {previewNote && <div className={previewNote.kind} role="status">{previewNote.message}</div>}
        {phase && (
          <Progress
            phase={phase}
            loading={loading}
            quick={quick}
            full={res}
            options={options}
            elapsed={elapsed}
            rankers={catalog?.rankers ?? []}
            ranker={ranker}
            onRanker={(id) => {
              setRanker(id);
              const r = lastReq.current;
              if (r) void run(r.task || undefined, r.priority, false, id);
            }}
            cached={fromCache}
            picked={pickedNames(res ?? quick, tab)}
          />
        )}
        {phase && (
          <Results
            res={phase === "full" ? res : phase === "quick" ? quick : null}
            phase={phase}
            tab={tab}
            onTab={pickPrio}
            catalog={catalog}
            stale={dirty}
            have={using.plans}
            cached={fromCache}
            onRerun={() => {
              const r = lastReq.current;
              if (r) void run(r.task || undefined, r.priority, true);
            }}
            sendText={params.get("send") === "1" ? answerText(answerReq) : undefined}
            handoffText={answerText(answerReq)}
            answerId={answerId}
            taskId={taskId || undefined}
            audience={audience}
          />
        )}
        {taskId && <SourcesPanel taskId={taskId} audience={audience} />}
      </main>
    </div>
  );
}
