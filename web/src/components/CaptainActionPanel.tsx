import { useEffect, useRef, useState } from "react";
import {
  canDecideCaptainAction, canDispatchCaptainAction, createCaptainRequestId, decideCaptainAction,
  dispatchCaptainAction, draftCaptainAction, fetchCaptainActions,
  type CaptainAction, type CaptainActionsSnapshot,
} from "../lib/captainActions";

export function CaptainActionPreview({ action, disabled, onDecision, onDispatch }: {
  action: CaptainAction;
  disabled: boolean;
  onDecision: (decision: "approve" | "deny") => void;
  onDispatch: () => void;
}) {
  return <article className="space-y-2 rounded border border-border p-3 text-xs">
    <dl className="grid gap-2 sm:grid-cols-2">
      {[
        ["Project scope", action.project], ["Target captain", action.target],
        ["Actor", action.actor], ["Action", action.action],
        ["Payload hash", action.payload_hash], ["Approval ID", action.approval_id],
        ["Approval", action.approval_state], ["Expires", action.expires_at],
        ["Decided by", action.decided_by || "No decision"], ["Outcome", action.outcome],
        ["Receipt", action.receipt_id || "No dispatch receipt"],
      ].map(([label, value]) => <div key={label} className="min-w-0">
        <dt className="text-text-muted">{label}</dt><dd className="break-all">{value}</dd>
      </div>)}
    </dl>
    <p className="whitespace-pre-wrap break-words rounded bg-bg p-2">{action.message}</p>
    <p className="text-text-muted">One message in this project's captain session. Replies cannot approve or trigger another action. Delivery does not confirm task success.</p>
    <div className="flex gap-3">
      <button type="button" disabled={disabled || !canDecideCaptainAction(action)} onClick={() => onDecision("approve")}>Approve exact message</button>
      <button type="button" disabled={disabled || !canDecideCaptainAction(action)} onClick={() => onDecision("deny")}>Deny</button>
      <button type="button" disabled={disabled || !canDispatchCaptainAction(action)} onClick={onDispatch}>Send approved message</button>
    </div>
  </article>;
}

export default function CaptainActionPanel({ project, target, paused }: {
  project: string;
  target: string;
  paused: boolean;
}) {
  const [snapshot, setSnapshot] = useState<CaptainActionsSnapshot | null>(null);
  const [message, setMessage] = useState("");
  const requestId = useRef("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  // A failed read leaves decisions disabled. Retained observations never grant
  // permission; the server rechecks the complete binding at dispatch time.
  const [stale, setStale] = useState(true);
  useEffect(() => { requestId.current = ""; }, [project, target]);
  async function refresh() {
    try {
      const next = await fetchCaptainActions(project);
      setSnapshot(next);
      setStale(false);
      setError("");
    } catch {
      setStale(true);
      setError("Captain action status unavailable.");
    }
  }
  useEffect(() => {
    if (paused) { setStale(true); return; }
    let active = true;
    fetchCaptainActions(project).then((next) => {
      if (active) { setSnapshot(next); setStale(false); setError(""); }
    }).catch(() => {
      if (active) { setStale(true); setError("Captain action status unavailable."); }
    });
    return () => { active = false; };
  }, [project, paused]);
  async function run(work: () => Promise<CaptainAction>) {
    setBusy(true);
    let failure = "";
    try { await work(); }
    catch (err) { failure = err instanceof Error ? err.message : "Captain action unavailable."; }
    finally {
      await refresh();
      if (failure) setError(failure);
      setBusy(false);
    }
  }
  const disabled = busy || paused || stale || !snapshot?.enabled;
  return <details className="border-b border-border px-4 py-2">
    <summary className="cursor-pointer text-xs">Captain message approval</summary>
    <div className="mt-3 max-h-80 space-y-3 overflow-y-auto">
      <p className="text-xs text-text-muted">Live use is disabled until Operator selects the captain and authorizes the action.</p>
      {error && <p role="alert" className="text-xs text-red">{error}</p>}
      <button type="button" disabled={busy || paused} onClick={() => { void refresh(); }} className="text-xs">Refresh action status</button>
      {snapshot?.enabled && <div className="space-y-2 text-xs">
        <p>Project: {project} · Target captain: {target || "Unassigned"}</p>
        <label className="block">Message<textarea value={message} disabled={busy} maxLength={16000}
          onChange={(e) => { setMessage(e.target.value); requestId.current = ""; }}
          className="block w-full rounded border border-border bg-bg p-2" /></label>
        <button type="button" disabled={disabled || !target || !message.trim()} onClick={() => {
          void run(() => {
            requestId.current ||= createCaptainRequestId();
            return draftCaptainAction(project, requestId.current, target, message);
          });
        }}>Preview and request approval</button>
      </div>}
      {snapshot?.actions.map((action) => <CaptainActionPreview key={action.approval_id} action={action} disabled={disabled}
        onDecision={(decision) => { void run(() => decideCaptainAction(action, decision)); }}
        onDispatch={() => { void run(() => dispatchCaptainAction(action)); }} />)}
    </div>
  </details>;
}
