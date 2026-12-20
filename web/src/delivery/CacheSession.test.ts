import { createElement as h } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { DeliveryService, RouteTest } from "./api";
import { CacheBadge, CacheSessionPanel, cacheOutcome, emptyTally, pathTaken, tallyAdd } from "./CacheSession";
import { purgeScopeText } from "./Origins";

const proxy = { id: "svc_p", origin: { kind: "proxy" } } as unknown as DeliveryService;
const share = { id: "svc_s", origin: { share_id: "shr_1" } } as unknown as DeliveryService;

function test(headers: Record<string, string> | undefined, status = 200, error?: string): RouteTest {
  return {
    schema: "eridian.route_test/v1",
    zone_id: "zon_1",
    service_id: "svc_p",
    method: "GET",
    url: "http://z.example/a.js",
    outcome: "served",
    tested_at: "2026-12-20T10:00:00Z",
    lookup: { url: "http://z.example/a.js", elapsed_ms: 1, body_bytes: 0 },
    edge: { url: "http://e1.example/a.js", name: "edge-1", status, elapsed_ms: 2, body_bytes: 3, ...(headers ? { headers } : {}), ...(error ? { error } : {}) },
  } as unknown as RouteTest;
}

describe("cacheOutcome", () => {
  it("reads X-Cache and Age of proxy services", () => {
    expect(cacheOutcome(test({ "X-Cache": "HIT", Age: "12" }), proxy)).toEqual({ kind: "proxy", state: "HIT", age: 12 });
    expect(cacheOutcome(test({ "x-cache": "miss" }), proxy)).toEqual({ kind: "proxy", state: "MISS" });
    expect(cacheOutcome(test({}), proxy)).toEqual({ kind: "proxy", state: "" });
    expect(cacheOutcome(test({ "X-Cache": "WEIRD" }), proxy)).toEqual({ kind: "proxy", state: "" });
  });
  it("marks share services as local serves and ignores failed hops", () => {
    expect(cacheOutcome(test({ "X-Cache": "HIT" }), share)).toEqual({ kind: "share" });
    expect(cacheOutcome(test(undefined, 200, "connection refused"), proxy)).toEqual({ kind: "none" });
    expect(cacheOutcome(test({}), undefined)).toEqual({ kind: "none" });
  });
});

describe("tallyAdd", () => {
  it("counts requests, hits, origin fetches and local serves per request key", () => {
    let t = emptyTally();
    for (const x of ["MISS", "HIT", "STALE", "REVALIDATED", "BYPASS"]) t = tallyAdd(t, "k", test({ "X-Cache": x }), proxy);
    expect([t.requests, t.hits, t.originFetches, t.localServes]).toEqual([5, 2, 3, 0]);
    expect(t.recent[0]!.outcome).toEqual({ kind: "proxy", state: "BYPASS" });
    expect(t.recent[0]!.node).toBe("edge-1");
    t = tallyAdd(t, "k", test({}), share);
    expect(t.localServes).toBe(1);
    // A different URL starts a new tally.
    t = tallyAdd(t, "other", test({ "X-Cache": "HIT" }), proxy);
    expect([t.key, t.requests, t.hits]).toEqual(["other", 1, 1]);
  });
  it("keeps the latest ten answers", () => {
    let t = emptyTally();
    for (let i = 0; i < 15; i++) t = tallyAdd(t, "k", test({ "X-Cache": "HIT" }), proxy);
    expect(t.recent).toHaveLength(10);
    expect(t.requests).toBe(15);
  });
});

describe("rendering", () => {
  it("badges each state and the share copy", () => {
    expect(renderToStaticMarkup(h(CacheBadge, { o: { kind: "proxy", state: "HIT", age: 4 } }))).toContain("X-Cache HIT · age 4 s");
    expect(renderToStaticMarkup(h(CacheBadge, { o: { kind: "proxy", state: "MISS" } }))).toContain("X-Cache MISS");
    expect(renderToStaticMarkup(h(CacheBadge, { o: { kind: "share" } }))).toContain("Served from local share copy");
    expect(renderToStaticMarkup(h(CacheBadge, { o: { kind: "none" } }))).toBe("");
  });
  it("shows the tally, path taken and that edge hops are real", () => {
    const t = tallyAdd(tallyAdd(emptyTally(), "k", test({ "X-Cache": "MISS" }), proxy), "k", test({ "X-Cache": "HIT" }), proxy);
    const html = renderToStaticMarkup(h(CacheSessionPanel, { t, busy: false, onSend: () => {}, onReset: () => {} }));
    expect(html).toContain("Send again");
    expect(html).toContain("each edge hop is a real request");
    expect(html).toContain("lookup step stays a dry trace");
    expect(html).toMatch(/data-testid="tally-requests">2</);
    expect(html).toMatch(/data-testid="tally-hits">1</);
    expect(html).toMatch(/data-testid="tally-origin">1</);
    expect(html).toContain(pathTaken({ kind: "proxy", state: "HIT" }));
  });
  it("describes paths and purge scopes", () => {
    expect(pathTaken({ kind: "proxy", state: "MISS" })).toContain("origin");
    expect(pathTaken({ kind: "share" })).toContain("local share copy");
    expect(purgeScopeText({ all: true })).toBe("everything");
    expect(purgeScopeText({ paths: ["/a"], prefixes: ["/img/"] })).toBe("/a, /img/*");
  });
});
