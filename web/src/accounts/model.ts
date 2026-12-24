// Pure helpers for the Accounts and My account views (card 21): number
// formatting, usage periods, quota state, change impact and audit wording.
// The controller decides everything; these only explain it.

import type {
  Customer,
  CustomerQuota,
  CustomerRequest,
  EffectivePermissions,
  EridianEvent,
  Permission,
  Service,
  UserRole,
  UserScope,
} from "../api/types";

export const ACCOUNTS = "/accounts";
export const customerPath = (id: string) => `${ACCOUNTS}/customers/${encodeURIComponent(id)}`;
export const memberPath = (id: string) => `${ACCOUNTS}/team/${encodeURIComponent(id)}`;

const units = ["B", "KB", "MB", "GB", "TB", "PB", "EB"];

/** Decimal byte size, e.g. 1.5 GB. */
export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n < 0) return "—";
  let i = 0;
  let v = n;
  while (v >= 1000 && i < units.length - 1) {
    v /= 1000;
    i++;
  }
  return `${i === 0 ? v : v < 10 ? v.toFixed(2) : v < 100 ? v.toFixed(1) : Math.round(v)} ${units[i]}`;
}

export function formatCount(n: number): string {
  return Number.isFinite(n) ? n.toLocaleString("en-US") : "—";
}

/** "YYYY-MM" (UTC) of d. */
export function periodOf(d: Date): string {
  return `${d.getUTCFullYear()}-${String(d.getUTCMonth() + 1).padStart(2, "0")}`;
}

/** The current and previous n-1 usage periods, newest first. */
export function recentPeriods(now: Date, n = 12): string[] {
  const out: string[] = [];
  for (let i = 0; i < n; i++) out.push(periodOf(new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth() - i, 1))));
  return out;
}

export function periodLabel(p: string): string {
  const [y, m] = p.split("-").map(Number);
  if (!y || !m) return p;
  return new Date(Date.UTC(y, m - 1, 1)).toLocaleString("en-US", { month: "long", year: "numeric", timeZone: "UTC" });
}

/** Share of a limit used, 0..∞ (null when unlimited). */
export function quotaShare(used: number, limit: number): number | null {
  return limit > 0 ? used / limit : null;
}

export type Tone = "good" | "warn" | "bad" | "muted";

export function stateInfo(c: Pick<Customer, "state" | "suspended">): { label: string; tone: Tone } {
  const s = c.state ?? (c.suspended ? "suspended" : "active");
  if (s === "suspended") return { label: "Suspended", tone: "bad" };
  if (s === "over_quota") return { label: "Over quota · suspended", tone: "bad" };
  return { label: "Active", tone: "good" };
}

/** Current usage is over a monthly limit. */
export function overLimit(c: Pick<Customer, "quota" | "usage">): boolean {
  if (!c.usage) return false;
  const q = c.quota;
  return (q.requests > 0 && c.usage.requests > q.requests) || (q.bytes > 0 && c.usage.bytes > q.bytes);
}

/** Over a limit with action advisory (still serving). */
export function overAdvisory(c: Pick<Customer, "quota" | "usage" | "state">): boolean {
  return c.state !== "over_quota" && c.quota.action !== "suspend" && overLimit(c);
}

export function quotaText(q: CustomerQuota): string {
  const parts = [
    q.requests > 0 ? `${formatCount(q.requests)} requests` : "unlimited requests",
    q.bytes > 0 ? formatBytes(q.bytes) : "unlimited transfer",
  ];
  return `${parts.join(" · ")} per month · ${q.action === "suspend" ? "suspend when exceeded" : "advisory"}`;
}

/** Owned services of customer id. */
export function ownedBy(services: Service[], id: string): Service[] {
  return services.filter((s) => s.customer_id === id);
}

export function serviceLabel(s: Pick<Service, "name" | "domains" | "path_prefix">): string {
  const d = s.domains[0] ?? "";
  return `${s.name} · ${d}${s.path_prefix && s.path_prefix !== "/" ? s.path_prefix : ""}${s.domains.length > 1 ? ` +${s.domains.length - 1}` : ""}`;
}

/** Parses a domain list typed one per line or comma separated. */
export function parseDomains(text: string): string[] {
  const out: string[] = [];
  for (const raw of text.split(/[\s,]+/)) {
    const d = raw.trim().toLowerCase().replace(/\.$/, "");
    if (d && !out.includes(d)) out.push(d);
  }
  return out;
}

/** api/v1 DomainCovers: claim covers itself and its subdomains. */
export function domainCovers(claim: string, d: string): boolean {
  return d === claim || d.endsWith(`.${claim}`);
}

