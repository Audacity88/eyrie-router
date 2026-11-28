# Model Picker: shared definitions (draft 1, 2026-10-07)

The Model Picker (internally
"picker": package, `/api/picker/*`, `/picker`, `~/.eyrie/picker`) answers
"I want to ___ using ___, and my priority is ___" with a
recommended model on a surface, the reason, and the evidence. One core,
three consumers: the web page (`/picker`), the commander (`recommend_model`
tool), and later anything else that calls `POST /api/picker/recommend`.

Everything here is provisional and spike-grade. Lanes that need a change to
these definitions note it in their handoff instead of silently diverging.

Files in this directory:

- `README.md` (this file): the three record types and the API.
- `observation.schema.json`, `catalog.schema.json`: JSON Schemas the
  extractors and the catalog validate against.
- `benchmarks.schema.json`: published benchmark scores (`data/picker/benchmarks.json`),
  one row per model x metric x harness/effort, each tied to a source whose
  reuse terms are recorded.

## Where data lives

| Data | Path | Why there |
| --- | --- | --- |
| Catalog (public facts: models, surfaces, prices, limits) | repo `data/picker/catalog.json` | Public information, reviewed in git. |
| Observations (evidence: who used what for what, how it went) | `~/.eyrie/picker/observations/<source>.jsonl` | Contains Operator's private sessions and teammates' shared notes. Never committed. |
| Local inventory (what is installed / running here) | computed at request time | Changes constantly. |

### Workflow lessons (PK-L1)

Model-independent lessons use `workflow-lesson.schema.json`, separately from
model observations. Record JSONL in
`~/.eyrie/picker/observations/lessons/<source>.jsonl` (or the `lessons/`
subdirectory of `EYRIE_PICKER_OBSERVATIONS`). Reviewed shared lessons may also
live in `data/picker/workflow-lessons.jsonl`; missing files are fine.

Each record requires `id`, `kind: "workflow_lesson"`, `lesson`, `evidence`,
`date` (YYYY-MM-DD), `source_ref`, `applies_to` (distinct v0 task types), and
`visibility` (`private`, `team`, or `public`). See
`internal/picker/testdata/workflow-lessons.jsonl` for a neutral example.
Invalid lines and later duplicate ids are skipped.

The API and commander use `Engine.RecommendWithLessons`. After ranking,
lessons whose `applies_to` intersects the classified task types appear beside
each pick as "Workflow context", with evidence, date and source ref. Private
lessons appear only for audience `operator`; the response still passes the audience
gate. Lessons never reach the classifier or ranker, change scores or evidence
counts, or enter the frozen `Engine.Recommend` evaluation. Quick previews
continue to show estimates without context.

Workflow basis entries retain the lesson ID and source ref. Private lessons use the existing `own_data` classification and an
`own:workflow:<lesson-id>` ref so they are withheld from team answers.
The UI labels both shared and private lessons as "Workflow context".

## 1. Catalog entry ("offering")

One model on one surface through one harness. "Opus 5.5 in claude.ai" and
"Opus 5.5 in Claude Code" are two offerings of one model.

```json
{
  "id": "anthropic.claude-opus-5-5@claude-code",
  "model": {"id": "claude-opus-5-5", "name": "Claude Opus 5.5", "maker": "Anthropic", "released": "2026-..", "aliases": ["opus 5.5", "claude-group/claude-opus-5-5"]},
  "harness": {"id": "claude-code", "name": "Claude Code", "kind": "cli"},
  "surface": "cli",
  "access": {
    "plans": ["Claude Pro", "Claude Max"],
    "api": true,
    "price": {"input_usd_per_mtok": 0, "output_usd_per_mtok": 0, "plan_usd_month": null},
    "local": null
  },
  "limits": {"context_tokens": 0, "max_output_tokens": 0, "notes": "compacts at ..."},
  "capabilities": ["tools", "vision", "files", "computer_use", "web_search", "long_context", "image_output"],
  "privacy": "cloud",
  "sources": [{"url": "https://...", "retrieved": "2026-10-07", "claim": "price"}],
  "updated": "2026-10-07"
}
```

- `surface`: `web` | `desktop` | `cli` | `api` | `local`.
- `harness.kind`: `web` | `desktop` | `cli` | `api` | `local-runtime` (Ollama, llama.cpp, LM Studio).
- `access.local` (local offerings only): `{"runtime": "ollama", "host": "laptop", "installed": true, "fit": {...llmfit fields...}}`.
- Unknown numbers are `null`, never 0. Every price and limit has a `sources` entry.
- `access.plan_prices`: monthly USD per plan named in `plans` (monthly-billing
  price; `null` when the maker does not publish one). `plan_usd_month` is the
  cheapest of them, so a single number still works for sorting.
- Prices are short-context list prices. Long-context surcharges, promotional
  end dates and cache rates go in `limits.notes`.
- `model.aliases` holds every string the extractors may meet for this model
  (gateway ids such as `codex-group/gpt-6-astra`, nicknames such as "Astra").
  Extractors map raw names to `model.id` through it.
