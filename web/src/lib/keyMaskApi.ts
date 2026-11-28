import type { SetKeyResponse } from "./types";

// Validation can use two 15-second provider probes. Allow both attempts plus
// backend/transport overhead before aborting the browser request.
const KEY_SAVE_TIMEOUT = 40_000;

/** Save with validation and return the server's masked key response. */
export async function setKey(provider: string, key: string): Promise<SetKeyResponse> {
  try {
    const res = await fetch(`/api/keys/${encodeURIComponent(provider)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ key, skip_validation: false }),
      signal: AbortSignal.timeout(KEY_SAVE_TIMEOUT),
    });
    if (!res.ok) {
      const body = await res.json().catch(() => ({ error: res.statusText }));
      throw new Error(body.error || `Failed to set key: ${res.statusText}`);
    }
    return await res.json();
  } catch (err) {
    if (err instanceof DOMException && err.name === "TimeoutError") {
      const name = ({ openrouter: "OpenRouter", anthropic: "Anthropic", openai: "OpenAI", deepseek: "DeepSeek" } as Record<string, string>)[provider] ?? "provider";
      throw new Error(`could not reach ${name} to check the key (timeout/network): try again`);
    }
    throw err;
  }
}
