import { describe, expect, it } from "vitest";
import { ApiClient } from "../api/client";
import { shareApi, type PlacementNode, type PlacementStatus, type SharePolicy } from "../api/shares";
import type { ShareMember } from "../api/types";
import {
  formatBytes,
  formToPolicy,
  normalizePlacement,
  parseExclusions,
  pathHint,
  planMovement,
  planPathChanges,
  resolvePath,
  settleLimited,
  placementSummary,
  policyToForm,
  repairProgress,
  samePlacement,
  scheduleSummary,
  validShareName,
  zoneHealth,
} from "./model";

const policy = (over: Partial<SharePolicy> = {}): SharePolicy => ({
  schedule: { mode: "continuous" },
  bandwidth: {},
  retention: { days: 14, versions: 10 },
  ...over,
});

const node = (id: string, over: Partial<PlacementNode> = {}): PlacementNode => ({
  node_id: id,
  name: id,
  role: "receive_only",
  state: "active",
  eligible: true,
  expected_bytes: 0,
  files: 0,
  bytes: 0,
  pending: 0,
  surplus: 0,
  ...over,
});

const status = (nodes: PlacementNode[], over: Partial<PlacementStatus> = {}): PlacementStatus => ({
  schema: "eridian.share_placement/v1",
  share_id: "share_x",
  mode: "full",
  placement: { copies: 0 },
  logical_bytes: 1000,
  logical_files: 10,
  full_bytes: 1000 * nodes.length,
  planned_bytes: nodes.reduce((n, x) => n + x.expected_bytes, 0),
  under_replicated: false,
  insufficient_zones: 0,
  over_capacity_nodes: 0,
  pending: 0,
  surplus: 0,
  zones: [
    {
      site_id: "site_a",
      site_name: "SFO",
      members: nodes.length,
      eligible: nodes.filter((n) => n.eligible).length,
      available: nodes.filter((n) => n.eligible && !n.lost).length,
      lost: nodes.filter((n) => n.lost).length,
      copies: 2,
      effective_copies: 2,
      planned_bytes: 0,
      nodes,
    },
  ],
  generated_at: "2026-12-18T10:00:00Z",
  ...over,
});

describe("formatting", () => {
  it("formats bytes in binary units", () => {
    expect(formatBytes(0)).toBe("0 B");
    expect(formatBytes(512)).toBe("512 B");
    expect(formatBytes(1536)).toBe("1.5 KiB");
    expect(formatBytes(10 * 1024 ** 3)).toBe("10 GiB");
  });
  it("summarizes schedules and placement", () => {
    expect(scheduleSummary(policy())).toBe("Continuous");
    expect(scheduleSummary(policy({ schedule: { mode: "windows", windows: [{ days: ["mon"], start: "22:00", end: "06:00" }] } }))).toBe("mon 22:00–06:00 UTC");
    expect(placementSummary(undefined)).toBe("Full replication");
    expect(placementSummary({ copies: 2, site_ids: ["site_a"] })).toBe("2 copies per site · 1 site");
  });
});

describe("policy form", () => {
  it("round-trips a policy and keeps placement", () => {
    const p = policy({
      schedule: { mode: "windows", windows: [{ days: ["mon", "fri"], start: "22:00", end: "06:00" }] },
      bandwidth: { per_transfer_bytes_per_second: 10 * 1024 * 1024, per_node_bytes_per_second: 80 * 1024 * 1024 },
      exclusions: ["*.tmp", "/build/"],
      placement: { copies: 2 },
    });
    const f = policyToForm(p);
    expect(f.perTransfer).toBe("10");
    expect(f.exclusions).toBe("*.tmp\n/build/");
    const { policy: back, errors } = formToPolicy(f, p);
    expect(errors).toEqual({});
    expect(back).toEqual(p);
  });
  it("reports errors the controller would reject", () => {
    const f = policyToForm(policy());
    f.mode = "windows";
    expect(formToPolicy(f, policy()).errors.windows).toBeTruthy();
    f.windows = [{ days: [], start: "00:00", end: "24:00" }];
    expect(formToPolicy(f, policy()).errors.windows).toMatch(/full day/);
    f.windows = [{ days: [], start: "01:00", end: "02:00" }];
    f.perTransfer = "0.01"; // below 64 KiB/s
    f.retentionDays = "5000";
    const r = formToPolicy(f, policy());
    expect(r.errors.windows).toBeUndefined();
    expect(r.errors.perTransfer).toBeTruthy();
    expect(r.errors.retentionDays).toBeTruthy();
    f.perTransfer = "20";
    f.perNode = "10";
    expect(formToPolicy(f, policy()).errors.perTransfer).toMatch(/per-server/);
  });
  it("drops all-days and duplicate exclusions", () => {
    const f = policyToForm(policy());
    f.mode = "windows";
    f.windows = [{ days: ["sun", "mon", "tue", "wed", "thu", "fri", "sat"], start: "01:00", end: "02:00" }];
    expect(formToPolicy(f, policy()).policy.schedule.windows).toEqual([{ start: "01:00", end: "02:00" }]);
    expect(parseExclusions(" *.tmp \n\n*.tmp\nlogs/")).toEqual(["*.tmp", "logs/"]);
  });
});

