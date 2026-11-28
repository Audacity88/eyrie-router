import { useEffect, useState } from "react";

type RuntimePrompt = {
  kind?: "runtime";
  request: { kind?: string; agent: string; summary: string; command?: string; cwd?: string; reason?: string; files?: string[]; diff?: string; options: string[]; session_scope?: string };
  record: { ID: string; State: string; ExpiresAt: string };
};

type StatePrompt = {
  kind: "state";
  record: {
    id: string; project: string; target: string;
    action: "projectstate.set_owners" | "projectstate.mark_decided";
    actor: string; summary: string; created_at: string; expires_at: string; state: string;
  };
};

type Prompt = RuntimePrompt | StatePrompt;

function approvalID(prompt: Prompt) {
  return prompt.kind === "state" ? prompt.record.id : prompt.record.ID;
}

function approvalState(prompt: Prompt) {
  return prompt.kind === "state" ? prompt.record.state : prompt.record.State;
}

function approvalExpiry(prompt: Prompt) {
  return prompt.kind === "state" ? prompt.record.expires_at : prompt.record.ExpiresAt;
}

function isExpired(prompt: Prompt, now: number) {
  const deadline = Date.parse(approvalExpiry(prompt));
  const state = approvalState(prompt);
  return state === "expired" || (state === "requested" && (!Number.isFinite(deadline) || deadline <= now));
}

function asExpired(prompt: Prompt): Prompt {
  return prompt.kind === "state"
    ? { ...prompt, record: { ...prompt.record, state: "expired" } }
    : { ...prompt, record: { ...prompt.record, State: "expired" } };
}

// Keep an observed expiry visible after the relay drops its live payload.
// A stale poll cannot give an ended request its buttons back.
export function reconcileApprovalPrompts(previous: Prompt[], incoming: Prompt[], now = Date.now()): Prompt[] {
  const expired = previous.filter((p) => isExpired(p, now)).map(asExpired);
  const ended = new Set(expired.map(approvalID));
  return [...incoming.filter((p) => !ended.has(approvalID(p))), ...expired];
}

export function postApprovalDecision(projectId: string, id: string, decision: string, fetcher: typeof fetch = fetch) {
  return fetcher(`/api/projects/${encodeURIComponent(projectId)}/approvals/${encodeURIComponent(id)}`, {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ decision }),
  });
}

export function NativeApprovals({ projectId }: { projectId: string }) {
  const [prompts, setPrompts] = useState<Prompt[]>([]);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState("");
  const [truncated, setTruncated] = useState(false);
  useEffect(() => {
    const controller = new AbortController();
    setPrompts([]);
    setError("");
    setTruncated(false);
    const load = async () => {
      try {
        const res = await fetch(`/api/projects/${encodeURIComponent(projectId)}/approvals`, { signal: controller.signal });
        if (!res.ok) { if (!controller.signal.aborted) setPrompts((previous) => reconcileApprovalPrompts(previous, [])); return; }
        const incoming = await res.json() as Prompt[];
        if (!controller.signal.aborted) {
          setPrompts((previous) => reconcileApprovalPrompts(previous, incoming));
          setTruncated(res.headers.get("X-State-Approvals-Truncated") === "true");
        }
      } catch { if (!controller.signal.aborted) setPrompts((previous) => reconcileApprovalPrompts(previous, [])); }
    };
    void load();
    const timer = setInterval(load, 1000);
    return () => { controller.abort(); clearInterval(timer); };
  }, [projectId]);

  const decide = async (id: string, decision: string) => {
    setBusy(id);
    setError("");
    try {
      const res = await postApprovalDecision(projectId, id, decision);
      if (!res.ok) throw new Error(res.status === 409 ? "This approval has ended." : "The decision could not be saved.");
      setPrompts((prev) => prev.filter((p) => approvalID(p) !== id));
    } catch (err) { setError(err instanceof Error ? err.message : "The decision could not be saved."); }
    finally { setBusy(""); }
  };

  return <div className="space-y-2">
    {error && <p role="alert">{error}</p>}
    {truncated && <p role="status">Showing the 50 oldest pending state approvals. Decide these to see more.</p>}
    <NativeApprovalCards prompts={prompts} busy={busy} decide={decide} />
  </div>;
}

function StateApprovalCard({ prompt, busy, decide, now }: { prompt: StatePrompt; busy: string; decide: (id: string, option: string) => void; now: number }) {
  const record = prompt.record;
  return <div className="border border-border rounded p-3 space-y-2">
    <p>State approval: {record.action === "projectstate.set_owners" ? "Change owners" : "Mark decision decided"}</p>
    <p>Project: {record.project}</p>
    <p>Target: {record.target}</p>
    <p>Requester: {record.actor}</p>
    <p className="whitespace-pre-wrap break-all">{record.summary}</p>
    {isExpired(prompt, now) ? <p role="status">Expired</p> : <>
      <p>Decisions require confirmation with your macOS account. Match approval {record.id} in the confirmation prompt.</p>
      <p>Expires {new Date(record.expires_at).toLocaleString()}</p>
      <div className="flex gap-2">{["approve", "deny"].map((option) => <button key={option} disabled={!!busy} onClick={() => void decide(record.id, option)} className="border border-border rounded px-2 py-1 disabled:opacity-50">
        {option === "approve" ? "Approve" : "Deny"}
      </button>)}</div>
    </>}
  </div>;
}

export function NativeApprovalCards({ prompts, busy, decide }: { prompts: Prompt[]; busy: string; decide: (id: string, option: string) => void }) {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), 250);
    return () => clearInterval(timer);
  }, []);
  return <div className="space-y-2">
    {prompts.filter((p) => approvalState(p) === "requested" || approvalState(p) === "expired").map((p) => p.kind === "state"
      ? <StateApprovalCard key={p.record.id} prompt={p} busy={busy} decide={decide} now={now} />
      : <div key={p.record.ID} className="border border-border rounded p-3 space-y-2">
      <p>{p.request.agent} asks for approval: {p.request.summary}</p>
      {p.request.cwd && <p>Working directory: {p.request.cwd}</p>}
      {p.request.reason && <p>{p.request.reason}</p>}
      {p.request.files?.length ? <p>Files: {p.request.files.join(", ")}</p> : null}
      {p.request.command && <pre className="whitespace-pre-wrap break-all">{p.request.command}</pre>}
      {p.request.diff && <pre className="max-h-48 overflow-auto whitespace-pre-wrap">{p.request.diff}</pre>}
      {p.request.kind === "permissions" && p.request.options.includes("approve") && <p>These permissions allow subsequent operations for the rest of this turn.</p>}
      {p.request.options.includes("approve_session") && <p>{p.request.session_scope}</p>}
      {isExpired(p, now) ? <p role="status">Expired</p> : <>
      <p>Decisions require confirmation with your macOS account. Match approval {p.record.ID} in the confirmation prompt.</p>
      <p>Expires {new Date(p.record.ExpiresAt).toLocaleTimeString()}</p>
      <div className="flex gap-2">{p.request.options.map((option) => <button key={option} disabled={!!busy} onClick={() => void decide(p.record.ID, option)} className="border border-border rounded px-2 py-1 disabled:opacity-50">
        {option === "approve" ? (p.request.kind === "permissions" ? "Approve for this turn" : "Approve once") : option === "approve_session" ? "Approve for session" : "Deny"}
      </button>)}</div></>}
    </div>)}
  </div>;
}
