// Console authorization (card 20). The controller enforces every
// permission; the console only hides what the session cannot use, from
// Session.permissions (role, status and customer scope already applied).

import type { Permission, Session } from "./api/types";
import { sections, type Section } from "./nav";

/** Permissions a role held before card 20, for controllers that do not send Session.permissions. */
const legacy: Record<string, Permission[]> = {
  operator: ["audit.read", "team.read", "cluster.read", "cluster.edit", "customer.read", "customer.edit", "customer.manage", "service.read", "service.edit", "credentials.secret_write", "share_content.read", "service_log.read", "dns.read", "dns.edit"],
  viewer: ["audit.read", "team.read", "cluster.read", "customer.read", "service.read", "dns.read"],
};

/** Whether the session effectively holds p (anywhere in its scope). */
export function can(s: Session, p: Permission): boolean {
  if (s.user.status !== "active") return false;
  if (s.permissions) return s.permissions.includes(p);
  return s.user.role === "owner" || (legacy[s.user.role] ?? []).includes(p);
}

/** True when the session is limited to selected customers. */
export function customerScoped(s: Session): boolean {
  return s.user.role !== "owner" && s.user.scope === "customers";
}

/**
 * Section → permissions that make it useful (any one). Sections not listed
 * are open to every signed-in user.
 */
const sectionNeeds: Record<string, Permission[]> = {
  delivery: ["service.read"],
  // DNS domains and nameservers (contract v48, card D6).
  dns: ["dns.read"],
  // Zones are infrastructure: lookups, placement and route tests.
  zones: ["cluster.read"],
  provisioning: ["cluster.read"],
  servers: ["cluster.read"],
  shares: ["cluster.read"],
  network: ["cluster.read"],
  protocols: ["cluster.read"],
  // Jobs need cluster.read, the audit log audit.read; the page shows the tabs held.
  operations: ["cluster.read", "audit.read"],
  automation: ["cluster.read"],
  alerts: ["cluster.read"],
  accounts: ["customer.read", "team.read"],
  // Runtime settings (card ST1).
  settings: ["cluster.read"],
};

export function sectionAllowed(s: Session, id: string): boolean {
  const needs = sectionNeeds[id];
  return !needs || needs.some((p) => can(s, p));
}

/** Sections the session may open, in navigation order. */
export function visibleSections(s: Session): Section[] {
  return sections.filter((x) => sectionAllowed(s, x.id));
}
