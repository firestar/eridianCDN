import { describe, expect, it } from "vitest";
import type { Customer, EffectivePermissions, MeridianEvent, Service } from "../api/types";
import { groupSecret } from "./MyAccount";
import {
  browserOf,
  customerImpact,
  describeEvent,
  formatBytes,
  overAdvisory,
  parseDomains,
  permissionDiff,
  recentPeriods,
  stateInfo,
  suspensionImpact,
} from "./model";

const svc = (id: string, domains: string[], share: string, customer = "cust_a"): Service => ({
  schema: "meridian.service/v1",
  id,
  name: id,
  domains,
  path_prefix: "/",
  customer_id: customer,
  origin: { share_id: share },
  policy_ttl_seconds: 600,
  revision: 1,
});

const cust = (over: Partial<Customer> = {}): Customer => ({
  schema: "meridian.customer/v1",
  id: "cust_a",
  name: "Alpha",
  email: "ops@alpha.test",
  domains: ["alpha.test"],
  share_ids: ["shr_a"],
  quota: { requests: 1000, bytes: 0, action: "advisory" },
  suspended: false,
  revision: 3,
  state: "active",
  usage: { schema: "meridian.customer_usage/v1", customer_id: "cust_a", period: "2026-12", start: "", end: "", requests: 500, bytes: 10 },
  ...over,
});

describe("formatting", () => {
  it("formats decimal bytes and periods", () => {
    expect(formatBytes(0)).toBe("0 B");
    expect(formatBytes(1500)).toBe("1.50 KB");
    expect(formatBytes(42e9)).toBe("42.0 GB");
    expect(recentPeriods(new Date(Date.UTC(2026, 0, 15)), 3)).toEqual(["2026-01", "2025-12", "2025-11"]);
    expect(parseDomains("Alpha.test\n www.alpha.test., alpha.test")).toEqual(["alpha.test", "www.alpha.test"]);
    expect(groupSecret("ABCDEFGHIJ")).toBe("ABCD EFGH IJ");
    expect(browserOf("Mozilla/5.0 (X11; Linux x86_64) Chrome/140.0 Safari/537.36")).toBe("Chrome on Linux");
  });
});

describe("customer state and impact", () => {
  it("labels suspension and advisory overage", () => {
    expect(stateInfo(cust({ state: "suspended", suspended: true })).label).toBe("Suspended");
    expect(stateInfo(cust({ state: "over_quota" })).tone).toBe("bad");
    expect(overAdvisory(cust({ usage: { ...cust().usage!, requests: 2000 } }))).toBe(true);
    expect(overAdvisory(cust({ quota: { requests: 1000, bytes: 0, action: "suspend" }, usage: { ...cust().usage!, requests: 2000 } }))).toBe(false);
  });

  it("blocks dropping a claim or share an owned service still uses", () => {
    const owned = [svc("svc_1", ["cdn.alpha.test"], "shr_a")];
    const next = { name: "Alpha", email: "ops@alpha.test", domains: [], share_ids: [], quota: cust().quota };
    const imp = customerImpact(cust(), next, owned);
    expect(imp.blockers).toHaveLength(2);
    expect(imp.blockers[0]).toContain("svc_1");
    // A narrower claim that still covers the service is fine.
    const narrower = customerImpact(cust(), { ...next, domains: ["cdn.alpha.test"], share_ids: ["shr_a"] }, owned);
    expect(narrower.blockers).toEqual([]);
  });

  it("explains quota changes against current usage", () => {
    const owned = [svc("svc_1", ["cdn.alpha.test"], "shr_a")];
    const base = { name: "Alpha", email: "ops@alpha.test", domains: ["alpha.test"], share_ids: ["shr_a"] };
    const stop = customerImpact(cust(), { ...base, quota: { requests: 100, bytes: 0, action: "suspend" } }, owned);
    expect(stop.lines[0]).toContain("stop serving");
    const resume = customerImpact(cust({ state: "over_quota", quota: { requests: 100, bytes: 0, action: "suspend" } }), { ...base, quota: { requests: 0, bytes: 0, action: "suspend" } }, owned);
    expect(resume.lines[0]).toContain("resumes");
    expect(customerImpact(cust(), { ...base, quota: cust().quota }, owned)).toMatchObject({ changed: false });
  });

  it("lists affected services on suspend and quota holds on resume", () => {
    const owned = [svc("svc_1", ["cdn.alpha.test"], "shr_a")];
    const s = suspensionImpact(cust(), owned, true);
    expect(s[0]).toContain("1 owned service");
    expect(s[0]).toContain("10 min");
    const r = suspensionImpact(cust({ suspended: true, quota: { requests: 100, bytes: 0, action: "suspend" } }), owned, false);
    expect(r.at(-1)).toContain("stays stopped");
  });
});

describe("permissions and history", () => {
  const eff = (granted: string[]): EffectivePermissions => ({
    schema: "meridian.effective_permissions/v1",
    user_id: "usr_x",
    role: "operator",
    status: "active",
    scope: "infrastructure",
    granted: granted.map((permission) => ({ permission, scope: "all" })),
    denied: [],
  });
  it("diffs grants", () => {
    expect(permissionDiff(eff(["cluster.read", "cluster.edit"]), eff(["cluster.read", "audit.read"]))).toEqual({
      gained: ["audit.read"],
      lost: ["cluster.edit"],
    });
  });
  it("describes access events", () => {
    const ev = (type: string, data: Record<string, unknown>): MeridianEvent => ({
      schema: "meridian.event/v1",
      id: "evt_1",
      seq: 1,
      time: "2026-12-18T00:00:00Z",
      type,
      source: { role: "controller" },
      actor: { kind: "user", id: "usr_x" },
      subject: { kind: "user", id: "usr_x" },
      data,
    });
    expect(describeEvent(ev("access.denied", { reason: "out_of_scope", kind: "customer", resource_id: "cust_b", client_ip: "10.0.0.1" })).detail).toContain(
      "outside customer scope (customer cust_b)",
    );
    expect(describeEvent(ev("user.updated", { mfa: "enabled" })).title).toBe("MFA enabled");
    expect(describeEvent(ev("user.updated", { role: { from: "viewer", to: "operator" } })).detail).toContain("role viewer → operator");
  });
});
