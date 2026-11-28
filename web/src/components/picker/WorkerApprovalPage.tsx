import { useEffect, useState } from "react";
import { asJSON } from "./pickerApi";
import { canApproveWorker, decideWorkerApproval, pendingWorkerApproval } from "./worker";
import type { WorkerApproval } from "./worker";

export function WorkerApprovalDetails({ approval }: { approval: WorkerApproval }) {
  return <>
    <p>Offering {approval.scope.selection.offering_id} · model {approval.scope.selection.model} · {approval.scope.preflight.harness} · provider {approval.scope.preflight.provider}</p>
    <p>Project {approval.scope.selection.project_id} · worker {approval.scope.selection.agent_id} · task {approval.scope.selection.worker.task_id}</p>
    <p>Workspace {approval.scope.preflight.workspace} · expires {new Date(approval.expires_at).toLocaleTimeString()}</p>
    <pre>{approval.scope.selection.worker.prompt}</pre>
  </>;
}

// This page runs in the browser and origin that received the decision credential.
export function WorkerApprovalPage({ approvalID }: { approvalID: string }) {
  const [approval, setApproval] = useState<WorkerApproval | null>(null);
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState("");
  const [decided, setDecided] = useState(false);

  useEffect(() => {
    let active = true;
    void pendingWorkerApproval(approvalID).then(
      (pending) => { if (active) setApproval(pending); },
      () => { if (active) setMessage("This approval session is unavailable or expired. Return to the picker and use Open approval session to try again."); },
    );
    return () => { active = false; };
  }, [approvalID]);

  async function decide(decision: "approve" | "deny") {
    if (!approval || busy || decided) return;
    setBusy(true); setMessage("");
    try {
      const result = await decideWorkerApproval(approval, decision, typed);
      setDecided(true);
      setMessage(result.attempt_id ? `Attempt ${result.attempt_id} admitted.` : "Request denied.");
    } catch (e) {
      setMessage(`${e instanceof Error ? e.message : "Decision response unavailable."} Check the attempt before requesting another approval.`);
    } finally { setBusy(false); }
  }

  async function checkAttempt() {
    if (!approval || busy) return;
    setBusy(true);
    const attempt = approval.scope.selection.worker.attempt_id;
    try {
      const result = await asJSON<{ state: string }>(await fetch(`/api/codex-workers/${encodeURIComponent(attempt)}`));
      setMessage(`Attempt ${attempt}: ${result.state}`); setDecided(true);
    } catch (e) { setMessage(e instanceof Error ? e.message : "Attempt status unavailable."); }
    finally { setBusy(false); }
  }

  return <main className="send-wb confirm">
    <h1>Approve read-only Codex worker</h1>
    <p>Two-minute limit, one attempt. Review the frozen request. No process starts until you approve.</p>
    {approval && <>
      <WorkerApprovalDetails approval={approval} />
      {!decided && <>
        <label>Type <code>{`approve ${approval.approval_id}`}</code>{" "}
          <input value={typed} disabled={busy} onChange={(e) => setTyped(e.target.value)} autoComplete="off" />
        </label>
        <button type="button" disabled={busy || !canApproveWorker(approval, typed)} onClick={() => decide("approve")}>Approve one attempt</button>{" "}
        <button type="button" disabled={busy} onClick={() => decide("deny")}>Deny</button>
      </>}
      <button type="button" className="link" disabled={busy} onClick={checkAttempt}>Check attempt status</button>
    </>}
    {message && <p role="status">{message}</p>}
  </main>;
}
