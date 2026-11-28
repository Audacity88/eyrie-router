# Project constraints at the picker boundary

PK-C1, 2026-10-09. Proposed contract for review, with synthetic examples.
This card adds no live restriction, project binding, or dispatch.
`allowed` in the fixtures means eligible for a recommendation under the proposed
rules. It does not mean approved to execute.

## Source snapshot

- Picker stack: `pk-c1-project-constraints`, based on `pk-d2l-live-send` at
  `7e09e53b9c3fd033b5194858e8732e8ad4e4dd44`.
- H-01: read with `git show private/main:internal/harness/contract.go` at
  local remote-tracking snapshot `9a8f593d0c48e4a66075ac7b4d26e94f84a17a4c`.
  H-01 is absent from this stack. No fetch or runtime inspection was performed.
- S2-06 project bindings are not built. Binding fields below are proposed
  inputs, not an existing store or API.
- Board `tZPDtTDcLR`, Fable #12, and PK-DL handoff #327/e491748b are task-provided
  provenance. Their contents were not independently read with network off.

## Existing behavior and owners

| Input or behavior | Existing owner and meaning |
| --- | --- |
| `surfaces` | `picker.Request`, `ValidateRequest`, and `Filter` in `internal/picker/types.go` and `filter.go`. Omitted, null, or empty means anywhere. Nonempty values must be one of `web`, `desktop`, `cli`, `api`, or `local`. |
| `models` | Same owner. Omitted or null means all models. Explicit empty is invalid. Matching uses exact catalog model IDs, not display names or aliases. |
| `only_plans` | `Filter`, `passesPlans`, and `passesPlansFor` in `filter.go`. Null means unrestricted. Empty still permits local offerings, offerings with `privacy=local`, and offerings with no plans and no API. It does not permit every catalog plan priced at zero. |
| API and gateway access | `PlanAPI` in `types.go` permits API-only access. `PlanTFY` in `usage.go` plus the engine's internal gateway model map permits API-capable models seen in gateway usage. Historical usage is not authoritative project permission or current adapter support. |
| `have_plans`, readiness | `Status` in `filter.go` uses the user's claimed plans, `only_plans`, free-plan pricing, and installed/healthy inventory. `ready` is availability, not project permission or execution approval. |
| Request UI and callers | `web/src/pages/PickerPage.tsx` remembers plan claims locally and caches answers by request filters. `pickerApi.ts` declares the request. HTTP `handlePicker` rejects unknown fields. `internal/commander/tools_picker.go` calls the same engine, but converts empty `models` to nil. No caller has a project selector yet. |
| Task filters | `dropToollessCandidates` in `catalog_merge.go` drops uninstalled local suggestions without tools for tasks that need tools. `filterCapability` in `filter.go` prefers computer-use capability but restores its input if none qualify. That fallback must never restore a project-excluded offering. |
| Candidate cap | `capLocalCandidates` in `catalog_merge.go` keeps the best three uninstalled local suggestions per host. Installed models and catalog entries without an installed flag do not consume the cap. Both `Recommend` and `Preview` apply it after request/task filters. |
| Project identity | `project.Project.ID` and `Store.Get` in `internal/project/project.go`. Names and `SessionKey` are labels, not unique binding authority. The project record has no workspace, model policy, or execution limits. |
| Execution | H-01 `harness.Request`, `Validate`, `Check`, and `Limits` own execution fields. Validate requires nonempty IDs, exact offering/harness/model, an absolute workspace, and positive timeout. Check requires launch/cancel and checks resume, usage, and advertised models. Empty advertised models means unknown support, not a confirmed allowlist. |

The proposed contract keeps catalog context/output token limits separate from
H-01 time limits. Neither is a spending budget. H-01 has no monetary, token,
concurrency, or project budget field.

## Proposed context and authority

The caller supplies an optional exact `project_id` with ordinary picker filters.
A server resolver reads the project record and one S2-06 binding snapshot.
It returns a context separate from `picker.Request`. A caller cannot submit
an authoritative policy, workspace root, approval, or replacement binding.
Prompt text, source IDs, the current working directory, and remembered UI
preferences cannot select a project implicitly.

Every proposed field has an owner or a pending policy decision below.

