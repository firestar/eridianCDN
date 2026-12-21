import { describe, expect, it } from "vitest";
import type { CacheSyncSummary, ServiceRequest, ValidationProblem } from "./api";
import {
  bytesText,
  freshnessText,
  peerHitShare,
  policyMaxBytes,
  syncDefaultMax,
  syncFreshnessOptions,
  syncOn,
  syncProblems,
  syncSizeOptions,
  syncSummary,
  syncTotals,
  windowText,
} from "./cacheSync";
import { emptyForm, fromRequest, toRequest } from "./serviceModel";

const MiB = 1 << 20;

const proxy = (cache: ServiceRequest["cache"]): ServiceRequest => ({
  name: "media",
  domains: ["media.example.com"],
  path_prefix: "/",
  listeners: ["http"],
  origin: { kind: "proxy", endpoints: [{ name: "primary", kind: "upstream", url: "https://origin.example.com" }] },
  targets: { site_ids: ["site_a"] },
  ...(cache ? { cache } : {}),
});

describe("cache sync texts", () => {
  it("formats sizes and freshness", () => {
    expect(bytesText(512)).toBe("512 bytes");
    expect(bytesText(64 * MiB)).toBe("64 MiB");
    expect(bytesText(1024 * MiB)).toBe("1 GiB");
    expect(bytesText(1.5 * MiB)).toBe("1.5 MiB");
    expect(freshnessText(30)).toBe("30 s");
    expect(freshnessText(60)).toBe("60 s");
    expect(freshnessText(900)).toBe("15 min");
    expect(freshnessText(90)).toBe("90 s");
    expect(windowText(3600)).toBe("Last 1 h");
  });

  it("summarizes the policy's sync", () => {
    expect(syncSummary(undefined)).toBe("Off");
    expect(syncSummary({})).toBe("Off");
    expect(syncSummary({ sync: { mode: "off", max_object_bytes: 64 * MiB, min_ttl_seconds: 60 } })).toBe("Off");
    expect(syncSummary({ sync: { mode: "push", max_object_bytes: 64 * MiB, min_ttl_seconds: 60 } })).toBe("Push on fill · objects up to 64 MiB · at least 60 s fresh");
    expect(syncOn({ sync: { mode: "push", max_object_bytes: 0, min_ttl_seconds: 0 } })).toBe(true);
    expect(syncOn({ sync: { mode: "off", max_object_bytes: 0, min_ttl_seconds: 0 } })).toBe(false);
  });
});

describe("cache sync options", () => {
  it("defaults to 64 MiB, at most the cache's object limit", () => {
    expect(policyMaxBytes("")).toBe(1024 * MiB);
    expect(policyMaxBytes("abc")).toBe(1024 * MiB);
    expect(policyMaxBytes(" 1048576 ")).toBe(MiB);
    expect(syncDefaultMax(1024 * MiB)).toBe(64 * MiB);
    expect(syncDefaultMax(8 * MiB)).toBe(8 * MiB);
  });

  it("offers the presets the object limit allows, default first", () => {
    expect(syncSizeOptions(1024 * MiB, "").map((o) => o.label)).toEqual(["Default (64 MiB)", "1 MiB", "8 MiB", "64 MiB", "256 MiB", "1 GiB"]);
    expect(syncSizeOptions(10 * MiB, "").map((o) => o.label)).toEqual(["Default (10 MiB)", "1 MiB", "8 MiB"]);
    expect(syncSizeOptions(1024 * MiB, "")[0]!.value).toBe("");
  });

  it("keeps a stored value that is no preset or is above the limit", () => {
    expect(syncSizeOptions(1024 * MiB, String(2 * MiB)).map((o) => o.label)).toEqual(["Default (64 MiB)", "1 MiB", "2 MiB", "8 MiB", "64 MiB", "256 MiB", "1 GiB"]);
    const over = syncSizeOptions(8 * MiB, String(64 * MiB));
    expect(over.map((o) => o.label)).toEqual(["Default (8 MiB)", "1 MiB", "8 MiB", "64 MiB (above the cache's object limit)"]);
    expect(over[3]!.value).toBe(String(64 * MiB));
  });

  it("offers 30 s, 60 s, 5 min and 15 min of freshness", () => {
    expect(syncFreshnessOptions("60")).toEqual([
      { value: "30", label: "30 s" },
      { value: "60", label: "60 s (default)" },
      { value: "300", label: "5 min" },
      { value: "900", label: "15 min" },
    ]);
    expect(syncFreshnessOptions("120").map((o) => o.value)).toEqual(["30", "60", "120", "300", "900"]);
  });
});

