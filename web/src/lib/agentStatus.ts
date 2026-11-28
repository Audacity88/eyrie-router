import type { AgentStatusView } from "./types";

export interface StatusSnapshot {
  agents: AgentStatusView[] | null;
  observedAt: number | null;
  stale: boolean;
  loading: boolean;
  error: string | null;
}

export const initialStatusSnapshot: StatusSnapshot = {
  agents: null, observedAt: null, stale: true, loading: false, error: null,
};
export const statusPollInterval = 15_000;
const snapshotStaleAfter = 45_000;

// Own one request generation so responses from before a disconnect, refresh,
// or unmount cannot replace the canonical snapshot fetched after it.
export function createStatusSource(
  fetchSnapshot: (signal: AbortSignal) => Promise<AgentStatusView[]>,
  onChange: (snapshot: StatusSnapshot) => void,
  initial: StatusSnapshot = initialStatusSnapshot,
  now: () => number = Date.now,
) {
  let snapshot = initial;
  let request: AbortController | null = null;
  let disposed = false;
  const publish = (updates: Partial<StatusSnapshot>) => {
    snapshot = { ...snapshot, ...updates };
    if (!disposed) onChange(snapshot);
  };
  const invalidate = () => {
    if (disposed) return;
    request?.abort();
    request = null;
    publish({ stale: true, loading: false });
  };
  return {
    async refresh(reconnect = false) {
      if (disposed) return;
      if (request && !reconnect) {
        if (snapshot.observedAt === null || now() - snapshot.observedAt > snapshotStaleAfter) publish({ stale: true });
        return;
      }
      request?.abort();
      const current = new AbortController();
      request = current;
      publish({
        loading: true,
        stale: snapshot.stale || reconnect || snapshot.observedAt === null ||
          now() - snapshot.observedAt > snapshotStaleAfter,
      });
      try {
        const agents = await fetchSnapshot(current.signal);
        if (disposed || request !== current) return;
        publish({ agents, observedAt: now(), stale: false, loading: false, error: null });
      } catch {
        if (disposed || request !== current) return;
        publish({ stale: true, loading: false, error: "Status unavailable. Retrying the latest snapshot." });
      } finally {
        if (request === current) request = null;
      }
    },
    invalidate,
    dispose() {
      disposed = true;
      request?.abort();
      request = null;
    },
  };
}

export function watchStatusSource(
  source: ReturnType<typeof createStatusSource>,
  browser: Window = window,
  page: Document = document,
): () => void {
  // Browser network hints do not determine whether the localhost API is
  // reachable. Request results own availability; hidden pages still pause.
  const visible = () => page.visibilityState !== "hidden";
  const reconnect = () => {
    source.invalidate();
    if (visible()) void source.refresh(true);
  };
  reconnect();
  const interval = browser.setInterval(() => {
    if (visible()) void source.refresh();
  }, statusPollInterval);
  browser.addEventListener("online", reconnect);
  browser.addEventListener("offline", reconnect);
  browser.addEventListener("focus", reconnect);
  page.addEventListener("visibilitychange", reconnect);
  return () => {
    source.dispose();
    browser.clearInterval(interval);
    browser.removeEventListener("online", reconnect);
    browser.removeEventListener("offline", reconnect);
    browser.removeEventListener("focus", reconnect);
    page.removeEventListener("visibilitychange", reconnect);
  };
}

export function statusLabel(state: string): string {
  switch (state) {
    case "idle": return "Idle";
    case "running": return "Running";
    case "offline": return "Offline";
    case "awaiting_approval": return "Waiting for approval";
    case "failed": return "Failed";
    default: return "Unknown";
  }
}

export function receiptLabel(state: string): string {
  switch (state) {
    case "queued": return "Queued";
    case "leased": return "Queued (leased)";
    case "dispatching": return "Waiting for delivery";
    case "delivered": return "Delivered";
    case "handled": return "Handled";
    case "dead": return "Failed delivery";
    default: return "Unknown delivery";
  }
}
