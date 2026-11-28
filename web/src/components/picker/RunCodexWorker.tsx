import { useRef, useState } from "react";
import { newAnswerId } from "./ask";
import { asJSON } from "./pickerApi";
import {
  openWorkerApprovalSession, requestWorkerApproval, workerTargets,
} from "./worker";
import type { WorkerApproval, WorkerTarget } from "./worker";
import { WorkerApprovalDetails } from "./WorkerApprovalPage";

export function RunCodexWorker({ offering, model, prompt, taskId, answerId }: {
  offering: string; model: string; prompt: string; taskId?: string; answerId: string;
}) {
  const [opened, setOpened] = useState(false);
  const [targets, setTargets] = useState<WorkerTarget[]>([]);
  const [target, setTarget] = useState("");
  const [approval, setApproval] = useState<WorkerApproval | null>(null);
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState("");
  const [decided, setDecided] = useState(false);
  const attempt = useRef(`picker-${newAnswerId()}`);

  async function open() {
    setOpened(true); setBusy(true);
    try { setTargets(await workerTargets(offering)); }
    catch (e) { setMessage(e instanceof Error ? e.message : "Could not load project workers."); }
    finally { setBusy(false); }
  }

  async function request() {
    const selected = targets[Number(target)];
    if (target === "" || !selected || busy) return;
    setBusy(true); setMessage("");
    try {
      setApproval(await requestWorkerApproval({
        project_id: selected.project_id, agent_id: selected.agent_id, offering_id: offering,
        harness: "codex-exec", model, timeout_seconds: 120,
        worker: { request_id: `picker-${answerId}`, task_id: taskId || `picker-${answerId}`, attempt_id: attempt.current, prompt },
      }));
    } catch (e) { setMessage(e instanceof Error ? e.message : "Could not request approval."); }
    finally { setBusy(false); }
  }

  async function openSession() {
    if (!approval || busy || decided) return;
    setBusy(true); setMessage("");
    try {
      await openWorkerApprovalSession(approval);
      setMessage("Review and approve or deny this request in the newly opened browser tab. This tab can check its attempt status.");
    } catch (e) { setMessage(e instanceof Error ? e.message : "Could not open the approval session."); }
    finally { setBusy(false); }
  }

  async function checkAttempt() {
    setBusy(true);
    try {
      const result = await asJSON<{ state: string }>(await fetch(`/api/codex-workers/${encodeURIComponent(attempt.current)}`));
      setMessage(`Attempt ${attempt.current}: ${result.state}`); setDecided(true);
    } catch (e) { setMessage(e instanceof Error ? e.message : "Attempt status unavailable."); }
    finally { setBusy(false); }
  }

  if (!opened) return <button type="button" className="send-wb" onClick={open}>Request read-only Codex run…</button>;
  return <div className="send-wb confirm">
    <p>Read-only Codex worker. Two-minute limit, one attempt. No process starts until you approve.</p>
    <label>Project worker{" "}
      <select value={target} disabled={busy || decided} onChange={(e) => {
        setTarget(e.target.value); setApproval(null); setMessage("");
      }}>
        <option value="">Choose a project and worker</option>
        {targets.map((t, i) => <option key={`${t.project_id}|${t.agent_id}`} value={i}>{t.project_name} / {t.name}</option>)}
      </select>
    </label>
    {!busy && targets.length === 0 && <p>No project worker is bound to this offering. Configure its project target first.</p>}
    {!approval && <button type="button" onClick={request} disabled={busy || target === "" || decided}>Request approval</button>}
    {approval && <>
      <WorkerApprovalDetails approval={approval} />
      {!decided && <button type="button" disabled={busy} onClick={openSession}>Open approval session</button>}
    </>}
    {message && <p role="status">{message}</p>}
    {approval && <button type="button" className="link" disabled={busy} onClick={checkAttempt}>Check attempt status</button>}
  </div>;
}
