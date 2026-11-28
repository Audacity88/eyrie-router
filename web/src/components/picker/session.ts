const decisionStorageKey = "eyrie-picker-decision";
const decisionHeader = "X-Eyrie-Picker-Decision";

// Browser storage is scoped to scheme, host AND port. Cookies are not port
// scoped and must never carry approval authority on the loopback dashboard.
export function pickerDecisionHeaders(storage?: Storage): Record<string, string> {
  try {
    storage ??= window.localStorage;
    const session = JSON.parse(storage.getItem(decisionStorageKey) ?? "null");
    if (session && typeof session.credential === "string" && /^[A-Za-z0-9_-]{43}$/.test(session.credential) &&
      Date.parse(session.expires_at) > Date.now()) {
      return { [decisionHeader]: session.credential };
    }
  } catch { /* Unavailable or invalid browser storage grants no authority. */ }
  try { storage?.removeItem(decisionStorageKey); } catch { /* Storage may be disabled. */ }
  return {};
}

// Only the local dashboard browser launcher supplies this one-use capability.
// Remove it before rendering, navigation, or any other request. Never persist
// it in storage or include it in an HTTP URL, error, or log.
export async function openPickerSession(browser: Pick<Window, "location" | "history" | "localStorage"> = window): Promise<void> {
  const params = new URLSearchParams(browser.location.hash.slice(1));
  const bootstrap = params.get("picker_session");
  if (bootstrap === null) return;
  params.delete("picker_session");
  const remaining = params.toString();
  browser.history.replaceState(browser.history.state, "", browser.location.pathname + browser.location.search + (remaining ? `#${remaining}` : ""));
  try {
    browser.localStorage.removeItem(decisionStorageKey);
    const response = await fetch("/api/picker/workers/session", {
      method: "POST", credentials: "omit", redirect: "error", cache: "no-store",
      headers: { "Content-Type": "application/json" }, body: JSON.stringify({ bootstrap }),
    });
    if (response.status === 200) {
      const session = await response.json();
      if (typeof session.credential === "string" && /^[A-Za-z0-9_-]{43}$/.test(session.credential) &&
        Date.parse(session.expires_at) > Date.now()) {
        browser.localStorage.setItem(decisionStorageKey, JSON.stringify({ credential: session.credential, expires_at: session.expires_at }));
        return;
      }
    }
  } catch { /* Report only the recovery action, never the capability. */ }
  throw new Error("Picker authorization could not be opened. Use Open approval session to try again.");
}