export interface Impact {
  /** One line per consequence, most important first. */
  lines: string[];
  /** Changes the API would refuse; shown before submitting. */
  blockers: string[];
  changed: boolean;
}

const sameSet = (a: string[], b: string[]) => a.length === b.length && a.every((x) => b.includes(x));

/**
 * What saving next over cur changes. services are the customer's owned
 * services (scope-visible); shareName resolves share IDs.
 */
export function customerImpact(
  cur: Customer | null,
  next: CustomerRequest,
  owned: Service[],
  shareName: (id: string) => string = (id) => id,
): Impact {
  const lines: string[] = [];
  const blockers: string[] = [];
  if (!cur) {
    lines.push(`Creates customer ${next.name} (${next.email}).`);
    if (next.domains.length) lines.push(`Claims ${next.domains.join(", ")} and their subdomains; no other customer may use them.`);
    if (next.share_ids.length) lines.push(`Allows publishing ${next.share_ids.map(shareName).join(", ")}. Replication is unchanged.`);
    lines.push(`Quota: ${quotaText(next.quota)}.`);
    return { lines, blockers, changed: true };
  }
  if (cur.name !== next.name || cur.email !== next.email) lines.push(`Contact becomes ${next.name} · ${next.email}.`);
  const addD = next.domains.filter((d) => !cur.domains.includes(d));
  const dropD = cur.domains.filter((d) => !next.domains.includes(d));
  if (addD.length) lines.push(`Claims ${addD.join(", ")}.`);
  for (const d of dropD) {
    const users = owned.filter((s) => s.domains.some((x) => domainCovers(d, x) && !next.domains.some((n) => domainCovers(n, x))));
    if (users.length) blockers.push(`${d} is still used by ${users.map((s) => s.name).join(", ")}. Move or change those services first.`);
    else lines.push(`Releases ${d}; unowned services may use it afterwards.`);
  }
  const addS = next.share_ids.filter((s) => !cur.share_ids.includes(s));
  const dropS = cur.share_ids.filter((s) => !next.share_ids.includes(s));
  if (addS.length) lines.push(`Allows publishing ${addS.map(shareName).join(", ")}. Replication is unchanged.`);
  for (const s of dropS) {
    const users = owned.filter((x) => (x.origin.kind ?? "share") === "share" && x.origin.share_id === s);
    if (users.length) blockers.push(`${shareName(s)} is still published by ${users.map((x) => x.name).join(", ")}.`);
    else lines.push(`Stops allowing ${shareName(s)} for new services. Its files and replicas stay.`);
  }
  const q = cur.quota;
  const nq = next.quota;
  const action = (a: string) => (a === "suspend" ? "suspend" : "advisory");
  if (q.requests !== nq.requests || q.bytes !== nq.bytes || action(q.action) !== action(nq.action)) {
    lines.push(`Quota becomes ${quotaText(nq)}.`);
    const u = cur.usage;
    if (u) {
      const over = (nq.requests > 0 && u.requests > nq.requests) || (nq.bytes > 0 && u.bytes > nq.bytes);
      if (over && action(nq.action) === "suspend")
        lines.unshift(`Usage this month is already over the new quota: ${owned.length} owned service(s) stop serving within their policy lifetime.`);
      else if (!over && cur.state === "over_quota") lines.unshift(`Usage is under the new quota: delivery of ${owned.length} owned service(s) resumes.`);
      else if (over) lines.push("Usage is over the new quota; it is recorded as advisory and delivery continues.");
    }
  }
  const changed =
    cur.name !== next.name ||
    cur.email !== next.email ||
    !sameSet(cur.domains, next.domains) ||
    !sameSet(cur.share_ids, next.share_ids) ||
    q.requests !== nq.requests ||
    q.bytes !== nq.bytes ||
    action(q.action) !== action(nq.action);
  if (!changed) lines.push("Nothing changes.");
  return { lines, blockers, changed };
}

/** Consequences of suspending (true) or resuming (false) delivery. */
export function suspensionImpact(c: Customer, owned: Service[], suspend: boolean): string[] {
  const names = owned.map(serviceLabel);
  if (suspend) {
    const ttl = owned.length ? Math.max(...owned.map((s) => s.policy_ttl_seconds || 3600)) : 3600;
    return [
      owned.length
        ? `Edges refuse requests for ${owned.length} owned service(s) with 403 at their next update; a partitioned edge stops within ${Math.round(ttl / 60)} min.`
        : "The customer owns no services, so nothing stops serving now; services assigned later start suspended.",
      ...names,
      "Service settings, domain claims, share links, replication and other customers stay unchanged.",
    ];
  }
  const lines = [
    owned.length ? `Delivery may resume for ${owned.length} owned service(s); servers' readiness checks still apply.` : "The customer owns no services.",
    ...names,
  ];
  if (c.state === "over_quota" || (c.quota.action === "suspend" && overLimit(c)))
    lines.push("Usage is over a quota with action suspend: delivery stays stopped until the quota is raised, the action is advisory, or the month ends.");
  return lines;
}

