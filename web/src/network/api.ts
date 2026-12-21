// Fleet telemetry (card 35), peer transport settings (card 36) and link
// policies (card 42c). Wire types mirror api/v1/telemetry.go,
// api/v1/transport.go and api/v1/linkpolicy.go.

import { api } from "../api/client";
import type { Connectivity } from "../api/types";

export const NetSchemas = {
  fleet: "eridian.fleet_telemetry/v1",
  node: "eridian.node_telemetry/v1",
  linkPage: "eridian.link_health_page/v1",
  link: "eridian.link_telemetry/v1",
  settings: "eridian.transport_settings/v1",
  transport: "eridian.transport/v1",
  validation: "eridian.transport_validation/v1",
  rollback: "eridian.transport_rollback/v1",
  linkPolicy: "eridian.link_policy/v1",
  linkPolicyRequest: "eridian.link_policy_request/v1",
  linkPolicyPage: "eridian.link_policy_page/v1",
  cdnEvents: "eridian.cdn_event_page/v1",
} as const;

/** "15m" is newer than the others: controllers without it answer 400 and the Overview falls back to 1h. */
export type TelemetryRange = "15m" | "1h" | "6h" | "24h";
export const RANGES: { value: TelemetryRange; label: string }[] = [
  { value: "1h", label: "Last hour" },
  { value: "6h", label: "Last 6 hours" },
  { value: "24h", label: "Last 24 hours" },
];

/** api/v1 FleetSiteNone: nodes without a site. */
export const SITE_NONE = "none";

export interface NodePoint {
  at: string;
  missing?: boolean;
  nodes?: number;
  requests: number;
  bytes: number;
  errors: number;
  latency_ms: number;
  /** 95th percentile of request latency; absent on controllers that only keep the mean. */
  latency_p95_ms?: number;
  cache_hits: number;
  cache_misses: number;
  cache_bypass: number;
  /** Cache sync (v42); absent while zero: fills pushed to peer edges, objects stored from peers, pushes and pulls lost, and cache hits served from synced objects (part of cache_hits). */
  cache_sync_out?: number;
  cache_sync_in?: number;
  cache_sync_dropped?: number;
  peer_hits?: number;
  /** Cache to share (v43); absent while zero: fills written to a share, cache hits served from share copies (part of cache_hits), writes lost and files evicted over the cap. */
  cache_share_written?: number;
  cache_share_hits?: number;
  cache_share_dropped?: number;
  cache_share_evicted?: number;
  replicated_files: number;
  replicated_bytes: number;
  replication_failures: number;
  disk_used_ratio: number;
  in_flight: number;
  gap?: boolean;
}

export type LinkState = "healthy" | "degraded" | "failing" | "idle" | "unknown";
export const LINK_STATES: { value: LinkState; label: string }[] = [
  { value: "failing", label: "Failing" },
  { value: "degraded", label: "Degraded" },
  { value: "unknown", label: "Unknown (no report)" },
  { value: "idle", label: "Idle" },
  { value: "healthy", label: "Healthy" },
];

export interface LinkCounts {
  healthy: number;
  degraded: number;
  failing: number;
  idle: number;
  unknown: number;
}

export interface SiteTelemetry {
  site_id: string;
  nodes: number;
  reporting: number;
  requests: number;
  bytes: number;
  errors: number;
  latency_ms: number;
  latency_p95_ms?: number;
  cache_hits: number;
  cache_misses: number;
  /** Cache sync (v42), as in NodePoint; absent while zero. */
  cache_sync_out?: number;
  cache_sync_in?: number;
  cache_sync_dropped?: number;
  peer_hits?: number;
  /** Cache to share (v43), as in NodePoint; absent while zero. */
  cache_share_written?: number;
  cache_share_hits?: number;
  cache_share_dropped?: number;
  cache_share_evicted?: number;
  replicated_bytes: number;
  replication_failures: number;
  disk_used_ratio: number;
  last_sample_at?: string;
}

export interface FleetTelemetry {
  schema: string;
  range: TelemetryRange;
  bucket_seconds: number;
  nodes: number;
  reporting: number;
  clock_skewed: number;
  links: number;
  link_states: LinkCounts;
  points: NodePoint[];
  dropped: number;
  sites?: SiteTelemetry[];
}

