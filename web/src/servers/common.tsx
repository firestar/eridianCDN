// Shared pieces of the Servers views (card 23): status badges, filter <->
// URL mapping, label lookups and polling.

import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { api, type ApiError } from "../api/client";
import type {
  Connectivity,
  DeliveryState,
  FleetQuery,
  Group,
  MembershipState,
  NodeIdentity,
  Session,
  Share,
  Site,
} from "../api/types";
import { can } from "../access";
import { toApiError } from "../setup";

export const SERVERS = "/servers";
export const nodePath = (id: string) => `${SERVERS}/nodes/${encodeURIComponent(id)}`;

/**
 * A destructive button that asks again in place (no native confirm):
 * the first press shows the consequence with Confirm and Cancel.
 */
export function ConfirmButton({
  label,
  name,
  confirmLabel,
  message,
  onConfirm,
  disabled,
  describedBy,
  className = "danger",
}: {
  label: string;
  /** Accessible name when label alone is ambiguous in a list. */
  name?: string;
  confirmLabel?: string;
  message: ReactNode;
  onConfirm: () => void;
  disabled?: boolean;
  describedBy?: string;
  className?: string;
}) {
  const [asking, setAsking] = useState(false);
  const confirmRef = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (asking) confirmRef.current?.focus();
  }, [asking]);
  if (!asking) {
    return (
      <button type="button" className={className} disabled={disabled} aria-label={name} aria-describedby={describedBy} onClick={() => setAsking(true)}>
        {label}
      </button>
    );
  }
  return (
    <span className="confirm" role="group" aria-label={name ?? label}>
      <span className="confirm-msg">{message}</span>
      <button
        ref={confirmRef}
        type="button"
        className="danger"
        disabled={disabled}
        onClick={() => {
          setAsking(false);
          onConfirm();
        }}
      >
        {confirmLabel ?? `Confirm ${label.toLowerCase()}`}
      </button>
      <button type="button" onClick={() => setAsking(false)}>
        Cancel
      </button>
    </span>
  );
}

/** Server, site and group changes need cluster.edit (infrastructure scope). */
export function canEdit(s: Session): boolean {
  return can(s, "cluster.edit");
}

// ---- badges ----

const membershipText: Record<MembershipState, string> = {
  pending: "Awaiting approval",
  approved: "Approved",
  revoked: "Revoked",
  decommissioned: "Decommissioned",
};
const deliveryText: Record<DeliveryState, string> = { held: "Delivery held", active: "Serving", draining: "Draining" };
const connText: Record<Connectivity, string> = { unknown: "Never connected", online: "Online", stale: "Stale", offline: "Offline" };

export function MembershipBadge({ m }: { m: MembershipState }) {
  const tone = m === "approved" ? "good" : m === "pending" ? "warn" : "bad";
  return <span className={`badge badge-${tone}`}>{membershipText[m]}</span>;
}

export function DeliveryBadge({ d, membership }: { d: DeliveryState; membership: MembershipState }) {
  if (membership !== "approved" && d === "held") return null;
  const tone = d === "active" ? "good" : d === "draining" ? "warn" : "muted";
  return <span className={`badge badge-${tone}`}>{deliveryText[d]}</span>;
}

export function ConnLabel({ c, at }: { c: Connectivity; at?: string | undefined }) {
  const tone = c === "online" ? "ok" : c === "stale" ? "degraded" : c === "offline" ? "offline" : "unknown";
  return (
    <span className="conn-cell">
      <span className={`dot dot-${tone}`} aria-hidden="true" />
      <span>{connText[c]}</span>
      {at ? <span className="muted small"> · {ago(at)}</span> : null}
    </span>
  );
}

export interface StatusView {
  label: string;
  tone: "good" | "warn" | "bad" | "muted";
}

/**
 * One status for a server (design: a single filled badge) plus at most one
 * qualifier. Membership wins over connectivity: a revoked or pending server
 * is that first, whatever its connection.
 */
