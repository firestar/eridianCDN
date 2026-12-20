import { describe, expect, it } from "vitest";
import type { RouteCandidate, RouteTest, RouteTrace } from "./api";
import {
  isEmpty,
  matrixRows,
  MAX_PAIR_SITES,
  NO_FAILURES,
  pool,
  ruleText,
  setEdge,
  toggleLookup,
  toggleSite,
  topology,
  toSimulation,
  verdict,
} from "./resilienceModel";

const cand = (node_id: string, site_id: string, extra: Partial<RouteCandidate> = {}): RouteCandidate => ({
  node_id,
  site_id,
  host: `${node_id}.cdn.example.test`,
  state: "serving",
  holds_file: true,
  index_age_ms: 10,
  health_age_ms: 10,
  eligible: true,
  ...extra,
});
const trace = (candidates: RouteCandidate[], extra: Partial<RouteTrace> = {}): RouteTrace => ({
  schema: "eridian.route_trace/v1",
  lookup_node_id: "node_l1",
  time: "",
  host: "sfo.cdn.example.test",
  path: "/a",
  snapshot_revision: 1,
  status: 307,
  candidates,
  ...extra,
});
const test = (extra: Partial<RouteTest>): RouteTest => ({
  schema: "eridian.route_test/v1",
  zone_id: "zone_1",
  service_id: "svc_1",
  method: "GET",
  url: "http://sfo.cdn.example.test/a",
  tested_at: "",
  outcome: "served",
  lookup: { url: "http://sfo.cdn.example.test/a", elapsed_ms: 1, body_bytes: 0, status: 307 },
  ...extra,
});
const zone = { site_id: "site_sfo", fallback_site_id: "site_lax" };

describe("failure sets", () => {
  it("are empty until something fails", () => {
    expect(isEmpty(NO_FAILURES)).toBe(true);
    expect(toSimulation(NO_FAILURES)).toBeUndefined();
    expect(isEmpty(setEdge(NO_FAILURES, "node_a", "up"))).toBe(true);
  });
  it("combine sites, offline and stale edges and lookups in one sorted simulation", () => {
    let f = toggleSite(NO_FAILURES, "site_lax");
    f = toggleSite(f, "site_sfo");
    f = setEdge(f, "node_b", "offline");
    f = setEdge(f, "node_a", "offline");
    f = setEdge(f, "node_c", "stale");
    f = toggleLookup(f, "node_l1");
    expect(toSimulation(f)).toEqual({
      scenario: "combined",
      down_site_ids: ["site_lax", "site_sfo"],
      offline_edge_ids: ["node_a", "node_b"],
      stale_edge_ids: ["node_c"],
      offline_lookup_ids: ["node_l1"],
    });
  });
  it("toggle back up and drop empty lists", () => {
    let f = toggleSite(toggleSite(NO_FAILURES, "site_sfo"), "site_sfo");
    f = setEdge(setEdge(f, "node_a", "stale"), "node_a", "up");
    f = toggleLookup(toggleLookup(f, "node_l1"), "node_l1");
    expect(isEmpty(f)).toBe(true);
    expect(toSimulation(setEdge(f, "node_a", "stale"))).toEqual({ scenario: "combined", stale_edge_ids: ["node_a"] });
  });
});

describe("topology", () => {
  it("orders zone site, fallback, then other sites, with edges from the trace", () => {
    const t = topology(zone, trace([cand("node_b", "site_sfo"), cand("node_a", "site_sfo"), cand("node_c", "site_lax", { fallback: true })]), [
      "site_sea",
      "site_lax",
      "site_sfo",
    ]);
    expect(t.sites.map((s) => [s.id, s.role, s.edges.map((e) => e.nodeId)])).toEqual([
      ["site_sfo", "primary", ["node_a", "node_b"]],
      ["site_lax", "fallback", ["node_c"]],
      ["site_sea", "none", []],
    ]);
    expect(t.edges.map((e) => e.nodeId)).toEqual(["node_a", "node_b", "node_c"]);
  });
  it("works without a fallback or trace", () => {
    expect(topology({ site_id: "site_sfo" }, undefined, []).sites).toEqual([{ id: "site_sfo", role: "primary", edges: [] }]);
  });
});