// ---- permissions ----

export const permissionText: Record<Permission, string> = {
  "audit.read": "Read the audit log",
  "team.read": "See team members and invitations",
  "team.manage": "Invite and manage members",
  "cluster.read": "Read servers, shares and cluster state",
  "cluster.edit": "Change servers, shares, sites and groups",
  "customer.read": "Read customers, usage and quotas",
  "customer.edit": "Rename customers, suspend and resume",
  "customer.manage": "Create and delete customers; change domains, share links and quotas",
  "service.read": "Read published services",
  "service.edit": "Publish and change services",
  "setup.manage": "Run first-install setup",
  "credentials.secret_write": "Store and rotate secrets without a password",
  "share_content.read": "Read the contents of share files",
  "service_log.read": "Read access logs",
  "dns.read": "Read DNS domains, records and nameservers",
  "dns.edit": "Change DNS domains, records and nameservers",
};

export function permissionLabel(p: string): string {
  return (permissionText as Record<string, string>)[p] ?? p;
}

export const roleText: Record<UserRole, string> = {
  owner: "Owner — everything, including team and setup",
  operator: "Operator — change delivery, replication and customers; read share files",
  viewer: "Viewer — read configuration, status and audit; not the contents of share files",
};

export function scopeText(scope: UserScope | undefined, ids: string[] | undefined, customerName: (id: string) => string): string {
  if (scope !== "customers") return "All infrastructure";
  return ids?.length ? ids.map(customerName).join(", ") : "No customers";
}

/**
 * When the member last made an authenticated request (console-data-contract
 * §6). Undefined on controllers that do not report it, or before the member
 * has been active since the upgrade.
 */
export function lastActiveOf(u: object): string | undefined {
  const v = (u as { last_active?: unknown }).last_active;
  return typeof v === "string" && !Number.isNaN(Date.parse(v)) ? v : undefined;
}

/** Tone of a usage meter: over the limit is bad, the last fifth is a warning. */
export function usageTone(used: number, limit: number): "bad" | "warn" | "accent" {
  if (limit <= 0) return "accent";
  const r = used / limit;
  return r > 1 ? "bad" : r >= 0.8 ? "warn" : "accent";
}

/** Grants gained and lost between two effective-permission reports. */
export function permissionDiff(cur: EffectivePermissions | null, next: EffectivePermissions): { gained: string[]; lost: string[] } {
  const key = (g: { permission: string; scope: string }) => `${g.permission}@${g.scope}`;
  const before = new Set((cur?.granted ?? []).map(key));
  const after = new Set(next.granted.map(key));
  return {
    gained: next.granted.filter((g) => !before.has(key(g))).map((g) => g.permission),
    lost: (cur?.granted ?? []).filter((g) => !after.has(key(g))).map((g) => g.permission),
  };
}

// ---- audit wording ----

const eventText: Record<string, string> = {
  "session.created": "Signed in",
  "session.login_failed": "Sign-in failed",
  "session.revoked": "Session ended",
  "access.denied": "Access denied",
  "user.created": "Account created",
  "user.updated": "Access changed",
  "user.deleted": "Removed from the team",
  "user.password_changed": "Password changed",
  "user.mfa_setup_started": "MFA setup started",
  "user.mfa_enabled": "MFA enabled",
  "user.mfa_disabled": "MFA disabled",
  "user.mfa_reset": "MFA reset by an owner",
  "user.recovery_codes_regenerated": "Recovery codes regenerated",
  "user.reauth_failed": "Password confirmation failed",
  "user.profile_updated": "Profile changed",
  "team.invitation_created": "Invited a member",
  "team.invitation_accepted": "Accepted an invitation",
  "team.invitation_revoked": "Revoked an invitation",
  "team.invitation_rejected": "Invitation link refused",
  "customer.created": "Customer created",
  "customer.updated": "Customer changed",
  "customer.deleted": "Customer deleted",
  "customer.suspended": "Delivery suspended",
  "customer.resumed": "Delivery resumed",
  "customer.quota_exceeded": "Quota exceeded",
  "customer.quota_cleared": "Quota back within limits",
  "api_credential.created": "API credential created",
  "api_credential.rotated": "API credential rotated",
  "api_credential.revoked": "API credential revoked",
  "mcp.grant_created": "MCP client connected",
  "mcp.grant_revoked": "MCP client disconnected",
  "mcp.authorization_denied": "MCP client authorization denied",
};

