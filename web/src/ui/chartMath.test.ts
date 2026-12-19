import { describe, expect, it } from "vitest";
import { hugScale, pointAt, segments, ticks, utcClock, utcLabel, type Sample } from "./chartMath";

const at = (i: number) => new Date(Date.UTC(2026, 11, 19, 16, i)).toISOString();
const series = (values: (number | null)[]): Sample[] => values.map((value, i) => ({ at: at(i), value }));

describe("chart math", () => {
  it("hugs the data instead of pinning the axis at zero", () => {
    const s = hugScale([133_000, 144_000]);
    expect(s.low).toBeGreaterThan(130_000);
    expect(s.low + s.span).toBeGreaterThan(144_000);
    expect(s.span).toBeCloseTo(11_000 * 1.18);
  });

  it("never drops below zero or rises above the cap", () => {
    expect(hugScale([0, 10]).low).toBe(0);
    const pct = hugScale([96, 100], 100);
    expect(pct.low + pct.span).toBeCloseTo(100);
  });

  it("gives flat and empty series a usable span", () => {
    expect(hugScale([])).toEqual({ low: 0, span: 1 });
    expect(hugScale([0, 0])).toEqual({ low: 0, span: 1 });
    expect(hugScale([50, 50]).span).toBeGreaterThan(0);
  });

  it("lists ticks from the top of the scale down", () => {
    expect(ticks({ low: 10, span: 40 })).toEqual([50, 40, 30, 20, 10]);
  });

  it("breaks the line at missing buckets and keeps lone samples as dots", () => {
    const seg = segments(series([1, 2, null, 3, null, 4, 5]), { low: 0, span: 10 }, 600, 100);
    expect(seg.lines).toHaveLength(2);
    expect(seg.areas).toHaveLength(2);
    expect(seg.dots).toEqual([3]);
    expect(seg.lines[0]).toBe("M0.00 90.00 L100.00 80.00");
    expect(seg.areas[0]!.endsWith("L100.00 100 L0.00 100 Z")).toBe(true);
  });

  it("places points as plot fractions and skips missing ones", () => {
    const s = series([0, null, 10]);
    expect(pointAt(s, 2, { low: 0, span: 10 })).toEqual({ x: 1, y: 0 });
    expect(pointAt(s, 1, { low: 0, span: 10 })).toBeNull();
  });

  it("labels times in UTC", () => {
    expect(utcLabel(at(5))).toBe("16:05");
    expect(utcLabel(at(5), true)).toBe("Dec 19 16:05");
    expect(utcLabel("nope")).toBe("");
    expect(utcClock(new Date(Date.UTC(2026, 0, 2, 3, 4, 5)))).toBe("03:04:05");
  });
});
