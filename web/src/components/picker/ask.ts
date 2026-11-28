/** A random id for one answer, minted when it arrives and kept with it
 *  (also in the answer cache). Not derived from the answer's timestamp:
 *  two answers within one second must not share an id (Codex #524 P2). */
export function newAnswerId(): string {
  const b = new Uint8Array(12);
  crypto.getRandomValues(b);
  return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
}

/** Pin the text an answer was made for, so the ask sends that text and not
 *  whatever is in the box now (Codex #511 P2). */
export interface AnswerText {
  task: string;
  fullPrompt: string | null;
}

export function answerText(req: { task: string; full_prompt: string | null } | null): AnswerText | null {
  if (!req) return null;
  const task = req.task.trim();
  const fp = req.full_prompt && req.full_prompt.trim() ? req.full_prompt : null;
  if (!task && !fp) return null;
  return { task, fullPrompt: fp };
}
