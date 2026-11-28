import { useRef, useState } from "react";
import type { ManualPreview } from "./handoff";

export function ManualHandoff({ preview }: { preview: ManualPreview }) {
  const [reviewing, setReviewing] = useState(false);
  const [message, setMessage] = useState("");
  const [copying, setCopying] = useState(false);
  const copyPending = useRef(false);

  async function copy() {
    if (!reviewing || copyPending.current) return;
    copyPending.current = true;
    setCopying(true);
    setMessage("");
    try {
      await navigator.clipboard.writeText(preview.task);
      setMessage("Task copied. Paste it in the destination yourself. Eyrie has not run it.");
    } catch {
      setMessage("Could not copy. Select and copy the displayed task yourself.");
    } finally {
      copyPending.current = false;
      setCopying(false);
    }
  }

  function open() {
    if (!reviewing || !preview.url) return;
    // A separate user click opens only the displayed fixed destination.
    // No automatic copy, paste, model selection or execution follows.
    window.open(preview.url, "_blank", "noopener,noreferrer");
    setMessage("Opening requested. If the app did not open, check your browser. Select the model and paste the task yourself. Eyrie has not run it.");
  }

  if (!reviewing) {
    return (
      <button type="button" className="manual-handoff" onClick={() => {
        setMessage("");
        setReviewing(true);
      }}>
        Review manual handoff…
      </button>
    );
  }

  return (
    <section className="manual-handoff" aria-label="Review manual handoff">
      <div>Destination: {preview.destination}</div>
      <div>Web address: {preview.url ?? "No configured web address"}</div>
      <div>Chosen model: {preview.model}</div>
      <div>Task to copy:</div>
      <pre>{preview.task}</pre>
      <ul>{preview.limitations.map((line, i) => <li key={i}>{line}</li>)}</ul>
      <button type="button" onClick={() => void copy()} disabled={copying}>
        {copying ? "Copying…" : "Confirm and copy task"}
      </button>{" "}
      <button type="button" onClick={open} disabled={!preview.url}>
        Confirm and open destination
      </button>{" "}
      <button type="button" className="link" onClick={() => setReviewing(false)} disabled={copying}>
        Cancel
      </button>
      <div role="status">{message}</div>
    </section>
  );
}
