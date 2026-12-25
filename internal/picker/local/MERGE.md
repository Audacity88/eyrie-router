# Merging lane 2 (internal/picker/local) with lane 3 (internal/picker)

Written 2026-10-07 against picker-core `d95a6807` and this branch. Nothing
here edits lane 3's files; it is what whoever merges should apply.

## 1. Wire the hook (one function)

picker-core declares, in `internal/picker/load.go`:

```go
var LocalOfferings func(ctx context.Context, opts LocalOptions) ([]byte, error)
type LocalOptions struct{}
```

`internal/picker` must not import `internal/picker/local` if `local` ever
imports `picker` (it does not today), so wire it where both are visible,
e.g. `internal/server/server.go` next to the picker routes, or an
`init()` in a new `internal/picker/wire_local.go`:

```go
picker.LocalOfferings = func(ctx context.Context, _ picker.LocalOptions) ([]byte, error) {
	return local.Offerings(ctx, local.Options{})
}
```

`local.Offerings` returns a bare JSON array of offerings; `mergeLocal`
already accepts an array. Offering ids are stable (`local.<model>@<route>`
for installed, `local.<org/model>@<runtime>.<host>` for candidates), so
they replace stub catalog entries with the same id and append the rest.

## 2. Options worth passing later

`LocalOptions` is empty, so the core gets the defaults: no task-type
filter (candidates are not required to have tool calling), every curated
candidate that fits on each machine (laptop always, plus the mini when a
route serves from it), 32k context, no llmfit discovery.

Ranking is the core's job, not lane 2's (Dan, 2026-10-07): lane 2 only
filters (fits at `--min-fit good`, not installed, tool calling for agentic
and coding task types) and returns candidates in
`data/picker/local-candidates.json` order. llmfit's composite `fit.score`
and `fit.score_components {quality, speed, fit, context}` are passed
through untouched for the ranker to weigh. Expect about 10-20 local
candidates per machine. When the core knows the
classified task type before it loads the catalog, pass it:

```go
type LocalOptions struct{ TaskType string } // picker side
local.Options{TaskType: opts.TaskType}       // in the wire function
```

`TaskType` accepts the picker's task types (`coding.spec`, ...): coding,
agent.*, ops.* and design.ui keep only tool-capable candidates.

## 3. What the ranker sees (engine.go, the LocalNote builder)

The core's prompt line for a local offering includes `host`, `runtime`,
`installed` and the whole `fit` object. Three suggestions for lane 3:

- Add `speed` to the keys it prints. `access.local.speed` is
  `{tok_s, basis, measured_at, ...}`; `basis` is `measured` (our llmfit
  bench on the serving machine), `measured_community_llmfit` (llmfit's
  community data for identical hardware) or `estimated` (llmfit roofline
  times our own measured/roofline factor for that machine). Without it the
  ranker reads `fit.estimated_tps`, which on the mini is llmfit's 3.0x
  calibrated figure and overshoots by 1.1-1.9x.
- Add `served_quant` and `health` (an unhealthy route should not be
  recommended as "ready").
- Trim `fit` to `fit_level, score, score_components, memory_required_gb,
  best_quant, runtime, scored_on, hardware_estimated`; the rest
  (estimate_basis, notes, capabilities, ...) costs prompt tokens and says
  little to the ranker. Keep `score_components`: lane 2 no longer ranks, so
  the ranker is the only place quality vs speed vs headroom gets weighed.
- Host values: `laptop` (this machine), `mini`, or `profile:<name>` when a
  hardware profile was requested. The builder's switch treats anything
  but `laptop` as "another machine"; `profile:*` should read as
  "scored for hardware profile <name>".

## 4. Status

`Status()` in filter.go returns `ready` for `installed: true` and
`needs_setup` otherwise, which matches: installed = served by a
local-route route now; candidates and discovery results are
`installed: false`.
