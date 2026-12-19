import { describe, expect, it } from "vitest";
import { can, customerScoped, sectionAllowed, visibleSections } from "./access";
import type { Session, User } from "./api/types";
import { navEntries } from "./search";
import { canEdit } from "./servers/common";

function session(user: Partial<User>, permissions?: string[]): Session {
  return {
    schema: "eridian.session/v1",
    id: "ses_x",
    csrf_token: "c",
    created_at: "",
    expires_at: "",
    idle_expires_at: "",
    user: { schema: "eridian.user/v1", id: "usr_x", email: "u@example.com", display_name: "U", role: "viewer", status: "active", created_at: "", ...user },
    ...(permissions ? { permissions } : {}),
  };
}

// UI authorization only hides what the API would refuse; the API is tested
// separately (internal/roles/controller TestTeamAccessAPI).
describe("console authorization", () => {
  const scopedOperator = session({ role: "operator", scope: "customers", customer_ids: ["cust_a"] }, [
    "customer.read",
    "customer.edit",
    "service.read",
    "service.edit",
  ]);
  const viewer = session({ role: "viewer" }, ["audit.read", "team.read", "cluster.read", "customer.read", "service.read"]);
  const owner = session({ role: "owner" }, ["audit.read", "team.read", "team.manage", "cluster.read", "cluster.edit"]);

  it("follows Session.permissions, not the role name", () => {
    expect(can(scopedOperator, "service.edit")).toBe(true);
    expect(can(scopedOperator, "cluster.read")).toBe(false);
    expect(canEdit(scopedOperator)).toBe(false); // operator role, but no infrastructure scope
    expect(canEdit(viewer)).toBe(false);
    expect(canEdit(owner)).toBe(true);
    expect(customerScoped(scopedOperator)).toBe(true);
    expect(customerScoped(viewer)).toBe(false);
  });

  it("denies everything to disabled users", () => {
    expect(can(session({ role: "owner", status: "disabled" }, ["cluster.edit"]), "cluster.edit")).toBe(false);
  });

  it("falls back to role grants for controllers without permissions", () => {
    expect(can(session({ role: "operator" }), "cluster.edit")).toBe(true);
    expect(can(session({ role: "operator" }), "team.manage")).toBe(false);
    expect(can(session({ role: "viewer" }), "cluster.edit")).toBe(false);
    expect(can(session({ role: "owner" }), "team.manage")).toBe(true);
  });

  it("hides infrastructure sections from customer-scoped members", () => {
    const ids = visibleSections(scopedOperator).map((s) => s.id);
    expect(ids).toEqual(["overview", "delivery", "accounts", "me"]);
    expect(sectionAllowed(scopedOperator, "servers")).toBe(false);
    expect(sectionAllowed(scopedOperator, "zones")).toBe(false);
    expect(visibleSections(viewer).map((s) => s.id)).toContain("zones");
    expect(sectionAllowed(scopedOperator, "operations")).toBe(false);
    expect(visibleSections(viewer).map((s) => s.id)).toContain("servers");
    // Search offers only reachable sections.
    const entries = navEntries((s) => sectionAllowed(scopedOperator, s.id)).map((e) => e.path);
    expect(entries.some((p) => p.startsWith("/servers"))).toBe(false);
    expect(entries).toContain("/delivery#services");
  });

  it("opens Operations to either jobs (cluster.read) or audit (audit.read)", () => {
    expect(sectionAllowed(session({ role: "viewer" }, ["cluster.read"]), "operations")).toBe(true);
    expect(sectionAllowed(session({ role: "viewer" }, ["audit.read"]), "operations")).toBe(true);
    expect(sectionAllowed(session({ role: "viewer" }, ["service.read"]), "operations")).toBe(false);
    expect(sectionAllowed(session({ role: "viewer" }, ["audit.read"]), "alerts")).toBe(false);
  });

  it("always offers My account", () => {
    expect(sectionAllowed(session({ role: "viewer", scope: "customers", customer_ids: ["c"] }, []), "me")).toBe(true);
  });
});