export interface NodeTelemetry {
  schema: string;
  node_id: string;
  range: TelemetryRange;
  bucket_seconds: number;
  last_sample_at?: string;
  clock_offset_ms: number;
  clock_skewed: boolean;
  points: NodePoint[];
}

export interface LinkHealth {
  from_node_id?: string;
  to_node_id?: string;
  from_site_id?: string;
  to_site_id?: string;
  state: LinkState;
  reason?: string;
  window_seconds: number;
  requests: number;
  failures: number;
  bytes: number;
  latency_ms: number;
  last_sample_at?: string;
  last_error?: string;
  /** Degraded-latency threshold from the node link's policy (card 42c). */
  slow_ms?: number;
}

export interface LinkHealthPage {
  schema: string;
  items: LinkHealth[];
  counts: LinkCounts;
  next_cursor?: string;
  untracked?: number;
}

export interface LinkPoint {
  at: string;
  missing?: boolean;
  requests: number;
  failures: number;
  bytes: number;
  latency_ms: number;
}

export interface LinkTelemetry {
  schema: string;
  health: LinkHealth;
  range: TelemetryRange;
  bucket_seconds: number;
  points: LinkPoint[];
}

export interface LinkQuery {
  node?: string;
  site?: string;
  from_site?: string;
  to_site?: string;
  state?: LinkState | "";
  /** Only links between two members of this share (card 42c). */
  share?: string;
}

/** api/v1 LinkPolicySpec (card 42c): from -> to is "forward". */
export interface LinkPolicySpec {
  from_node_id: string;
  to_node_id: string;
  enabled: boolean;
  forward_bytes_per_second: number;
  reverse_bytes_per_second: number;
  slow_ms: number;
  max_attempts: number;
  note?: string;
}

export interface LinkPolicy extends LinkPolicySpec {
  schema: string;
  id: string;
  revision: number;
  created_at: string;
  updated_at: string;
  updated_by?: string;
}

export interface LinkPolicyPage {
  schema: string;
  items: LinkPolicy[];
  next_cursor?: string;
}

/** api/v1 bounds and defaults for link policies. */
export const LINK_LIMITS = { maxSlowMs: 60_000, maxAttempts: 20, defaultAttempts: 3, maxMiBs: 100 * 1024 } as const;

/** The policy's side seen from node `from` toward `to`: its cap for data from -> to. */
export function capFor(p: LinkPolicySpec, from: string, to: string): number {
  return p.from_node_id === from && p.to_node_id === to ? p.forward_bytes_per_second : p.reverse_bytes_per_second;
}

function policyBody(s: LinkPolicySpec) {
  const body: Record<string, unknown> = {
    schema: NetSchemas.linkPolicyRequest,
    from_node_id: s.from_node_id,
    to_node_id: s.to_node_id,
    enabled: s.enabled,
    forward_bytes_per_second: s.forward_bytes_per_second,
    reverse_bytes_per_second: s.reverse_bytes_per_second,
    slow_ms: s.slow_ms,
    max_attempts: s.max_attempts,
  };
  if (s.note) body["note"] = s.note;
  return body;
}

export interface TransportSettings {
  schema?: string;
  revision: number;
  concurrency: number;
  poll_interval_seconds: number;
  handshake_timeout_seconds: number;
  response_timeout_seconds: number;
  idle_timeout_seconds: number;
  max_idle_per_peer: number;
  note?: string;
  updated_at?: string;
  updated_by?: string;
}

export type TransportKnob = Exclude<keyof TransportSettings, "schema" | "revision" | "note" | "updated_at" | "updated_by">;

