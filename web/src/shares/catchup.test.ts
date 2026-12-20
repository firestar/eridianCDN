import { describe, expect, it } from "vitest";
import type { CatchupMember, ShareCatchupStatus } from "../api/shares";
import {
  behindText,
  catchupPercent,
  catchupPollMs,
  catchupSummary,
  filterCatchup,
  percentOf,
  reconnectText,
  remainingText,
  stagedText,
  statusCounts,
  transferPercent,
  versionsText,
} from "./catchup";

const row = (over: Partial<CatchupMember>): CatchupMember => ({
  node_id: "node_a",
  name: "edge-a",
  share_id: "share_1",
  share_name: "web",
  role: "receive_only",
  connectivity: "online",
  state: "active",
  status: "caught_up",
  versions_behind: 0,
  will_skip: 0,
  progress: 1,
  ...over,
});

describe("catch-up model", () => {
  it("never shows 100% before the work is done", () => {
    expect(percentOf(0)).toBe(0);
    expect(percentOf(0.999)).toBe(99);
    expect(percentOf(1)).toBe(100);
    expect(percentOf(Number.NaN)).toBe(0);
    expect(transferPercent({ path: "x", size: 3, chunks: 3, chunks_done: 2, bytes_done: 2, started_at: "" })).toBe(66);
    expect(transferPercent({ path: "x", size: 0, chunks: 0, chunks_done: 0, bytes_done: 0, started_at: "" })).toBe(0);
  });

  it("describes what is left to fetch", () => {
    expect(remainingText(row({ catchup: { files: 0, bytes: 0, chunks: 0, received_chunks: 4 } }))).toBe("Nothing to fetch");
    expect(remainingText(row({ status: "behind", catchup: { files: 2, bytes: 3 << 20, chunks: 1, received_chunks: 0 } }))).toBe("2 files · 3.0 MiB · 1 chunk");
    expect(remainingText(row({ status: "behind", catchup: { files: 1, bytes: 10, chunks: 1, received_chunks: 0, partial: true } }))).toMatch(/^at least 1 file/);
    expect(remainingText(row({ status: "sending", role: "send_only" }))).toMatch(/never fetches/);
    expect(remainingText(row({ status: "unknown" }))).toBe("Waiting for its first report");
    expect(remainingText(row({ status: "offline", connectivity: "offline" }))).toMatch(/No figures/);
    expect(remainingText(row({ status: "offline", catchup: { files: 0, bytes: 0, chunks: 0, received_chunks: 0 } }))).toBe("Nothing left from before it went away");
  });

  it("does not claim done at the start of a burst (syncing, stale figures)", () => {
    const t = { path: "a", size: 10, chunks: 4, chunks_done: 1, bytes_done: 1, started_at: "" };
    const burst = row({ status: "syncing", progress: 1, catchup: { files: 0, bytes: 0, chunks: 0, received_chunks: 0, active: [t] } });
    expect(remainingText(burst)).toBe("Fetching 1 file · totals at the next report");
    expect(remainingText(row({ status: "syncing", catchup: { files: 0, bytes: 0, chunks: 0, received_chunks: 0 } }))).toBe("Fetching · totals at the next report");
    expect(catchupPercent(burst)).toBe(99);
    expect(catchupPercent(row({}))).toBe(100);
    expect(behindText(row({ versions_behind: 5, will_skip: 3 }))).toBe("5 changes behind · 3 to skip");
    expect(behindText(row({}))).toBe("");
  });

  it("does not claim done for a behind row without file totals", () => {
    const behind = row({ status: "behind", versions_behind: 3, progress: 1, catchup: { files: 0, bytes: 0, chunks: 0, received_chunks: 0 } });
    expect(remainingText(behind)).toBe("3 changes to fetch · totals at the next report");
    expect(remainingText(behind)).not.toMatch(/Nothing to fetch/);
    expect(catchupPercent(behind)).toBe(99);
    expect(catchupPercent({ ...behind, progress: 0 })).toBe(0);
  });

  it("says staged chunks survive a cut and versions are skipped", () => {
    const r = row({ status: "offline", connectivity: "offline", versions_behind: 5, will_skip: 3,
      catchup: { files: 1, bytes: 4 << 20, chunks: 1, staged_chunks: 2, staged_bytes: 8 << 20, received_chunks: 0, skipped_versions: 2 },
      changed_since_seen: { files: 2, bytes: 1024, paths: ["notes.txt", "video.bin"] } });
    expect(stagedText(r)).toBe("2 chunks staged (8.0 MiB) — kept and resumed, not fetched again");
    expect(versionsText(r)).toBe("5 changes behind its sources · 3 intermediate versions will be skipped · 2 intermediate versions skipped so far");
    expect(reconnectText(r)).toBe(
      "On reconnect: 1 file (4.0 MiB) still to fetch · at least 2 files (1.0 KiB) changed since it was last seen · 2 staged chunks resumed · 3 intermediate versions skipped — only current versions are fetched.",
    );
    expect(reconnectText(row({}))).toBe("");
    expect(reconnectText(row({ status: "offline" }))).toBe("On reconnect: nothing known to fetch.");
    expect(stagedText(row({}))).toBe("");
    expect(versionsText(row({}))).toBe("");
  });

  it("polls fast only while a server syncs", () => {
    expect(catchupPollMs(undefined)).toBe(10_000);
    expect(catchupPollMs([row({}), row({ status: "syncing" })])).toBe(3_000);
  });

  it("filters by name, ID, share and status; counts statuses", () => {
    const rows = [row({}), row({ node_id: "node_b", name: "edge-b", status: "offline" }), row({ node_id: "node_c", name: "origin", status: "sending", share_name: "docs" })];
    expect(filterCatchup(rows, "EDGE", "").map((r) => r.node_id)).toEqual(["node_a", "node_b"]);
    expect(filterCatchup(rows, "", "offline").map((r) => r.node_id)).toEqual(["node_b"]);
    expect(filterCatchup(rows, "node_c", "").length).toBe(1);
    expect(filterCatchup(rows, "docs", "").length).toBe(1);
    const c = statusCounts(rows);
    expect(c.caught_up).toBe(1);
    expect(c.offline).toBe(1);
    expect(c.sending).toBe(1);
    expect(c.syncing).toBe(0);
  });

  it("summarizes a share", () => {
    const doc: ShareCatchupStatus = {
      schema: "eridian.share_catchup/v1",
      share_id: "share_1",
      share_name: "web",
      generated_at: "",
      total: 3,
      items: [],
      sources: [],
      totals: { members: 3, online: 2, offline: 1, caught_up: 1, syncing: 1, behind: 0, files: 3, bytes: 2 * 1024 ** 3, chunks: 8, staged_bytes: 0, versions_behind: 5 },
    };
    expect(catchupSummary(doc)).toBe("1 of 3 servers caught up · 1 syncing · 1 offline · 2.0 GiB to fetch");
  });
});