- Bare family names ("opus", "sol", "fable") are not aliases: they live in the
  catalog's top-level `ambiguous_aliases`, each a list of `{model, from}`. Resolve
  to the newest candidate whose `from` is on or before the observation date; a
  harness that pins a version (Claude Code's `fable` = Fable 5.1) wins.
  `unmapped_config_models` lists config strings deliberately left unmapped.
- `dispatch` (optional, PK-D3) says how a pick gets run: `eyrie` (an
  `internal/adapter` implementation can start this harness; `adapter` names it,
  today only `codex` for Codex CLI and `zeroclaw-acp` for ZeroClaw), `handoff`
  (a hosted web app the person takes the task to) or `manual` (everything
  else; the default). The loader downgrades an `eyrie` claim whose harness has
  no adapter in `picker.EyrieAdapters` to `manual`, and `handoff` off the web
  to `manual`, so a card never shows something as runnable by Eyrie that
  isn't. Starting a run from a pick is PK-I1 (approval-gated); the badge only
  says Eyrie can run it. Cursor appears as a desktop harness with no adapter;
  Cursor cloud agents wait for H-CUR0.

## 2. Observation

One piece of evidence about how a model did on a kind of task.

```json
{
  "id": "external:5f6a70ff-...#1",
  "kind": "session",
  "model": "claude-opus-5-5",
  "model_raw": "claude-group/claude-opus-5-5",
  "harness": "claude-code",
  "surface": "cli",
  "task": {"summary": "Generate AP Psych unit 4.4 content with a media pass", "types": ["data.bulk-generation"], "focus_tags": ["content-generation", "edtech"]},
  "outcome": "success",
  "outcome_basis": "inferred",
  "note": "One sentence: what went well or badly, in the source's terms.",
  "metrics": {"cost_usd": null, "cost_kind": "unknown", "tokens": 44400000, "duration_s": null, "turns": null},
  "source": {"system": "external", "ref": "external:5f6a70ff-06a3-4872-a480-0b0f9fad46a9", "author": "teammate@example.com", "date": "2026-10-06"},
  "visibility": "team",
  "extracted": {"by": "claude-haiku-4-5", "at": "2026-10-07T01:00:00+08:00", "confidence": 0.6}
}
```

- `kind`: `session` (an actual working session) | `opinion` (someone's
  stated view, e.g. a teammate in a call) | `post_mortem` (a structured
  review) | `benchmark` (published measurement).
- `model`: catalog `model.id`, or `null` when the raw name maps to nothing
  (keep `model_raw`; unmapped names get reported, never guessed).
- `outcome`: `success` | `partial` | `failure` | `abandoned` | `unknown`.
  `outcome_basis`: `explicit` (the source says so) | `inferred` (extractor's
  reading) | `none`.
- `metrics.cost_kind`: `reported` | `estimated` | `unknown`. Unknown cost is
  `null`, never 0.
- `visibility`: `private` (Operator's own data) | `team` (shared with
  the the team team) | `public`. The picker may count private and team
  observations for any team user, but only quotes text whose visibility
  allows it (team site: team + public quotes; private as counts only).
- `task.types`: from the list below; 1-3 per observation. `focus_tags` are
  free-form (a teammate's post-mortem focus tags go here verbatim).
- `setup` (optional): the model's role when the evidence is about several
  models working together, e.g. a frontier planner with cheap workers.
  `role`: `solo` | `planner` | `worker` | `judge` | `reviewer`; `with`: the
  other models' raw names (or catalog ids); `pattern`: free text such as
  `swarm` or `planner-worker`. Each member gets its own observation; rows
  from one source share the `source.ref` node. Absent or `null` = not stated
  (most sessions). The outcome is the setup's, not the model's alone.

### Task types (v0, fixed list)

`coding.spec` (implement from a tight spec) · `coding.open` (open-ended
feature/design-in-code) · `coding.review` · `coding.debug` ·
`coding.subagent` (small scoped tickets in parallel) · `design.ui` ·
`agent.computer-use` · `research.long` (long session, context must
persist) · `research.short` (deterministic lookup/understanding) ·
`reasoning.programmatic` · `writing.long` · `writing.edit` ·
`data.bulk-generation` · `data.extraction` · `support.triage` ·
`ops.automation` · `other`.

## 3. Recommend API

`POST /api/picker/recommend`

```json
{
  "task": "Implement a feature from a written spec with epics and stories",
  "full_prompt": null,
  "surfaces": ["web", "desktop", "cli", "local"],
  "only_plans": null,
  "models": null,
  "priority": "quality",
  "audience": "team"
}
```

- `only_plans`: `null` = no restriction; else plan names (`"Claude Pro"`,
  `"ChatGPT Plus"`, ...); free and local offerings always pass.
- `models`: `null` = all; else model ids.
- `priority`: `balanced` (default) | `quality` | `price` | `speed` | `privacy`.
  `balanced` is computed in code from the four scores
  (3 x quality + price + speed; privacy breaks ties).
- `have_plans` (optional): plans the user already pays for. Marks those
  offerings `ready` without filtering anything out (`only_plans` filters).
  Offerings on a $0 plan (`plan_prices`) are `ready` too.
- `audience`: `team` | `operator` (controls which observation text may be quoted).

Response:

```json
{
  "read_as": {"summary": "Coding task with a clear, tight spec.", "types": ["coding.spec"]},
  "rankings": {
    "quality": [{
      "offering": "xai.grok-4-7@opencode",
      "status": "ready",
      "why": "Follows a tightly written spec without second-guessing constraints.",
      "basis": [
        {"kind": "team_note", "text": "...", "refs": ["external:...#3"], "date": "2026-10-05"},
        {"kind": "own_data", "text": "12 sessions, 9 accepted", "refs": ["zeroclaw-ledger:..."], "date": "2026-10-06"},
        {"kind": "benchmark", "text": "...", "refs": ["https://..."], "date": "2026-09-30"},
        {"kind": "judgement", "text": "...", "refs": [], "date": null}
      ],
      "watch_out": null,
      "scores": {"quality": 5, "price": 3, "speed": 4, "privacy": 2},
      "tied_with": []
    }],
    "balanced": [], "price": [], "speed": [], "privacy": []
  },
  "conflicts": [{"text": "a teammate named Sol for computer use, then Astra.", "refs": ["..."]}],
  "ruled_out": [{"offering": "...", "reason": "not available on the surfaces you chose"}],
  "meta": {"catalog_updated": "2026-10-07", "observations_used": 42, "model": "...", "generated_at": "..."}
}
```

- `status`: `ready` (installed or on a plan the user has) | `needs_plan` |
  `needs_setup` | `unavailable`.
- `basis.kind`: `team_note` (a teammate's own result or view) | `relayed`
  (a teammate passing on someone else's claim: lane 5's
  `origin:relayed_news` / `origin:relayed_benchmark` tags; shown as
  second-hand, never a `team_note` or `benchmark`) | `own_data` (the user's own usage) |
  `team_usage` (the team's gateway metrics) | `benchmark` | `judgement`. A
  `judgement` basis is the picker LLM's own opinion and is labelled so in
  the UI. Every non-judgement basis has at least one ref that resolves to an
  observation id or a URL. The core retries once with the errors; after
  that it drops picks whose offering id does not exist and relabels any
  claim whose refs do not check out as `judgement` (listed in
  `meta.relabelled`). Operator, 2026-10-07.
- Up to 3 picks per ranking. The `privacy` ranking holds only picks scored
  4-5 on privacy (local); it is empty when no local option fits, rather
  than repeating the cloud order.
- `POST /api/picker/preview` takes the same request and returns the same
  shape in about 2 s with `meta.preview: true`: Jev scores each model's fit
  (one call, evidence digest in its state); price, speed and privacy are
  scored in code from the catalog, gateway usage and local measurements;
  one offering per model, newest in each family; no reasons or basis. The
  page shows it as a quick estimate until the full answer arrives.
- The picker API and the commander's `recommend_model` tool check vault state
  on each request. Saving, replacing, or deleting a key in Settings
  or onboarding takes effect without restarting the dashboard. Without a ranking
  model, recommendations return an explicit setup message. The commander relays
  that message instead of substituting built-in model advice.
- `ranker` (request, optional): which model writes the full answer, one
  of the ids in `GET /api/picker/catalog` `rankers` (default
  `gemini-flash`; also `gpt-luna`, `haiku`, `sonnet`, `opus`, all via
  OpenRouter). `meta.ranker_label` names it; `meta.candidates` /
  `meta.candidate_models` count what it weighed. The list is empty when
  `EYRIE_PICKER_MODEL` pins the ranker.
- `conflicts[].models`: catalog models the conflict's evidence is about;
  the UI shows a conflict on the card of the model it concerns.
- `tied_with`: other picks in the same ranking with the same score on it
  (and on quality). The UI shows them as tied: the evidence does not
  separate them. Ties are not broken by how much evidence a model has,
  since that measures how much people talk about it (Operator, 2026-10-07).
  Within a tie, an offering the user can use now is listed first.
- `offerings`: every offering named in `rankings` (local suggestions that
  are not installed appear only here, not in the catalog).
- Team usage: when a TrueFoundry key is configured, 30-day gateway metrics
  per model (requests, people, cost per request, median speed, failure
  rate) are evidence `usage:tfy:<model>`, cited as `team_usage`. Adoption is
  never a reason on its own. `have_plans` may include
  `TrueFoundry gateway (team)`: API-capable offerings of models the
  gateway serves are then `ready`.

## 4. How the core decides (v0)


1. Filter offerings by request constraints in code (surface, plans,
   models, capabilities the task needs).
2. Classify the task into `task.types` (LLM, one call, cheap model).
3. Pull observations matching those types for the surviving models.
4. One LLM call ranks the survivors on all four priorities with the
   observations and catalog facts in the prompt, returning the response
   shape above.
5. Validate ids and refs; drop or retry invalid picks.

Known facts (2026-10-07): "Astra" is OpenAI's GPT-6 Astra (gateway id
`codex-group/gpt-6-astra`); a teammate's "Fable" in his post-mortems is the
model `claude-fable-5`.