/** The knobs with their api/v1 bounds (transportFields). */
export const KNOBS: { key: TransportKnob; label: string; unit: string; min: number; max: number; hint: string }[] = [
  { key: "concurrency", label: "Transfers per node", unit: "", min: 1, max: 64, hint: "Files one node downloads at once." },
  { key: "poll_interval_seconds", label: "Poll interval", unit: "s", min: 2, max: 3600, hint: "How often a receiver checks each sender's inventory (jittered)." },
  { key: "handshake_timeout_seconds", label: "Handshake timeout", unit: "s", min: 1, max: 120, hint: "Mutual-TLS handshake with a peer." },
  { key: "response_timeout_seconds", label: "Response timeout", unit: "s", min: 5, max: 600, hint: "Wait for a peer's response headers." },
  { key: "idle_timeout_seconds", label: "Idle timeout", unit: "s", min: 5, max: 3600, hint: "Pooled peer connections close after this long unused." },
  { key: "max_idle_per_peer", label: "Idle connections per peer", unit: "", min: 1, max: 64, hint: "Pooled idle connections kept per peer." },
];

export interface TransportProblem {
  field?: string;
  message: string;
}

export interface TransportChange {
  field: TransportKnob;
  from: number;
  to: number;
}

export interface TransportValidation {
  schema: string;
  valid: boolean;
  errors: TransportProblem[];
  warnings: TransportProblem[];
  changes: TransportChange[];
  base_revision: number;
  targets: number;
  offline: number;
}

export type TransportNodeState = "applied" | "pending" | "offline" | "failed";
export const NODE_STATES: { value: TransportNodeState; label: string }[] = [
  { value: "failed", label: "Failed" },
  { value: "pending", label: "Pending" },
  { value: "offline", label: "Offline" },
  { value: "applied", label: "Applied" },
];

export interface TransportNode {
  node_id: string;
  hostname?: string;
  site_id?: string;
  conn: Connectivity;
  state: TransportNodeState;
  applied_revision: number;
  applied_known: boolean;
  error?: string;
}

export interface Transport {
  schema: string;
  current: TransportSettings;
  defaults: TransportSettings;
  history: TransportSettings[];
  counts: Record<TransportNodeState, number>;
  nodes: TransportNode[];
}

// ---- overview additions (docs/console-data-contract.md); every new field is optional ----

/** Latency incident of one site (GET /api/v1/telemetry/events), newest first. */
export interface CDNEvent {
  id: string;
  at: string;
  site_id: string;
  kind: "latency.open" | "latency.escalate" | "latency.recover";
  severity: "warning" | "critical" | "info";
  latency_ms: number;
  latency_p95_ms?: number;
  threshold_ms: number;
  requests: number;
}

export interface CDNEventPage {
  schema: string;
  items: CDNEvent[];
  next_cursor?: string;
}

/** One share as the Overview shows it; rate and conflicts are absent on older controllers. */
export interface ShareLive {
  id: string;
  name: string;
  paused: boolean;
  /** Bytes received per second by the share's members (last 5 minutes). */
  transfer_bps?: number;
  conflicts?: number;
}

export interface ShareOverview {
  shares: ShareLive[];
  /** Shares with at least one open conflict; undefined when the controller does not count them. */
  withConflicts?: number;
}

interface SharePage {
  items: { id: string; name: string; paused: boolean }[];
  next_cursor?: string;
  stats?: Record<string, { transfer_bps?: number; conflicts?: number }>;
  shares_with_conflicts?: number;
}

/** Site location and impact fields the controller may add to a site. */
/** POST /api/v1/config/retry-reachable: online servers woken to fetch the current revision. */
export interface ConfigRetry {
  schema: string;
  revision: number;
  retried: string[];
  skipped: { node_id: string; reason: "offline" | "stale" | "unknown" | "in_sync" }[];
}
export interface SiteGeo {
  city?: string;
  latitude?: number;
  longitude?: number;
  shares_affected?: number;
}

const enc = encodeURIComponent;
const sig = (signal?: AbortSignal) => (signal ? { signal } : {});
const clean = (q: Record<string, string | number | undefined>) => {
  const out: Record<string, string | number> = {};
  for (const [k, v] of Object.entries(q)) if (v !== undefined && v !== "") out[k] = v;
  return out;
};

/** Only the knobs and note: what PUT and validate accept. */
export function settingsBody(s: Pick<TransportSettings, TransportKnob | "note">) {
  const body: Record<string, unknown> = { schema: NetSchemas.settings };
  for (const k of KNOBS) body[k.key] = s[k.key];
  if (s.note) body["note"] = s.note;
  return body;
}

