export interface AgentInfo {
  instance_id?: string;
  name: string;
  display_name?: string;
  framework: string;
  host: string;
  port: number;
  alive: boolean;
  health?: HealthStatus;
  status?: AgentStatus;
  commander_capable: boolean;
}

export interface HealthStatus {
  alive: boolean;
  uptime: number;
  ram_bytes: number;
  cpu_percent: number;
  pid: number;
  components?: Record<string, ComponentHealth>;
}

export interface ComponentHealth {
  status: string;
  last_error?: string;
  restart_count: number;
}

export interface AgentStatus {
  provider: string;
  model: string;
  channels: string[];
  skills: number;
  errors_24h: number;
  gateway_port: number;
  provider_status?: string; // "ok", "error", or undefined (unknown)
}

// Metadata-only contract from GET /api/agents/status. Receipt evidence is
// separate from execution state and does not assert task completion.
export interface AgentStatusView {
  name: string;
  display_name?: string;
  framework: string;
  runtime: string;
  origin: string;
  runtime_instance_id?: string;
  alive: boolean;
  state: string;
  busy: boolean;
  current_task?: string;
  session_id?: string;
  task_id?: string;
  attempt_id?: string;
  last_progress_at?: string;
  stale: boolean;
  reason?: string;
  approval_state?: string;
  mailbox_receipt?: {
    request_id: string;
    attempt_id?: string;
    state: string;
    queued_at: string;
    delivered_at?: string;
    handled_at?: string;
  };
  capabilities: {
    agent_id?: string;
    project_id?: string;
    offering_id?: string;
    state: string;
    reason?: string;
  }[];
}

export interface LogEntry {
  timestamp: string;
  level: string;
  message: string;
}

export interface ActivityEvent {
  timestamp: string;
  type: string;
  summary: string;
  full_content?: string;
  fields?: Record<string, unknown>;
}

export interface Session {
  key: string;
  title: string;
  last_message?: string;
  channel?: string;
  readonly?: boolean;
}

export interface SessionsResponse {
  supported: boolean;
  sessions: Session[];
}

export interface ChatPart {
  type: "text" | "tool_call";
  text?: string;
  id?: string;
  name?: string;
  args?: Record<string, unknown>;
  output?: string;
  error?: boolean;
  pending?: boolean;
}

export interface ChatMessage {
  timestamp: string;
  role: "user" | "assistant";
  content: string;
  channel?: string;
  parts?: ChatPart[];
}

export interface ChatEvent {
  type: "delta" | "tool_start" | "tool_result" | "done" | "error";
  content?: string;
  tool?: string;
  tool_id?: string;
  args?: Record<string, unknown>;
  output?: string;
  success?: boolean;
  error?: string;
  code?: string; // Machine-readable error code (e.g. "auth_expired", "agent_unreachable")
  input_tokens?: number;
  output_tokens?: number;
  cost_usd?: number;
}

export interface ConfigField {
  key: string;
  label: string;
  type: "text" | "number" | "select" | "checkbox" | "multiselect";
  default?: unknown;
  required: boolean;
  description: string;
  options?: string[];
  /** Suggested values for text fields — renders as a dropdown with a custom option.
   *  Can be a flat array or a map keyed by another field's value (e.g., provider → models). */
  suggestions?: string[] | Record<string, string[]>;
  /** When suggestions is a map, this is the key of the field whose value selects the list. */
  suggestions_key?: string;
  min?: number;
  max?: number;
  /** Hide behind an "advanced" toggle in the quick setup form. */
  advanced?: boolean;
  /** Layout group name — fields with the same group render side-by-side. */
  group?: string;
}

export interface ConfigSchema {
  common_fields: ConfigField[];
  api_key_hint: string;
}

export interface Framework {
  id: string;
  name: string;
  description: string;
  language: string;
  repository: string;
  website?: string;
  install_method: string;
  install_cmd: string;
  requirements: string[];
  config_format: string;
  config_path: string;
  config_dir: string;
  binary_path: string;
  adapter_type: string;
  default_port?: number;
  start_cmd: string;
  stop_cmd: string;
  status_cmd: string;
  restart_cmd?: string;
  pid_file?: string;
  state_file?: string;
  health_url?: string;
  log_dir: string;
  log_format: string;
  config_schema?: ConfigSchema;
  min_version?: string;     // minimum compatible version from registry
  latest_version?: string;  // latest known release version from registry
  installed?: boolean;      // binary exists on disk
  configured?: boolean;     // config file exists (onboarding complete)
  version?: string;         // installed binary version (from --version)
  version_status?: "outdated" | "update_available" | "current";
}

export interface InstallProgress {
  framework_id: string;
  phase: string;
  status: "running" | "success" | "error";
  progress: number;
  message: string;
  error?: string;
  started_at: string;
  completed_at?: string;
  /** Kind of operation this progress represents. Consumed by
   *  frameworkStatus.ts to reliably distinguish install from uninstall
   *  instead of substring-matching `message`. Optional for backward
   *  compatibility; legacy consumers fall back to the message check. */
  operation?: "install" | "uninstall";
}

export interface InstallLogEvent {
  type: "log";
  message: string;
}