describe("cache sync preview warnings", () => {
  it("keeps the problems of field cache.sync", () => {
    const problems: ValidationProblem[] = [
      { severity: "error", code: "invalid_argument", field: "spec.domains", message: "domain taken" },
      { severity: "warning", code: "failed_precondition", field: "cache.sync", message: "edge lax-edge-02 has no agent role" },
      { severity: "warning", code: "failed_precondition", field: "spec.cache.sync.max_object_bytes", message: "too large" },
      { severity: "warning", code: "failed_precondition", field: "cache.synchronous", message: "other" },
      { severity: "warning", code: "failed_precondition", message: "no field" },
    ];
    expect(syncProblems(problems).map((p) => p.message)).toEqual(["edge lax-edge-02 has no agent role", "too large"]);
    expect(syncProblems(undefined)).toEqual([]);
  });
});

describe("cache sync figures", () => {
  const summary: CacheSyncSummary = {
    window_seconds: 3600,
    nodes: [
      { node_id: "node_a", cache_sync_out: 12, cache_sync_in: 3, cache_sync_dropped: 1, peer_hits: 4, cache_hits: 20 },
      { node_id: "node_b", cache_sync_out: 3, cache_sync_in: 12, cache_sync_dropped: 0, peer_hits: 11, cache_hits: 20 },
      { node_id: "node_other", cache_sync_out: 100, cache_sync_in: 100, cache_sync_dropped: 100, peer_hits: 100, cache_hits: 100 },
    ],
  };

  it("sums the service's edges only", () => {
    expect(syncTotals(summary, ["node_a", "node_b", "node_silent"])).toEqual({ out: 15, in: 15, dropped: 1, peerHits: 15, cacheHits: 40, reporting: 2, windowSeconds: 3600 });
    expect(syncTotals(summary, [])?.reporting).toBe(0);
    expect(syncTotals(null, ["node_a"])).toBeNull();
    expect(syncTotals(undefined, ["node_a"])).toBeNull();
  });

  it("gives peer hits as a share of cache hits", () => {
    expect(peerHitShare(15, 40)).toBe("38%");
    expect(peerHitShare(1, 40)).toBe("2.5%");
    expect(peerHitShare(0, 40)).toBe("0%");
    expect(peerHitShare(50, 40)).toBe("100%");
    expect(peerHitShare(0, 0)).toBeNull();
  });
});

describe("service form cache sync", () => {
  const cache = { default_ttl_seconds: 300, max_ttl_seconds: 86400, query: "all" as const, max_object_bytes: 1024 * MiB };

  it("starts off and leaves sync out of untouched services", () => {
    const f = fromRequest(proxy(cache));
    expect(f.cacheSyncMode).toBe("off");
    expect(f.cacheSyncMinTTL).toBe("60");
    expect(f.cacheSyncMaxBytes).toBe("");
    expect(toRequest(f).cache).toEqual(cache);
    expect(emptyForm().cacheSyncMode).toBe("off");
  });

  it("round-trips stored sync settings, also when off", () => {
    for (const mode of ["push", "off"] as const) {
      const req = proxy({ ...cache, sync: { mode, max_object_bytes: 8 * MiB, min_ttl_seconds: 300 } });
      expect(toRequest(fromRequest(req))).toEqual(req);
    }
  });

  it("turning sync on sends the defaults as 0 and the chosen freshness", () => {
    const f = fromRequest(proxy(cache));
    f.cacheSyncMode = "push";
    expect(toRequest(f).cache?.sync).toEqual({ mode: "push", max_object_bytes: 0, min_ttl_seconds: 60 });
    f.cacheSyncMaxBytes = String(8 * MiB);
    f.cacheSyncMinTTL = "30";
    expect(toRequest(f).cache?.sync).toEqual({ mode: "push", max_object_bytes: 8 * MiB, min_ttl_seconds: 30 });
  });

  it("drops sync with the cache", () => {
    const f = fromRequest(proxy({ ...cache, sync: { mode: "push", max_object_bytes: 8 * MiB, min_ttl_seconds: 300 } }));
    f.cacheOn = false;
    expect(toRequest(f).cache).toBeUndefined();
  });
});
