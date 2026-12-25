# Eyrie v1 API contract

Contract version: 0.3 (draft, provisional)
Status: first draft by fable for Magnus to review (M1 in `docs/eyrie-v1-prd.md`; 0.2 additions follow the provisional PRD r2, `docs/eyrie-v1-prd-r2.md`). 0.3 folds in the v0 dot run (commander consulted fable and Magnus on section 9, 2026-10-06 ~03:13). Magnus answered from the commander's paraphrase, not this file, and had read fable's answer first, so treat the agreement as convergence and re-check with him before M2.
Updated: 2026-10-06
Server: the new Rust service. Frontend: the existing React app.
Editing rule: one named editor at a time. Every change bumps the version and
adds a line to the changelog at the bottom.

This file is the source of truth for what crosses the wire between the Rust
backend and the UI (and any agent client). Language-internal types are free
to differ.

---

## 1. Conventions

**Base URL.** `http://127.0.0.1:<port>/api/v1`. Port configurable in
`~/.eyrie/config.toml` under `[service] port`; default 7271. The Go server
keeps its own port and routes; the two never share a path. The service
binds loopback only.

**Browser gateway (0.3).** The browser never calls 7271 directly. It calls
`/api/v1` on its own origin; the Vite proxy (dev) and the Go static server
(prod) forward to the service and add the service token. This avoids CORS
preflights and lets `EventSource` (which cannot set headers) work.

**Auth.**
- Agent and CLI clients send `Authorization: Bearer <token>`. The token is
  read from `~/.eyrie/service-token` (mode 600, created on first start).
