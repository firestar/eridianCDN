// Large tabbed live chart (design "Performance" card): metric tabs with
// their headline values over one chart, and a range switch. Missing buckets
// are gaps, never zero. Hover or arrow keys read a value; times are UTC.

import { useId, useMemo, useRef, useState, type KeyboardEvent, type PointerEvent, type ReactNode } from "react";
import { hugScale, pointAt, segments, ticks, utcLabel, type Sample } from "./chartMath";
import { Segmented, type SegOption } from "./components";

const W = 1000;
const H = 150;

export interface PerfMetric {
  id: string;
  /** Tab label ("RPS", "Egress"). */
  label: string;
  /** Headline under the label ("134,106"); "—" while unknown. */
  value: string;
  /** Evenly spaced buckets, oldest first. Pass complete buckets only: a bucket still filling reads as a drop. */
  samples: Sample[];
  /** Formats axis ticks and the hover value ("141k req/s"). */
  format: (v: number) => string;
  /** Upper bound of the axis, e.g. 100 for percentages. */
  cap?: number;
}

export interface PerformanceChartProps<R extends string> {
  title?: string;
  /** Heading id (hash links focus "area-…"). */
  titleId?: string;
  metrics: readonly PerfMetric[];
  /** Selected metric id; leave out to let the chart keep it. */
  metric?: string;
  onMetric?: (id: string) => void;
  ranges: readonly SegOption<R>[];
  range: R;
  onRange: (r: R) => void;
  /** Seconds per bucket; day-long ranges label the date too. */
  bucketSeconds: number;
  /** Extra header controls (pause, refresh), left of the range switch. */
  actions?: ReactNode;
  /** Shown over the plot when there is nothing to draw. */
  empty?: string;
}

