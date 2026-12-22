import { describe, expect, it } from "vitest";
import { ApiClient } from "../api/client";
import { shareApi, type PlacementWhatIf } from "../api/shares";
import raw from "./testdata/placement_whatif.engine.json?raw";
import {
  copiesLabel,
  extraTotal,
  formPlacement,
  planSummary,
  rangeText,
  savedPercent,
  scenarioSummary,
  setExtra,
  shareText,
  siteDistribution,
  whatIfForm,
  whatIfRequest,
} from "./whatIfModel";

// Written by the engine's own test (internal/placement TestWhatIf -update):
// policy 2 copies over NYC (3 available of 4 receivers, 1 offline, plus a
// send-only source), FRA 2, SIN 1 + 2 hypothetical, LON 0 + 3 hypothetical;
// 7000003 logical bytes; copies 0..3 compared.
const engine = JSON.parse(raw) as PlacementWhatIf;
const L = engine.plan.logical_bytes;

describe("what-if figures match the placement engine", () => {
  it("the plan summary equals the engine's scenario of the same copy count", () => {
    const sc = engine.scenarios.find((s) => s.copies === engine.plan.placement.copies);
    expect(sc).toBeDefined();
    expect(planSummary(engine.plan)).toEqual(scenarioSummary(sc!));
  });

  it("uses the engine's bytes, not its own estimate", () => {
    const s = planSummary(engine.plan);
    expect(s.fullBytes).toBe(engine.plan.full_bytes);
    expect(s.plannedBytes).toBe(engine.plan.planned_bytes);
    expect(s.plannedBytes).toBe(L * 8);
    // Full replication counts the 11 available receivers, not the offline one.
    expect(s.fullBytes).toBe(L * 11);
    expect(s.savedBytes).toBe(L * 3);
    expect(s.saved).toBe(27.3);
    // So the Full row stores what the headline calls full replication.
    const full = scenarioSummary(engine.scenarios.find((x) => x.copies === 0)!);
    expect(full.plannedBytes).toBe(s.fullBytes);
    expect(full.saved).toBe(0);
    // Integer division in the engine: 7000003 * 2 / 3 rounds down.
    expect(s.bytesLo).toBe(4666668);
    expect(s.bytesHi).toBe(L);
    expect(s.fracLo).toBeCloseTo(2 / 3, 10);
    expect(s.fracHi).toBe(1);
    expect(s.holders).toBe(8);
    expect(s.servers).toBe(11);
    expect(s.sites).toBe(4);
    expect(s.short).toBe(0);
  });

  it("every compared scenario agrees with the engine", () => {
    expect(engine.scenarios.map((s) => s.copies)).toEqual([0, 1, 2, 3]);
    for (const sc of engine.scenarios) {
      const s = scenarioSummary(sc);
      expect(s.plannedBytes).toBe(sc.planned_bytes);
      expect(s.short).toBe(sc.insufficient_zones);
      expect(s.holders).toBe(sc.holders);
      // The engine's contract: planned = logical bytes x copies of each file.
      expect(sc.planned_bytes).toBe(L * sc.holders);
      expect(sc.zones.reduce((n, z) => n + z.planned_bytes, 0)).toBe(sc.planned_bytes);
      for (const z of sc.zones) if (z.available) expect(z.server_bytes).toBe(Math.floor((L * z.effective_copies) / z.available));
    }
    const [full, one, , three] = engine.scenarios.map(scenarioSummary);
    expect(full!.copies).toBe(0);
    expect(full!.fracLo).toBe(1);
    expect(one!.saved).toBe(63.6); // 4 of 11 available receivers
    expect(three!.short).toBe(1); // FRA has 2 servers
  });

  it("site tiles carry the engine's per-server bytes", () => {
    const tiles = siteDistribution(engine.plan);
    expect(tiles.map((t) => t.name)).toEqual(["FRA", "LON", "NYC", "SIN"]);
    for (const t of tiles) {
      const z = engine.plan.zones.find((x) => x.site_id === t.siteId)!;
      for (const c of t.cells) {
        const n = z.nodes.find((x) => x.node_id === c.id)!;
        expect(c.bytes).toBe(n.eligible && !n.lost ? n.expected_bytes : 0);
      }
      expect(t.fraction).toBe(z.available ? z.effective_copies / z.available : 0);
    }
    const nyc = tiles.find((t) => t.name === "NYC")!;
    expect(nyc.cells.map((c) => c.kind)).toEqual(["holder", "holder", "holder", "lost", "ineligible"]);
    expect(nyc.serverBytes).toBe(4666668);
    const lon = tiles.find((t) => t.name === "LON")!;
    expect(lon.hypothetical).toBe(3);
    expect(lon.cells.every((c) => c.kind === "hypothetical" && c.bytes === 4666668)).toBe(true);
    const sin = tiles.find((t) => t.name === "SIN")!;
    expect(sin.cells.map((c) => c.kind)).toEqual(["holder", "hypothetical", "hypothetical"]);
    expect(sin.insufficient).toBe(false);
  });
});