export function nodeStatus(
  n: Pick<NodeIdentity, "membership" | "delivery" | "maintenance">,
  h: { connectivity: Connectivity; status?: "ok" | "degraded" | "failing" | undefined },
): { main: StatusView; extra: StatusView | null } {
  if (n.membership !== "approved") {
    const tone = n.membership === "pending" ? "warn" : n.membership === "revoked" ? "bad" : "muted";
    return { main: { label: membershipText[n.membership], tone }, extra: null };
  }
  const main: StatusView =
    h.connectivity === "online"
      ? { label: "Online", tone: "good" }
      : h.connectivity === "offline"
        ? { label: "Offline", tone: "bad" }
        : { label: connText[h.connectivity], tone: "warn" };
  const extra: StatusView | null = n.maintenance
    ? { label: "Maintenance", tone: "warn" }
    : n.delivery === "draining"
      ? { label: "Draining", tone: "warn" }
      : h.status === "failing"
        ? { label: "Failing checks", tone: "bad" }
        : h.status === "degraded"
          ? { label: "Degraded", tone: "warn" }
          : n.delivery === "held"
            ? { label: "Delivery held", tone: "muted" }
            : null;
  return { main, extra };
}

export function NodeStatusBadges({ n, h }: { n: Parameters<typeof nodeStatus>[0]; h: Parameters<typeof nodeStatus>[1] }) {
  const s = nodeStatus(n, h);
  return (
    <>
      <span className={`badge badge-${s.main.tone}`}>{s.main.label}</span>
      {s.extra ? <span className={`badge badge-${s.extra.tone}`}>{s.extra.label}</span> : null}
    </>
  );
}

export function ago(iso: string, now = Date.now()): string {
  const s = Math.max(0, Math.round((now - Date.parse(iso)) / 1000));
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)} min ago`;
  if (s < 86400) return `${Math.floor(s / 3600)} h ago`;
  return `${Math.floor(s / 86400)} d ago`;
}

export function when(iso?: string): string {
  return iso ? new Date(iso).toLocaleString() : "—";
}

// ---- filters <-> URL ----

export const filterKeys = [
  "q",
  "site",
  "group",
  "share",
  "membership",
  "delivery",
  "maintenance",
  "connectivity",
  "role",
  "version",
  "os",
  "reach",
] as const satisfies readonly (keyof FleetQuery)[];

export function parseQuery(search: string): FleetQuery {
  const p = new URLSearchParams(search);
  const q: Record<string, string> = {};
  for (const k of filterKeys) {
    const v = p.get(k);
    if (v) q[k] = v;
  }
  return q as FleetQuery;
}

export function queryString(q: FleetQuery): string {
  const p = new URLSearchParams();
  for (const k of filterKeys) {
    const v = q[k];
    if (v) p.set(k, v);
  }
  const s = p.toString();
  return s ? `?${s}` : "";
}

export function inventoryLink(q: FleetQuery): string {
  return `${SERVERS}${queryString(q)}#inventory`;
}

/** The Add server page; mode opens its wizard, node or job resumes one. */
export function addServerLink(mode?: "incoming" | "outgoing", resume?: { node?: string; job?: string }): string {
  const p = new URLSearchParams();
  if (mode) p.set("add", mode);
  if (resume?.node) p.set("node", resume.node);
  if (resume?.job) p.set("job", resume.job);
  const s = p.toString();
  return `${SERVERS}${s ? `?${s}` : ""}#enrollment`;
}

// ---- labels ----

export interface Labels {
  sites: Site[];
  groups: Group[];
  shares: Share[];
  siteName: (id?: string) => string;
  groupName: (id: string) => string;
  shareName: (id: string) => string;
  reload: () => void;
  error: ApiError | null;
}