function str(v: unknown): string {
  return typeof v === "string" ? v : typeof v === "number" ? String(v) : "";
}

/** One-line description of an access-history event. */
export function describeEvent(ev: EridianEvent): { title: string; detail: string } {
  const d = (ev.data ?? {}) as Record<string, unknown>;
  let title = eventText[ev.type] ?? ev.type;
  const bits: string[] = [];
  if (ev.type === "access.denied") {
    if (d.reason === "out_of_scope") bits.push(`outside customer scope (${str(d.kind)} ${str(d.resource_id)})`);
    else if (d.reason === "needs_infrastructure_scope") bits.push("needs infrastructure scope");
    if (d.permission) bits.push(`needs ${str(d.permission)}`);
    if (d.method || d.path) bits.push(`${str(d.method)} ${str(d.path)}`.trim());
    if (d.via === "api_credential") bits.push(`with API credential ${str(d.via_id)}`);
    else if (d.via === "mcp_grant") bits.push(`through MCP client authorization ${str(d.via_id)}`);
  } else if (ev.type.startsWith("mcp.")) {
    if (d.client_name) bits.push(`“${str(d.client_name)}”`);
    if (Array.isArray(d.scopes)) bits.push(d.scopes.map(str).join(", "));
    if (d.reason) bits.push(str(d.reason).replace(/_/g, " "));
  } else if (ev.type.startsWith("api_credential.")) {
    if (d.name) bits.push(`“${str(d.name)}”`);
    if (Array.isArray(d.permissions)) bits.push(d.permissions.map(str).join(", "));
    if (d.reason) bits.push(str(d.reason).replace(/_/g, " "));
  } else if (ev.type === "user.updated") {
    const mfa = str(d.mfa);
    if (mfa === "enabled") title = "MFA enabled";
    else if (mfa === "disabled") title = `MFA disabled${d.factor ? ` (${str(d.factor)})` : ""}`;
    else if (mfa === "reset") title = "MFA reset by an owner";
    else if (d.email || d.display_name_changed) title = "Profile changed";
    for (const k of ["role", "status", "email"]) {
      const c = d[k] as { from?: unknown; to?: unknown } | undefined;
      if (c && typeof c === "object") bits.push(`${k} ${str(c.from)} → ${str(c.to)}`);
    }
    if (d.display_name_changed) bits.push("display name changed");
    const sc = d.scope as { to?: unknown; customer_ids?: unknown } | undefined;
    if (sc && typeof sc === "object")
      bits.push(`scope → ${str(sc.to)}${Array.isArray(sc.customer_ids) && sc.customer_ids.length ? ` (${sc.customer_ids.length} customer(s))` : ""}`);
  } else if (ev.type === "session.revoked" && d.reason) {
    bits.push(str(d.reason).replace(/_/g, " "));
  } else if (ev.type === "session.login_failed" && d.reason) {
    bits.push(str(d.reason).replace(/_/g, " "));
  }
  if (ev.actor.kind === "user" && ev.subject.kind === "user" && ev.actor.id !== ev.subject.id) bits.push(`by ${ev.actor.id}`);
  if (ev.subject.kind === "customer" && ev.actor.kind === "user") bits.push(`by ${ev.actor.id}`);
  if (d.reason && ev.type.startsWith("customer.")) bits.push(str(d.reason).replace(/_/g, " "));
  const where = [str(d.client_ip), d.user_agent ? browserOf(str(d.user_agent)) : ""].filter(Boolean).join(" · ");
  if (where) bits.push(where);
  return { title, detail: bits.join(" · ") };
}

/** Short browser description from a user agent string. */
export function browserOf(ua?: string): string {
  if (!ua) return "Unknown client";
  const b = /Edg\//.test(ua) ? "Edge" : /Firefox\//.test(ua) ? "Firefox" : /Chrome\//.test(ua) ? "Chrome" : /Safari\//.test(ua) ? "Safari" : /curl\//.test(ua) ? "curl" : "";
  const os = /Windows/.test(ua) ? "Windows" : /Mac OS X/.test(ua) ? "macOS" : /Android/.test(ua) ? "Android" : /iPhone|iPad/.test(ua) ? "iOS" : /Linux/.test(ua) ? "Linux" : "";
  return [b, os].filter(Boolean).join(" on ") || ua.slice(0, 60);
}