describe("verdict", () => {
  it("served locally with the 307 Location", () => {
    const v = verdict(
      test({
        lookup: { url: "", elapsed_ms: 1, body_bytes: 0, status: 307, headers: { Location: "http://node_a.cdn.example.test/a" } },
        trace: trace([cand("node_a", "site_sfo", { selected: true })], { selected_node_id: "node_a" }),
      }),
    );
    expect(v).toMatchObject({ kind: "served", status: 307, location: "http://node_a.cdn.example.test/a", nodeId: "node_a", siteId: "site_sfo" });
  });
  it("fallback, 503, 404, lookup down and edge failure", () => {
    const fb = trace([cand("node_c", "site_lax", { selected: true, fallback: true })], { fallback: true, location: "http://node_c.cdn.example.test/a" });
    expect(verdict(test({ trace: fb })).kind).toBe("fallback");
    expect(verdict(test({ trace: fb })).location).toBe("http://node_c.cdn.example.test/a");
    const down = test({ outcome: "rejected", lookup: { url: "", elapsed_ms: 1, body_bytes: 0, status: 503 }, trace: trace([], { status: 503, message: "no edge holding this file is available" }) });
    expect(verdict(down)).toMatchObject({ kind: "unavailable", status: 503, message: "no edge holding this file is available" });
    expect(verdict(down).location).toBeUndefined();
    expect(verdict(test({ outcome: "rejected", lookup: { url: "", elapsed_ms: 1, body_bytes: 0, status: 404 } })).kind).toBe("not_found");
    expect(verdict(test({ outcome: "lookup_unreachable", lookup: { url: "", elapsed_ms: 0, body_bytes: 0, error: "every lookup host is offline" } }))).toEqual({
      kind: "lookup_down",
      message: "every lookup host is offline",
    });
    expect(verdict(test({ outcome: "edge_failed", edge: { url: "", elapsed_ms: 1, body_bytes: 0, error: "refused" } })).kind).toBe("edge_failed");
    expect(verdict(test({ outcome: "rejected", lookup: { url: "", elapsed_ms: 1, body_bytes: 0, status: 403 } })).kind).toBe("rejected");
  });
});

describe("failure matrix", () => {
  it("lists every single site, every single edge and site pairs for small zones", () => {
    const t = topology(zone, trace([cand("node_a", "site_sfo"), cand("node_c", "site_lax")]), ["site_sea"]);
    const rows = matrixRows(t);
    expect(rows.map((r) => r.key)).toEqual([
      "site:site_sfo",
      "site:site_lax",
      "site:site_sea",
      "edge:node_a",
      "edge:node_c",
      "pair:site_sfo+site_lax",
      "pair:site_sfo+site_sea",
      "pair:site_lax+site_sea",
    ]);
    expect(toSimulation(rows[3]!.failures)).toEqual({ scenario: "combined", offline_edge_ids: ["node_a"] });
    expect(toSimulation(rows[5]!.failures)).toEqual({ scenario: "combined", down_site_ids: ["site_lax", "site_sfo"] });
  });
  it("drops pairs and unconsulted sites above the pair limit", () => {
    const others = Array.from({ length: MAX_PAIR_SITES }, (_, i) => `site_o${i}`);
    const rows = matrixRows(topology(zone, trace([cand("node_a", "site_sfo")]), others));
    expect(rows.map((r) => r.key)).toEqual(["site:site_sfo", "site:site_lax", "edge:node_a"]);
  });
  it("pool keeps order and bounds concurrency", async () => {
    let live = 0;
    let peak = 0;
    const out = await pool([5, 1, 3, 2, 4], 2, async (n) => {
      live++;
      peak = Math.max(peak, live);
      await new Promise((r) => setTimeout(r, n));
      live--;
      return n * 10;
    });
    expect(out).toEqual([50, 10, 30, 20, 40]);
    expect(peak).toBe(2);
  });
});

describe("rule text", () => {
  const name = (id: string) => id.replace("site_", "").toUpperCase();
  it("names the one fallback site", () => {
    expect(ruleText(zone, name)).toContain("SFO first, then LAX — one fallback site only");
  });
  it("explains local-only zones", () => {
    expect(ruleText({ site_id: "site_sfo" }, name)).toContain("names no fallback site");
  });
});
