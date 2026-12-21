import { describe, expect, it } from "vitest";
import { requestOf, type CacheSyncSummary, type DeliveryService, type ServiceRequest, type ValidationProblem } from "./api";
import { servicesCachingToShare, shareDefaultMax, shareLimitsText, shareOn, shareProblems, shareSizeOptions, shareSummary, shareTotalOptions, shareTotals } from "./cacheShare";
import { syncProblems } from "./cacheSync";
import { emptyForm, fromRequest, servicesOfShare, toRequest } from "./serviceModel";

const MiB = 1 << 20;
const GiB = 1024 * MiB;

const proxy = (cache: ServiceRequest["cache"], name = "media"): ServiceRequest => ({
  name,
  domains: ["media.example.com"],
  path_prefix: "/",
  listeners: ["http"],
  origin: { kind: "proxy", endpoints: [{ name: "primary", kind: "upstream", url: "https://origin.example.com" }] },
  targets: { site_ids: ["site_a"] },
  ...(cache ? { cache } : {}),
});

const cache = { default_ttl_seconds: 300, max_ttl_seconds: 86400, query: "all" as const, max_object_bytes: 1024 * MiB };
const share = { share_id: "share_cache", max_object_bytes: 64 * MiB, max_total_bytes: 4 * GiB };
const name = (id: string) => (id === "share_cache" ? "media-cache" : id);

describe("cache to share texts", () => {
  it("summarizes the policy's share", () => {
    expect(shareSummary(undefined, name)).toBe("Off");
    expect(shareSummary({}, name)).toBe("Off");
    expect(shareSummary({ share }, name)).toBe("Saved to share media-cache · objects up to 64 MiB · cap 4 GiB");
    expect(shareSummary({ share: { share_id: "share_x", max_object_bytes: 0, max_total_bytes: 0 } }, name)).toBe("Saved to share share_x");
    expect(shareLimitsText({ share })).toBe("objects up to 64 MiB · cap 4 GiB");
    expect(shareLimitsText({})).toBe("");
  });

  it("is on with a share id only", () => {
    expect(shareOn({ share })).toBe(true);
    expect(shareOn({ share: { share_id: "", max_object_bytes: 0, max_total_bytes: 0 } })).toBe(false);
    expect(shareOn({})).toBe(false);
    expect(shareOn(undefined)).toBe(false);
  });
});

describe("cache to share options", () => {
  it("offers object sizes the cache's object limit allows, default first", () => {
    expect(shareDefaultMax(1024 * MiB)).toBe(64 * MiB);
    expect(shareDefaultMax(8 * MiB)).toBe(8 * MiB);
    expect(shareSizeOptions(1024 * MiB, "").map((o) => o.label)).toEqual(["Default (64 MiB)", "1 MiB", "8 MiB", "64 MiB", "256 MiB", "1 GiB"]);
    expect(shareSizeOptions(10 * MiB, "").map((o) => o.label)).toEqual(["Default (10 MiB)", "1 MiB", "8 MiB"]);
    expect(shareSizeOptions(1024 * MiB, "")[0]!.value).toBe("");
    expect(shareSizeOptions(8 * MiB, String(64 * MiB)).map((o) => o.label)).toEqual(["Default (8 MiB)", "1 MiB", "8 MiB", "64 MiB (above the cache's object limit)"]);
  });

  it("offers total caps from 1 GiB, default 4 GiB first", () => {
    expect(shareTotalOptions("").map((o) => o.label)).toEqual(["Default (4 GiB)", "1 GiB", "2 GiB", "4 GiB", "8 GiB", "16 GiB", "64 GiB", "256 GiB"]);
    expect(shareTotalOptions("")[0]!.value).toBe("");
    expect(shareTotalOptions(String(8 * GiB)).some((o) => o.value === String(8 * GiB))).toBe(true);
  });

  it("keeps a stored cap that is no preset", () => {
    const opts = shareTotalOptions(String(3 * GiB));
    expect(opts.map((o) => o.label)).toEqual(["Default (4 GiB)", "1 GiB", "2 GiB", "3 GiB", "4 GiB", "8 GiB", "16 GiB", "64 GiB", "256 GiB"]);
  });
});

describe("cache to share preview warnings", () => {
  const problems: ValidationProblem[] = [
    { severity: "warning", code: "failed_precondition", field: "cache.share", message: "edge lax-edge-02 is not a member of the share" },
    { severity: "warning", code: "failed_precondition", field: "spec.cache.share", message: "sfo-edge-02 receives only" },
    { severity: "error", code: "not_found", field: "spec.cache.share.share_id", message: "share not found" },
    { severity: "warning", code: "failed_precondition", field: "cache.sync", message: "edge lax-edge-02 has no agent role" },
    { severity: "warning", code: "failed_precondition", field: "cache.shared", message: "other" },
    { severity: "warning", code: "failed_precondition", message: "no field" },
  ];

  it("keeps the problems of field cache.share and below", () => {
    expect(shareProblems(problems).map((p) => p.message)).toEqual(["edge lax-edge-02 is not a member of the share", "sfo-edge-02 receives only", "share not found"]);
    expect(shareProblems(undefined)).toEqual([]);
  });

  it("stays apart from the cache sync warnings", () => {
    expect(syncProblems(problems).map((p) => p.message)).toEqual(["edge lax-edge-02 has no agent role"]);
  });
});