| Proposed field | Authority, merge, and pending decision |
| --- | --- |
| `project_id`, `resolution` | Existing project store owns the ID. Resolver produces `unscoped`, `resolved`, `unknown`, or `ambiguous`. Waiting on Operator Q1 determines when an unscoped request is acceptable. |
| `binding_ref`, `binding_revision` | Proposed S2-06 server-side binding identity and revision. Waiting on Operator Q2 for the binding schema, revision owner, caller access, and metadata disclosure policy. A missing, stale, or conflicting required snapshot cannot become an unrestricted context. |
| `policy.surfaces`, `policy.models` | Waiting on Operator Q3 for who can edit project allowlists, their defaults, and the effect of paused/completed/archived project status. Values use existing surface enums and exact model IDs. Null explicitly means unrestricted. Empty means deny all, including when an intersection becomes empty. Missing required policy is unresolved, not null. |
| `policy.only_plans` | Existing plan labels and predicates are owned by picker. Project authority and free/local exemption policy wait on Operator Q4. Proposed label intersection preserves existing plan semantics in the examples. |
| `workspace` | Maps to H-01 `Request.Workspace`. Proposed S2-06 binding supplies one workspace. Waiting on Operator Q5 for permitted roots, path canonicalization, symlinks, remote-host identity, and overrides. Synthetic examples require exact equality with an already normalized binding path. They never inspect real paths. |
| `timeout_seconds`, `default_timeout_seconds`, `max_timeout_seconds` | Fixture serialization and proposed binding inputs for H-01 `Limits.Timeout`, not an existing JSON API. Request value must be positive. Proposed effective value is the smaller of request timeout and positive project ceiling. An absent request value uses the binding default. Missing or invalid defaults/ceilings withhold context. Defaults and ceilings wait on Operator Q6. |
| `cancel_grace_seconds`, `receipt_timeout_seconds` | H-01 owns zero-value defaults of 10 and 5 seconds. These are lifecycle deadlines, not task budgets. The proposal retains server-owned defaults; exposing overrides or adding project ceilings waits on Operator Q6. |
| `require_usage` | Maps to H-01 `Request.RequireUsage`. Proposed merge is request OR project requirement. The requirement's project owner waits on Operator Q6. Unknown adapter usage support cannot satisfy a required execution check. |
| `task`, `full_prompt`, `priority`, `ranker`, `audience`, `have_plans` | Existing picker owners remain. Task classification and ranking do not change hard allowlists. `audience` controls evidence disclosure, not project access. Plan claims do not widen project policy. Ranker choice controls the model writing the answer, not the selected offering; restrictions on that model or evidence egress wait on Operator Q7. |
| Execution IDs, offering/harness/model, resume, approval | H-01 owns `RequestID`, `TaskID`, `AttemptID`, `OfferingID`, `Harness`, `Model`, `ResumeSession`, and `ApprovalBinding`. A later execution builder takes the chosen exact offering and validated context. IDs, resume authority, and approval bindings are not invented by the picker. |

A later execution boundary re-resolves the binding revision and validates
the frozen request with H-01. A changed binding invalidates a cached decision.
Picker eligibility never manufactures an approval or guarantees adapter support.

## Request and project merge rules

For each allowlist, null is the identity and two non-null lists intersect.
Normalize request `surfaces=[]` to null to preserve existing behavior.
Reject request `models=[]` as today. Keep project `surfaces=[]` and `models=[]`
as deny all. Never pass an empty merged model list through today's
`ValidateRequest`, or an empty merged surface list through today's `Filter`.
The follow-up needs a separate eligibility predicate for those states.

Intersect `only_plans` labels before applying the existing plan predicate.
This chooses a common access route instead of letting a multi-plan offering
pass two independent predicates using different subscriptions. Empty merged
plans still retain existing free/local exemptions under the Q4 fixture
assumption. A project that forbids cloud use must restrict surfaces or models;
the plan filter alone does not express that policy. Gateway route availability
is derived server-side, never trusted from a request. Fixtures contain no
gateway credentials and do not infer permission from usage.

Workspace requests can select the bound path or omit it. A different path
withholds the project context until Q5 defines an override rule. Limits can
only tighten a project maximum, and `require_usage=false` cannot remove a
project requirement. No disjoint filter triggers a fallback to global choices.

## Unknown and ambiguous projects

- An omitted project is `unscoped`. Under the Q1 fixture assumption, general
  recommendations retain today's request filtering and carry no project claim.
- An explicit nonexistent ID, unavailable store, missing binding, or incomplete
  policy yields `unknown`. Proposed project rankings are empty and eligibility
  is withheld. The caller must choose a resolvable project or explicitly start
  a separate unscoped request if Q1 permits it.
- Conflicting explicit and trusted binding IDs, or multiple binding matches,
  yield `ambiguous`. Do not choose by name, newest timestamp, or first match.
- Workspace conflicts also withhold eligibility. A resolved project with no
  eligible offerings is `restricted`, not `unknown` and not a ranking failure.

Proposed response diagnostics include resolution, binding revision, and stable
reason codes. Excluded offerings use `ruled_out`; withheld context has a
context-level reason. Returning workspace paths or other project metadata
to a caller requires the access and disclosure policy pending under Q2.
Cache keys must include project ID and binding revision.

