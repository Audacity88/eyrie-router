package projectstate

const schemaVersion = 4

type schemaObject struct {
	kind, name, table, statement string
}

// Frozen v1 DDL, retained independently of later schemas for migration validation.
// Implicit SQLite autoindexes are covered by the exact table constraints.
// History has no implicit rowid that REPLACE could use to bypass its key guard.
var schemaV1Objects = []schemaObject{
	{"table", "projects", "projects", `CREATE TABLE projects (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	version INTEGER NOT NULL DEFAULT 0 CHECK (version >= 0),
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
)`},
	{"table", "sections", "sections", `CREATE TABLE sections (
	project_id TEXT NOT NULL REFERENCES projects(id),
	section TEXT NOT NULL,
	body TEXT NOT NULL,
	version INTEGER NOT NULL CHECK (version > 0),
	actor TEXT NOT NULL,
	ts INTEGER NOT NULL,
	PRIMARY KEY (project_id, section)
)`},
	{"table", "section_history", "section_history", `CREATE TABLE section_history (
	project_id TEXT NOT NULL REFERENCES projects(id),
	section TEXT NOT NULL,
	version INTEGER NOT NULL CHECK (version > 0),
	body TEXT NOT NULL,
	actor TEXT NOT NULL,
	ts INTEGER NOT NULL,
	PRIMARY KEY (project_id, section, version)
) WITHOUT ROWID`},
	{"table", "changes", "changes", `CREATE TABLE changes (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	project_id TEXT NOT NULL REFERENCES projects(id),
	section TEXT NOT NULL,
	from_version INTEGER NOT NULL CHECK (from_version >= 0),
	to_version INTEGER NOT NULL CHECK (to_version = from_version + 1),
	project_version INTEGER NOT NULL CHECK (project_version > 0),
	actor TEXT NOT NULL,
	summary TEXT NOT NULL,
	body_sha256 TEXT NOT NULL,
	imported INTEGER NOT NULL DEFAULT 0 CHECK (imported IN (0, 1)),
	revert_of INTEGER NOT NULL DEFAULT 0 CHECK (revert_of >= 0),
	ts INTEGER NOT NULL,
	UNIQUE (project_id, project_version),
	FOREIGN KEY (project_id, section, to_version)
		REFERENCES section_history(project_id, section, version)
)`},
	{"table", "outbox", "outbox", `CREATE TABLE outbox (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	change_seq INTEGER NOT NULL UNIQUE REFERENCES changes(seq),
	project_id TEXT NOT NULL REFERENCES projects(id),
	section TEXT NOT NULL,
	project_version INTEGER NOT NULL,
	actor TEXT NOT NULL,
	state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'sent', 'failed')),
	attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
	created_at INTEGER NOT NULL
)`},
	{"index", "outbox_pending", "outbox", `CREATE INDEX outbox_pending ON outbox(state, id)`},
	{"trigger", "changes_no_update", "changes", `CREATE TRIGGER changes_no_update BEFORE UPDATE ON changes
BEGIN SELECT RAISE(ABORT, 'projectstate: changes are immutable'); END`},
	{"trigger", "changes_no_delete", "changes", `CREATE TRIGGER changes_no_delete BEFORE DELETE ON changes
BEGIN SELECT RAISE(ABORT, 'projectstate: changes are immutable'); END`},
	{"trigger", "history_no_update", "section_history", `CREATE TRIGGER history_no_update BEFORE UPDATE ON section_history
BEGIN SELECT RAISE(ABORT, 'projectstate: section history is immutable'); END`},
	{"trigger", "history_no_delete", "section_history", `CREATE TRIGGER history_no_delete BEFORE DELETE ON section_history
BEGIN SELECT RAISE(ABORT, 'projectstate: section history is immutable'); END`},
	{"trigger", "changes_no_replace", "changes", `CREATE TRIGGER changes_no_replace BEFORE INSERT ON changes
WHEN EXISTS (SELECT 1 FROM changes WHERE seq = NEW.seq
    OR (project_id = NEW.project_id AND project_version = NEW.project_version))
BEGIN SELECT RAISE(ABORT, 'projectstate: changes are immutable'); END`},
	{"trigger", "history_no_replace", "section_history", `CREATE TRIGGER history_no_replace BEFORE INSERT ON section_history
WHEN EXISTS (SELECT 1 FROM section_history WHERE project_id = NEW.project_id
    AND section = NEW.section AND version = NEW.version)
BEGIN SELECT RAISE(ABORT, 'projectstate: section history is immutable'); END`},
}