describe("what-if request", () => {
  it("starts from the policy and compares 0..3 plus the chosen count", () => {
    const f = whatIfForm({ copies: 5, site_ids: ["site_b", "site_a"] });
    expect(whatIfRequest(f)).toEqual({ placement: { copies: 5, site_ids: ["site_a", "site_b"] }, compare_copies: [0, 1, 2, 3, 5] });
    expect(whatIfRequest(whatIfForm(null))).toEqual({ compare_copies: [0, 1, 2, 3] });
  });

  it("adds hypothetical servers in site order and keeps the group filter", () => {
    let f = whatIfForm({ copies: 2, group_ids: ["group_x"] });
    f = setExtra(setExtra(f, "site_z", 2), "site_a", 1);
    expect(whatIfRequest(f, ["group_x"])).toEqual({
      placement: { copies: 2, group_ids: ["group_x"] },
      extra_servers: [
        { site_id: "site_a", count: 1, group_ids: ["group_x"] },
        { site_id: "site_z", count: 2, group_ids: ["group_x"] },
      ],
      compare_copies: [0, 1, 2, 3],
    });
    expect(formPlacement(f, ["group_x"])).toEqual({ copies: 2, group_ids: ["group_x"] });
    f = setExtra(f, "site_z", 0);
    expect(f.extra).toEqual({ site_a: 1 });
  });

  it("caps the total at the API limit", () => {
    let f = setExtra(whatIfForm(), "site_a", 1000);
    f = setExtra(f, "site_b", 500);
    expect(f.extra.site_b).toBe(24);
    expect(extraTotal(f)).toBe(1024);
    expect(setExtra(f, "site_c", -3).extra.site_c).toBeUndefined();
  });

  it("posts the versioned schema", async () => {
    const calls: { url: string; body: unknown }[] = [];
    const fetcher = (async (url: RequestInfo | URL, init?: RequestInit) => {
      calls.push({ url: String(url), body: JSON.parse(String(init?.body)) });
      return new Response(raw, { status: 200, headers: { "Content-Type": "application/json" } });
    }) as typeof fetch;
    const api = shareApi(new ApiClient({ fetch: fetcher }));
    const res = await api.whatIf("share_1", whatIfRequest(whatIfForm({ copies: 2 })));
    expect(calls[0]!.url).toContain("/api/v1/shares/share_1/placement/whatif");
    expect(calls[0]!.body).toEqual({ schema: "eridian.placement_whatif_request/v1", placement: { copies: 2 }, compare_copies: [0, 1, 2, 3] });
    expect(res.plan.planned_bytes).toBe(engine.plan.planned_bytes);
  });
});

describe("formatting", () => {
  it("rounds shares like the playground", () => {
    expect(shareText(2 / 3)).toBe("67%");
    expect(shareText(1 / 15)).toBe("6.7%");
    expect(shareText(1)).toBe("100%");
    expect(rangeText(0.5, 0.5, shareText)).toBe("50%");
    expect(rangeText(0.5, 1, shareText)).toBe("50% to 100%");
    expect(savedPercent(0, 0)).toBe(0);
    expect(copiesLabel(0)).toBe("Full");
    expect(copiesLabel(1)).toBe("1 copy");
  });
});
