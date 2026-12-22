import { describe, expect, it } from "vitest";
import type { CDNEvent, LinkHealth, SiteTelemetry } from "./api";
import { attention, busiestSites, cdnEventRow, fmtBps, fmtMs, fmtRps, fmtRpsAxis, listedServers, serversOnline } from "./overviewModel";

const site = (id: string, over: Partial<SiteTelemetry> = {}): SiteTelemetry => ({
  site_id: id,
  nodes: 10,
  reporting: 10,
  requests: 0,
  bytes: 0,
  errors: 0,
  latency_ms: 0,
  cache_hits: 0,
  cache_misses: 0,
  replicated_bytes: 0,
  replication_failures: 0,
  disk_used_ratio: 0,
  ...over,
});

const link = (from: string, to: string, state: LinkHealth["state"], reason?: string): LinkHealth => ({
  from_site_id: from,
  to_site_id: to,
  state,
  window_seconds: 600,
  requests: 10,
  failures: 0,
  bytes: 0,
  latency_ms: 5,
  ...(reason ? { reason } : {}),
});

const name = (id: string) => id.toUpperCase();

describe("overview formats", () => {
  it("shows byte rates as bits per second", () => {
    expect(fmtBps(0)).toBe("0 bps");
    expect(fmtBps(125)).toBe("1.00 Kbps");
    expect(fmtBps(1_768_750_000)).toBe("14.15 Gbps");
    expect(fmtBps(14_050_000_000)).toBe("112.4 Gbps");
    expect(fmtBps(Number.NaN)).toBe("—");
  });

  it("formats request rates for headlines and axes", () => {
    expect(fmtRps(136_032.4)).toBe((136_032).toLocaleString());
    expect(fmtRps(4.25)).toBe("4.3");
    expect(fmtRps(0.01)).toBe("<0.1");
    expect(fmtRps(0)).toBe("0");
    expect(fmtRpsAxis(141_200)).toBe("141k req/s");
    expect(fmtRpsAxis(12)).toBe("12.0 req/s");
    expect(fmtMs(43.84)).toBe("43.8 ms");
    expect(fmtMs(265.4)).toBe("265 ms");
  });

  it("counts servers online against every listed server, so the parts add up", () => {
    // Fleet fixture: 410 approved of 498 listed; pending and revoked servers are unknown too.
    const c = { online: 291, stale: 0, offline: 9, unknown: 198 };
    expect(listedServers(c)).toBe(498);
    expect(serversOnline(c)).toEqual({ value: "291 / 498", sub: "9 offline · 198 unknown" });
    expect(serversOnline({ ...c, online: 288, stale: 3 }).sub).toBe("9 offline · 198 unknown · 3 stale");
  });
});

describe("busiestSites", () => {
  it("ranks by requests per second and leaves idle sites out", () => {
    const rows = busiestSites([site("a", { requests: 600 }), site("b", { requests: 6000 }), site("c")], 60, name, 5);
    expect(rows.map((r) => [r.id, r.label, r.value])).toEqual([
      ["b", "B", 100],
      ["a", "A", 10],
    ]);
    expect(rows[0]?.to).toBe("/network?site=b#sites");
  });

  it("returns nothing for an empty range", () => {
    expect(busiestSites([site("a", { requests: 5 })], 0, name)).toEqual([]);
  });
});

describe("attention", () => {
  it("lists silent sites, bad links, conflicts, failed configuration and alerts, worst first", () => {
    const items = attention({
      sites: [site("cpt", { nodes: 12, reporting: 0 }), site("sin", { nodes: 20, reporting: 17 }), site("fra")],
      links: [link("nyc", "fra", "degraded", "slow"), link("nyc", "sfo", "failing"), link("nyc", "lhr", "healthy"), link("fra", "fra", "failing")],
      siteName: name,
      sharesAffected: new Map([["cpt", 6]]),
      conflicts: [
        { id: "s1", name: "Docs", conflicts: 2 },
        { id: "s2", name: "Media", conflicts: 0 },
      ],
      alerts: { open: 3, critical: 0 },
      config: { failed: 1, revision: 18 },
    });
    expect(items.map((i) => [i.id, i.tone])).toEqual([
      ["site:cpt", "bad"],
      ["link:nyc|sfo", "bad"],
      ["config", "bad"],
      ["site:sin", "warn"],
      ["link:nyc|fra", "warn"],
      ["share:s1", "warn"],
      ["alerts", "warn"],
    ]);
    expect(items[0]).toMatchObject({ title: "CPT · 12 not reporting", detail: "0 of 12 servers reporting · 6 shares affected", to: "/servers?site=cpt#inventory" });
    expect(items[4]).toMatchObject({ title: "NYC → FRA", detail: "Degraded link · slow", to: "/network?from_site=nyc&to_site=fra#links" });
    expect(items[5]?.title).toBe("Docs · 2 file conflicts");
  });

  it("is empty when nothing is wrong or nothing is known", () => {
    expect(attention({ sites: [site("a")], links: [link("a", "b", "healthy")], siteName: name, alerts: { open: 0, critical: 0 }, config: null })).toEqual([]);
    expect(attention({ sites: [], links: [], siteName: name })).toEqual([]);
  });
});

describe("cdnEventRow", () => {
  const ev: CDNEvent = { id: "e1", at: "2026-12-19T17:19:52Z", site_id: "fra", kind: "latency.escalate", severity: "critical", latency_ms: 900, latency_p95_ms: 1240, threshold_ms: 500, requests: 1 };

  it("names the incident and carries the site's figures", () => {
    expect(cdnEventRow(ev, name)).toMatchObject({
      id: "e1",
      time: ev.at,
      tone: "bad",
      title: "Latency critical",
      detail: "FRA · p95 1240 ms · threshold 500 ms · 1 request",
    });
  });

  it("falls back to the mean without a histogram and marks recovery good", () => {
    const { latency_p95_ms: _p, ...mean } = ev;
    const row = cdnEventRow({ ...mean, kind: "latency.recover", severity: "info", latency_ms: 41.2 }, name);
    expect(row.tone).toBe("good");
    expect(row.detail).toContain("mean 41.2 ms");
  });
});