// SPS-2 adds mutable identity, ownership, and decision records. Their audit
// history remains in the append-only v1 logs. These are also the migration DDL.
var rightsSchemaObjects = []schemaObject{
	{"table", "agents", "agents", `CREATE TABLE agents (
    agent_id TEXT PRIMARY KEY,
    key_sha256 TEXT NOT NULL UNIQUE,
    created_at INTEGER NOT NULL,
    revoked_at INTEGER NOT NULL DEFAULT 0
)`},
	{"table", "owners", "owners", `CREATE TABLE owners (
    project_id TEXT NOT NULL REFERENCES projects(id),
    target TEXT NOT NULL,
    agent_id TEXT NOT NULL REFERENCES agents(agent_id),
    PRIMARY KEY (project_id, target, agent_id)
)`},
	{"table", "decisions", "decisions", `CREATE TABLE decisions (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id),
    text TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('proposed', 'decided', 'superseded')),
    proposed_by TEXT NOT NULL REFERENCES agents(agent_id),
    decided_by TEXT NOT NULL DEFAULT '',
    evidence TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    decided_at INTEGER NOT NULL DEFAULT 0
)`},
}

// V2 is exactly v1 plus the SPS-2 objects. Never derive the frozen v1 list by
// filtering this list: v1 validation must not silently inherit future edits.
var schemaV2Objects = append(append([]schemaObject(nil), schemaV1Objects...), rightsSchemaObjects...)

