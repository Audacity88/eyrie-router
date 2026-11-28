import { useEffect, useRef, useState } from "react";

// Glyphs for the "Matrix" resolve: half-width katakana, digits, capitals.
const GLYPHS =
  "ｱｲｳｴｵｶｷｸｹｺｻｼｽｾｿﾀﾁﾂﾃﾄﾅﾆﾇﾈﾉﾊﾋﾌﾍﾎﾏﾐﾑﾒﾓﾔﾕﾖﾗﾘﾙﾚﾛﾜﾝ0123456789ABCDEFGHJKLMNPQRSTUVWXYZ";

const reduceMotion = () =>
  typeof window !== "undefined" &&
  !!window.matchMedia?.("(prefers-reduced-motion: reduce)").matches;

/**
 * Text that, when it changes, resolves into the new text character by
 * character through random glyphs (left to right, with jitter). The first
 * render shows the text as is. `delay` staggers sections of a card.
 */
export function Scramble({
  text,
  delay = 0,
  className,
}: {
  text: string;
  delay?: number;
  className?: string;
}) {
  const [shown, setShown] = useState(text);
  const [active, setActive] = useState(false);
  const prev = useRef(text);
  const delayRef = useRef(delay);
  delayRef.current = delay;

  useEffect(() => {
    if (text === prev.current) return;
    const from = prev.current;
    prev.current = text;
    if (reduceMotion()) {
      setShown(text);
      return;
    }
    const n = text.length;
    const d = delayRef.current;
    const dur = Math.min(1100, 320 + n * 5);
    const at = Array.from(
      { length: n },
      (_, i) =>
        d + (i / Math.max(1, n)) * dur * 0.7 + Math.random() * dur * 0.3,
    );
    const t0 = performance.now();
    let last = -1e9;
    let raf = 0;
    let lit = false;
    const step = (now: number) => {
      if (now - last >= 50) {
        last = now;
        const t = now - t0;
        if (!lit && t >= d) {
          lit = true; // tint only while glyphs are cycling, not during the delay
          setActive(true);
        }
        let out = "";
        let done = true;
        for (let i = 0; i < n; i++) {
          const c = text[i];
          if (t >= at[i] || c === " " || c === "\n") {
            out += c;
            continue;
          }
          done = false;
          out +=
            t < d
              ? (from[i] ?? "")
              : GLYPHS[(Math.random() * GLYPHS.length) | 0];
        }
        setShown(out);
        if (done) {
          setActive(false);
          return;
        }
      }
      raf = requestAnimationFrame(step);
    };
    raf = requestAnimationFrame(step);
    return () => {
      cancelAnimationFrame(raf);
      setShown(text);
      setActive(false);
    };
  }, [text]);

  return (
    <span
      className={`scr${active ? " on" : ""}${className ? " " + className : ""}`}
    >
      {shown}
    </span>
  );
}