describe("placement figures", () => {
  it("normalizes placement for comparison", () => {
    expect(normalizePlacement({ copies: 0, site_ids: [], group_ids: [] })).toBeNull();
    expect(normalizePlacement({ copies: 1, site_ids: ["b", "a", "a"] })).toEqual({ copies: 1, site_ids: ["a", "b"] });
    expect(samePlacement(null, { copies: 0 })).toBe(true);
    expect(samePlacement({ copies: 1 }, { copies: 2 })).toBe(false);
  });
  it("measures repair progress on available eligible members only", () => {
    const st = status([
      node("a", { expected_bytes: 100, bytes: 100 }),
      node("b", { expected_bytes: 100, bytes: 40, pending: 3 }),
      node("c", { expected_bytes: 100, bytes: 0, lost: true, lost_reason: "offline" }),
      node("d", { eligible: false, bytes: 500, surplus: 2 }),
    ]);
    const r = repairProgress(st);
    expect(r).toMatchObject({ expected: 200, held: 140, pending: 3, repairing: 1, surplus: 2, progress: 70 });
    expect(zoneHealth(st.zones[0]!)).toBe("repairing");
  });
  it("computes planned movement between status and plan", () => {
    const cur = status([node("a", { expected_bytes: 1000 }), node("b", { expected_bytes: 1000 }), node("c", { expected_bytes: 1000 })]);
    const plan = status([node("a", { expected_bytes: 700 }), node("b", { expected_bytes: 600 }), node("c", { expected_bytes: 0, eligible: false })], {
      mode: "hashed",
      placement: { copies: 1 },
    });
    const m = planMovement(cur, plan);
    expect(m.inbound).toBe(0);
    expect(m.freed).toBe(1700);
    expect(m.plannedBefore).toBe(3000);
    expect(m.plannedAfter).toBe(1300);
    expect(m.rows.map((r) => [r.node_id, r.delta, r.eligibility])).toEqual([
      ["c", -1000, "loses"],
      ["b", -400, "same"],
      ["a", -300, "same"],
    ]);
  });
});

describe("validation hints", () => {
  it("checks names and paths like api/v1", () => {
    expect(validShareName("web-assets_2")).toBe(true);
    expect(validShareName("2web")).toBe(false);
    expect(pathHint("linux", "/srv/x")).toBeUndefined();
    expect(pathHint("linux", "srv/x")).toContain("/srv/eridian/");
    expect(pathHint("windows", "D:\\Sync\\x")).toBeUndefined();
    expect(pathHint("windows", "\\\\server\\x")).toBeTruthy();
  });
});