- Browser requests arrive through the gateway with the token (0.3; replaces
  0.2's token-less browser `GET`). For mutations the gateway also requires
  `X-Eyrie-Client: web` and an exact allowed `Origin`, else
  `403 origin_rejected`. `X-Eyrie-Client` is a CSRF check, not
  authentication. GETs do not require `Origin` (same-origin GETs often omit
  it); reject cross-site GETs via Fetch Metadata where present.
- The service checks `Host` against an allowlist (`127.0.0.1:<port>`,
  `localhost:<port>`) to stop DNS rebinding, and compares tokens in
  constant time. No permissive CORS.
- Limit, stated: this scheme does not isolate mutually untrusted processes
  running as Dan's OS user.

**IDs.** Prefixed ULIDs, opaque to clients:
`rsp_` responsibility, `run_` run, `dsp_` dispatch, `att_` attempt,
`apv_` approval, `rly_` relay, `req_` request, `ctx_` context brief, `evt_` event.
Worker profiles use a readable slug (`zeroclaw-default`, `codex-gpt6-sol`).

**Time.** RFC 3339, UTC, millisecond precision: `2026-10-06T01:00:00.000Z`.
Schedules carry their own IANA timezone.

**Idempotency.** Every `POST` that creates something or starts work accepts
`Idempotency-Key: <client uuid>`. A repeated key within 24 h returns the
original response with `200` and header `Idempotent-Replay: true`, and
starts nothing. The UI always sends one. (0.3) Keys are scoped per
endpoint. The same key with a different body returns
`422 idempotency_mismatch`. A duplicate that arrives while the first request
is still in flight returns `409 in_flight`. The stored result is committed
in the same transaction as the change it records.

**Pagination.** List endpoints take `?limit=` (default 50, max 200) and
`?cursor=`; responses carry `next_cursor` (null at the end).

**Versioning.** Every response carries header `Eyrie-Contract: <contract version>` (0.3 now).
Additive changes (new optional fields, new event types) are minor bumps.
Clients ignore unknown fields and unknown event types.

---

## 2. Shared value types

### 2.1 Usage

Cost is never a bare number. Unknown is never zero.

```json
{
  "kind": "reported",
  "usd": 0.0412,
  "input_tokens": 18234,
  "cached_input_tokens": 16900,
  "output_tokens": 812,
  "model": "anthropic/claude-sonnet-4.6",
  "source": "openrouter"
}
```

| `kind` | Meaning | `usd` |
| --- | --- | --- |
| `reported` | Provider or runtime reported the cost | number |
| `estimated` | Eyrie computed it from tokens × price table | number, shown labelled |
| `quota` | Subscription/plan usage, no per-call price | null; `quota_note` string |
| `unknown` | No usage data | null |

Aggregates (`usage_total`) are a list of these grouped by `kind`, never one
summed figure across kinds:

```json
"usage_total": [
  {"kind": "reported", "usd": 0.31, "count": 4},
  {"kind": "unknown", "usd": null, "count": 1}
]
```

### 2.2 Usage attribution

Every usage record carries `attributed_to`: `coordinator`, `context`,
`attempt`, or `verification`, plus the owning ids.

### 2.3 Tier

`"read" | "local_write" | "publish"`. Defined in PRD 5.4.

### 2.4 Blocked reason

```json
{"code": "approval_pending", "message": "Waiting on apv_01J…", "ref": "apv_01J…"}
```

Codes: `approval_pending`, `budget_exhausted`, `worker_unavailable`,
`context_required_unavailable`, `outcome_unknown`, `input_needed`,
`capability_missing`.

---

## 3. Records

**Record versions (0.3).** Every mutable record (responsibility, run,
dispatch, attempt, approval, relay) carries `updated_seq`: the `seq` of the
event for its latest change (section 5.1). Mutations that can conflict
take `expected_updated_seq`; a mismatch returns `409 version_conflict` with
the current record. The UI drops a refetched record whose `updated_seq` is
older than an event it has already applied. The routing table keeps its
own `version` (3.9) for the same purpose.

### 3.1 Responsibility

```json
{
  "id": "rsp_01JABCDEF",
  "title": "PR / board drift report",
  "instructions": "Each morning, compare your open zeroclaw-labs/zeroclaw PRs against the board cards in /path/to/workspace/work-items/pr-<n>.yaml. Report drift and propose corrections. Change nothing.",
  "state": "active",
  "schedule": {"kind": "cron", "expr": "0 9 * * *", "tz": "Asia/Singapore"},
  "next_due_at": "2026-10-06T01:00:00.000Z",
  "tier": "read",
  "allowed_profiles": ["zeroclaw-default", "codex-gpt6-sol"],
  "allowed_providers": ["openrouter"],
  "context": {"policy": "optional", "providers": ["nessie", "files"], "paths": ["/path/to/workspace/work-items"]},
  "budget": {"per_run_usd": 1.0, "per_day_usd": 2.0, "allow_unpriced": false, "max_attempts_per_dispatch": 2, "run_timeout_s": 900},
  "project_id": null,
  "created_at": "2026-10-05T15:30:00.000Z",
  "updated_at": "2026-10-05T15:30:00.000Z",
  "last_run": {"id": "run_01J…", "status": "succeeded", "finished_at": "…"}
}
```

- `state`: `active` | `paused` (no new runs; in-flight continue) |
  `disabled` (no future schedule; manual runs allowed).
- `schedule`: `{"kind":"cron",...}` | `{"kind":"interval","every_s":N}` |
  `{"kind":"manual"}`.
- `context.policy`: `required` | `optional` | `none`.
- `budget.per_run_usd` / `per_day_usd` may be null (no allowance; unpriced
  rules still apply).

### 3.2 Run

```json
{
  "id": "run_01JRUN",
  "responsibility_id": "rsp_01JABCDEF",
  "trigger": {"kind": "schedule", "due_at": "2026-10-06T01:00:00.000Z", "coalesced": 0},
  "status": "succeeded",
  "started_at": "…", "finished_at": "…",
  "summary": "3 PRs drifted: #10804 card says draft, PR is ready; …",
  "dispatch_ids": ["dsp_01J…"],
  "context_brief_id": "ctx_01J…",
  "usage_total": [{"kind": "reported", "usd": 0.21, "count": 3}],
  "blocked": null,
  "error": null
}
```

- `trigger.kind`: `schedule` | `manual` | `chat` | `dispatch_completed` |
  `approval_resolved` | `relay`. `coalesced` = missed occurrences folded in.
- `status`: `queued` | `running` | `blocked` | `succeeded` | `failed` |
  `cancelled` | `skipped_overlap`.
- Chat turns are also runs (`responsibility_id: null`, `trigger.kind: chat`).

### 3.3 Dispatch

```json
{
  "id": "dsp_01JDSP",
  "run_id": "run_01JRUN",
  "task_type": "review",
  "brief": "List open PRs authored by Audacity88 … report each mismatch with card path.",
  "cwd": "/path/to/workspace",
  "tier": "read",
  "acceptance": {"method": "user_accept", "criteria": "Every open PR appears once with card status and PR status."},
  "routing": {"rule": "review[0]", "profile": "zeroclaw-default", "override_reason": null, "candidates_rejected": [{"profile": "codex-gpt6-sol", "reason": "budget"}]},
  "status": "verifying",
  "blocked": null,
  "attempt_ids": ["att_01JATT"],
  "result": {"text": "…final worker message…", "artifacts": [{"path": "/…/drift-2026-10-06.md", "bytes": 2210}]},
  "verification": {"method": "user_accept", "status": "pending", "notes": null},
  "verdict": null,
  "usage_total": [...],
  "created_at": "…", "updated_at": "…"
}
```

- `status`: `draft` | `queued` | `running` | `blocked` | `verifying` |
  `completed` | `failed` | `cancelled`. `draft` has no endpoint that creates
  or submits it: decision A in section 9 (keep with `PATCH` + `/submit`, or
  drop and let `POST /dispatches` go straight to `queued`).
- `acceptance.method`: `command`, `artifact_exists`, `reviewer` (another
  profile), `user_accept`. A worker's final message moves status to
  `verifying`, never straight to `completed`.
- `command` acceptance (0.3): the service runs it as a bounded subprocess,
  never through a worker (a worker costs tokens, adds a failure mode, and
  could rewrite the check). Shape:
  `{"method": "command", "argv": ["go", "test", "./..."], "shell": false, "cwd": "…", "env": {…}, "timeout_s": 300, "output_limit_bytes": 1048576, "expect": "ok"}`.
  `argv` is an array; shell execution only with `shell: true`. The
  definition is frozen when the dispatch leaves `draft` (or at submit) and
  no worker can change it. `cwd` is validated; env is explicit; timeout or
  cancel kills the whole process group. The dispatch-create screen shows
  the exact command before Dan confirms.
- Limit, stated: the `read` tier does not make a command read-only, and a
  frozen `argv` does not stop a worker editing the scripts it calls. A
  sandbox for verification is decision C in section 9.
- `verification` for `command` (0.3):
  `{"method": "command", "status": "passed"|"failed"|"timed_out"|"pending", "exit_code": 0, "signal": null, "output_tail": "…", "output_artifact_ref": "…", "started_at": "…", "finished_at": "…"}`.
- `verdict`: null | `accepted` | `rejected` (Dan's, with optional `note`).

### 3.4 Attempt

```json
{
  "id": "att_01JATT",
  "dispatch_id": "dsp_01JDSP",
  "n": 1,
  "profile": "zeroclaw-default",
  "status": "succeeded",
  "native": {"runtime": "zeroclaw", "transport": "acp", "session_id": "3dc9…"},
  "started_at": "…", "finished_at": "…",
  "cancel": null,
  "usage": [{"kind": "reported", "usd": 0.17, "attributed_to": "attempt", "...": "..."}],
  "error": null
}
```

- `status`: `queued` | `running` | `cancel_requested` | `succeeded` |
  `failed` | `cancelled` | `interrupted` | `unknown`.
- `interrupted`: Eyrie stopped while it ran and recovery confirmed it did
  not finish. `unknown`: recovery could not tell; the dispatch goes
  `blocked` with `outcome_unknown` and nothing relaunches until Dan resolves.
- `cancel`: `{"requested_at": "…", "confirmed_at": "…" | null, "unconfirmable": bool}`.

### 3.5 Approval

```json
{
  "id": "apv_01JAPV",
  "status": "pending",
  "tier": "publish",
  "requested_by": {"kind": "attempt", "id": "att_01JATT", "profile": "codex-gpt6-sol"},
  "action": {
    "kind": "shell",
    "summary": "Post a comment on PR #10804",
    "exact": "ghz pr comment 10804 -R zeroclaw-labs/zeroclaw --body-file /…/c.md",
    "body": "Full text of the comment …",
    "cwd": "/…"
  },
  "scope": "once",
  "native_request_id": "item/commandExecution/requestApproval:42",
  "created_at": "…",
  "expires_at": "2026-10-06T03:00:00.000Z",
  "decision": null
}
```

- `status`: `pending` | `approved` | `denied` | `expired` | `superseded`
  (runtime restarted or request changed; must be re-asked).
- `scope`: `once` | `responsibility` (only valid for `local_write`; covers
  the same action kind for that responsibility until revoked).
- `action.kind`: `shell`, `file_write`, `file_delete`, `network`,
  `github_write`, `message`, `permission_change`, `tool` (generic; `exact`
  holds the tool name and args JSON).
- `decision`: `{"by": "dan", "at": "…", "result": "approved", "edited": {…} | null, "note": "…"}`.
  `edited` replaces fields of `action` (e.g. body text) for edit-and-approve.

### 3.6 Relay

```json
{
  "id": "rly_01JRLY",
  "title": "Reconcile v1 API contract",
  "artifact": {"path": "/path/to/Development/eyrie/docs/eyrie-api.md", "working_copy": "/path/to/.eyrie/relays/rly_01JRLY/eyrie-api.md"},
  "question": "Is this contract sufficient for M2 and M3? Propose concrete edits.",
  "author": "zeroclaw-default",
  "reviewer": "codex-gpt6-sol",
  "round_limit": 2,
  "status": "needs_dan",
  "rounds": [
    {"n": 1, "reviewer_dispatch": "dsp_…", "author_dispatch": "dsp_…", "changed": true},
    {"n": 2, "reviewer_dispatch": "dsp_…", "author_dispatch": "dsp_…", "changed": false}
  ],
  "summary": {
    "changed": "Added attempt.native.transport; split blocked reason codes.",
    "agreed": ["SQLite owned by Rust service", "Idempotency-Key on all creating POSTs"],
    "disagreements": [
      {"point": "Global vs per-run event stream", "author": "One global stream with filters is enough for v1.", "reviewer": "Per-attempt transcripts should be a separate stream to keep the global one small."}
    ]
  },
  "usage_total": [...],
  "created_at": "…", "updated_at": "…"
}
```

- `status`: `running` | `agreed` | `needs_dan` | `round_limit` | `failed` |
  `cancelled`.
- The relay edits only `working_copy`. Applying it to `artifact.path` is a
  `local_write` approval.

### 3.7 Context brief

```json
{
  "id": "ctx_01JCTX",
  "run_id": "run_01JRUN",
  "policy": "optional",
  "status": "partial",
  "query": "board card conventions for zeroclaw PRs",
  "retrieved_at": "…",
  "sources": [
    {"provider": "nessie", "ref": "nessie:8F2C…", "title": "…", "source_date": "2026-09-17", "excerpt": "…"},
    {"provider": "files", "ref": "/path/to/workspace/work-items/pr-10804.yaml", "source_date": "2026-10-04", "excerpt": "…"}
  ],
  "gaps": [{"provider": "nessie", "reason": "not_running"}],
  "contradictions": []
}
```

- `status`: `complete` | `partial` | `unavailable`. With policy
  `required`, `unavailable` blocks the run (`context_required_unavailable`).

### 3.8 Worker profile

```json
{
  "id": "zeroclaw-default",
  "runtime": "zeroclaw",
  "transport": "acp",
  "model": "anthropic/claude-sonnet-4.6",
  "host": "local",
  "workspace_roots": ["/path/to/Development"],
  "max_tier": "local_write",
  "health": {"status": "ok", "checked_at": "…", "detail": null},
  "capabilities": {
    "approval_forwarding": true,
    "cancel": true,
    "usage_reporting": "reported",
    "read_only_mode": true,
    "streaming": true,
    "resume_session": false
  }
}
```

- `capabilities.*` values are measured by the M0 spike and re-probed on
  health check, not declared. Unknown is `null`, shown as unknown.
- A dispatch needing a capability the profile lacks is rejected at routing
  (`capability_missing`), not attempted.

### 3.9 Routing table

```json
{
  "version": 3,
  "rules": {
    "review":      ["zeroclaw-default", "codex-gpt6-sol"],
    "code_change": ["codex-gpt6-sol", "zeroclaw-default"],
    "research":    ["zeroclaw-default"],
    "summarize":   ["zeroclaw-cheap"],
    "mechanical":  ["zeroclaw-cheap"]
  }
}
```

Backed by `~/.eyrie/routing.toml`. `PUT` requires the current `version`
(optimistic lock; `409 version_conflict` otherwise).

---

### 3.10 Request (0.2)

The dot-facing unit of work. A responsibility activation, a chat message,
or a direct API call can create one.

```json
{
  "id": "req_01JREQ",
  "mode": "execute",
  "outcome": "Figure out the API design for Eyrie v1.",
  "purpose": "Unblock the backend and UI lanes; correctness over speed.",
  "context_scope": {"project_id": null, "paths": ["/path/to/Development/eyrie/docs"], "inferred": true},
  "status": "running",
  "collaborators": [
    {"profile": "zeroclaw-fable", "role": "consumer and UI view", "why": "Owns the UI lane; wrote contract 0.1.",
     "session": {"runtime": "zeroclaw", "agent": "fable", "session_id": "eyrie-v0-…", "continuity": "new_session", "note": "Same agent identity and memory files; new chat session."}},
    {"profile": "codex-magnus", "role": "backend constraints", "why": "Owns the backend lane.",
     "session": {"runtime": "codex", "thread_id": "01a10cc6-…", "host": "mini", "continuity": "fresh_thread", "note": "Not Dan's existing Magnus thread; no shared history."}}
  ],
  "limits": {"max_dispatches": 6, "max_elapsed_s": 1800},
  "result": {
    "summary": "…",
    "artifacts": [{"path": "/…/eyrie-api.md", "kind": "proposed"}],
    "decided_by_dot": [{"point": "…", "decision": "…", "reason": "…"}],
    "needs_dan": [{"reason": "goal_unclear", "question": "…"}],
    "actions_taken": [],
    "evidence": [{"kind": "transcript", "ref": "project:63038794-…#msg-…"}]
  },
  "usage_total": [{"kind": "reported", "usd": 0.40, "count": 1}, {"kind": "unknown", "usd": null, "count": 1}],
  "created_at": "…", "updated_at": "…"
}
```

- `mode`: `advise` (returns a recommendation in `result`, never creates a
  dispatch; a server-side check rejects dispatch creation for advise
  requests with `409 advise_only`) | `execute`.
- `session.continuity`: `existing_session` | `new_session` (same agent,
  new conversation) | `fresh_thread` (no shared history with the named
  collaborator) | `unknown`. The UI shows anything other than
  `existing_session` as a continuity gap.
- `needs_dan[].reason`: `goal_unclear` | `out_of_mandate_tradeoff` |
  `permission_required` | `limit_reached` | `collaborator_unavailable`.
- Runs and dispatches gain an optional `request_id`.

## 4. Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| POST | `/requests` | `{mode, outcome, purpose?, context_scope?, limits?}` → `202 {request_id}` (0.2) |
| GET | `/requests/{id}` | Read (0.2) |
| POST | `/requests/{id}/cancel` | Cancel (0.2) |
| GET | `/health` | `{status, contract, version, db: "ok"}`; no auth |
| GET | `/activity` | Home view in one call (below) |
| GET | `/responsibilities` | List |
| POST | `/responsibilities` | Create (body: 3.1 without server fields) |
| GET | `/responsibilities/{id}` | Read |
| PATCH | `/responsibilities/{id}` | Partial update; `state` changes here |
| DELETE | `/responsibilities/{id}` | Only when no run is in flight; else `409` |
| POST | `/responsibilities/{id}/run` | Manual run now → `202 {run_id}` |
| GET | `/runs?responsibility_id=&status=` | List |
| GET | `/runs/{id}` | Read, with embedded dispatch summaries |
| POST | `/runs/{id}/cancel` | Cancel all in-flight attempts of the run |
| GET | `/dispatches?status=&run_id=` | List |
| POST | `/dispatches` | Manual dispatch (M2): `{task_type, brief, cwd, tier, acceptance, profile?}` → `202 {dispatch_id}` |
| GET | `/dispatches/{id}` | Read, with attempts |
| POST | `/dispatches/{id}/submit` | `draft` → `queued`; only if decision A keeps `draft` |
| POST | `/dispatches/{id}/cancel` | Cancel current attempt |
| POST | `/dispatches/{id}/retry` | New attempt; `{profile?}`; respects attempt cap |
| POST | `/dispatches/{id}/resolve` | Resolve `outcome_unknown`: `{outcome: "succeeded"\|"failed", note}` |
| POST | `/dispatches/{id}/verdict` | `{verdict: "accepted"\|"rejected", note}` |
| GET | `/attempts/{id}/transcript?after=<chunk_n>` | Transcript (0.3): JSON pages, or SSE follow with `Accept: text/event-stream` (section 5.3) |
| GET | `/approvals?status=pending` | Inbox |
| GET | `/approvals/{id}` | Read |
| POST | `/approvals/{id}/decide` | `{result: "approved"\|"denied", edited?, note?, scope?}`; `409` if not pending |
| GET | `/relays` | List |
| POST | `/relays` | `{title, artifact_path, question, author, reviewer, round_limit}` → `202 {relay_id}` |
| GET | `/relays/{id}` | Read |
| POST | `/relays/{id}/cancel` | Cancel |
| POST | `/relays/{id}/apply` | Request approval to copy the working copy over the artifact → `{approval_id}` |
| GET | `/context-briefs/{id}` | Read |
| GET | `/profiles` | Worker profiles with health and capabilities |
| POST | `/profiles/{id}/probe` | Re-run capability probe |
| GET | `/routing` | Routing table |
| PUT | `/routing` | Replace (with `version`) |
| GET | `/usage?since=&until=&group_by=responsibility\|profile\|kind` | Ledger rollups |
| POST | `/chat` | Coordinator chat turn; SSE response (section 5.3) |
| GET | `/chat/history` | Persisted chat messages |
| GET | `/events` | Global SSE stream (section 5) |
| POST | `/tick` | Run due responsibilities now (launchd hook); token only |

### 4.1 `GET /activity`

```json
{
  "running":   [{"kind": "run", "id": "run_…", "title": "PR / board drift report", "started_at": "…", "profile": "zeroclaw-default"}],
  "waiting":   [{"kind": "approval", "id": "apv_…", "summary": "Post a comment on PR #10804", "tier": "publish", "expires_at": "…"},
                {"kind": "dispatch", "id": "dsp_…", "summary": "Outcome unknown after restart", "blocked": {"code": "outcome_unknown"}},
                {"kind": "relay", "id": "rly_…", "summary": "2 disagreements"}],
  "scheduled": [{"responsibility_id": "rsp_…", "title": "…", "next_due_at": "…"}],
  "done":      [{"kind": "run", "id": "run_…", "title": "…", "status": "succeeded", "finished_at": "…", "usage_total": [...]}],
  "budget":    [{"responsibility_id": "rsp_…", "day_spent": [{"kind": "reported", "usd": 0.4}], "per_day_usd": 2.0}],
  "as_of_seq": 1842
}
```

`as_of_seq` lets the UI open `/events?since=1842` with no gap. (0.3) It is
the highest committed `seq` visible to the same database read that built the
snapshot, so subscribing from it misses nothing and replays nothing the
snapshot already shows.

---

## 5. Events (SSE)

### 5.1 Envelope

`GET /events?since=<seq>&kinds=run,dispatch,...` (also honours
`Last-Event-ID`). Each message:

```
id: 1843
event: dispatch.status
data: {"seq":1843,"ts":"2026-10-06T01:00:12.004Z","type":"dispatch.status","subject":{"kind":"dispatch","id":"dsp_01JDSP"},"data":{"from":"running","to":"verifying"}}
```

- `seq` (0.3): events are allocated in the same SQLite transaction as the
  state change and published only after commit, so `seq` order is commit
  order. The contract promises ordered, committed events, not consecutive
  numbers (filtered subscribers see gaps anyway). Events are persisted;
  `since` replays from the store (retention: 7 days).
- A `since` older than retention returns `409 cursor_expired`; the UI
  refetches `/activity` and resumes from its `as_of_seq`.
- SSE `id` is the `seq`. Proposed, not yet agreed: an explicit `since`
  wins over `Last-Event-ID`. Slow-client handling (buffer limit, then
  disconnect and the client replays) is an open M2 item.
- A `heartbeat` event every 15 s (`data: {}`) so the UI can show
  "disconnected" honestly.
- The UI treats events as invalidation hints and refetches the subject; the
  `data` payload is a convenience, not the full record.

### 5.2 Event types

| Type | `data` |
| --- | --- |
| `responsibility.changed` | `{fields: [...]}` |
| `run.status` | `{from, to, blocked?}` |
| `dispatch.status` | `{from, to, blocked?}` |
| `attempt.status` | `{from, to}` |
| `attempt.transcript_available` | `{chunk_n}` (0.3; navigation hint only, no text) |
| `approval.created` | `{tier, summary, expires_at}` |
| `approval.resolved` | `{result: "approved"\|"denied"\|"expired"\|"superseded"}` |
| `relay.status` | `{from, to, round}` |
| `usage.recorded` | a 2.1 usage record + `attributed_to` |
| `profile.health` | `{status, detail}` |
| `service.started` | `{boot_id}` (0.3): the UI marks recovered records "reconciled after restart" and drops stale subscriptions |
| `heartbeat` | `{}` |

(0.3) Transcript text is not on `/events`: token deltas would swamp a log
kept for 7 days, and transcripts are evidence with their own retention. The
dispatch detail view opens `/attempts/{id}/transcript` instead. Budget: one
global stream plus one open transcript, because browsers allow 6
connections per origin over HTTP/1.1.

### 5.3 Transcript chunks and chat

Same shapes as today's commander SSE (`internal/commander/events.go`), so
the existing chat UI code carries over:

```json
{"type": "delta", "text": "…"}
{"type": "tool_call", "id": "…", "name": "…", "args": {}}
{"type": "tool_result", "id": "…", "name": "…", "output": "…", "error": false}
{"type": "message", "role": "assistant", "content": "…"}
{"type": "confirm_required", "approval_id": "apv_…"}
{"type": "done", "usage": {…2.1…}}
{"type": "error", "error": "…"}
```

Change from today: `confirm_required` carries an `approval_id` from the
durable store instead of the in-memory `pa_` id; `done` carries a usage
record instead of bare token counts.

Transcript endpoint (0.3): each chunk carries `chunk_n` (attempt-local,
increasing) and large tool output carries a truncation marker with an
artifact ref. Proposed, not yet agreed (Magnus asked for these to be
specified, not for these answers): the SSE form replays from `after` (or
chunk 0) before following, and ends with a `{"type": "end", "status": …}`
frame when the attempt reaches a terminal state. Behaviour after transcript
retention expires: open.

---

## 6. Errors

```json
{"error": {"code": "budget_exhausted", "message": "Daily allowance of $2.00 spent for rsp_01JABCDEF.", "details": {"responsibility_id": "rsp_01JABCDEF"}}}
```

| HTTP | `code` |
| --- | --- |
| 400 | `invalid_request` (`details.fields`) |
| 401 | `unauthorized` |
| 403 | `origin_rejected`, `tier_exceeded` |
| 404 | `not_found` |
| 409 | `conflict`, `version_conflict`, `not_pending`, `in_flight`, `overlap`, `cursor_expired` |
| 422 | `capability_missing`, `budget_exhausted`, `unpriced_not_allowed`, `attempt_limit`, `context_required_unavailable`, `idempotency_mismatch` |

Open (0.3): status codes and bodies for create, submit, cancel, retry and
decide (section 9, M2 items).
| 503 | `worker_unavailable`, `db_unavailable` |
| 500 | `internal` (message is the real error; localhost only) |

---

## 7. Behaviour the contract promises

1. A creating `POST` with a repeated `Idempotency-Key` never starts a second
   run, dispatch, or relay.
2. A dispatch is persisted before any worker process starts.
3. No attempt is relaunched while its predecessor is `unknown`.
4. `approved` only executes the action as stored (or as `edited`), bound to
   one attempt. `expired` and `superseded` never execute.
5. Usage of kind `unknown` is never rendered or summed as $0.
6. A worker's final message never sets a dispatch to `completed`.
7. Missed schedule occurrences produce at most one run.

Each of these gets an acceptance fixture in M2/M3.

## 8. Fixtures

The JSON blocks above are fixtures v0.1. When M2 starts, extract them to
`docs/eyrie-api/fixtures/<record>.json` and validate both the Rust
serializers and the TypeScript types against them in CI.

## 8a. v0 subset (0.2)

v0 runs on the current Go Eyrie (PRD r2 section 1b), not the Rust service, and
does not implement this contract. It records its outcome in the shape of
3.10 so v0 evidence maps onto v1 later. Mapping onto what exists today:

| 3.10 field | v0 source |
| --- | --- |
| request | a message to the commander (`POST /api/commander/chat`) |
| collaborators, session | project participants (`/api/projects/{id}`), ZeroClaw `session_id`, Codex thread id in the instance `config.json` |
| dispatches | commander `send_to_project` calls (`RiskConfirm` today) and the project-chat @mention hops |
| result | the commander's final message, written to a v0 result file |
| usage | ZeroClaw `done` frame `cost_usd`; Codex usage `unknown` unless the turn reports it |

## 9. After the v0 dot run (0.3)

The 0.2 open points went to fable and Magnus through the commander on
2026-10-06 (project `63038794`, ~02:43-03:13). Points 1-4 are folded into
sections 1, 3, 5 and 6 above. Caveats: Magnus could not read the file (his
ssh read was refused) and worked from the commander's paraphrase; he had
fable's answer in his context, so agreement is not independent.

### Open M2 items (from Magnus, plus fable's)

| Area | Needs a contract decision |
| --- | --- |
| Ownership | Sole owner of chat, approval state and dispatch execution while Go and Rust coexist; migration and cutover (decision B). |
| Atomicity | Resource changes, events and idempotency results commit together; how external side effects are recovered after an ambiguous failure. |
| Restart recovery | Persisted execution claims, stale-claim recovery, interrupted attempts, running verifier processes; recovery marker on attempts. |
| State machine | Legal transitions per record; cancel races, especially during `verifying`. |
| Approvals | Decisions atomic and single-use; expiry, supersession, stale decisions. |
| SSE delivery | Event ids, reconnect precedence, heartbeat, slow-client disconnect and replay (5.1). |
| Errors | Bodies and status codes for create, submit, cancel, retry, decide. |
| Transcripts | Replay and end-of-stream behaviour; retention expiry (5.3). |

Magnus's priority: transactional state plus durable events, then restart
reconciliation and snapshot/replay.

### Decisions for Dan

- A. `draft` dispatch status: keep (add `PATCH /dispatches/{id}` and
  `/submit`) or drop (`POST /dispatches` goes straight to `queued`).
- B. Go/Rust ownership during M2: (a) Go owns everything, Rust read-only;
  (b) Rust owns from the start and Go proxies; (c) hard cutover after
  draining in-flight work. PRD r2 decision 9 already rules out both owning
  the same state.
- C. Verification sandbox: M2 requirement, or ship the bounded subprocess
  with the stated limit (3.3) and sandbox later. Raised by Magnus.

## Changelog

- 0.1 (2026-10-05, fable): first draft.
- 0.2 (2026-10-06, fable; provisional, depends on PRD r2): Request record (3.10) with advise/execute mode,
  purpose, collaborator rationale and session continuity, dot decisions,
  needs-Dan reasons; `/requests` endpoints; v0 subset mapping (8a). Prefix
  `req_`.
- 0.3 (2026-10-06, fable; provisional, from the v0 dot run): browser
  gateway, Host allowlist, CSRF-only `X-Eyrie-Client` (1); idempotency
  scope, mismatch and in-flight (1); `updated_seq` + `expected_updated_seq`
  on mutable records (3); `command` acceptance as argv subprocess, frozen,
  verification fields, stated limits (3.3); `seq` = commit order, not
  gap-free; `cursor_expired`; snapshot watermark (4.1, 5.1); transcripts
  off `/events`, `attempt.transcript_available`, `service.started`,
  approval result values (5.2); transcript endpoint shape (4, 5.3); error
  codes (6); section 9 now lists open M2 items and decisions A-C.