/** Sites, groups and shares for names and pickers. */
export function useLabels(): Labels {
  const [data, setData] = useState<{ sites: Site[]; groups: Group[]; shares: Share[] }>({ sites: [], groups: [], shares: [] });
  const [error, setError] = useState<ApiError | null>(null);
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    const ctl = new AbortController();
    Promise.all([api.sites(ctl.signal), api.groups(ctl.signal), api.shares(ctl.signal)]).then(
      ([sites, groups, shares]) => {
        if (ctl.signal.aborted) return;
        const byName = (a: { name: string }, b: { name: string }) => a.name.localeCompare(b.name);
        setData({ sites: sites.sort(byName), groups: groups.sort(byName), shares: shares.sort(byName) });
        setError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [nonce]);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  const find = (list: { id: string; name: string }[], id: string) => list.find((x) => x.id === id)?.name ?? id;
  return {
    ...data,
    siteName: (id) => (id ? find(data.sites, id) : "—"),
    groupName: (id) => find(data.groups, id),
    shareName: (id) => find(data.shares, id),
    reload,
    error,
  };
}

/** Calls fn every ms while the tab is visible (and once when it returns). */
export function usePoll(fn: () => void, ms: number, enabled = true) {
  const ref = useRef(fn);
  ref.current = fn;
  useEffect(() => {
    if (!enabled) return;
    const t = setInterval(() => document.visibilityState === "visible" && ref.current(), ms);
    const vis = () => document.visibilityState === "visible" && ref.current();
    document.addEventListener("visibilitychange", vis);
    return () => {
      clearInterval(t);
      document.removeEventListener("visibilitychange", vis);
    };
  }, [ms, enabled]);
}

// ---- action eligibility (the server decides; this previews it) ----

export type Sel = Pick<NodeIdentity, "id" | "revision" | "fingerprint" | "name" | "hostname" | "membership" | "delivery" | "maintenance">;

const live = (n: Sel) => n.membership !== "revoked" && n.membership !== "decommissioned";

export const actionInfo: Record<
  string,
  { label: string; verb: string; eligible: (n: Sel) => boolean; why: string; danger?: boolean; reason?: boolean }
> = {
  approve: { label: "Approve…", verb: "Approve", eligible: (n) => n.membership === "pending", why: "not awaiting approval" },
  release: {
    label: "Release for delivery",
    verb: "Release",
    eligible: (n) => n.membership === "approved" && n.delivery !== "active",
    why: "not approved or already serving",
    reason: true,
  },
  drain: { label: "Drain", verb: "Drain", eligible: (n) => n.delivery === "active", why: "not serving", reason: true },
  hold: { label: "Hold delivery", verb: "Hold", eligible: (n) => n.delivery !== "held", why: "already held", reason: true },
  maintenance_on: {
    label: "Start maintenance",
    verb: "Start maintenance on",
    eligible: (n) => live(n) && !n.maintenance,
    why: "revoked, decommissioned or already in maintenance",
    reason: true,
  },
  maintenance_off: { label: "End maintenance", verb: "End maintenance on", eligible: (n) => n.maintenance, why: "not in maintenance", reason: true },
  set_site: { label: "Move to site…", verb: "Move", eligible: live, why: "revoked or decommissioned" },
  add_group: { label: "Add to group…", verb: "Add", eligible: live, why: "revoked or decommissioned" },
  remove_group: { label: "Remove from group…", verb: "Remove", eligible: live, why: "revoked or decommissioned" },
  revoke: {
    label: "Revoke or reject…",
    verb: "Revoke",
    eligible: live,
    why: "already revoked or decommissioned",
    danger: true,
  },
  decommission: {
    label: "Decommission…",
    verb: "Decommission",
    eligible: (n) => n.membership !== "decommissioned" && n.delivery === "held",
    why: "delivery not held (drain and hold first) or already decommissioned",
    danger: true,
    reason: true,
  },
};

export function normFingerprint(s: string): string {
  return s.trim().toLowerCase().replace(/^sha256:/, "");
}

// ---- delivery state wording ----

/** Seconds a draining (or maintenance) edge keeps accepting clients that a lookup already sent to it. Hold is immediate. */
export const DRAIN_GRACE_SECONDS = 10;

/** What each delivery action does, as the confirmation dialogs say it. */
export const deliveryActionText = {
  drain: `Lookups stop choosing this server at once. It keeps serving clients already sent to it for ${DRAIN_GRACE_SECONDS} seconds, then refuses new requests. Downloads in progress finish. Shares keep syncing.`,
  hold: "The server refuses new requests at once and stays out of delivery until released. Clients that were just sent to it can get an error; drain first to avoid that. Downloads in progress finish. Shares keep syncing.",
  maintenance: `Lookups stop choosing this server at once. It keeps serving clients already sent to it for ${DRAIN_GRACE_SECONDS} seconds, then refuses new requests until maintenance ends. Downloads in progress finish. Its alerts are muted.`,
  bulkDrain: `Lookups stop choosing these servers at once. They keep serving clients already sent to them for ${DRAIN_GRACE_SECONDS} seconds, then refuse new requests. Downloads in progress finish. Shares keep syncing.`,
} as const;

/**
 * The line under a draining server's delivery card. While the server still
 * accepts clients already sent to it, it reports at least one request in
 * flight even when idle (the open window itself counts), so a small count
 * is not presented as a download that will not finish.
 */
export function drainNote(drained: boolean, inFlight: number): string {
  if (drained) return "Drained: no requests in flight. Safe to hold.";
  const n = `${inFlight.toLocaleString()} request${inFlight === 1 ? "" : "s"} in flight`;
  return `Draining: ${n}. For the first ${DRAIN_GRACE_SECONDS} seconds the server still accepts clients already sent to it and reports at least 1 in flight even when idle; after that the count is downloads still finishing.`;
}