## Eligibility before candidate caps

Both preview and full recommendation must use the same proposed sequence.

1. Validate caller filters and resolve the context before loading candidates
   or sending task text to a classifier. Withhold project ranking on unresolved
   identity or required policy.
2. Merge catalog/local inventory, then apply request and project hard filters.
3. Apply task/tool/capability selection only to those survivors. Its existing
   capability fallback can return only this already eligible set.
4. Apply the per-host local suggestion cap, then preview representative/family
   selection, evidence selection, and ranking. Installed models stay exempt
   from the suggestion cap, but never from project eligibility.
5. Keep capped suggestions distinct from policy exclusions. An unavailable or
   needs-setup offering can remain a recommendation; execution eligibility
   still belongs to H-01 and a scoped approval boundary.

The fixture cap case excludes the three highest-scoring suggestions by project
model policy and keeps three lower-scoring eligible suggestions plus an
eligible installed model. A fourth eligible suggestion is capped. Applying
the cap first would lose every eligible suggestion.

## Synthetic checks and follow-up scope

`project-context-fixtures.json` contains allowed, restricted, unknown,
ambiguous, and unscoped examples, plus null/empty merge, workspace, timeout,
usage, and cap-order examples. Project/binding IDs, paths, subscription names,
and models are synthetic. The API marker uses the existing `PlanAPI` label.
`check-project-context-fixtures.py` is an offline fixture oracle, not product
code or proof that current picker APIs implement this proposal. Its expected
outputs include eligibility before caps and candidates after caps.
Fixture `state` is the decision outcome, distinct from context `resolution`.
The oracle covers the synthetic shapes present in the file, not a complete
input schema, gateway inventory, path resolution, or task classification.

Run `python3 docs/picker/check-project-context-fixtures.py`. Existing focused
Go filter/cap tests and web picker tests check the source mapping separately.
H-01 runtime behavior, S2-06 integration, and live project enforcement are
unverified by this card.

The next small implementation card can add a pure resolver interface and
eligibility function to `internal/picker`, with an injected in-memory binding
source and parity checks for preview/full recommendation. It can reuse these
examples without wiring live project policy or sends. After Operator settles Q1-Q7
and S2-06 owns a real binding store, a separate card can wire the server,
commander, UI selector/cache, and diagnostics. Dispatch and approval handling
remain separate work. No H-01 cherry-pick is needed for the pure picker slice.

## Validation results

All commands ran offline in this checkout on 2026-10-09. Go commands used
`GOPROXY=off GOSUMDB=off GOCACHE=/Users/example/eyrie-codex-cache/go-build
GOMODCACHE=/Users/example/eyrie-codex-cache/gomod` as environment variables.

```sh
python3 docs/picker/check-project-context-fixtures.py
```

PASS: 23 synthetic cases and six outcomes. The cap-first alternative fails
the cap example. This checks the proposal only.

```sh
go test -race ./internal/picker/... -run '^Test(FilterSurfacePlansModels|ValidateRequest|UsageAggregateAndGatewayStatus|CodingCandidateSurvivesToollessOverCap|LocalCandidateCapStillApplies|SelectedLocalModelSurvivesOverCapRecommend)$'
```

PASS: six existing picker tests with the race detector. The `local` subpackage
compiled but had no matching tests.

```sh
go test -race ./internal/picker/... -run '^(TestFilterSurfacePlansModels|TestValidateRequest|TestUsageAggregateAndGatewayStatus|TestCodingCandidateSurvivesToollessOverCap|TestLocalCandidateCapStillApplies|TestLocalCandidateCapStillAppliesPreview|TestSelectedLocalModelSurvivesOverCapRecommend|TestSelectedLocalModelSurvivesOverCapPreview)$'
```

Could not complete: `TestSelectedLocalModelSurvivesOverCapPreview` panicked
because `httptest` could not bind a loopback listener, `operation not permitted`.
The two preview cap tests remain unverified in this sandbox. Their source
ordering was inspected; no test or runtime code was changed to bypass the ban.

From `web/`:

```sh
npm_config_cache=/Users/example/eyrie-codex-cache/npm npx --offline --no-install vitest run test/pickerApi.test.mjs test/pickerAsk.test.mjs test/pickerDispatch.test.mjs
```

Unavailable: `ENOTCACHED`. Vitest is absent from the installed dependencies and
offline cache. No package was installed and no network request was sent.
These existing `.mjs` tests use `node:test`. From the repository root:

```sh
node --experimental-strip-types --test web/test/pickerApi.test.mjs web/test/pickerAsk.test.mjs web/test/pickerDispatch.test.mjs
```

PASS: 21 web checks. No web source changed. Live project enforcement,
S2-06, H-01 runtime integration, and dispatch were not exercised.
