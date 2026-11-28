import { useEffect, useRef } from "react";
import type { CatalogView, Priority } from "./pickerApi";
import { PRIORITIES, SURFACE_LABELS } from "./pickerApi";

/** Popover anchored under a sentence blank; closes on outside click or Escape. */
export function Popover({
  anchor,
  onClose,
  width,
  children,
}: {
  anchor: HTMLElement | null;
  onClose: () => void;
  width?: number;
  children: React.ReactNode;
}) {
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    function down(e: MouseEvent) {
      const t = e.target as Node;
      if (ref.current?.contains(t) || anchor?.contains(t)) return;
      onClose();
    }
    function key(e: KeyboardEvent) {
      if (e.key === "Escape") onClose();
    }
    document.addEventListener("mousedown", down);
    document.addEventListener("keydown", key);
    return () => {
      document.removeEventListener("mousedown", down);
      document.removeEventListener("keydown", key);
    };
  }, [anchor, onClose]);
  if (!anchor) return null;
  const parent = anchor.offsetParent as HTMLElement | null;
  const pw = parent?.clientWidth ?? 860;
  const w = width ?? 380;
  const left = Math.max(0, Math.min(anchor.offsetLeft, pw - w));
  const top = anchor.offsetTop + anchor.offsetHeight + 8;
  return (
    <div ref={ref} className="pop" style={{ left, top, width: w }}>
      {children}
    </div>
  );
}

export interface UsingState {
  surfaces: Set<string>;
  /** Only show offerings on the plans below (only_plans). */
  payOnly: boolean;
  /** Plans the user has (have_plans); remembered in localStorage. */
  plans: Set<string>;
  models: Set<string>;
}

export function usingSummary(
  st: UsingState,
  catalog: CatalogView | null,
): string {
  const all = catalog?.surfaces ?? ["web", "desktop", "cli", "local"];
  const n = st.surfaces.size;
  // "anything" = every surface a person uses directly (API is opt-in).
  const everyday = all.filter((s) => s !== "api");
  const isEveryday = everyday.every((s) => st.surfaces.has(s));
  let txt =
    n === 0 || isEveryday
      ? st.surfaces.has("api")
        ? "anything, API included"
        : "anything"
      : all
          .filter((s) => st.surfaces.has(s))
          .map((s) => (SURFACE_LABELS[s] ?? s).toLowerCase())
          .join(" or ");
  if (st.payOnly) txt += ", only what I have";
  const total = catalog?.models.length ?? 0;
  if (total && st.models.size < total)
    txt += ` (${st.models.size} model${st.models.size === 1 ? "" : "s"})`;
  return txt;
}

export function UsingPopover({
  catalog,
  st,
  onChange,
}: {
  catalog: CatalogView | null;
  st: UsingState;
  onChange: (next: UsingState) => void;
}) {
  const surfaces = catalog?.surfaces ?? ["web", "desktop", "cli", "local"];
  const toggle = (set: Set<string>, v: string) => {
    const n = new Set(set);
    if (n.has(v)) n.delete(v);
    else n.add(v);
    return n;
  };
  return (
    <>
      <h4>Where will you use it?</h4>
      <div className="opts">
        {surfaces.map((s) => (
          <button
            key={s}
            type="button"
            className={`toggle ${st.surfaces.has(s) ? "on" : ""}`}
            onClick={() =>
              onChange({ ...st, surfaces: toggle(st.surfaces, s) })
            }
          >
            {SURFACE_LABELS[s] ?? s}
          </button>
        ))}
      </div>
      <hr />
      <details
        style={{ marginTop: 0 }}
        open={st.plans.size === 0 ? undefined : false}
      >
        <summary className="link">
          Plans I have{st.plans.size > 0 ? ` (${st.plans.size})` : ""}…
        </summary>
        <div
          className="sub"
          style={{
            maxHeight: 180,
            overflowY: "auto",
            paddingLeft: 4,
            marginTop: 6,
          }}
        >
          {(catalog?.plans ?? []).map((p) => (
            <label key={p}>
              <input
                type="checkbox"
                checked={st.plans.has(p)}
                onChange={() => onChange({ ...st, plans: toggle(st.plans, p) })}
              />
              {p}
            </label>
          ))}
        </div>
        <div style={{ fontSize: 12, color: "var(--muted)", marginTop: 4 }}>
          Remembered on this browser. Marks what you can use right now.
        </div>
      </details>
      <label style={{ marginTop: 8 }}>
        <input
          type="checkbox"
          checked={st.payOnly}
          onChange={(e) => onChange({ ...st, payOnly: e.target.checked })}
        />
        Only show what I already have (plus free and local)
      </label>
      <hr />
      <details style={{ marginTop: 0 }}>
        <summary className="link">Choose specific models…</summary>
        <div style={{ marginTop: 8 }}>
          {(catalog?.models ?? []).map((m) => (
            <label key={m.id}>
              <input
                type="checkbox"
                checked={st.models.has(m.id)}
                onChange={() =>
                  onChange({ ...st, models: toggle(st.models, m.id) })
                }
              />
              {m.name}{" "}
              <span style={{ color: "var(--muted)" }}>· {m.maker}</span>
            </label>
          ))}
        </div>
      </details>
    </>
  );
}

export function PriorityPopover({
  value,
  onPick,
}: {
  value: Priority;
  onPick: (p: Priority) => void;
}) {
  return (
    <>
      <h4>What matters most?</h4>
      {PRIORITIES.map((p) => (
        <button
          key={p.id}
          type="button"
          className={`prio-opt ${value === p.id ? "on" : ""}`}
          onClick={() => onPick(p.id)}
        >
          {p.id}
          <small>{p.hint}</small>
        </button>
      ))}
    </>
  );
}
