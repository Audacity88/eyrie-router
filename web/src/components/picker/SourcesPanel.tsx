import { useEffect, useState } from "react";
import type { SourcesLoad } from "./sources";
import { currentSources, fetchTaskSources, sourceRows, sourcesKey, sourcesSummary } from "./sources";

/** picker: which agents' native Nessie sessions (and which cited evidence)
 *  belong to this task. References only; each opens in Nessie, which
 *  checks the viewer's own access. */
export function SourcesPanel({ taskId, audience }: { taskId: string; audience: string }) {
  // One stored load, tagged with its task and audience; currentSources
  // ignores it unless it matches what is asked for now.
  const [stored, setStored] = useState<SourcesLoad | null>(null);
  useEffect(() => {
    const key = sourcesKey(taskId, audience);
    let live = true;
    fetchTaskSources(taskId, audience)
      .then((v) => live && setStored({ key, data: v }))
      .catch((e: Error) => live && setStored({ key, error: e.message }));
    return () => {
      live = false;
    };
  }, [taskId, audience]);

  const cur = currentSources(stored, taskId, audience);
  if (cur.state === "loading") return null;
  if (cur.state === "error")
    return <aside className="sources error">Could not load this task's sources: {cur.error}</aside>;
  if (cur.state === "none")
    return <aside className="sources">No source index for task {taskId} yet.</aside>;
  const ts = cur.data;
  return (
    <aside className="sources" data-testid="task-sources">
      <h4>
        Where this task ran {ts.title ? <span className="t">· {ts.title}</span> : null}
      </h4>
      {ts.fixture && (
        <div className="fixture">Synthetic example: shows the wiring, not live trace coverage.</div>
      )}
      <div className="t">
        Task {ts.task_id}
        {ts.request_id ? ` · picker request ${ts.request_id}` : ""} · {sourcesSummary(ts)}
      </div>
      <ul>
        {sourceRows(ts).map((r) => (
          <li key={r.key} className={r.link ? "" : "off"}>
            <span className="kind">{r.kind}</span> {r.who && <b>{r.who}</b>} {r.where && <>in {r.where}</>} ·{" "}
            {r.link ? (
              <a href={r.link} target="_blank" rel="noreferrer">
                open in Nessie
              </a>
            ) : (
              <span>{r.state}</span>
            )}
          </li>
        ))}
      </ul>
      {ts.rejected && ts.rejected.length > 0 && (
        <div className="t">{ts.rejected.length} index entr{ts.rejected.length === 1 ? "y" : "ies"} rejected</div>
      )}
    </aside>
  );
}
