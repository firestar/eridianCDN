import { describe, expect, it } from "vitest";
import {
  burstFor,
  burstHint,
  candidateText,
  makeBurst,
  metricBar,
  metricText,
  parsePaths,
  pathsError,
  previewEdges,
  sentBefore,
  tally,
  whyText,
  type RoutePreview,
  type RoutePreviewCandidate,
  type RoutePreviewRun,
} from "./routePreview";

const m = (o: Partial<NonNullable<RoutePreviewCandidate["metrics"]>> = {}) => ({
  in_flight: 0,
  utilization: 0,
  bytes_per_second: 0,
  capacity_bytes_per_second: 100 << 20,
  weight: 100,
  wrr_current: 100,
  hash_score: "8000000000000000",
  ...o,
});
const cand = (id: string, o: Partial<RoutePreviewCandidate> = {}): RoutePreviewCandidate => ({
  node_id: id,
  site_id: "site_a",
  host: `${id}.cdn.test`,
  state: "serving",
  holds_file: true,
  eligible: true,
  ...o,
});

function run(strategy: RoutePreviewRun["strategy"], picks: (string | null)[]): RoutePreviewRun {
  return {
    strategy,
    unrouted: picks.filter((p) => !p).length,
    totals: [],
    steps: picks.map((p, i) => ({
      path: `/f${i}`,
      key: `f${i}`,
      status: p ? 307 : 503,
      ...(p ? { selected_node_id: p } : { message: "no edge holding this file is available" }),
      candidates: ["a", "b"].map((id) => cand(id, { selected: id === p, metrics: m({ in_flight: id === p ? 1 : 2, wrr_current: id === p ? 150 : 50 }) })),
    })),
  };
}

describe("route preview bursts", () => {
  it("gives a proxy zone custom paths and a neutral hint instead of a missing-files error", () => {
    expect(burstFor(false, "hot")).toBe("hot");
    expect(burstFor(false, "custom")).toBe("custom");
    expect(burstFor(true, "hot")).toBe("custom");
    expect(burstFor(true, "mixed")).toBe("custom");
    expect(burstHint(true, "hot")).toContain("A proxy zone has no file list");
    expect(burstHint(true, "hot")).not.toMatch(/no files yet|unavailable/);
    expect(burstHint(false, "mixed")).toBe("Requests cycle through the zone's files in a shuffled order.");
  });
  it("makes deterministic hot and mixed bursts within the limit", () => {
    const files = ["/a", "/b", "/c", "/d"];
    const hot = makeBurst("hot", files, 50, 7);
    expect(hot).toHaveLength(50);
    expect(makeBurst("hot", files, 50, 7)).toEqual(hot);
    expect(hot.filter((p) => p === "/a").length).toBeGreaterThan(30);
    const mixed = makeBurst("mixed", files, 10, 3);
    expect(mixed).toHaveLength(10);
    // Every file once per round.
    expect(new Set(mixed.slice(0, 4))).toEqual(new Set(files));
    expect(makeBurst("mixed", files, 500)).toHaveLength(100);
    expect(makeBurst("hot", [], 10)).toEqual([]);
    expect(makeBurst("hot", ["/only"], 3)).toEqual(["/only", "/only", "/only"]);
  });

  it("parses and checks custom paths like apiv1.ValidPreviewPath", () => {
    expect(parsePaths(" /a\n\nb/c \r\n")).toEqual(["/a", "/b/c"]);
    expect(pathsError([])).toMatch(/at least one/);
    expect(pathsError(Array.from({ length: 101 }, () => "/x"))).toMatch(/at most 100/);
    expect(pathsError(["/ok", "/bad path"])).toMatch(/^Line 2/);
    expect(pathsError(["/a#b"])).toMatch(/^Line 1/);
    expect(pathsError(["/ok?v=1"])).toBe("");
  });
});

describe("route preview replay", () => {
  it("tallies selections up to the current step", () => {
    const r = run("least_connections", ["a", "b", "a", null]);
    expect(tally(r, 0)).toEqual({ counts: {}, routed: 0, unrouted: 0 });
    expect(tally(r, 3)).toEqual({ counts: { a: 2, b: 1 }, routed: 3, unrouted: 0 });
    expect(tally(r, 4).unrouted).toBe(1);
    expect(sentBefore(r, 3, "a")).toBe(2);
  });

  it("lists every considered edge once, local first", () => {
    const p: RoutePreview = {
      schema: "eridian.route_preview/v1",
      zone_id: "zone_x",
      lookup_node_id: "node_l",
      generated_at: "2026-12-20T00:00:00Z",
      snapshot_revision: 1,
      runs: [
        {
          ...run("consistent_hash", ["b"]),
          steps: [{ path: "/x", status: 307, selected_node_id: "b", candidates: [cand("z", { fallback: true, eligible: false, reason: "fallback_not_needed" }), cand("b"), cand("a")] }],
        },
      ],
    };
    expect(previewEdges(p).map((e) => e.node_id)).toEqual(["a", "b", "z"]);
  });

  it("explains each strategy with the values it compared", () => {
    const lc = run("least_connections", ["b", "a"]);
    expect(whyText(lc, 1)).toMatch(/^a\.cdn\.test has the fewest requests in flight: 1 in flight over 1 other eligible edge\./);
    const wrr = run("weighted_round_robin", ["a"]);
    expect(whyText(wrr, 0)).toMatch(/highest round robin value: counter 50 \+ weight 100 = 150 .*pays the total weight 200/);
    const ch = run("consistent_hash", ["a"]);
    expect(whyText(ch, 0)).toMatch(/rendezvous score for f0: 0x8000000000000000/);
    const lu = run("least_utilization", ["a"]);
    expect(whyText(lu, 0)).toMatch(/lowest utilization: 0% of capacity \(0 MiB\/s of 100 MiB\/s\)/);
    const none = run("least_utilization", [null]);
    expect(whyText(none, 0)).toBe("No edge: clients get HTTP 503 (no edge holding this file is available).");
    expect(metricText("least_connections", m({ in_flight: 5 }), 2)).toBe("3 reported + 2 sent by this burst = 5 in flight");
  });

  it("describes rejected and drained candidates", () => {
    const r = run("least_connections", ["a"]);
    expect(candidateText(r, 0, cand("b", { eligible: false, drained: true, reason: "draining" }))).toBe("Drained for this preview");
    expect(candidateText(r, 0, cand("b", { eligible: false, reason: "file_not_held" }))).toBe("Edge does not hold the file");
    expect(candidateText(r, 0, cand("b", { eligible: false, reason: "not_serving", detail: "held" }))).toBe("Edge does not serve this service · held");
  });

  it("scales metric bars per strategy", () => {
    const all = [m({ in_flight: 2 }), m({ in_flight: 4 })];
    expect(metricBar("least_connections", all[0]!, all)).toBe(0.5);
    expect(metricBar("least_utilization", m({ utilization: 2 }), all)).toBe(1);
    expect(metricBar("consistent_hash", m({ hash_score: "ffff000000000000" }), all)).toBe(1);
  });
});
