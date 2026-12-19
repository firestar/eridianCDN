// Small single-series time charts for telemetry (card 36). Missing
// buckets are gaps, never zero; the latest bucket is partial and drawn
// dashed. Hover or arrow keys show a value; every chart has a table.
// Line, fill and tooltip styling is shared with ui/PerformanceChart.

import { useId, useMemo, useRef, useState, type KeyboardEvent, type PointerEvent } from "react";
import type { Sample } from "../ui/chartMath";
import { StatusBadge } from "../ui/components";

export type { Sample };

const W = 320;
const H = 120;
const PAD = { l: 4, r: 4, t: 10, b: 18 };

function niceMax(v: number): number {
  if (v <= 0) return 1;
  const p = 10 ** Math.floor(Math.log10(v));
  for (const m of [1, 2, 2.5, 5, 10]) if (v <= m * p) return m * p;
  return 10 * p;
}

function timeLabel(iso: string, long: boolean): string {
  const d = new Date(iso);
  return long
    ? d.toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" })
    : d.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });
}

export function TimeChart({
  title,
  samples,
  format,
  summary,
  bucketSeconds,
}: {
  title: string;
  samples: Sample[];
  format: (v: number) => string;
  /** Headline value shown next to the title (e.g. the latest rate). */
  summary?: string;
  bucketSeconds: number;
}) {
  const id = useId();
  const fillId = `${id.replace(/[^a-zA-Z0-9]/g, "")}-fill`;
  const [hover, setHover] = useState<number | null>(null);
  const svg = useRef<SVGSVGElement>(null);
  const n = samples.length;
  const max = useMemo(() => niceMax(Math.max(0, ...samples.map((s) => s.value ?? 0))), [samples]);
  const x = (i: number) => PAD.l + (n <= 1 ? 0 : (i * (W - PAD.l - PAD.r)) / (n - 1));
  const y = (v: number) => PAD.t + (H - PAD.t - PAD.b) * (1 - v / max);
  const missing = samples.filter((s) => s.value === null).length;
  const long = bucketSeconds * n > 6 * 3600;

  // Runs of present samples become separate paths (gaps stay empty). The
  // last bucket is still filling: its segment is drawn dashed.
  const { lines, areas, dots } = useMemo(() => {
    const lines: { d: string; partial: boolean }[] = [];
    const areas: string[] = [];
    const dots: number[] = []; // isolated samples: no neighbor to draw a line to
    let run: number[] = [];
    const flush = () => {
      if (!run.length) return;
      if (run.length === 1) {
        dots.push(run[0]!);
        run = [];
        return;
      }
      const full = run[run.length - 1] === n - 1 ? run.slice(0, -1) : run;
      const path = (idx: number[]) => idx.map((i, k) => `${k ? "L" : "M"}${x(i).toFixed(1)} ${y(samples[i]!.value!).toFixed(1)}`).join(" ");
      if (full.length > 1) {
        lines.push({ d: path(full), partial: false });
        areas.push(`${path(full)} L${x(full[full.length - 1]!).toFixed(1)} ${y(0)} L${x(full[0]!).toFixed(1)} ${y(0)} Z`);
      }
      if (full !== run) lines.push({ d: path(run.slice(-2)), partial: true });
      run = [];
    };
    samples.forEach((s, i) => {
      if (s.value === null) flush();
      else run.push(i);
    });
    flush();
    return { lines, areas, dots };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [samples, max, n]);

  const pick = (e: PointerEvent<SVGSVGElement>) => {
    const r = svg.current?.getBoundingClientRect();
    if (!r || n === 0) return;
    const fx = ((e.clientX - r.left) / r.width) * W;
    setHover(Math.max(0, Math.min(n - 1, Math.round(((fx - PAD.l) / (W - PAD.l - PAD.r)) * (n - 1)))));
  };
  const onKey = (e: KeyboardEvent<SVGSVGElement>) => {
    if (n === 0) return;
    if (e.key === "ArrowLeft" || e.key === "ArrowRight") {
      e.preventDefault();
      setHover((h) => Math.max(0, Math.min(n - 1, (h ?? n - 1) + (e.key === "ArrowLeft" ? -1 : 1))));
    } else if (e.key === "Home") setHover(0);
    else if (e.key === "End") setHover(n - 1);
    else if (e.key === "Escape") setHover(null);
  };
  const h = hover !== null ? samples[hover] : undefined;
  const hoverText = h ? `${timeLabel(h.at, long)} · ${h.value === null ? "no report" : format(h.value)}${hover === n - 1 ? " (bucket in progress)" : ""}` : "";
  const present = samples.filter((s) => s.value !== null);
  const label = `${title}: ${present.length ? `peak ${format(Math.max(...present.map((s) => s.value!)))}` : "no data"}${
    missing ? `, ${missing} of ${n} buckets without reports` : ""
  }. Use arrow keys to read values.`;

  return (
    <figure className="chart" aria-labelledby={`${id}-t`}>
      <figcaption className="chart-head">
        <span id={`${id}-t`} className="chart-title">
          {title}
        </span>
        {summary ? <span className="chart-value">{summary}</span> : null}
      </figcaption>
      <div className="chart-plot">
        <svg
          ref={svg}
          viewBox={`0 0 ${W} ${H}`}
          preserveAspectRatio="none"
          role="img"
          aria-label={label}
          tabIndex={0}
          onPointerMove={pick}
          onPointerLeave={() => setHover(null)}
          onKeyDown={onKey}
          onBlur={() => setHover(null)}
        >
          <defs>
            <linearGradient id={fillId} x2="0" y2="1">
              <stop stopColor="var(--chart-fill)" stopOpacity=".42" />
              <stop offset="1" stopColor="var(--chart-fill)" stopOpacity=".03" />
            </linearGradient>
          </defs>
          <line className="chart-grid" x1={PAD.l} x2={W - PAD.r} y1={y(max)} y2={y(max)} />
          <line className="chart-grid" x1={PAD.l} x2={W - PAD.r} y1={y(max / 2)} y2={y(max / 2)} />
          <line className="chart-axis" x1={PAD.l} x2={W - PAD.r} y1={y(0)} y2={y(0)} />
          {samples.map((s, i) =>
            s.value === null ? <rect key={i} className="chart-missing" x={x(i) - 1.5} y={PAD.t} width={3} height={H - PAD.t - PAD.b} /> : null,
          )}
          {areas.map((d, i) => (
            <path key={`a${i}`} className="chart-area" d={d} style={{ fill: `url(#${fillId})` }} />
          ))}
          {lines.map((l, i) => (
            <path key={`l${i}`} className={l.partial ? "chart-line partial" : "chart-line"} d={l.d} vectorEffect="non-scaling-stroke" />
          ))}
          {dots.map((i) => (
            <circle key={`d${i}`} className={i === n - 1 ? "chart-dot partial" : "chart-dot"} cx={x(i)} cy={y(samples[i]!.value!)} r={3} />
          ))}
          {samples.map((s, i) =>
            s.gap && s.value !== null ? <circle key={`g${i}`} className="chart-gap" cx={x(i)} cy={y(s.value)} r={3} /> : null,
          )}
          {h ? <line className="chart-cross" x1={x(hover!)} x2={x(hover!)} y1={PAD.t} y2={y(0)} vectorEffect="non-scaling-stroke" /> : null}
          {h && h.value !== null ? <circle className="chart-dot" cx={x(hover!)} cy={y(h.value)} r={4} /> : null}
        </svg>
        <span className="chart-y" aria-hidden="true">
          {format(max)}
        </span>
        {h ? (
          <span className="chart-tip" role="status" style={{ left: `${(x(hover!) / W) * 100}%` }}>
            {hoverText}
          </span>
        ) : null}
      </div>
      <div className="chart-x" aria-hidden="true">
        <span>{n ? timeLabel(samples[0]!.at, long) : ""}</span>
        <span>Now</span>
      </div>
      <details className="chart-table">
        <summary>Table</summary>
        <div className="table-wrap">
          <table className="table compact">
            <caption className="visually-hidden">{title} per bucket</caption>
            <thead>
              <tr>
                <th scope="col">Bucket start</th>
                <th scope="col" className="num">
                  Value
                </th>
              </tr>
            </thead>
            <tbody>
              {[...samples].reverse().map((s, i) => (
                <tr key={s.at}>
                  <td>
                    {timeLabel(s.at, long)}
                    {i === 0 ? <span className="muted small"> · in progress</span> : null}
                    {s.gap ? <span className="muted small"> · after a gap</span> : null}
                  </td>
                  <td className="num">{s.value === null ? <span className="muted">no report</span> : format(s.value)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </details>
    </figure>
  );
}

/** A labeled state badge: tone plus text, never color alone. */
export function StateBadge({ tone, children }: { tone: "good" | "warn" | "bad" | "muted"; children: string }) {
  return <StatusBadge tone={tone}>{children}</StatusBadge>;
}
