import { describe, expect, it } from "vitest";
import { actionInfo, ago, inventoryLink, normFingerprint, parseQuery, queryString, type Sel } from "./common";

const node = (over: Partial<Sel> = {}): Sel => ({
  id: "node_x",
  revision: 3,
  fingerprint: "sha256:" + "ab".repeat(32),
  name: "sfo-edge-001",
  hostname: "sfo-edge-001",
  membership: "approved",
  delivery: "held",
  maintenance: false,
  ...over,
});

describe("fleet filters", () => {
  it("round-trips only known filter keys", () => {
    const q = parseQuery("site=site_a&q=sfo&from=evil&maintenance=true&delivery=");
    expect(q).toEqual({ site: "site_a", q: "sfo", maintenance: "true" });
    expect(queryString(q)).toBe("?q=sfo&site=site_a&maintenance=true");
    expect(queryString({})).toBe("");
    expect(inventoryLink({ membership: "pending" })).toBe("/servers?membership=pending#inventory");
  });
});

describe("bulk action eligibility", () => {
  it("previews the server's rules", () => {
    expect(actionInfo.approve!.eligible(node({ membership: "pending" }))).toBe(true);
    expect(actionInfo.approve!.eligible(node())).toBe(false);
    expect(actionInfo.release!.eligible(node())).toBe(true);
    expect(actionInfo.release!.eligible(node({ membership: "pending" }))).toBe(false);
    expect(actionInfo.drain!.eligible(node({ delivery: "active" }))).toBe(true);
    expect(actionInfo.drain!.eligible(node())).toBe(false);
    expect(actionInfo.decommission!.eligible(node({ delivery: "active" }))).toBe(false);
    expect(actionInfo.decommission!.eligible(node({ membership: "revoked" }))).toBe(true);
    expect(actionInfo.decommission!.eligible(node({ membership: "decommissioned" }))).toBe(false);
    expect(actionInfo.set_site!.eligible(node({ membership: "revoked" }))).toBe(false);
    expect(actionInfo.maintenance_off!.eligible(node({ maintenance: true }))).toBe(true);
  });

  it("normalizes fingerprints like the API", () => {
    expect(normFingerprint("  SHA256:ABCD ")).toBe("abcd");
    expect(normFingerprint("abcd")).toBe("abcd");
  });

  it("formats relative times", () => {
    const now = Date.parse("2026-12-18T10:00:00Z");
    expect(ago("2026-12-18T09:59:30Z", now)).toBe("30s ago");
    expect(ago("2026-12-18T09:50:00Z", now)).toBe("10 min ago");
    expect(ago("2026-12-18T07:00:00Z", now)).toBe("3 h ago");
  });
});
