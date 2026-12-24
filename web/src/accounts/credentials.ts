// Pure helpers for the API credential views (cards MCP1, MCP3). The server
// enforces every rule; these only pick defaults and wording.

import type { APICredential } from "../api/types";
import type { Tone } from "./model";

/**
 * Permissions a credential may carry (internal/auth grantable), in API order.
 * internal/auth/console_permissions_test.go fails when this differs from the
 * server's list.
 */
export const GRANTABLE = [
  "audit.read",
  "team.read",
  "cluster.read",
  "cluster.edit",
  "customer.read",
  "customer.edit",
  "customer.manage",
  "service.read",
  "service.edit",
  "credentials.secret_write",
  "share_content.read",
  "service_log.read",
  "dns.read",
  "dns.edit",
] as const;

/**
 * Selected in a new credential's form (internal/auth readOnlyGrants). A
 * permission is never a default just because it reads: share_content.read
 * opens the files themselves.
 */
export const DEFAULT_GRANTS = ["audit.read", "team.read", "cluster.read", "customer.read", "service.read", "dns.read"] as const;

/** Reads the contents of share files; offered, never preselected, warned about. */
export const SHARE_CONTENT_READ = "share_content.read";

/** Stores and rotates secrets without the account password. */
export const SECRET_WRITE = "credentials.secret_write";

/** Shown in the credential form while share_content.read is selected, after "Share file contents: ". */
export const SHARE_CONTENT_WARNING = "whoever holds this credential can read every file in every share.";

/** Lifetimes offered in the form (days); the API accepts 1-365. */
export const EXPIRY_DAYS = [7, 30, 90, 180, 365] as const;
export const DEFAULT_EXPIRY_DAYS = 90;

/** Grants the caller may put on a credential: grantable ∩ what they hold. */
export function grantableFor(held: readonly string[] | undefined): string[] {
  const have = new Set(held ?? []);
  return GRANTABLE.filter((p) => have.has(p));
}

/** The server's default: every default read permission the caller holds. */
export function defaultGrants(held: readonly string[] | undefined): string[] {
  const defaults: readonly string[] = DEFAULT_GRANTS;
  return grantableFor(held).filter((p) => defaults.includes(p));
}

/** True when the selection writes anything (worth a warning). */
export function writes(perms: readonly string[]): boolean {
  return perms.some((p) => !p.endsWith(".read"));
}

export function stateTone(s: APICredential["state"]): Tone {
  return s === "active" ? "good" : s === "expired" ? "warn" : "muted";
}

const reasonText: Record<string, string> = {
  revoked_by_user: "revoked by you",
  revoked_by_admin: "revoked by an owner",
  user_disabled: "revoked when the account was disabled",
  user_removed: "revoked when the account was removed",
};

export function stateText(c: APICredential): string {
  if (c.state === "revoked") return reasonText[c.revoke_reason ?? ""] ?? "revoked";
  return c.state;
}

/** Grants the owner no longer holds, so the credential cannot use them now. */
export function dormant(c: APICredential): string[] {
  if (c.state !== "active") return [];
  const eff = new Set(c.effective_permissions);
  return c.permissions.filter((p) => !eff.has(p));
}

/** Per-user cap on unexpired, unrevoked credentials (docs/api-credentials.md). */
export const MAX_ACTIVE = 25;

export function activeCount(list: readonly APICredential[] | undefined): number {
  return (list ?? []).filter((c) => c.state === "active").length;
}

const DAY_MS = 86_400_000;

/** Active and expiring within a week: worth rotating now. */
export function expiringSoon(c: APICredential, now = Date.now()): boolean {
  if (c.state !== "active") return false;
  const left = Date.parse(c.expires_at) - now;
  return left >= 0 && left < 7 * DAY_MS;
}

/** Who relies on the credential, as far as the controller saw. */
export function lastUse(c: APICredential, ago: (t: string) => string): string {
  if (!c.last_used_at) return "never used";
  return `last used ${ago(c.last_used_at)}${c.last_used_ip ? ` from ${c.last_used_ip}` : ""}`;
}

/** Consequence of revoking, shown before confirming. */
export function revokeImpact(c: APICredential, ago: (t: string) => string, by: "owner" | "admin"): string {
  const use = c.last_used_at
    ? `It was ${lastUse(c, ago)}; that client gets 401 at once.`
    : "It was never used, so nothing should break.";
  const next = by === "admin" ? "The member has to create a new one." : "Create a new one if it is still needed.";
  return `${use} This cannot be undone. ${next}`;
}

/** Consequence of rotating, shown in the rotate form. */
export function rotateImpact(c: APICredential, ago: (t: string) => string): string {
  const use = c.last_used_at ? ` It was ${lastUse(c, ago)}; update that client with the new secret.` : " It was never used.";
  return `The secret ending …${c.hint} stops working at once.${use} Name and permissions stay.`;
}

/** What disabling or removing a member does to their credentials; null when nothing. */
export function accountImpact(list: readonly APICredential[] | undefined, action: "disable" | "remove"): string | null {
  const n = activeCount(list);
  if (n === 0) return null;
  const what = n === 1 ? "1 active API credential is" : `${n} active API credentials are`;
  const stay = n === 1 ? "stays" : "stay";
  return action === "disable" ? `${what} revoked and ${stay} revoked if the member is restored.` : `${what} revoked and deleted.`;
}
