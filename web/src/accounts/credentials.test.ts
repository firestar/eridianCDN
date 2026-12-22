import { describe, expect, it } from "vitest";
import type { APICredential, EridianEvent } from "../api/types";
import {
  MAX_ACTIVE,
  accountImpact,
  activeCount,
  defaultGrants,
  dormant,
  expiringSoon,
  grantableFor,
  lastUse,
  revokeImpact,
  rotateImpact,
  stateText,
  stateTone,
  writes,
} from "./credentials";
import { describeEvent, permissionLabel } from "./model";

const cred = (over: Partial<APICredential>): APICredential => ({
  schema: "eridian.api_credential/v1",
  id: "apic_x",
  user_id: "usr_x",
  name: "CI",
  permissions: ["cluster.read", "cluster.edit"],
  effective_permissions: ["cluster.read", "cluster.edit"],
  hint: "abcd",
  state: "active",
  created_at: "2026-12-18T10:00:00Z",
  expires_at: "2027-03-18T10:00:00Z",
  ...over,
});

describe("API credential helpers", () => {
  it("offers only grantable permissions the caller holds", () => {
    const owner = ["audit.read", "team.read", "team.manage", "cluster.read", "cluster.edit", "setup.manage", "service.read"];
    expect(grantableFor(owner)).toEqual(["audit.read", "team.read", "cluster.read", "cluster.edit", "service.read"]);
    expect(defaultGrants(owner)).toEqual(["audit.read", "team.read", "cluster.read", "service.read"]);
    expect(defaultGrants(["customer.read", "service.read", "service.edit"])).toEqual(["customer.read", "service.read"]);
    expect(grantableFor(undefined)).toEqual([]);
  });
  it("offers share file contents but never selects it by default", () => {
    const operator = ["audit.read", "team.read", "cluster.read", "cluster.edit", "service.read", "credentials.secret_write", "share_content.read"];
    expect(grantableFor(operator)).toContain("share_content.read");
    expect(defaultGrants(operator)).toEqual(["audit.read", "team.read", "cluster.read", "service.read"]);
    expect(grantableFor(["audit.read", "cluster.read"])).not.toContain("share_content.read");
    expect(writes(["cluster.read", "share_content.read"])).toBe(false);
    expect(permissionLabel("share_content.read")).toBe("Read the contents of share files");
  });
  it("flags write grants and dormant grants", () => {
    expect(writes(["cluster.read"])).toBe(false);
    expect(writes(["cluster.read", "service.edit"])).toBe(true);
    expect(dormant(cred({ effective_permissions: ["cluster.read"] }))).toEqual(["cluster.edit"]);
    expect(dormant(cred({ state: "revoked", effective_permissions: [] }))).toEqual([]);
  });
  it("words states", () => {
    expect(stateTone("active")).toBe("good");
    expect(stateTone("expired")).toBe("warn");
    expect(stateText(cred({ state: "revoked", revoke_reason: "user_disabled" }))).toBe("revoked when the account was disabled");
    expect(stateText(cred({ state: "expired" }))).toBe("expired");
  });
  it("describes credential audit events", () => {
    const ev = (type: string, data: Record<string, unknown>): EridianEvent =>
      ({ schema: "eridian.event/v1", id: "evt_x", seq: 1, time: "2026-12-18T10:00:00Z", type, source: { role: "controller" },
        actor: { kind: "user", id: "usr_x" }, subject: { kind: "api_credential", id: "apic_x" }, data }) as unknown as EridianEvent;
    expect(describeEvent(ev("api_credential.created", { name: "CI", permissions: ["cluster.read"] })).title).toBe("API credential created");
    expect(describeEvent(ev("api_credential.created", { name: "CI", permissions: ["cluster.read"] })).detail).toContain("cluster.read");
    expect(describeEvent(ev("api_credential.revoked", { reason: "user_disabled" })).detail).toContain("user disabled");
    expect(describeEvent(ev("access.denied", { permission: "cluster.edit", via: "api_credential", via_id: "apic_x" })).detail).toContain("with API credential apic_x");
  });
});

describe("API credential impact (card MCP3)", () => {
  const ago = (t: string) => `ago(${t})`;
  const used = cred({ last_used_at: "2026-12-19T09:00:00Z", last_used_ip: "192.0.2.7" });
  it("counts active credentials against the cap", () => {
    expect(MAX_ACTIVE).toBe(25);
    expect(activeCount([cred({}), cred({ state: "expired" }), cred({ state: "revoked" }), cred({})])).toBe(2);
    expect(activeCount(undefined)).toBe(0);
  });
  it("flags credentials expiring within a week", () => {
    const now = Date.parse("2026-12-19T00:00:00Z");
    expect(expiringSoon(cred({ expires_at: "2026-12-22T00:00:00Z" }), now)).toBe(true);
    expect(expiringSoon(cred({ expires_at: "2027-01-30T00:00:00Z" }), now)).toBe(false);
    expect(expiringSoon(cred({ state: "expired", expires_at: "2026-12-18T00:00:00Z" }), now)).toBe(false);
    expect(expiringSoon(cred({ state: "revoked", expires_at: "2026-12-22T00:00:00Z" }), now)).toBe(false);
  });
  it("words last use and the revoke and rotate impact", () => {
    expect(lastUse(cred({}), ago)).toBe("never used");
    expect(lastUse(used, ago)).toBe("last used ago(2026-12-19T09:00:00Z) from 192.0.2.7");
    expect(revokeImpact(cred({}), ago, "owner")).toBe("It was never used, so nothing should break. This cannot be undone. Create a new one if it is still needed.");
    expect(revokeImpact(used, ago, "admin")).toContain("from 192.0.2.7; that client gets 401 at once.");
    expect(revokeImpact(used, ago, "admin")).toContain("The member has to create a new one.");
    expect(rotateImpact(used, ago)).toContain("The secret ending …abcd stops working at once.");
    expect(rotateImpact(used, ago)).toContain("update that client with the new secret");
    expect(rotateImpact(cred({}), ago)).toContain("It was never used.");
  });
  it("states what disabling or removing a member does to credentials", () => {
    expect(accountImpact([], "disable")).toBeNull();
    expect(accountImpact(undefined, "remove")).toBeNull();
    expect(accountImpact([cred({ state: "revoked" })], "disable")).toBeNull();
    expect(accountImpact([cred({})], "disable")).toBe("1 active API credential is revoked and stays revoked if the member is restored.");
    expect(accountImpact([cred({}), cred({})], "remove")).toBe("2 active API credentials are revoked and deleted.");
  });
});