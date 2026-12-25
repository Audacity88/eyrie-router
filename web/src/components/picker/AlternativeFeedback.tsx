import { useEffect, useState } from "react";
import type { Offering, Pick, Priority } from "./pickerApi";
import { alternativePicks, fetchFeedback, previewFeedback, saveFeedback } from "./feedback";
import type { FeedbackPreview, FeedbackRecord } from "./feedback";

export function AlternativeFeedback({ answerId, priority, picks, offerings, audience }: {
  answerId: string; priority: Priority; picks: Pick[]; offerings: Map<string, Offering>; audience: "team" | "dan";
}) {
  const options = alternativePicks(picks);
  const [chosen, setChosen] = useState(options[0]?.offering ?? "");
  const [author, setAuthor] = useState("");
  const [reason, setReason] = useState("");
  const [visibility, setVisibility] = useState<"private" | "team">("private");
  const [preview, setPreview] = useState<FeedbackPreview | null>(null);
  // The feedback view changes independently of the recommendation audience,
  // so opening private feedback retains the displayed answer's identity.
  const [feedbackAudience, setFeedbackAudience] = useState(audience);
  const [listing, setListing] = useState<{ audience: "team" | "dan"; records: FeedbackRecord[] } | null>(null);
  const records = listing?.audience === feedbackAudience ? listing.records : [];
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [saved, setSaved] = useState(false);
  useEffect(() => {
    let active = true;
    fetchFeedback(answerId, feedbackAudience).then((items) => { if (active) setListing({ audience: feedbackAudience, records: items }); })
      .catch(() => { if (active) setError("Could not load feedback for this answer."); });
    return () => { active = false; };
  }, [answerId, feedbackAudience]);
  const name = (id: string) => {
    const o = offerings.get(id);
    return o ? `${o.model.name} in ${o.harness.name}` : id;
  };
  const edit = () => { setPreview(null); setSaved(false); setError(""); };
  async function showPreview() {
    setBusy(true); setError("");
    try {
      setPreview(await previewFeedback({ answer_id: answerId, priority, chosen_offering: chosen,
        rationale: reason, author, visibility }));
    } catch (e) { setError(e instanceof Error ? e.message : "Could not preview feedback."); }
    finally { setBusy(false); }
  }
  async function save() {
    if (!preview || busy) return;
    setBusy(true); setError("");
    try {
      const record = await saveFeedback(preview);
      if (feedbackAudience === "dan" || record.visibility === "team") {
        setListing((current) => ({ audience: feedbackAudience,
          records: [...(current?.audience === feedbackAudience ? current.records : []).filter((item) => item.id !== record.id), record] }));
      }
      setSaved(true); setPreview(null);
    } catch (e) { setError(e instanceof Error ? e.message : "Could not save feedback."); }
    finally { setBusy(false); }
  }
  return (
    <div className="card alternative-feedback">
      <h3>Alternative top pick</h3>
      <p>Save a user preference beside this answer. It does not change the rankings or send work.</p>
      <p>Feedback view: {feedbackAudience === "dan" ? "Dan's private view" : "Team view"}</p>
      {audience === "team" && (
        <button type="button" disabled={busy} onClick={() => {
          edit();
          setFeedbackAudience(feedbackAudience === "team" ? "dan" : "team");
        }}>
          {feedbackAudience === "team" ? "View private feedback for this answer" : "Return to team feedback"}
        </button>
      )}
      {records.filter((r) => r.priority === priority).map((r) => (
        <div className="basis" key={r.id}>
          <strong>User preference: {name(r.chosen_offering)}</strong>
          <p>{r.rationale}</p>
          <small>{r.author} (self-reported) · {r.visibility === "team" ? "Team view" : "Dan's private view"} · Original: {name(r.original_offering)}</small>
        </div>
      ))}
      <p>User preferences are separate from Dan's verdict and an unknown verdict.</p>
      {options.length > 0 ? (
        <>
          <fieldset disabled={busy}>
            <label>Alternative offering
              <select value={chosen} onChange={(e) => { edit(); setChosen(e.target.value); }}>
                {options.map((p) => <option key={p.offering} value={p.offering}>{name(p.offering)} ({p.status.replace(/_/g, " ")})</option>)}
              </select>
            </label>
            <label>Your name (self-reported)
              <input value={author} maxLength={100} onChange={(e) => { edit(); setAuthor(e.target.value); }} />
            </label>
            <label>Reason
              <textarea value={reason} maxLength={4000} onChange={(e) => { edit(); setReason(e.target.value); }} />
            </label>
            <label>Visibility
              <select value={visibility} onChange={(e) => { edit(); setVisibility(e.target.value as "private" | "team"); }}>
                <option value="private">Dan's private view</option>
                {audience === "team" && <option value="team">Team view</option>}
              </select>
            </label>
            {audience === "dan" && <p>This answer uses private context. Its feedback stays in Dan's private view.</p>}
            <button type="button" disabled={!author.trim() || !reason.trim()} onClick={() => void showPreview()}>Preview feedback</button>
          </fieldset>
          {preview && (
            <div className="basis" aria-live="polite">
              <strong>Audience: {preview.audience}</strong>
              <p>{name(preview.record.original_offering)} → {name(preview.record.chosen_offering)}</p>
              <p>{preview.record.rationale}</p>
              <p>Author: {preview.record.author} (self-reported)</p>
              <button type="button" disabled={busy} onClick={() => void save()}>Save feedback</button>
            </div>
          )}
        </>
      ) : <p>No different eligible offering in this ranking.</p>}
      {saved && <p role="status">Feedback saved{visibility === "private" && feedbackAudience === "team" ? "; open private feedback for this answer to read it" : ""}.</p>}
      {error && <p role="alert">{error}</p>}
    </div>
  );
}
