import { useEffect, useRef, useState } from "react";
import { RefreshCw } from "lucide-react";
import { fetchAgentsStatus } from "../lib/api";
import { useData } from "../lib/DataContext";
import { cleanDisplayName } from "../lib/format";
import type { AgentStatusView } from "../lib/types";
import {
  createStatusSource, initialStatusSnapshot, receiptLabel, statusLabel,
  watchStatusSource, type StatusSnapshot,
} from "../lib/agentStatus";
import Metric from "./StatusMetric";

function timestamp(value?: string): string {
  if (!value) return "Not reported";
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? "Not reported" : date.toLocaleString();
}

function reasonText(reason?: string): string | undefined {
  switch (reason) {
    case "progress_unavailable": return "No explicit progress has been reported.";
    case "progress_clock_skew": return "Progress time is ahead of the local clock.";
    case "no_recent_explicit_progress": return "No recent explicit progress. The task may still be running.";
    case "runtime_not_observed": return "Runtime has not been observed.";
    case "runtime_stopped": return "Runtime is stopped.";
    case "runtime_unreachable": return "Runtime is unreachable.";
    case "runtime_failed": return "Runtime reported a failure.";
    case "mailbox_attempt_unresolved": return "Delivery attempt is unresolved.";
    case "mailbox_delivery_failed": return "Mailbox delivery failed.";
    case "status_unavailable": return "Execution status is unavailable.";
    case "execution_state_unknown": return "Execution state is unknown.";
    default: return undefined;
  }
}

function StateBadge({ label, state }: { label: string; state: string }) {
  const tone = state === "running" || state === "handled" ? "text-green border-green/30 bg-green/10" :
    state === "failed" || state === "dead" ? "text-red border-red/30 bg-red/10" :
    state === "awaiting_approval" || state === "queued" || state === "leased" || state === "dispatching" ?
      "text-yellow border-yellow/30 bg-yellow/10" : "text-text-secondary border-border bg-bg";
  return <span className={`rounded border px-2 py-0.5 text-xs ${tone}`}>{label}</span>;
}

function Field({ label, value }: { label: string; value?: string }) {
  return (
    <div className="min-w-0">
      <dt className="text-[10px] uppercase tracking-wider text-text-muted">{label}</dt>
      <dd className="mt-1 break-words text-xs text-text-secondary">{value || "Not reported"}</dd>
    </div>
  );
}

function TargetStatus({ agent, snapshotStale }: { agent: AgentStatusView; snapshotStale: boolean }) {
  const receipt = agent.mailbox_receipt;
  const approval = ["pending", "approved", "denied", "expired"].includes(agent.approval_state || "") ? agent.approval_state : undefined;
  return (
    <article className="rounded border border-border bg-surface p-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <h2 className="break-words text-sm font-semibold">{cleanDisplayName(agent.display_name) || agent.name}</h2>
          <p className="mt-1 break-words text-xs text-text-muted">{agent.name} · {agent.runtime} · {agent.origin}</p>
        </div>
        <div className="flex flex-wrap gap-2">
          <StateBadge label={statusLabel(agent.state)} state={agent.state} />
          {(snapshotStale || agent.stale) && <StateBadge label={snapshotStale ? "Stale snapshot" : "Stale progress"} state="queued" />}
        </div>
      </div>
      <dl className="mt-4 grid gap-4 sm:grid-cols-2">
        <Field label="Runtime instance" value={agent.runtime_instance_id} />
        <Field label="Current task" value={agent.current_task} />
        <Field label="Last progress" value={timestamp(agent.last_progress_at)} />
        <Field label="Task ID" value={agent.task_id} />
        <Field label="Session ID" value={agent.session_id} />
        <Field label="Attempt ID" value={agent.attempt_id} />
      </dl>
      {reasonText(agent.reason) && <p className="mt-3 text-xs text-text-muted">{reasonText(agent.reason)}</p>}
      {approval && <p className="mt-3 text-xs text-text-secondary">Approval: {approval}</p>}
      {/* Approval state alone does not authorize a captain action. ST-API has
          no approval action contract, so this view offers no action link. */}
      <div className="mt-4 border-t border-border pt-3">
        <h3 className="text-xs font-semibold">Mailbox receipt</h3>
        {receipt ? (
          <>
            <div className="mt-2"><StateBadge label={receiptLabel(receipt.state)} state={receipt.state} /></div>
            <dl className="mt-3 grid gap-3 sm:grid-cols-2">
              <Field label="Request ID" value={receipt.request_id} />
              <Field label="Receipt attempt ID" value={receipt.attempt_id} />
              <Field label="Queued at" value={timestamp(receipt.queued_at)} />
              <Field label="Delivered at" value={timestamp(receipt.delivered_at)} />
              <Field label="Handled at" value={timestamp(receipt.handled_at)} />
            </dl>
            <p className="mt-3 text-xs text-text-muted">Delivery and handling receipts do not confirm task success.</p>
          </>
        ) : <p className="mt-2 text-xs text-text-muted">No receipt reported.</p>}
      </div>
      <div className="mt-4 border-t border-border pt-3">
        <h3 className="text-xs font-semibold">Target bindings</h3>
        {agent.capabilities.map((binding, index) => (
          <div key={index} className="mt-2 rounded border border-border bg-bg p-3">
            <dl className="grid gap-3 sm:grid-cols-2">
              <Field label="Agent ID" value={binding.agent_id} />
              <Field label="Project ID" value={binding.project_id} />
              <Field label="Offering ID" value={binding.offering_id} />
              <Field label="Availability" value={["ready", "busy", "unreachable", "unmapped"].includes(binding.state) ? binding.state : "unknown"} />
            </dl>
          </div>
        ))}
        {agent.capabilities.length === 0 && <p className="mt-2 text-xs text-text-muted">No target binding reported.</p>}
      </div>
    </article>
  );
}