export interface Persona {
  id: string;
  name: string;
  role: string;
  description: string;
  icon: string;
  category: string;
  preferred_model: string;
  temperature?: number;
  max_tokens?: number;
  reasoning_level?: string;
  system_prompt: string;
  tools: string[];
  traits: string[];
  preferred_framework?: string;
  installed?: boolean;
  agent_name?: string;
  agent_alive?: boolean;
}

export interface PersonaCategory {
  id: string;
  name: string;
  description: string;
}

// --- Instance types ---

export type HierarchyRole = "commander" | "captain" | "talon" | "";

export interface AgentInstance {
  model?: string;
  id: string;
  name: string;
  display_name: string;
  framework: string;
  persona_id?: string;
  hierarchy_role?: HierarchyRole;
  project_id?: string;
  parent_id?: string;
  port: number;
  config_path: string;
  workspace_path: string;
  status: string;
  created_at: string;
  created_by: string;
}

export interface CreateInstanceRequest {
  name: string;
  framework: string;
  persona_id?: string;
  hierarchy_role?: HierarchyRole;
  project_id?: string;
  parent_id?: string;
  model?: string;
  auto_start?: boolean;
  created_by?: string;
}

// --- Project types ---

export interface Project {
  id: string;
  name: string;
  description: string;
  goal?: string;
  orchestrator_id?: string;
  default_respondent_id?: string;
  role_agent_ids?: string[];
  target_bindings?: {
    agent_id: string;
    runtime_instance_id: string;
    runtime_alias: string;
    runtime: string;
    author_aliases?: string[];
  }[];
  status: string;
  created_at: string;
  updated_at: string;
  created_by: string;
  session_key?: string;
}

export interface CreateProjectRequest {
  name: string;
  description: string;
  goal?: string;
}

export type ReviewTaskStatus = "queued" | "running" | "draft_ready" | "posted" | "failed";
export type ReviewTaskKind = "triage_issue" | "review_pr" | "rereview_pr" | "respond_reviewer";

export interface ReviewTask {
  id: string;
  project_id: string;
  domain: string;
  kind: ReviewTaskKind;
  repo: string;
  target_number: number;
  runner_kind?: string;
  status: ReviewTaskStatus;
  created_at: string;
  updated_at: string;
}

export interface ReviewArtifact {
  id: string;
  task_id: string;
  kind: string;
  content: string;
  created_at: string;
}

// --- Hierarchy types ---

export interface CommanderInfo {
  name: string;
  display_name: string;
  status: string;
  hierarchy_role: string;
}

export interface HierarchyTree {
  commander?: CommanderInfo;
  projects: ProjectTree[];
}

export interface ProjectTree {
  project: Project;
  captain?: AgentInstance;
  talons: AgentInstance[];
}

export interface ProjectChatMessage {
  id: string;
  sender: string;
  role: string; // "user", "commander", "captain", "talon"
  content: string;
  timestamp: string;
  mention?: string;
  parts?: ChatPart[];
  detail?: string; // expandable content (e.g., full briefing text)
  continuation_used?: boolean;
  exchange_timed_out?: boolean; // server-observed deadline, not reply text
  continue_message_id?: string; // cut-off reply resumed by this trigger
}

// --- Key vault types ---

export interface KeyEntry {
  provider: string;
  masked_key: string;
  has_key: boolean;
}

export interface SetKeyResponse {
  provider: string;
  masked_key: string;
  valid: boolean;
  verified: boolean;
}

export interface ValidateKeyResponse {
  valid: boolean;
  error?: string;
}

// --- Commander chat types ---

export interface CommanderDelta          { type: "delta"; text: string }
export interface CommanderToolCall       { type: "tool_call"; id: string; name: string; args: Record<string, unknown> }
export interface CommanderToolResult     { type: "tool_result"; id: string; name: string; output: string; error?: boolean }
export interface CommanderMessage        { type: "message"; role: string; content: string }
export interface CommanderDone           { type: "done"; input_tokens?: number; output_tokens?: number; context_tokens?: number; context_window?: number }
export interface CommanderError          { type: "error"; error: string }
export interface CommanderConfirmRequired { type: "confirm_required"; id: string; tool: string; args: Record<string, unknown>; summary: string }
export interface CommanderAutoApproved   { type: "auto_approved"; id: string; tool: string; summary: string }

export type CommanderEvent =
  | CommanderDelta
  | CommanderToolCall
  | CommanderToolResult
  | CommanderMessage
  | CommanderDone
  | CommanderError
  | CommanderConfirmRequired
  | CommanderAutoApproved;

export interface CommanderHistoryMessage {
  role: string; // "user" | "assistant" | "tool"
  content: string;
  tool_calls?: { id: string; function: { name: string; arguments: string } }[];
  tool_call_id?: string;
  name?: string;
}

/** GET /api/commander/status: what a reloaded panel needs to restore. */
export interface CommanderStatus {
  running: boolean;
  pending: { id: string; tool: string; args: Record<string, unknown>; summary: string; tool_call_id?: string }[];
  always_allowed: string[];
}

export interface MemoryEntry {
  key: string;
  value: string;
  created_at: string;
  updated_at: string;
}

export const FRAMEWORK_EMOJI: Record<string, string> = {
  zeroclaw: "🌀",
  openclaw: "🦞",
  hermes: "🔱",
  picoclaw: "🎯",
  embedded: "⚡",
};
