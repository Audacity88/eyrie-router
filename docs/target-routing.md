# Project target routing

S2-06 adds an explicit routing map to project metadata. It stores a visible
agent name separately from the stable agent ID, machine hostname, runtime
instance ID, native runtime alias, project, role, origin, catalog offering ID,
config model and model-mapping state. Approved registry and guest author aliases
are explicit entries in `author_aliases`.

## API

`PUT /api/projects/{id}/targets` replaces the project's routing map atomically.
The body contains `bindings`, an array of `project.TargetBinding`, and optionally
`catalog_offerings`, an array of `project.CatalogOffering`. It also requires
`expected_revision`, the unsigned integer `revision` from a fresh
`GET /api/projects/{id}`. GET returns the persisted `target_bindings`,
`unmapped_config_models`, and `revision`.

Missing, null, or invalid `expected_revision` values return HTTP 400. A revision
that differs from the stored revision returns HTTP 409. Neither response changes
the bindings, derived model projection, or revision. The check and replacement
share the directory write lock. A successful PUT returns the persisted project
with its new `revision`, exactly one greater than `expected_revision`.

For intentional replacement, read the project, review its current map, then send
the complete replacement with that read's revision. On HTTP 409, read and review
the current map again before retrying. Do not automatically retry an old
replacement with a newer revision. Two clients replacing from one revision
cannot both succeed. Any persisted project edit can invalidate the read.

Each binding requires these fields:

- `agent_id`, `display_name`, `machine_id`, `runtime`, `runtime_instance_id`,
  `runtime_alias`, `native_session_id`, `project_id`, `role`, and `config_model`.
- `role` is `captain` or `worker`.
- `origin` is `managed`, `discovered`, or `track-only`.
- External bindings require an absolute `config_path`. Managed bindings match
  Eyrie's instance ID and may also pin an absolute config path.

`native_session_id` is the existing adapter session key. Optional
`native_thread_id` pins that session to an existing runtime thread. Codex verifies
this association without rewriting its session map. Other adapters refuse a
thread pin until they implement verification.

`catalog_offerings` is a mapping projection supplied by the catalog owner. Its
entries contain `id`, `runtime`, `model`, and optional `config_aliases`. This
endpoint consumes the projection; it does not fetch, maintain or select a
catalog. A supplied `offering_id` restricts matching to that offering. Matching
uses the exact model or an explicit alias within the same runtime. It never uses
display names, substrings or a default model.

The server computes `model_mapping` rather than trusting the submitted state.
One match produces `mapped` and an exact runtime model. No match produces
`unmapped`; multiple matches produce `ambiguous`. Both unresolved states add the
config model to `unmapped_config_models` and block execution. Without a catalog
projection, bindings persist as explicitly unmapped.
`{"expected_revision":7,"bindings":[]}` explicitly clears the map and derived
model list when the stored revision is 7. Omitting `bindings` is an error.

`POST /api/projects/{id}/targets/{target}/wake` accepts `{"message":"..."}` and
streams adapter events to the bound native session. The first SSE event includes
the stable `agent_id` and visible `display_name`.

`POST /api/projects/{id}/targets/{target}/launch` starts the bound managed runtime.
Discovered and track-only origins cannot launch. Track-only origins also cannot
wake. The machine must match the backend's `os.Hostname()`.

`target` is a stable agent ID or an approved author alias. Display names and
native runtime aliases do not select a target. Missing bindings, alias collisions,
multiple matching runtime records, changed models and changed thread associations
return HTTP 409 before sending a message or starting a runtime. Wake also requires
the bound runtime to be available in discovery and running.

## Concurrent project writes

EY-P1 protects this binding path from stale project snapshots. Project JSON
includes a store-owned `revision`. New projects start at 1; existing files
without the field start at 0. Each successful persisted update advances the
revision, including binding and roster writes. A duplicate `AddAgent` is a
no-op and does not advance it.

`Store.Save` compares the submitted revision with the persisted revision under
the shared write lock. A mismatch returns `project.ErrConflict` without writing any
fields. For example, a name edit fetched before a target-map replacement cannot
erase the replacement. The name writer can reload, reapply only its name edit,
and save again, preserving both edits. Retrying the old whole-project snapshot
is not safe. `Save` takes a value, so a second save also requires a fresh read.