// FAC-QUEUE v4 migration DDL. These objects are installed only under BEGIN IMMEDIATE.
var workSchemaObjects = []schemaObject{
	{"table", "work_items", "work_items", `CREATE TABLE work_items (
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL REFERENCES projects(id),
  kind TEXT NOT NULL CHECK (kind IN ('code','noncode')),
  title TEXT NOT NULL,
  spec TEXT NOT NULL,
  acceptance TEXT NOT NULL,
  skill_tags TEXT NOT NULL DEFAULT '[]',
  risky INTEGER NOT NULL DEFAULT 0 CHECK (risky IN (0,1)),
  gates_required TEXT NOT NULL,
  depends_on TEXT NOT NULL DEFAULT '[]',
  owner TEXT NOT NULL REFERENCES agents(agent_id),
  created_by TEXT NOT NULL REFERENCES agents(agent_id),
  status TEXT NOT NULL CHECK (status IN ('open','claimed','in_review','changes_requested','approved','merging','merged','done','blocked')),
  blocked_from TEXT NOT NULL DEFAULT '',
  blocked_reason TEXT NOT NULL DEFAULT '',
  claimant TEXT NOT NULL DEFAULT '',
  epoch INTEGER NOT NULL DEFAULT 0,
  lease_token_sha256 TEXT NOT NULL DEFAULT '',
  lease_expires_at INTEGER NOT NULL DEFAULT 0,
  claimed_at INTEGER NOT NULL DEFAULT 0,
  attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  max_attempts INTEGER NOT NULL DEFAULT 5,
  head TEXT NOT NULL DEFAULT '',
  branch TEXT NOT NULL DEFAULT '',
  target_branch TEXT NOT NULL DEFAULT '',
  submission INTEGER NOT NULL DEFAULT 0,
  merge_commit TEXT NOT NULL DEFAULT '',
  dispatch_by TEXT NOT NULL DEFAULT '',
  dispatch_id TEXT NOT NULL DEFAULT '',
  dispatch_target_tip TEXT NOT NULL DEFAULT '',
  dispatch_expires_at INTEGER NOT NULL DEFAULT 0,
  version INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
  CHECK ((status = 'claimed') = (lease_token_sha256 <> ''))
)`},
	{"index", "work_claimable", "work_items", `CREATE INDEX work_claimable ON work_items(project_id, status, created_at)`},
	{"table", "work_gate_results", "work_gate_results", `CREATE TABLE work_gate_results (
  item_id TEXT NOT NULL REFERENCES work_items(id),
  submission INTEGER NOT NULL,
  gate TEXT NOT NULL,
  head TEXT NOT NULL,
  result TEXT NOT NULL CHECK (result IN ('pass','fail')),
  by_agent TEXT NOT NULL REFERENCES agents(agent_id),
  detail TEXT NOT NULL DEFAULT '',
  approval_id TEXT NOT NULL DEFAULT '',
  ts INTEGER NOT NULL,
  PRIMARY KEY (item_id, gate)
) WITHOUT ROWID`},
	{"table", "work_events", "work_events", `CREATE TABLE work_events (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  item_id TEXT NOT NULL REFERENCES work_items(id), project_id TEXT NOT NULL REFERENCES projects(id),
  action TEXT NOT NULL,
  from_status TEXT NOT NULL, to_status TEXT NOT NULL,
  actor TEXT NOT NULL, epoch INTEGER NOT NULL, submission INTEGER NOT NULL, head TEXT NOT NULL DEFAULT '',
  item_version INTEGER NOT NULL,
  request_id TEXT NOT NULL,
  request_sha256 TEXT NOT NULL,
  snapshot TEXT NOT NULL,
  gate TEXT NOT NULL DEFAULT '', result TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '',
  approval_id TEXT NOT NULL DEFAULT '',
  binding_sha256 TEXT NOT NULL DEFAULT '',
  summary TEXT NOT NULL, ts INTEGER NOT NULL,
  UNIQUE (actor, request_id)
)`},
	{"index", "work_events_approval", "work_events", `CREATE UNIQUE INDEX work_events_approval ON work_events(approval_id) WHERE approval_id <> ''`},
	{"table", "work_outbox", "work_outbox", `CREATE TABLE work_outbox (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  event_seq INTEGER NOT NULL UNIQUE REFERENCES work_events(seq),
  project_id TEXT NOT NULL REFERENCES projects(id), item_id TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','sent','failed')),
  attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0), created_at INTEGER NOT NULL
)`},
	{"index", "work_outbox_pending", "work_outbox", `CREATE INDEX work_outbox_pending ON work_outbox(state, id)`},
	{"trigger", "work_events_no_update", "work_events", `CREATE TRIGGER work_events_no_update BEFORE UPDATE ON work_events
BEGIN SELECT RAISE(ABORT, 'projectstate: work events are immutable'); END`},
	{"trigger", "work_events_no_delete", "work_events", `CREATE TRIGGER work_events_no_delete BEFORE DELETE ON work_events
BEGIN SELECT RAISE(ABORT, 'projectstate: work events are immutable'); END`},
	{"trigger", "work_events_no_replace", "work_events", `CREATE TRIGGER work_events_no_replace BEFORE INSERT ON work_events
WHEN EXISTS (SELECT 1 FROM work_events WHERE seq = NEW.seq
    OR (actor = NEW.actor AND request_id = NEW.request_id)
    OR (NEW.approval_id <> '' AND approval_id = NEW.approval_id))
BEGIN SELECT RAISE(ABORT, 'projectstate: work events are immutable'); END`},
}

// Frozen v3 object list (FAC-WAKES notifications), retained for v3 -> v4 migration validation.
var schemaV3Objects = append(append([]schemaObject(nil), schemaV2Objects...), notificationSchemaObjects...)

var schemaObjects = append(append([]schemaObject(nil), schemaV3Objects...), workSchemaObjects...)
