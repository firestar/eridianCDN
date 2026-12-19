import { describe, expect, it } from "vitest";
import { navEntries, search, type SearchEntry } from "./search";

describe("search", () => {
  const entries = navEntries();

  it("finds sections by title prefix first", () => {
    const hits = search("ser", entries);
    expect(hits[0]?.entry.id).toBe("servers");
  });

  it("matches keywords and areas", () => {
    expect(search("tls", entries).map((h) => h.entry.id)).toContain("delivery.domains");
    expect(search("invite", entries).map((h) => h.entry.id)).toContain("servers.enrollment");
  });

  it("requires every term", () => {
    const ids = search("cloud accounts", entries).map((h) => h.entry.id);
    expect(ids[0]).toBe("accounts.cloud");
    expect(search("cloud zzz", entries)).toHaveLength(0);
  });

  it("is case and accent insensitive and ignores blank queries", () => {
    expect(search("ZÓNES", entries)[0]?.entry.id).toBe("zones");
    expect(search("zone routing", entries)[0]?.entry.path).toBe("/zones#zones");
    expect(search("   ", entries)).toHaveLength(0);
  });

  it("treats regex characters literally", () => {
    expect(() => search("a(b", entries)).not.toThrow();
  });

  it("stays fast for 600 entries", () => {
    const many: SearchEntry[] = Array.from({ length: 600 }, (_, i) => ({
      id: `node_${i}`,
      title: `edge-${String(i).padStart(3, "0")}.sfo`,
      context: "Servers",
      path: `/servers/node_${i}`,
      keywords: ["sfo", `rack-${i % 20}`],
    }));
    const t0 = performance.now();
    const hits = search("edge-04", many, 50);
    expect(performance.now() - t0).toBeLessThan(50);
    expect(hits).toHaveLength(10);
    expect(hits[0]?.entry.title).toBe("edge-040.sfo");
  });
});
