// picker: how a pick gets run, and where, as shown on a pick card.
// Pure functions so web/test can check them without a browser.

export type DispatchMode = "eyrie" | "handoff" | "manual";

export interface DispatchInfo {
  mode: DispatchMode;
  adapter?: string;
  note?: string;
}

interface OfferingLike {
  live_agents?: { state: string; display_name: string }[];
  harness: { name: string; kind: string };
  surface: string;
  access: { local?: Record<string, unknown> | null };
  dispatch?: DispatchInfo;
}

const ADAPTER_LABEL: Record<string, string> = {
  codex: "Codex app-server",
  "zeroclaw-acp": "ZeroClaw ACP",
};

export interface Badge {
  mode: DispatchMode | "existing";
  text: string;
  title: string;
}

/** The dispatch badge. Anything other than a known eyrie adapter reads as
 *  manual: the UI never claims Eyrie can run something the server did not
 *  vouch for. A dispatch badge describes capability. A Codex worker still
 *  needs a scoped approval before it starts. */
export function dispatchBadge(o: OfferingLike | undefined): Badge {
  if (o?.live_agents?.length) {
    return {
      mode: "existing",
      text: "existing agent",
      title: "Read-only status observation. This picker does not start or send work to this agent.",
    };
  }
  const d = o?.dispatch;
  if (d?.mode === "eyrie" && d.adapter && ADAPTER_LABEL[d.adapter]) {
    return {
      mode: "eyrie",
      text: "Eyrie can run this",
      title: d.adapter === "codex"
        ? "Through Eyrie's Codex adapters. A scoped read-only worker approval starts one Codex exec attempt."
        : `Through Eyrie's ${ADAPTER_LABEL[d.adapter]} adapter. Starting a run requires its own approval path.`,
    };
  }
  if (d?.mode === "handoff") {
    return {
      mode: "handoff",
      text: "hand off to the web app",
      title:
        d.note ||
        "Take the task to the web app yourself. Eyrie does not run it or see the result.",
    };
  }
  return {
    mode: "manual",
    text: "run it yourself",
    title: d?.note || "Eyrie has no adapter for this harness.",
  };
}

const SURFACE_LABEL: Record<string, string> = {
  web: "web app",
  desktop: "desktop app",
  cli: "command line",
  api: "API",
  local: "local",
};

/** Where it runs: the surface, and for local models which machine. */
export function environmentText(o: OfferingLike | undefined): string {
  if (!o) return "";
  const base = SURFACE_LABEL[o.surface] ?? o.surface;
  if (o.surface === "local" && o.access.local) {
    const host = o.access.local.host;
    if (typeof host === "string" && host && host !== "laptop" && host !== "this" && host !== "localhost")
      return `${base} · ${host}`;
    return `${base} · this laptop`;
  }
  return base;
}