export const net = {
  fleet: (range: TelemetryRange, signal?: AbortSignal) =>
    api.get<FleetTelemetry>("/api/v1/telemetry", { query: { range }, schema: NetSchemas.fleet, ...sig(signal) }),
  node: (id: string, range: TelemetryRange, signal?: AbortSignal) =>
    api.get<NodeTelemetry>(`/api/v1/nodes/${enc(id)}/telemetry`, { query: { range }, schema: NetSchemas.node, ...sig(signal) }),
  links: (q: LinkQuery, after?: string, limit = 50, signal?: AbortSignal) =>
    api.get<LinkHealthPage>("/api/v1/telemetry/links", {
      query: clean({ ...q, after, limit }),
      schema: NetSchemas.linkPage,
      ...sig(signal),
    }),
  siteLinks: (q: LinkQuery, after?: string, limit = 1000, signal?: AbortSignal) =>
    api.get<LinkHealthPage>("/api/v1/telemetry/site-links", {
      query: clean({ site: q.site, from_site: q.from_site, to_site: q.to_site, state: q.state, after, limit }),
      schema: NetSchemas.linkPage,
      ...sig(signal),
    }),
  link: (from: string, to: string, range: TelemetryRange, signal?: AbortSignal) =>
    api.get<LinkTelemetry>(`/api/v1/telemetry/links/${enc(from)}/${enc(to)}`, { query: { range }, schema: NetSchemas.link, ...sig(signal) }),
  siteLink: (from: string, to: string, range: TelemetryRange, signal?: AbortSignal) =>
    api.get<LinkTelemetry>(`/api/v1/telemetry/site-links/${enc(from)}/${enc(to)}`, { query: { range }, schema: NetSchemas.link, ...sig(signal) }),
  /** Latency incidents, newest first. Controllers without the feed answer 404. */
  cdnEvents: (limit = 20, signal?: AbortSignal) =>
    api.get<CDNEventPage>("/api/v1/telemetry/events", { query: { limit }, schema: NetSchemas.cdnEvents, ...sig(signal) }),
  /** Every share with its live transfer rate and open conflicts, where reported. */
  async shareOverview(signal?: AbortSignal): Promise<ShareOverview> {
    const shares: ShareLive[] = [];
    let withConflicts: number | undefined;
    let after: string | undefined;
    do {
      const p = await api.get<SharePage>("/api/v1/shares", { query: clean({ limit: 1000, after }), ...sig(signal) });
      for (const s of p.items) {
        const st = p.stats?.[s.id];
        shares.push({
          id: s.id,
          name: s.name,
          paused: s.paused,
          ...(st?.transfer_bps !== undefined ? { transfer_bps: st.transfer_bps } : {}),
          ...(st?.conflicts !== undefined ? { conflicts: st.conflicts } : {}),
        });
      }
      if (p.shares_with_conflicts !== undefined) withConflicts = p.shares_with_conflicts;
      after = p.next_cursor || undefined;
    } while (after && shares.length < 10_000);
    return { shares, ...(withConflicts !== undefined ? { withConflicts } : {}) };
  },

  /** Wake every online server that is behind so it fetches its configuration now (cluster.edit). */
  async retryReachable(): Promise<ConfigRetry> {
    const r = (await api.request<ConfigRetry>("POST", "/api/v1/config/retry-reachable", { schema: "eridian.config_retry_result/v1" })).data;
    return { ...r, retried: r.retried ?? [], skipped: r.skipped ?? [] };
  },
  linkPolicies: (q: { node?: string; peer?: string }, after?: string, limit = 100, signal?: AbortSignal) =>
    api.get<LinkPolicyPage>("/api/v1/link-policies", { query: clean({ ...q, after, limit }), schema: NetSchemas.linkPolicyPage, ...sig(signal) }),
  /** The policy joining a and b (either order), or null. */
  async linkPolicyFor(a: string, b: string, signal?: AbortSignal): Promise<LinkPolicy | null> {
    const p = await net.linkPolicies({ node: a, peer: b }, undefined, 1, signal);
    return p.items[0] ?? null;
  },
  async createLinkPolicy(s: LinkPolicySpec): Promise<LinkPolicy> {
    return (await api.request<LinkPolicy>("POST", "/api/v1/link-policies", { body: policyBody(s), schema: NetSchemas.linkPolicy })).data;
  },
  async updateLinkPolicy(id: string, revision: number, s: LinkPolicySpec): Promise<LinkPolicy> {
    return (
      await api.request<LinkPolicy>("PUT", `/api/v1/link-policies/${enc(id)}`, { body: policyBody(s), ifMatch: revision, schema: NetSchemas.linkPolicy })
    ).data;
  },
  async deleteLinkPolicy(id: string, revision: number): Promise<void> {
    await api.request("DELETE", `/api/v1/link-policies/${enc(id)}`, { ifMatch: revision });
  },

  transport: (signal?: AbortSignal) => api.get<Transport>("/api/v1/transport", { schema: NetSchemas.transport, ...sig(signal) }),
  async validate(s: Pick<TransportSettings, TransportKnob | "note">): Promise<TransportValidation> {
    return (
      await api.request<TransportValidation>("POST", "/api/v1/transport/validate", { body: settingsBody(s), schema: NetSchemas.validation })
    ).data;
  },
  async apply(revision: number, s: Pick<TransportSettings, TransportKnob | "note">): Promise<Transport> {
    return (
      await api.request<Transport>("PUT", "/api/v1/transport", {
        body: settingsBody(s),
        ...(revision > 0 ? { ifMatch: revision } : {}),
        schema: NetSchemas.transport,
      })
    ).data;
  },
  async rollback(current: number, to: number, note?: string): Promise<Transport> {
    return (
      await api.request<Transport>("POST", "/api/v1/transport/rollback", {
        body: { schema: NetSchemas.rollback, revision: to, ...(note ? { note } : {}) },
        ...(current > 0 ? { ifMatch: current } : {}),
        schema: NetSchemas.transport,
      })
    ).data;
  },
};

