export default function StatusMetric({ label, value, sub, tone }: {
  label: string;
  value: string;
  sub?: string;
  tone?: "green" | "yellow" | "red";
}) {
  const valueClass = tone === "green" ? "text-green" : tone === "yellow" ? "text-yellow" : tone === "red" ? "text-red" : "text-text";
  return (
    <div className="rounded border border-border bg-surface p-4">
      <div className="text-[10px] font-medium uppercase tracking-wider text-text-muted">{label}</div>
      <div className={`mt-1.5 text-xl font-bold ${valueClass}`}>{value}</div>
      {sub && <div className="mt-1 text-[10px] text-text-muted">{sub}</div>}
    </div>
  );
}
