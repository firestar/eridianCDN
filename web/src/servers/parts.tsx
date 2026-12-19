// Small pieces shared by the Servers, Add server and Provisioning pages
// that the design system (web/src/ui) does not carry: label/value pair
// rows and the tone of a usage ratio. Styled in servers.css.

import type { ReactNode } from "react";

/** Tone of a usage ratio for a Meter: warn from 80 %, bad from 92 %, else the default bar. */
export function usageTone(ratio: number): "warn" | "bad" | undefined {
  return ratio >= 0.92 ? "bad" : ratio >= 0.8 ? "warn" : undefined;
}

/** Label left, bold value right (design "pair" rows). */
export function Pairs({ rows, label }: { rows: readonly (readonly [string, ReactNode] | null | false)[]; label?: string }) {
  return (
    <dl className="sv-pairs" aria-label={label}>
      {rows.map((r) =>
        r ? (
          <div key={r[0]} className="sv-pair">
            <dt>{r[0]}</dt>
            <dd>{r[1]}</dd>
          </div>
        ) : null,
      )}
    </dl>
  );
}
