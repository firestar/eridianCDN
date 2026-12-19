// Shared chart geometry (design "Performance" card). Pure, so it is unit
// tested; both the large tabbed chart and the small charts draw from it.

export interface Sample {
  at: string;
  /** null: no report in the bucket (missing). */
  value: number | null;
  /** The first sample after a long silence spans the missing time. */
  gap?: boolean;
}

export interface Scale {
  low: number;
  span: number;
}

/**
 * Vertical scale that hugs the data (the design does not pin the axis at
 * zero): the range is padded by 18% and centered, never drops below zero
 * and, with cap (e.g. 100 for percentages), never rises above it.
 */
export function hugScale(values: readonly number[], cap = Infinity): Scale {
  if (values.length === 0) return { low: 0, span: 1 };
  const min = Math.min(...values);
  const max = Math.max(...values);
  const span = Math.max((max - min) * 1.18, Math.abs(max) * 0.01, 1e-9) || 1;
  if (max === 0 && min === 0) return { low: 0, span: 1 };
  const low = Math.max(0, Math.min((min + max - span) / 2, cap === Infinity ? Infinity : cap - span));
  return { low, span };
}

/** n+1 tick values from the top of the scale down to its bottom. */
export function ticks(s: Scale, n = 4): number[] {
  return Array.from({ length: n + 1 }, (_, i) => s.low + s.span * (1 - i / n));
}

export interface Segments {
  /** One path per run of present samples; missing buckets break the line. */
  lines: string[];
  /** Closed area under each run, down to the bottom edge. */
  areas: string[];
  /** Runs of a single sample: nothing to connect, drawn as a dot. */
  dots: number[];
}

/** SVG paths over a w×h box; samples are evenly spaced, the last at the right edge. */
export function segments(samples: readonly Sample[], s: Scale, w: number, h: number): Segments {
  const n = samples.length;
  const x = (i: number) => (n <= 1 ? w : (i * w) / (n - 1));
  const y = (v: number) => h * (1 - (v - s.low) / s.span);
  const out: Segments = { lines: [], areas: [], dots: [] };
  let run: number[] = [];
  const flush = () => {
    if (run.length === 1) out.dots.push(run[0]!);
    else if (run.length > 1) {
      const d = run.map((i, k) => `${k ? "L" : "M"}${x(i).toFixed(2)} ${y(samples[i]!.value!).toFixed(2)}`).join(" ");
      out.lines.push(d);
      out.areas.push(`${d} L${x(run[run.length - 1]!).toFixed(2)} ${h} L${x(run[0]!).toFixed(2)} ${h} Z`);
    }
    run = [];
  };
  samples.forEach((p, i) => {
    if (p.value === null) flush();
    else run.push(i);
  });
  flush();
  return out;
}

/** Position of sample i as fractions of the plot (0..1), or null when missing. */
export function pointAt(samples: readonly Sample[], i: number, s: Scale): { x: number; y: number } | null {
  const p = samples[i];
  if (!p || p.value === null) return null;
  const n = samples.length;
  return { x: n <= 1 ? 1 : i / (n - 1), y: 1 - (p.value - s.low) / s.span };
}

/** HH:MM in UTC; with long, the day and month too (ranges over six hours). */
export function utcLabel(iso: string, long = false): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  const hm = `${String(d.getUTCHours()).padStart(2, "0")}:${String(d.getUTCMinutes()).padStart(2, "0")}`;
  if (!long) return hm;
  const month = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"][d.getUTCMonth()];
  return `${month} ${d.getUTCDate()} ${hm}`;
}

/** HH:MM:SS in UTC (header clock, event rows). */
export function utcClock(d: Date): string {
  return [d.getUTCHours(), d.getUTCMinutes(), d.getUTCSeconds()].map((n) => String(n).padStart(2, "0")).join(":");
}