describe("bulk path changes", () => {
  const mem = (node_id: string, os: string, path: string, revision = 3): ShareMember => ({
    schema: "eridian.share_member/v1",
    share_id: "share_1",
    node_id,
    role: "read_write",
    path,
    os,
    paused: false,
    revision,
  });
  const info = (id: string) => ({ name: { n1: "edge a", n2: "win-b", n3: "c" }[id] ?? id, site: id === "n1" ? "Frankfurt 1" : "" });

  it("resolves templates to safe segments", () => {
    expect(resolvePath(" /srv/{site}/{server} ", "edge a", "Frankfurt 1")).toBe("/srv/Frankfurt-1/edge-a");
    expect(resolvePath("/srv/{site}", "x", "")).toBe("/srv/none");
    expect(resolvePath("/srv/{server}", "../..", "")).toBe("/srv/..-..");
  });

  it("plans per-OS changes, skips unchanged and empty templates, flags bad folders", () => {
    const ms = [mem("n1", "linux", "/old", 7), mem("n2", "windows", "D:\\old"), mem("n3", "linux", "/srv/c")];
    const p = planPathChanges(ms, { linux: "/srv/{server}", windows: "" }, info);
    expect(p).toEqual([{ node_id: "n1", name: "edge a", os: "linux", from: "/old", to: "/srv/edge-a", revision: 7 }]);
    const w = planPathChanges(ms, { linux: "", windows: "srv\\{server}" }, info);
    expect(w).toHaveLength(1);
    expect(w[0]!.hint).toBeTruthy();
  });

  it("settles every item with bounded concurrency", async () => {
    let live = 0;
    let peak = 0;
    const res = await settleLimited([1, 2, 3, 4, 5, 6], 2, async (n) => {
      live++;
      peak = Math.max(peak, live);
      await new Promise((r) => setTimeout(r, 1));
      live--;
      if (n % 3 === 0) throw new Error(`bad ${n}`);
      return n * 10;
    });
    expect(peak).toBe(2);
    expect(res.map((r) => r.status)).toEqual(["fulfilled", "fulfilled", "rejected", "fulfilled", "fulfilled", "rejected"]);
    expect(res[1]).toEqual({ status: "fulfilled", value: 20 });
  });
});

describe("share API client", () => {
  it("sends schemas, If-Match and the placement plan body", async () => {
    const calls: { url: string; init: RequestInit }[] = [];
    const fetch = async (url: RequestInfo | URL, init?: RequestInit) => {
      calls.push({ url: String(url), init: init ?? {} });
      const schema = String(url).endsWith("/plan") ? "eridian.share_placement/v1" : "eridian.share/v1";
      return new Response(JSON.stringify({ schema }), { status: 200, headers: { "Content-Type": "application/json" } });
    };
    const c = shareApi(new ApiClient({ fetch: fetch as typeof globalThis.fetch }));
    await c.update("share_1", 4, { name: "web", policy: policy() });
    await c.plan("share_1", { copies: 2 });
    await c.plan("share_1", null);
    expect(calls[0]!.init.method).toBe("PUT");
    expect((calls[0]!.init.headers as Record<string, string>)["If-Match"]).toBe('"4"');
    expect(JSON.parse(String(calls[0]!.init.body))).toMatchObject({ schema: "eridian.share_request/v1", name: "web" });
    expect(JSON.parse(String(calls[1]!.init.body))).toEqual({ schema: "eridian.placement_plan_request/v1", placement: { copies: 2 } });
    expect(JSON.parse(String(calls[2]!.init.body))).toEqual({ schema: "eridian.placement_plan_request/v1" });
  });

describe("bulk folder PUT", () => {
  it("sends each member's revision as If-Match and surfaces revision_mismatch", async () => {
    const seen: (string | undefined)[] = [];
    const fetch = async (_url: RequestInfo | URL, init?: RequestInit) => {
      const im = (init?.headers as Record<string, string>)["If-Match"];
      seen.push(im);
      if (im === '"2"') return new Response(JSON.stringify({ code: "revision_mismatch", message: "stale" }), { status: 412, headers: { "Content-Type": "application/json" } });
      return new Response(JSON.stringify({ schema: "eridian.share_member/v1" }), { status: 200, headers: { "Content-Type": "application/json" } });
    };
    const c = shareApi(new ApiClient({ fetch: fetch as typeof globalThis.fetch }));
    const res = await settleLimited([{ n: "node_a", r: 5 }, { n: "node_b", r: 2 }], 4, (x) => c.putMember("share_1", x.n, x.r, { role: "read_write", path: "/x" }));
    expect(seen.sort()).toEqual(['"2"', '"5"']);
    expect(res[0]!.status).toBe("fulfilled");
    expect(res[1]!.status).toBe("rejected");
    expect((res[1] as PromiseRejectedResult).reason).toMatchObject({ code: "revision_mismatch" });
  });
});
});
