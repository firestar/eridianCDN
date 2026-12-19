// Small presentational parts shared by the Delivery and Zones views.

import type { ReactNode } from "react";
import type { Tone } from "../ui";

export interface Fact {
  label: string;
  value: ReactNode;
  tone?: Tone;
  mono?: boolean;
}

/** Label left, bold value right, a rule between rows (design "row rule" lists). */
export function Facts({ rows }: { rows: readonly (Fact | false | null | undefined)[] }) {
  const shown = rows.filter((r): r is Fact => !!r);
  return (
    <dl className="dl-facts">
      {shown.map((r) => (
        <div key={r.label}>
          <dt>{r.label}</dt>
          <dd className={[r.tone ? `tone-${r.tone}` : "", r.mono ? "mono" : ""].filter(Boolean).join(" ") || undefined}>{r.value}</dd>
        </div>
      ))}
    </dl>
  );
}

/** Requests per second for tables and tiles. */
export function formatRps(rps: number): string {
  return rps >= 100 ? Math.round(rps).toLocaleString() : rps.toFixed(rps < 10 ? 2 : 1);
}

/** Bytes per second as "12.4 MiB/s". */
export function formatRate(b?: number): string {
  if (!b) return "0 B/s";
  const u = ["B/s", "KiB/s", "MiB/s", "GiB/s"];
  let i = 0;
  let v = b;
  while (v >= 1024 && i < u.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(v < 10 && i ? 1 : 0)} ${u[i]}`;
}