For two snapshot writers editing the same field, the first successful save
wins; the stale writer receives `ErrConflict`.
`Store.SetTargetBindings(id, expectedRevision, bindings, offerings)` also compares
the expected revision under the shared write lock and returns `ErrConflict` on
a mismatch.
It returns the saved project snapshot on success, including its new revision.
Callers must read the current project before intentional replacement, including
explicit empty replacement. Legacy files without a revision accept an explicit
`expected_revision` of 0. Each replacement invalidates older `Save` and target-map
snapshots.

EY-P5 extends this contract to separate `Store` instances and processes sharing
one project directory on macOS, Linux, and BSD systems with `flock` support.
Every project metadata writer, including creation and deletion, acquires an
exclusive advisory lock on `<projects>/.write.lock` after its instance mutex.
The lock covers the read, revision check, field changes, and atomic replacement.
Creation also holds it while choosing a unique session key. Writers serialize
across the directory, including writes to different projects. Readers still use
atomic file replacement and do not acquire the filesystem lock. A list is not a
transactional snapshot of the directory.

The empty lock file persists and is not a stale-writer marker. Never delete or
replace it while stores are running: writers could then lock different inodes.
Normal returns, errors, and process exit release coordination by closing the
descriptor. A crashed writer needs no lock-file cleanup. A live hung writer can
block later writers indefinitely; there is no timeout or automatic lock stealing.
Recovery requires stopping that writer before retrying. Coordination errors and
unsupported platforms fail writes without falling back to the instance mutex.

The lock is advisory. All metadata writers must use this contract and the same
stable directory and lock file. Direct file edits, older Eyrie processes, and
network or distributed filesystems without reliable `flock` semantics are outside
the contract. Chat files and other stores are also outside this scope.
`fileutil.AtomicWrite` still writes and syncs a temporary file before renaming it.
A crash before rename can leave a `.tmp-*` file, which project listing ignores.
This change adds no multi-file transaction or stronger power-loss durability.

### Remaining caller migrations

Reset uses `Store.RemoveAgents` to remove successfully deleted or already-missing
instances from the current roster. Concurrent additions and failed deletions stay
in the roster. Lookup, deletion, or reconciliation failures return HTTP 500
instead of reporting a successful reset.

Instance deletion uses `Store.ClearInstanceReferences` to remove the instance
from current rosters and clear only captain references that still match its ID.
A concurrent replacement captain survives. Reference cleanup errors return HTTP
500 before instance metadata is deleted.

Instance creation uses `Store.LinkCaptain` to update only `OrchestratorID`
against the captain observed before provisioning. Name, roster and routing edits
made during provisioning survive. A changed captain returns HTTP 409 without
overwriting the replacement. Lookup or persistence failures return an explicit
error, never a successful captain link.

Linking happens before auto-start. A failed link deletes the newly provisioned
instance directory and returns `captain_linked: false`, its `instance_id`,
`cleanup: "deleted"` and recovery instructions. No creation event or chat message
is emitted. Reload the project before retrying creation. If deletion also fails,
HTTP 500 reports `cleanup: "failed"`; instance files may remain but were not
auto-started. Restore filesystem access and inspect the instance directory.
Use `DELETE /api/instances/{instance_id}` when metadata is readable; if partial
cleanup removed the metadata, remove the remaining directory after inspection.
Do not blindly retry creation or assign the stale captain over a replacement.

`handleUpdateProject` uses `Store.UpdateFields` to compare only submitted fields
with its initial read, then apply them to the current record under the shared write lock.
Concurrent edits to bindings, rosters or other omitted fields survive without a
client retry. If any submitted field's current value differs from the initial
read, the entire edit returns HTTP 409 without writing any fields. This compares
values, so a field changed and restored to its initial value is accepted. Deadline
comparison uses the instant in time. Omitted fields and JSON null fields retain
their existing behavior, including not clearing a deadline.

Captain messages and briefings start only after successful persistence and use
the persisted project.

EY-P5 validation uses temporary fixtures and subprocesses. No live dispatch is
part of EY-P1, EY-P4, or EY-P5 validation.

## Scope

Bindings persist in the existing project JSON file and share the project store's
lock with roster writes. Adding a binding does not claim work, assign a captain,
alter the roster, edit runtime identity files or migrate memory or conversation
history. Clients use the explicit target endpoints to enforce this routing map.
No UI or remote
machine transport is added in this slice.

Codex's in-memory active-turn registry uses the managed instance ID or external
config location. Runtime names remain visible names; repeated or renamed names
do not merge the active-turn state of different configs.