describe("cache to share figures", () => {
  const summary: CacheSyncSummary = {
    window_seconds: 3600,
    nodes: [
      { node_id: "node_a", cache_sync_out: 0, cache_sync_in: 0, cache_sync_dropped: 0, peer_hits: 0, cache_hits: 20, cache_share_written: 12, cache_share_dropped: 1 },
      { node_id: "node_b", cache_sync_out: 0, cache_sync_in: 0, cache_sync_dropped: 0, peer_hits: 0, cache_hits: 20, cache_share_written: 3, cache_share_hits: 9, cache_share_evicted: 2 },
      { node_id: "node_other", cache_sync_out: 0, cache_sync_in: 0, cache_sync_dropped: 0, peer_hits: 0, cache_hits: 100, cache_share_written: 100, cache_share_hits: 100 },
    ],
  };

  it("sums the service's edges only; counters omitted while zero count as 0", () => {
    expect(shareTotals(summary, ["node_a", "node_b", "node_silent"])).toEqual({ written: 15, hits: 9, dropped: 1, evicted: 2, cacheHits: 40, reporting: 2, windowSeconds: 3600 });
    expect(shareTotals(summary, [])?.reporting).toBe(0);
    expect(shareTotals(null, ["node_a"])).toBeNull();
    expect(shareTotals(undefined, ["node_a"])).toBeNull();
  });
});

describe("service form cache to share", () => {
  it("starts off and leaves share out of untouched services", () => {
    const f = fromRequest(proxy(cache));
    expect(f.cacheShareId).toBe("");
    expect(f.cacheShareMaxBytes).toBe("");
    expect(f.cacheShareMaxTotal).toBe("");
    expect(toRequest(f).cache).toEqual(cache);
    expect(emptyForm().cacheShareId).toBe("");
  });

  it("round-trips a stored cache.share (editing a service or draft keeps it)", () => {
    const req = proxy({ ...cache, share });
    expect(toRequest(fromRequest(req))).toEqual(req);
    const custom = proxy({ ...cache, share: { share_id: "share_cache", max_object_bytes: 2 * MiB, max_total_bytes: 3 * GiB } });
    expect(toRequest(fromRequest(custom))).toEqual(custom);
  });

  it("round-trips share next to sync, also through an unrelated edit", () => {
    const req = proxy({ ...cache, sync: { mode: "push", max_object_bytes: 8 * MiB, min_ttl_seconds: 300 }, share });
    expect(toRequest(fromRequest(req))).toEqual(req);
    const f = fromRequest(req);
    f.description = "edited";
    f.cacheDefaultTTL = "600";
    const out = toRequest(f);
    expect(out.cache?.share).toEqual(share);
    expect(out.cache?.sync).toEqual(req.cache?.sync);
  });

  it("keeps cache.share from a published service to its draft request", () => {
    const s: DeliveryService = { schema: "eridian.service/v1", id: "svc_1", revision: 3, policy_ttl_seconds: 3600, ...proxy({ ...cache, share }), path_prefix: "/" };
    expect(requestOf(s).cache?.share).toEqual(share);
    expect(toRequest(fromRequest(requestOf(s))).cache?.share).toEqual(share);
  });

  it("choosing a share sends the defaults as 0, then the chosen limits", () => {
    const f = fromRequest(proxy(cache));
    f.cacheShareId = "share_cache";
    expect(toRequest(f).cache?.share).toEqual({ share_id: "share_cache", max_object_bytes: 0, max_total_bytes: 0 });
    f.cacheShareMaxBytes = String(8 * MiB);
    f.cacheShareMaxTotal = String(16 * GiB);
    expect(toRequest(f).cache?.share).toEqual({ share_id: "share_cache", max_object_bytes: 8 * MiB, max_total_bytes: 16 * GiB });
  });

  it("Off removes share and keeps the rest of the cache policy", () => {
    const f = fromRequest(proxy({ ...cache, share }));
    f.cacheShareId = "";
    expect(toRequest(f).cache).toEqual(cache);
  });

  it("drops share with the cache", () => {
    const f = fromRequest(proxy({ ...cache, share }));
    f.cacheOn = false;
    expect(toRequest(f).cache).toBeUndefined();
  });
});

describe("services filling a share", () => {
  const list = [
    proxy({ ...cache, share }, "zeta"),
    proxy({ ...cache, share }, "alpha"),
    proxy({ ...cache, share: { ...share, share_id: "share_other" } }, "other"),
    proxy(cache, "plain"),
    { ...proxy(undefined, "web"), origin: { share_id: "share_cache" } },
  ];

  it("lists the proxy services whose cache.share is the share, by name", () => {
    expect(servicesCachingToShare(list, "share_cache").map((s) => s.name)).toEqual(["alpha", "zeta"]);
    expect(servicesCachingToShare(list, "share_none")).toEqual([]);
  });

  it("is apart from the services that publish the share", () => {
    expect(servicesOfShare(list, "share_cache").map((s) => s.name)).toEqual(["web"]);
  });
});