// The pure view also renders fixture snapshots without polling any services.
export function AgentStatusView({ snapshot, paused = false, onRefresh }: {
  snapshot: StatusSnapshot;
  paused?: boolean;
  onRefresh: () => void;
}) {
  const agents = snapshot.agents;
  const stale = paused || snapshot.stale;
  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between gap-3">
        <div>
          <h1 className="text-xl font-bold"><span className="text-accent">&gt;</span> status</h1>
          <p className="mt-1 text-xs text-text-muted">Target status and delivery receipts</p>
        </div>
        <button type="button" onClick={onRefresh} disabled={snapshot.loading || paused}
          className="flex items-center gap-1.5 rounded border border-border px-3 py-1.5 text-xs text-text-muted hover:text-text disabled:opacity-50">
          <RefreshCw className={`h-3 w-3 ${snapshot.loading ? "animate-spin" : ""}`} />
          refresh
        </button>
      </div>
      <div role="status" aria-live="polite" className={`rounded border px-4 py-3 text-xs ${stale ? "border-yellow/30 bg-yellow/5 text-yellow" : "border-border text-text-muted"}`}>
        {paused ? "Status refresh paused." : snapshot.error || (stale ?
          agents ? "Stale status. Reconnecting to the latest snapshot." : "Waiting for the first status snapshot." : "Latest status snapshot.")}
        {snapshot.observedAt !== null && <span className="ml-2">Last checked: {timestamp(new Date(snapshot.observedAt).toISOString())}</span>}
        {agents && stale && <span className="ml-2">Displayed states are last known observations.</span>}
      </div>
      {agents ? (
        <>
          <div className="grid gap-4 sm:grid-cols-3">
            <Metric label="Targets" value={String(agents.length)} />
            <Metric label="Running" value={String(agents.filter((a) => a.state === "running").length)} sub={stale ? "Last known" : undefined} />
            <Metric label="Waiting for approval" value={String(agents.filter((a) => a.state === "awaiting_approval").length)} tone="yellow" sub={stale ? "Last known" : undefined} />
          </div>
          {agents.length === 0 && <p className="text-xs text-text-muted">No targets reported.</p>}
          <div className="space-y-4">
            {agents.map((agent, index) => <TargetStatus key={`${agent.runtime}:${agent.runtime_instance_id || agent.name}:${index}`} agent={agent} snapshotStale={stale} />)}
          </div>
        </>
      ) : <p className="text-xs text-text-muted">{snapshot.loading ? "Loading status..." : "No status snapshot available."}</p>}
    </div>
  );
}

export default function AgentStatusPage() {
  const { backendPollingPaused, backendStarting } = useData();
  const paused = backendPollingPaused || backendStarting;
  const [snapshot, setSnapshot] = useState(initialStatusSnapshot);
  const snapshotRef = useRef(snapshot);
  const sourceRef = useRef<ReturnType<typeof createStatusSource> | null>(null);
  useEffect(() => {
    const update = (next: StatusSnapshot) => {
      snapshotRef.current = next;
      setSnapshot(next);
    };
    if (paused) {
      update({ ...snapshotRef.current, stale: true, loading: false });
      return;
    }
    const current = createStatusSource(fetchAgentsStatus, update, snapshotRef.current);
    sourceRef.current = current;
    const stop = watchStatusSource(current);
    return () => {
      stop();
      sourceRef.current = null;
    };
  }, [paused]);
  return <AgentStatusView snapshot={snapshot} paused={paused} onRefresh={() => { void sourceRef.current?.refresh(true); }} />;
}