export function PerformanceChart<R extends string>({
  title = "Performance",
  titleId,
  metrics,
  metric,
  onMetric,
  ranges,
  range,
  onRange,
  bucketSeconds,
  actions,
  empty = "No reports in this range",
}: PerformanceChartProps<R>) {
  const auto = useId();
  const hid = titleId ?? `${auto}-h`;
  const fillId = `${auto.replace(/[^a-zA-Z0-9]/g, "")}-fill`;
  const [own, setOwn] = useState(metrics[0]?.id ?? "");
  const [hover, setHover] = useState<number | null>(null);
  const plot = useRef<HTMLDivElement>(null);
  const current = metrics.find((m) => m.id === (metric ?? own)) ?? metrics[0];
  const samples = current?.samples ?? [];
  const n = samples.length;
  const long = bucketSeconds * n > 6 * 3600;

  const { scale, seg, present } = useMemo(() => {
    const present = samples.filter((s) => s.value !== null).map((s) => s.value!);
    const scale = hugScale(present, current?.cap);
    return { scale, seg: segments(samples, scale, W, H), present };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [samples, current?.cap]);

  if (!current) return null;
  const select = (id: string) => {
    setOwn(id);
    setHover(null);
    onMetric?.(id);
  };
  const pick = (e: PointerEvent<HTMLDivElement>) => {
    const r = plot.current?.getBoundingClientRect();
    if (!r || n === 0 || r.width === 0) return;
    setHover(Math.max(0, Math.min(n - 1, Math.round(((e.clientX - r.left) / r.width) * (n - 1)))));
  };
  const onKey = (e: KeyboardEvent<HTMLDivElement>) => {
    if (n === 0) return;
    if (e.key === "ArrowLeft" || e.key === "ArrowRight") {
      e.preventDefault();
      setHover((h) => Math.max(0, Math.min(n - 1, (h ?? n - 1) + (e.key === "ArrowLeft" ? -1 : 1))));
    } else if (e.key === "Home") setHover(0);
    else if (e.key === "End") setHover(n - 1);
    else if (e.key === "Escape") setHover(null);
  };

  let lastIdx = -1;
  for (let i = n - 1; i >= 0; i--) {
    if (samples[i]!.value !== null) {
      lastIdx = i;
      break;
    }
  }
  const lastPt = lastIdx >= 0 ? pointAt(samples, lastIdx, scale) : null;
  const h = hover !== null ? samples[hover] : undefined;
  const hoverPt = hover !== null ? pointAt(samples, hover, scale) : null;
  const hoverX = hover !== null ? (n <= 1 ? 1 : hover / (n - 1)) : 0;
  const rangeLabel = ranges.find((r) => r.value === range)?.label ?? range;
  const label = present.length
    ? `${current.label}, last ${rangeLabel}, ${current.format(Math.min(...present))} to ${current.format(Math.max(...present))}. Use arrow keys to read values.`
    : `${current.label}, last ${rangeLabel}: no data.`;
  const timeAt = (f: number) => (n ? utcLabel(samples[Math.round(f * (n - 1))]!.at, long) : "");

  return (
    <section className="ui-card ui-card-flush ui-perf" aria-labelledby={hid}>
      <header className="ui-card-head">
        <div className="ui-card-title">
          <h2 id={hid} tabIndex={-1}>
            {title}
          </h2>
        </div>
        <div className="actions">
          {actions}
          <Segmented label="Time range" options={ranges} value={range} onChange={onRange} />
        </div>
      </header>
      <div className="ui-perf-tabs" role="group" aria-label="Chart metric">
        {metrics.map((m) => (
          <button key={m.id} type="button" aria-pressed={m.id === current.id} onClick={() => select(m.id)}>
            {m.label}
            <strong>{m.value}</strong>
          </button>
        ))}
      </div>
      <div
        ref={plot}
        className="ui-perf-plot"
        role="img"
        aria-label={label}
        tabIndex={0}
        onPointerMove={pick}
        onPointerLeave={() => setHover(null)}
        onKeyDown={onKey}
        onBlur={() => setHover(null)}
      >
        {ticks(scale).map((v, i) => (
          <div key={i} className="ui-perf-grid" style={{ top: `${25 * i}%` }}>
            <span>{present.length ? current.format(v) : ""}</span>
          </div>
        ))}
        <span className="ui-perf-utc">UTC</span>
        <svg viewBox={`0 0 ${W} ${H}`} preserveAspectRatio="none" aria-hidden="true" focusable="false">
          <defs>
            <linearGradient id={fillId} x2="0" y2="1">
              <stop stopColor="var(--chart-fill)" stopOpacity=".42" />
              <stop offset="1" stopColor="var(--chart-fill)" stopOpacity=".03" />
            </linearGradient>
          </defs>
          {seg.areas.map((d, i) => (
            <path key={`a${i}`} d={d} fill={`url(#${fillId})`} />
          ))}
          {seg.lines.map((d, i) => (
            <path key={`l${i}`} className="ui-perf-line" d={d} vectorEffect="non-scaling-stroke" />
          ))}
        </svg>
        {seg.dots.map((i) => {
          const p = pointAt(samples, i, scale);
          return p ? <div key={i} className="ui-perf-dot solo" style={{ left: `${100 * p.x}%`, top: `${100 * p.y}%` }} /> : null;
        })}
        {lastPt ? <div className="ui-perf-dot" style={{ left: `${100 * lastPt.x}%`, top: `${100 * lastPt.y}%` }} /> : null}
        {h ? (
          <div className="ui-perf-marker" style={{ left: `${100 * hoverX}%` }}>
            {hoverPt ? <div className="ui-perf-dot" style={{ left: 0, top: `${100 * hoverPt.y}%` }} /> : null}
            <div className={hoverX > 0.7 ? "ui-perf-tip left" : "ui-perf-tip"} role="status">
              {utcLabel(h.at, long)} UTC{"\n"}
              {h.value === null ? "no report" : current.format(h.value)}
            </div>
          </div>
        ) : null}
        {present.length === 0 ? <p className="ui-perf-empty">{empty}</p> : null}
        <div className="ui-perf-times" aria-hidden="true">
          {[0, 0.25, 0.5, 0.75, 1].map((f) => (
            <span key={f} style={{ left: `${100 * f}%` }}>
              {timeAt(f)}
            </span>
          ))}
        </div>
      </div>
    </section>
  );
}
