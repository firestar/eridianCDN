import { describe, expect, it } from "vitest";
import { ApiClient } from "../api/client";
import { shareApi, type FileVersion, type NodeFileVersion, type VersionDecision } from "../api/shares";
import { compareVectors, explainDecision, referenceIndex, relationTo, shortHash, utcTime, vectorEntries, vectorText } from "./versions";

const names: Record<string, string> = { node_osl: "osl-01", node_lis: "lis-02" };
const nameOf = (id: string) => names[id] ?? id;
const fv = (hash: string, version: Record<string, number>, extra: Partial<FileVersion> = {}): FileVersion => ({ path: "fares.csv", kind: "file", hash, version, ...extra });

describe("version vectors", () => {
  it("orders like the Go Compare", () => {
    expect(compareVectors({}, {})).toBe("equal");
    expect(compareVectors({ a: 1 }, { a: 2 })).toBe("before");
    expect(compareVectors({ a: 2, b: 1 }, { a: 2 })).toBe("after");
    expect(compareVectors({ a: 2 }, { a: 1, b: 1 })).toBe("concurrent");
    expect(compareVectors({ a: 0 }, undefined)).toBe("equal");
  });

  it("relates copies: equal, ancestor, newer, concurrent (equal vectors, other content)", () => {
    const ref = fv("sha256:aa", { node_osl: 2 });
    expect(relationTo(fv("sha256:aa", { node_osl: 2 }), ref)).toBe("same");
    expect(relationTo(fv("sha256:00", { node_osl: 1 }), ref)).toBe("ancestor");
    expect(relationTo(fv("sha256:bb", { node_osl: 2, node_lis: 1 }), ref)).toBe("newer");
    expect(relationTo(fv("sha256:bb", { node_osl: 1, node_lis: 1 }), ref)).toBe("concurrent");
    expect(relationTo(fv("sha256:bb", { node_osl: 2 }), ref)).toBe("concurrent");
    expect(relationTo(fv("", { node_osl: 2 }, { deleted: true }), fv("", { node_osl: 2 }, { deleted: true }))).toBe("same");
  });

  it("names vector entries by server", () => {
    expect(vectorEntries({ node_osl: 3, node_lis: 2, node_x: 0 }, nameOf).map((e) => e.name)).toEqual(["lis-02", "osl-01"]);
    expect(vectorText({ node_osl: 3, node_lis: 2 }, nameOf)).toBe("lis-02:2 · osl-01:3");
    expect(vectorText(undefined, nameOf)).toBe("empty");
  });

  it("picks the newest copy as the reference", () => {
    const c = (relation: NodeFileVersion["relation"]): NodeFileVersion => ({ ...fv("h", {}), node_id: relation, relation });
    expect(referenceIndex([c("ancestor"), c("latest")])).toBe(1);
    expect(referenceIndex([c("ancestor"), c("concurrent")])).toBe(1);
    expect(referenceIndex([])).toBe(0);
  });

  it("formats hashes and times", () => {
    expect(shortHash("sha256:abcdef1234567890")).toBe("abcdef12");
    expect(utcTime("2026-04-12T09:14:37Z")).toBe("2026-04-12 09:14:37 UTC");
    expect(utcTime(undefined)).toBe("—");
  });
});

describe("rule explanations", () => {
  const base: VersionDecision = { rule: "follows", at: "2026-04-12T09:15:00Z", peer_node_id: "node_osl", local: { node_osl: 1 }, peer: { node_osl: 2 } };

  it("explains each playground rule with server names", () => {
    expect(explainDecision(base, "node_lis", nameOf).title).toBe("No conflict: one version followed the other.");
    expect(explainDecision({ ...base, peer_deleted: true }, "node_lis", nameOf).title).toBe("Deletion propagated.");
    const conflict = explainDecision(
      { ...base, rule: "conflict", winner_by: "later_mtime", local: { node_osl: 1, node_lis: 1 }, peer_mtime: "2026-04-12T09:15:51Z", local_mtime: "2026-04-12T09:15:14Z" },
      "node_lis",
      nameOf,
      "fares.conflict-20260412-091514-1a2b3c4d.csv",
    );
    expect(conflict.title).toBe("Concurrent edits: both versions kept.");
    expect(conflict.body).toContain("the later saved file wins (2026-04-12 09:15:51 UTC vs 2026-04-12 09:15:14 UTC)");
    expect(conflict.body).toContain("osl-01's version stays at the path");
    expect(conflict.body).toContain("lis-02 first kept its own version as fares.conflict-20260412-091514-1a2b3c4d.csv");
    const ebd = explainDecision({ ...base, rule: "edit_beats_delete", winner_by: "content_over_delete", local_deleted: true }, "node_lis", nameOf);
    expect(ebd.title).toBe("The edit beat the deletion.");
    expect(ebd.body).toContain("lis-02 took the file back from osl-01");
    expect(explainDecision({ ...base, rule: "merged" }, "node_lis", nameOf).title).toBe("Same change twice: histories merged.");
    expect(explainDecision({ ...base, rule: "mirror" }, "node_lis", nameOf).body).toContain("receive-only");
    expect(explainDecision({ rule: "restored", at: base.at }, "node_lis", nameOf).title).toBe("Replaced by a restore or resolution.");
    expect(explainDecision({ ...base, local: undefined }, "node_lis", nameOf).title).toBe("New file taken.");
  });
});

describe("share files API", () => {
  it("asks for one path and checks the schema", async () => {
    const urls: string[] = [];
    const fetch = async (url: RequestInfo | URL) => {
      urls.push(String(url));
      return new Response(JSON.stringify({ schema: "eridian.share_files/v1", share_id: "share_1", total: 0, items: [], reporting: 0 }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    };
    const c = shareApi(new ApiClient({ fetch: fetch as typeof globalThis.fetch }));
    await c.files("share_1");
    const one = await c.files("share_1", "docs/fares.csv");
    expect(urls[0]).toMatch(/\/api\/v1\/shares\/share_1\/files$/);
    expect(urls[1]).toContain("path=docs%2Ffares.csv");
    expect(one.items).toEqual([]);
  });
});