// ---- formatting and judgments shared by the views ----

export function fmtBytes(n: number): string {
  if (!Number.isFinite(n)) return "—";
  const u = ["B", "KB", "MB", "GB", "TB", "PB"];
  let i = 0;
  while (Math.abs(n) >= 1000 && i < u.length - 1) {
    n /= 1000;
    i++;
  }
  return `${n >= 100 || i === 0 ? Math.round(n) : n.toFixed(1)} ${u[i]}`;
}

export function fmtRate(perSecond: number, unit = "/s"): string {
  if (perSecond === 0) return `0${unit}`;
  if (perSecond < 0.1) return `<0.1${unit}`;
  return `${perSecond >= 100 ? Math.round(perSecond) : perSecond.toFixed(1)}${unit}`;
}

export function pct(part: number, whole: number): string {
  if (!whole) return "—";
  const p = (100 * part) / whole;
  return `${p >= 10 || p === 0 ? Math.round(p) : p.toFixed(1)}%`;
}

export const linkTone: Record<LinkState, "good" | "warn" | "bad" | "muted"> = {
  healthy: "good",
  degraded: "warn",
  failing: "bad",
  idle: "muted",
  unknown: "muted",
};
export const linkLabel: Record<LinkState, string> = {
  healthy: "Healthy",
  degraded: "Degraded",
  failing: "Failing",
  idle: "Idle",
  unknown: "Unknown",
};

/** Affected = failing + degraded; observed = everything with a report. */
export function affected(c: LinkCounts): { affected: number; observed: number; unknown: number } {
  return { affected: c.failing + c.degraded, observed: c.healthy + c.degraded + c.failing + c.idle, unknown: c.unknown };
}

/**
 * Data older than this many seconds is labeled stale: two buckets for
 * node data, the health window for links.
 */
export function staleAfter(bucketSeconds: number): number {
  return Math.max(60, 2 * bucketSeconds);
}

export function isStale(iso: string | undefined, seconds: number, now = Date.now()): boolean {
  return !iso || now - Date.parse(iso) > seconds * 1000;
}
