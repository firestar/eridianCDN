import { describe, expect, it } from "vitest";
import { affected, fmtBytes, fmtRate, isStale, KNOBS, pct, settingsBody, staleAfter } from "./api";

describe("network helpers", () => {
  it("sends only the knobs and a note", () => {
    const body = settingsBody({
      concurrency: 8,
      poll_interval_seconds: 20,
      handshake_timeout_seconds: 15,
      response_timeout_seconds: 60,
      idle_timeout_seconds: 90,
      max_idle_per_peer: 4,
      note: "faster",
      // extra fields must not leak into the request
      ...({ revision: 3, updated_by: "user_x" } as object),
    });
    expect(body).toEqual({
      schema: "meridian.transport_settings/v1",
      concurrency: 8,
      poll_interval_seconds: 20,
      handshake_timeout_seconds: 15,
      response_timeout_seconds: 60,
      idle_timeout_seconds: 90,
      max_idle_per_peer: 4,
      note: "faster",
    });
    expect(KNOBS.map((k) => k.key)).toHaveLength(6);
  });

  it("counts affected links separately from unknown ones", () => {
    expect(affected({ healthy: 5, degraded: 2, failing: 1, idle: 3, unknown: 4 })).toEqual({ affected: 3, observed: 11, unknown: 4 });
  });

  it("labels data stale after two buckets, at least a minute", () => {
    const now = Date.parse("2026-12-18T12:00:00Z");
    expect(staleAfter(300)).toBe(600);
    expect(staleAfter(10)).toBe(60);
    expect(isStale(undefined, 600, now)).toBe(true);
    expect(isStale("2026-12-18T11:55:00Z", 600, now)).toBe(false);
    expect(isStale("2026-12-18T11:49:00Z", 600, now)).toBe(true);
  });

  it("formats sizes, rates and ratios", () => {
    expect(fmtBytes(0)).toBe("0 B");
    expect(fmtBytes(1_500_000)).toBe("1.5 MB");
    expect(fmtRate(0.05)).toBe("<0.1/s");
    expect(fmtRate(250)).toBe("250/s");
    expect(pct(1, 0)).toBe("—");
    expect(pct(1, 3)).toBe("33%");
    expect(pct(1, 200)).toBe("0.5%");
  });
});
