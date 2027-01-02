// Delivery API (cards 11, 13, 17, 26-29): published services, origins,
// certificates, drafts and rollouts, zone routes and route tests. Wire
// types mirror api/v1/service.go, origin.go, certificate.go, rollout.go,
// routing.go and routetest.go.

import { api } from "../api/client";
import type { FleetNode, FleetPage, Page } from "../api/types";
import type { CertificateChallenge } from "./acmeDns";
import type { ZoneDns } from "./zoneDns";
import type { EdgeFeature, EdgeFeatures, NegativeCache, ProtectionChange } from "./edge/types";
import { onlyServerSentUnknown } from "./edge/model";

export const DeliverySchemas = {
  service: "eridian.service/v1",
  serviceRequest: "eridian.service_request/v1",
  serviceResolution: "eridian.service_resolution/v1",
  zone: "eridian.zone_route/v1",
  zoneRequest: "eridian.zone_route_request/v1",
  routeTestRequest: "eridian.route_test_request/v1",
  routeTest: "eridian.route_test/v1",
  routeFiles: "eridian.route_files/v1",
  draft: "eridian.service_draft/v1",
  draftRequest: "eridian.service_draft_request/v1",
  preview: "eridian.service_preview/v1",
  rollout: "eridian.service_rollout/v1",
  rolloutRequest: "eridian.rollout_request/v1",
  rolloutPlan: "eridian.rollout_plan/v1",
  drift: "eridian.service_drift/v1",
  purgeRequest: "eridian.cache_purge_request/v1",
  purge: "eridian.cache_purge/v1",
  serviceCache: "eridian.service_cache/v1",
  purgePreview: "eridian.cache_purge_preview/v1",
  certificate: "eridian.certificate/v1",
  certificateRequest: "eridian.certificate_request/v1",
  geoipStatus: "eridian.geoip_status/v1",
  geoipRefresh: "eridian.geoip_refresh/v1",
} as const;

export type ListenerKind = "http" | "https";
export const LISTENERS: { value: ListenerKind; label: string }[] = [
  { value: "http", label: "HTTP (edge.listen)" },
  { value: "https", label: "HTTPS (edge.tls_listen)" },
];

export interface ServiceTargets {
  site_ids?: string[];
  group_ids?: string[];
  node_ids?: string[];
  exclude_node_ids?: string[];
}

export type OriginKind = "share" | "proxy";
export type EndpointKind = "upstream" | "object";
export const ENDPOINT_KINDS: { value: EndpointKind; label: string }[] = [
  { value: "upstream", label: "HTTP(S) upstream" },
  { value: "object", label: "S3-compatible bucket" },
];

export interface OriginEndpoint {
  name: string;
  kind: EndpointKind;
  url: string;
  host_header?: string;
  /** Site mode only (contract v51): send the visitor's Host to this upstream instead of host_header or the URL host. */
  host_from_client?: boolean;
  bucket?: string;
  region?: string;
  key_prefix?: string;
  credential_ref?: string;
  timeout_seconds?: number;
}

export interface OriginHealthCheck {
  path?: string;
  interval_seconds?: number;
  timeout_seconds?: number;
  unhealthy_threshold?: number;
  healthy_threshold?: number;
}

export interface ServiceOrigin {
  kind?: OriginKind;
  share_id?: string;
  path?: string;
  endpoints?: OriginEndpoint[];
  health_check?: OriginHealthCheck;
}

export type CacheQuery = "all" | "ignore" | "allowlist";
export const CACHE_QUERY: { value: CacheQuery; label: string }[] = [
  { value: "all", label: "Every query parameter" },
  { value: "ignore", label: "Ignore the query" },
  { value: "allowlist", label: "Only listed parameters" },
];

/** Cache sync (v42): "push" shares fresh origin fills with the service's other edges. */
export type CacheSyncMode = "off" | "push";

export interface CacheSync {
  mode: CacheSyncMode;
  /** Larger entries are not synced. 0 on requests: 64 MiB, at most the policy's max_object_bytes. */
  max_object_bytes: number;
  /** Freshness an entry must have left to be synced. 0 on requests: 60. */
  min_ttl_seconds: number;
}

/** Cache to share (v43): edges write fresh origin fills into the share and serve misses from their local copy. Absent: off. */
export interface CacheShare {
  share_id: string;
  /** Larger objects are not written. 0 on requests: 64 MiB, at most the policy's max_object_bytes. */
  max_object_bytes: number;
  /** What one edge keeps in the share before it deletes its least recently used files. 0 on requests: 4 GiB. */
  max_total_bytes: number;
}
export interface CachePolicy {
  default_ttl_seconds: number;
  max_ttl_seconds: number;
  override_origin?: boolean;
  stale_while_revalidate_seconds?: number;
  stale_if_error_seconds?: number;
  query: CacheQuery;
  query_params?: string[];
  key_headers?: string[];
  max_object_bytes: number;
  sync?: CacheSync;
  share?: CacheShare;
  /** Keep the origin's "not found" answers and permanent redirects for a short time, in memory (v47). Absent: off. */
  negative?: NegativeCache;
}

/** One edge's cache sync counters over the summary's window (all its services). */
export interface CacheSyncNode {
  node_id: string;
  cache_sync_out: number;
  cache_sync_in: number;
  cache_sync_dropped: number;
  /** Cache hits served from entries a peer filled (part of cache_hits). */
  peer_hits: number;
  cache_hits: number;
  /** Cache to share (v43); absent while zero. cache_share_hits is part of cache_hits. */
  cache_share_written?: number;
  cache_share_hits?: number;
  cache_share_dropped?: number;
  cache_share_evicted?: number;
}

/** GET /api/v1/telemetry/services `cache_sync`: per-edge cache sync and cache to share counters over the last hour. */
export interface CacheSyncSummary {
  window_seconds: number;
  nodes: CacheSyncNode[];
}

export interface ServiceTLS {
  certificate_id?: string;
  redirect_http?: boolean;
  http2?: boolean;
  http3?: boolean;
}

/**
 * How edges answer a service (contract v51, docs/site-mode-contract.md).
 * files: the file CDN (GET and HEAD, no cookies). site: a whole web
 * application behind a proxy origin: every method, cookies and credentials
 * pass to the origin, and only what is the same for everybody is cached.
 */
export type DeliveryMode = "files" | "site";

/** Service.delivery; absent means files. */
export interface ServiceDelivery {
  mode: DeliveryMode;
  /** Site only. Largest request body; 0 or absent on requests: 32 MiB. */
  max_body_bytes?: number;
  /** Site only. Eridian keeps an address record per domain that lists the edges serving the site; absent: DNS is the operator's. */
  dns?: ZoneDns | null;
}
export interface DeliveryService extends EdgeFeatures {
  schema: string;
  id: string;
  name: string;
  description?: string;
  domains: string[];
  path_prefix: string;
  listeners: ListenerKind[];
  origin: ServiceOrigin;
  targets: ServiceTargets;
  index_document?: string;
  policy_ttl_seconds: number;
  customer_id?: string;
  cache?: CachePolicy;
  tls?: ServiceTLS;
  delivery?: ServiceDelivery;
  revision: number;
}

export interface ServiceRequest extends EdgeFeatures {
  name: string;
  description?: string;
  domains: string[];
  path_prefix?: string;
  listeners: ListenerKind[];
  origin: ServiceOrigin;
  targets: ServiceTargets;
  index_document?: string;
  policy_ttl_seconds?: number;
  customer_id?: string;
  cache?: CachePolicy;
  tls?: ServiceTLS;
  delivery?: ServiceDelivery;
}

/** The request that recreates s (for drafts of an existing service). */
export function requestOf(s: DeliveryService): ServiceRequest {
  const { schema: _s, id: _i, revision: _r, ...rest } = s;
  return rest;
}

export type TargetState =
  | "serving"
  | "excluded"
  | "not_edge"
  | "not_approved"
  | "no_member"
  | "held"
  | "draining"
  | "maintenance"
  | "folder_unavailable"
  /** The server runs a version without a protecting feature the service needs, so it does not get the service (v47). */
  | "unsupported";

export const targetStateText: Record<TargetState, string> = {
  serving: "Serving",
  excluded: "Excluded",
  not_edge: "No edge role",
  not_approved: "Not approved",
  no_member: "Not a share member",
  held: "Delivery held",
  draining: "Draining",
  maintenance: "Maintenance",
  folder_unavailable: "Share folder unavailable",
  unsupported: "Needs an upgrade",
};

/** Requests and response bytes per second over the last complete minutes (edge usage counters). */
export interface ServiceRate {
  service_id: string;
  rps: number;
  /** Bytes per second. */
  egress_bps: number;
  window_seconds: number;
}

export interface ServiceResolution {
  schema: string;
  service_id: string;
  revision: number;
  /** missing and message: the features an unsupported server lacks, and what to do about it (v47). */
  targets: { node_id: string; name: string; state: TargetState; delivered: boolean; path?: string; missing?: EdgeFeature[]; message?: string }[];
  serving: number;
  suspended?: string;
  /** Absent when no edge reported usage for the service (unknown, not 0). */
  rate?: ServiceRate;
}

export type RoutingStrategy = "least_utilization" | "least_connections" | "weighted_round_robin" | "consistent_hash";
export const STRATEGIES: { value: RoutingStrategy; label: string }[] = [
  { value: "least_utilization", label: "Least utilization" },
  { value: "least_connections", label: "Least connections" },
  { value: "weighted_round_robin", label: "Weighted round robin" },
  { value: "consistent_hash", label: "Consistent hash" },
];

/** site: one site with an optional fallback site; global: the nearest site with an eligible edge (contract v44). */
export type ZoneScope = "site" | "global";

export interface ZoneRoute {
  schema: string;
  id: string;
  service_id: string;
  /** Absent on records before v44: site. */
  scope?: ZoneScope;
  /** The zone's site (scope site); absent for global zones. */
  site_id?: string;
  /** Global zones only: the sites it is restricted to (absent: every site). */
  site_ids?: string[];
  hostname: string;
  edge_domain: string;
  lookup_node_ids: string[];
  strategy: RoutingStrategy;
  fallback_site_id?: string;
  /** Managed DNS records (v41, zoneDns.ts); absent or null: the operator manages DNS. */
  dns?: ZoneDns | null;
  revision: number;
}

export type ZoneRequest = Omit<ZoneRoute, "schema" | "id" | "revision">;

// ---- global zones: site decision and IP geolocation database (contract v44, api/v1/geo.go) ----

export interface GeoLocation {
  source: "ip" | "request";
  ip?: string;
  country?: string;
  city?: string;
  latitude: number;
  longitude: number;
}

export interface RouteSiteDistance {
  site_id: string;
  name?: string;
  /** From the client (or the lookup's site); -1: unknown. */
  distance_km: number;
  selected?: boolean;
}

export interface GeoTrace {
  reason: "nearest_to_client" | "lookup_site" | (string & {});
  detail?: string;
  client_location?: GeoLocation;
  /** Candidate sites in the order tried. */
  sites: RouteSiteDistance[];
  selected_site_id?: string;
  database?: string;
}

export interface ClientLocation {
  latitude: number;
  longitude: number;
}

export type GeoIPState = "ok" | "missing" | "stale" | "disabled" | "not_needed";

export interface GeoIPStatus {
  schema: string;
  state: GeoIPState | (string & {});
  enabled: boolean;
  needed: boolean;
  version?: string;
  sha256?: string;
  size?: number;
  source_url?: string;
  built_at?: string;
  downloaded_at?: string;
  checked_at?: string;
  error?: string;
  age_days?: number;
  next_check?: string;
  attribution: string;
}

export type RejectReason =
  | "held"
  | "draining"
  | "maintenance"
  | "index_unknown"
  | "index_expired"
  | "file_not_held"
  | "health_unknown"
  | "health_expired"
  | "probe_failed"
  | "not_serving"
  | "loop"
  | "fallback_not_needed"
  | "no_path"
  | "internal_only";

export const rejectText: Record<RejectReason, string> = {
  held: "Delivery held on this edge",
  draining: "Edge is draining",
  maintenance: "Edge is in maintenance",
  index_unknown: "Lookup has no replica index of this edge yet",
  index_expired: "Replica index of this edge expired",
  file_not_held: "Edge does not hold the file",
  health_unknown: "Edge status never probed",
  health_expired: "Edge status probe expired",
  probe_failed: "Latest edge status probe failed",
  not_serving: "Edge does not serve this service",
  loop: "Edge host is a zone hostname (loop)",
  fallback_not_needed: "Fallback site not needed",
  no_path: "Lookup cannot reach this edge either way",
  internal_only: "Internal-only edge",
};

export interface RouteCandidate {
  node_id: string;
  site_id: string;
  host: string;
  fallback?: boolean;
  state: string;
  holds_file: boolean;
  index_age_ms: number;
  health_age_ms: number;
  eligible: boolean;
  selected?: boolean;
  reason?: RejectReason;
  detail?: string;
  in_flight?: number;
  bytes_per_second?: number;
  capacity_bytes_per_second?: number;
  /** The reason comes from the test's failure simulation. */
  simulated?: boolean;
}

export interface RouteTrace {
  schema: string;
  lookup_node_id: string;
  time: string;
  host: string;
  path: string;
  snapshot_revision: number;
  route_id?: string;
  route_revision?: number;
  service_id?: string;
  share_id?: string;
  strategy?: RoutingStrategy;
  key?: string;
  status: number;
  message?: string;
  location?: string;
  selected_node_id?: string;
  fallback?: boolean;
  candidates: RouteCandidate[];
  simulated?: boolean;
  /** Simulation claim version the lookup applied (card PG2; 2 = combined failure sets). */
  sim_version?: number;
  /** Network the lookup classified the client as (card PD3 gap). */
  client_network?: ClientNetwork;
  /** A global zone's site decision (contract v44); absent for site zones and older lookups. */
  geo?: GeoTrace;
}

export interface RouteTestHop {
  node_id?: string;
  name?: string;
  address?: string;
  url: string;
  status?: number;
  error?: string;
  elapsed_ms: number;
  headers?: Record<string, string>;
  body_bytes: number;
  truncated?: boolean;
  sha256?: string;
  preview?: string;
}

export type RouteTestOutcome = "served" | "rejected" | "edge_failed" | "lookup_unreachable";

/** "combined" (card PG2) names its failures in the RouteSimulation lists; the URL tester offers the single scenarios. */
export type SimScenario = "edge_offline" | "edge_stale" | "site_unavailable" | "lookup_offline" | "combined";
export const SCENARIOS: { value: SimScenario | ""; label: string; hint: string }[] = [
  { value: "", label: "Normal", hint: "The real decision, nothing simulated." },
  { value: "edge_offline", label: "Best edge offline", hint: "The edge the lookup would pick answers no status probes." },
  { value: "edge_stale", label: "Best edge index stale", hint: "The lookup's replica index of that edge has expired." },
  { value: "site_unavailable", label: "All local edges unavailable", hint: "Every edge of the zone's site is offline; the fallback site answers." },
  { value: "lookup_offline", label: "Lookup host down", hint: "The lookup that would answer is down; another lookup of the zone is asked." },
];

export interface RouteSimulation {
  scenario: SimScenario;
  node_ids?: string[];
  /** Combined failure sets (scenario "combined" only). */
  down_site_ids?: string[];
  offline_edge_ids?: string[];
  stale_edge_ids?: string[];
  offline_lookup_ids?: string[];
}
/** Network a route test or preview client is on (card PD3 gap, contract v41): public clients are never sent to internal-only edges. */
export type ClientNetwork = "public" | "internal";
export const CLIENT_NETWORKS: { value: ClientNetwork | ""; label: string; hint: string }[] = [
  { value: "", label: "Automatic", hint: "Classified by the controller's own address, usually internal." },
  { value: "internal", label: "Internal", hint: "A client on a private network: internal-only edges may serve it." },
  { value: "public", label: "Public (internet)", hint: "A client on the internet: internal-only edges are refused (internal_only)." },
];

export interface RouteTest {
  schema: string;
  zone_id: string;
  service_id: string;
  method: string;
  url: string;
  tested_at: string;
  outcome: RouteTestOutcome;
  lookup: RouteTestHop;
  trace?: RouteTrace;
  edge?: RouteTestHop;
  simulation?: RouteSimulation;
  baseline_node_id?: string;
  skipped_lookups?: string[];
  /** Network the lookup treated the client as (card PD3 gap, contract v41). */
  client_network?: ClientNetwork;
}

export interface RouteTestOptions {
  method?: "GET" | "HEAD";
  lookupNodeId?: string;
  simulate?: RouteSimulation;
  traceOnly?: boolean;
  /** Test as a client on this network (card PD3 gap); empty: as the controller. */
  clientNetwork?: ClientNetwork;
  /** Global zones (contract v44): locate this client address, or test from these coordinates (not both). */
  clientIp?: string;
  clientLocation?: ClientLocation;
  signal?: AbortSignal;
}

export interface RouteFile {
  path: string;
  dir?: boolean;
  edges: number;
}

export interface RouteFiles {
  schema: string;
  zone_id: string;
  lookup_node_id: string;
  dir: string;
  entries: RouteFile[];
  truncated?: boolean;
}

// ---- drafts, previews, rollouts (card 28) ----

export interface Actor {
  kind: string;
  id?: string;
}

export interface ServiceDraft {
  schema: string;
  id: string;
  service_id: string;
  base_revision: number;
  spec: ServiceRequest & { schema: string };
  created_by: Actor;
  created_at: string;
  updated_at: string;
  revision: number;
  /** JSON paths of the last write this controller does not know (v47); the preview warns about each. */
  unknown_fields?: string[];
}

export interface ValidationProblem {
  severity: "error" | "warning";
  code: string;
  field?: string;
  message: string;
  details?: Record<string, string>;
}

export type PreviewChange = "add" | "remove" | "update" | "unchanged" | "none";

export interface ServicePreview {
  schema: string;
  draft_id: string;
  service_id: string;
  base_revision: number;
  current_revision: number;
  stale?: boolean;
  valid: boolean;
  problems: ValidationProblem[];
  changes: string[];
  targets: { node_id: string; name: string; site_id?: string; before?: TargetState; after?: TargetState; change: PreviewChange }[];
  summary: { add: number; remove: number; update: number; unchanged: number; serving_after: number };
  /** What the change adds to or takes from the service's protection (v47); absent: nothing. */
  protection?: ProtectionChange;
}

export interface RolloutStage {
  percent: number;
  node_ids?: string[];
}

export type DisconnectedPolicy = "skip" | "wait";

export interface RolloutStrategy {
  stages?: RolloutStage[];
  manual?: boolean;
  bake_seconds?: number;
  stage_timeout_seconds?: number;
  max_failed_nodes?: number;
  disconnected?: DisconnectedPolicy;
}

export type RolloutState = "running" | "paused" | "completed" | "rolled_back" | "superseded";
export type RolloutNodeStatus = "pending" | "applying" | "applied" | "failed" | "disconnected" | "skipped" | "unsupported";
export type RolloutAction = "advance" | "pause" | "resume" | "rollback";

export interface ServiceRollout {
  schema: string;
  id: string;
  service_id: string;
  draft_id?: string;
  from_revision: number;
  to_revision: number;
  previous?: DeliveryService;
  rollback_revision?: number;
  strategy: RolloutStrategy;
  state: RolloutState;
  stage: number;
  message?: string;
  nodes: { node_id: string; stage: number; status?: RolloutNodeStatus; expected_revision: number; applied_revision: number; error?: string }[];
  /** unsupported (v47): released servers that lack a protecting feature and do not get the service; absent while zero. */
  progress: Record<Exclude<RolloutNodeStatus, "unsupported">, number> & { unsupported?: number };
  created_by: Actor;
  created_at: string;
  stage_started_at: string;
  stage_complete_at?: string;
  finished_at?: string;
  revision: number;
}

/** Dry run of a rollout (eridian.rollout_plan/v1): the server's planner, nothing stored. */
export interface RolloutPlan {
  schema: string;
  draft_id: string;
  draft_revision: number;
  service_id: string;
  from_revision: number;
  to_revision: number;
  strategy: RolloutStrategy;
  valid: boolean;
  blocked?: string;
  stages: { percent: number; nodes: number; cumulative: number }[];
  nodes: { node_id: string; name?: string; site_id?: string; stage: number; named?: boolean }[];
  /** About the plan itself (v47), such as a protection released in stages. */
  warnings?: string[];
}
export function rolloutActive(r: ServiceRollout | null | undefined): boolean {
  return !!r && (r.state === "running" || r.state === "paused");
}

/**
 * Whether the service list already says serviceId has no rollout, so
 * GET /services/{id}/rollout (a 404 the browser logs) need not be sent.
 * rollouts is the list's `rollouts` (service ID to rollout ID); undefined
 * from a controller that does not send it: unknown, so ask.
 */
export function neverRolledOut(rollouts: Record<string, string> | undefined, serviceId: string): boolean {
  return rollouts !== undefined && !Object.hasOwn(rollouts, serviceId);
}

export type DriftState = "in_sync" | "pending" | "drifted" | "failed" | "disconnected";

export interface ServiceDrift {
  schema: string;
  service_id: string;
  revision: number;
  nodes: { node_id: string; state: DriftState; desired_revision: number; applied_revision: number; connectivity: string; error?: string; since: string }[];
  in_sync: number;
  drifted: number;
  redelivered?: string[];
}

// ---- purges (card 26) ----

export interface CachePurgeRequest {
  paths?: string[];
  prefixes?: string[];
  all?: boolean;
}

export interface CachePurge extends CachePurgeRequest {
  schema: string;
  service_id: string;
  seq: number;
  created_at: string;
  actor: Actor;
}

export interface ServiceCache {
  schema: string;
  service_id: string;
  seq: number;
  floor: number;
  purges: CachePurge[];
  revision: number;
}

/** A purge dry run (card PG4): POST .../purges?dry_run=1, nothing recorded. */
export interface CachePurgePreview {
  schema: string;
  service_id: string;
  service_name: string;
  domains: string[];
  /** False: the service has no edge cache (share folder, or no cache policy); warnings say why. */
  applies: boolean;
  scope: "all" | "paths" | "prefixes" | "mixed";
  paths?: string[];
  prefixes?: string[];
  all?: boolean;
  current_seq: number;
  /** The sequence the purge would get; 0 when it does not apply. */
  next_seq: number;
  /** Retained purges this one folds into the floor. */
  folded: number;
  summary: string[];
  warnings?: string[];
}

// ---- certificates (card 27) ----

export type CertificateSource = "managed" | "imported";
export type CertificateState = "pending" | "active" | "failed" | "expired";

export interface CertificateVersion {
  version: number;
  fingerprint: string;
  serial: string;
  issuer: string;
  dns_names: string[];
  not_before: string;
  not_after: string;
  renew_after?: string;
  installed_at: string;
}

export interface Certificate {
  schema: string;
  id: string;
  name: string;
  source: CertificateSource;
  domains: string[];
  customer_id?: string;
  state: CertificateState;
  current?: CertificateVersion;
  previous?: CertificateVersion;
  renewal?: { last_attempt_at?: string; last_success_at?: string; next_attempt_at?: string; failures?: number; last_error?: string; requested?: boolean };
  revision: number;
  /** Per-domain ACME challenge (card PD5); omitted domains use http-01. */
  challenges?: CertificateChallenge[];
}

export interface CertificateRequest {
  name: string;
  source: CertificateSource;
  domains?: string[];
  customer_id?: string;
  certificate_pem?: string;
  private_key_pem?: string;
  challenges?: CertificateChallenge[];
}

/** Mirrors api/v1 CertificateCovers: exact names or one-label wildcards. */
export function certCovers(names: string[], host: string): boolean {
  host = host.toLowerCase();
  return names.some((n) => {
    n = n.toLowerCase().replace(/\.$/, "");
    if (n === host) return true;
    if (n.startsWith("*.")) {
      const i = host.indexOf(".");
      return i > 0 && host.slice(i + 1) === n.slice(2);
    }
    return false;
  });
}

async function all<T>(path: string, signal?: AbortSignal, query: Record<string, string> = {}): Promise<T[]> {
  const out: T[] = [];
  let after: string | undefined;
  do {
    const p = await api.get<Page<T>>(path, { query: { ...query, limit: 1000, after }, ...(signal ? { signal } : {}) });
    out.push(...p.items);
    after = p.next_cursor || undefined;
  } while (after && out.length < 5000);
  return out;
}

const enc = encodeURIComponent;
const sig = (signal?: AbortSignal) => (signal ? { signal } : {});
/** Service and draft writes refuse fields the controller does not know (v47 section 13.1): a protection under a wrong name must not look saved. */
const STRICT = { strict: 1 };
const unprotect = (allow: boolean) => (allow ? { query: { allow_unprotect: 1 } } : {});

export const delivery = {
  /**
   * Services plus their rates and rollouts. Services without reported usage have no rate (unknown); older controllers send none.
   * rollouts maps a service to its latest rollout's ID; undefined when the controller does not say (older).
   */
  async servicesWithRates(signal?: AbortSignal): Promise<{ services: DeliveryService[]; rates: Record<string, ServiceRate>; rollouts: Record<string, string> | undefined }> {
    const services: DeliveryService[] = [];
    const rates: Record<string, ServiceRate> = {};
    let rollouts: Record<string, string> | undefined = {};
    let after: string | undefined;
    do {
      const p = await api.get<Page<DeliveryService> & { rates?: Record<string, ServiceRate>; rollouts?: Record<string, string> }>("/api/v1/services", {
        query: { limit: 1000, after },
        ...(signal ? { signal } : {}),
      });
      services.push(...p.items);
      Object.assign(rates, p.rates ?? {});
      // One page without the field: the whole answer is unknown.
      rollouts = rollouts && p.rollouts ? Object.assign(rollouts, p.rollouts) : undefined;
      after = p.next_cursor || undefined;
    } while (after && services.length < 5000);
    return { services, rates, rollouts };
  },
  services: (signal?: AbortSignal) => all<DeliveryService>("/api/v1/services", signal),
  async createService(req: ServiceRequest): Promise<DeliveryService> {
    return (
      await api.request<DeliveryService>("POST", "/api/v1/services", {
        query: STRICT,
        body: { schema: DeliverySchemas.serviceRequest, ...req },
        schema: DeliverySchemas.service,
      })
    ).data;
  },
  /** allowUnprotect: the user confirmed that paths the service protected become public (v47 section 13.3). */
  async deleteService(id: string, revision: number, allowUnprotect = false): Promise<void> {
    await api.request("DELETE", `/api/v1/services/${enc(id)}`, { ifMatch: revision, ...unprotect(allowUnprotect) });
  },
  resolution: (id: string, signal?: AbortSignal) =>
    api.get<ServiceResolution>(`/api/v1/services/${enc(id)}/targets`, { schema: DeliverySchemas.serviceResolution, ...sig(signal) }),
  /** Per-edge cache sync counters over the last hour (cluster.read); null when no edge reported cache activity or the controller is older. */
  cacheSync: (signal?: AbortSignal) =>
    api.get<{ cache_sync?: CacheSyncSummary }>("/api/v1/telemetry/services", sig(signal)).then((d) => d.cache_sync ?? null),

  // Drafts and rollouts: every change to a published service goes through
  // a draft, its preview and a staged rollout.
  drafts: (serviceId?: string, signal?: AbortSignal) =>
    all<ServiceDraft>("/api/v1/drafts", signal, serviceId ? { service_id: serviceId } : {}),
  async createDraft(serviceId: string | undefined, spec?: ServiceRequest): Promise<ServiceDraft> {
    return (
      await api.request<ServiceDraft>("POST", "/api/v1/drafts", {
        query: STRICT,
        body: {
          schema: DeliverySchemas.draftRequest,
          ...(serviceId ? { service_id: serviceId } : {}),
          ...(spec ? { spec: { schema: DeliverySchemas.serviceRequest, ...spec } } : {}),
        },
        schema: DeliverySchemas.draft,
      })
    ).data;
  },
  /**
   * Strict, with one exception (edge/model onlyServerSentUnknown): when the only fields refused are ones the
   * controller itself returned in d.spec and the form passed through, the write is repeated without strict.
   */
  /** from: the spec as the controller first sent it to this editor (default d.spec); what it holds may pass without strict. */
  async updateDraft(d: ServiceDraft, spec: ServiceRequest, from: unknown = d.spec): Promise<ServiceDraft> {
    const put = (strict: boolean) =>
      api.request<ServiceDraft>("PUT", `/api/v1/drafts/${enc(d.id)}`, {
        ...(strict ? { query: STRICT } : {}),
        body: { schema: DeliverySchemas.draftRequest, spec: { schema: DeliverySchemas.serviceRequest, ...spec } },
        ifMatch: d.revision,
        schema: DeliverySchemas.draft,
      });
    try {
      return (await put(true)).data;
    } catch (e) {
      if (!onlyServerSentUnknown(e as { code?: string }, from, spec)) throw e;
      return (await put(false)).data;
    }
  },
  async rebaseDraft(d: ServiceDraft, currentRevision: number): Promise<ServiceDraft> {
    return (
      await api.request<ServiceDraft>("PUT", `/api/v1/drafts/${enc(d.id)}`, {
        query: STRICT,
        body: { schema: DeliverySchemas.draftRequest, base_revision: currentRevision, spec: d.spec },
        ifMatch: d.revision,
        schema: DeliverySchemas.draft,
      })
    ).data;
  },
  async deleteDraft(d: ServiceDraft): Promise<void> {
    await api.request("DELETE", `/api/v1/drafts/${enc(d.id)}`, { ifMatch: d.revision });
  },
  preview: (id: string, signal?: AbortSignal) => api.get<ServicePreview>(`/api/v1/drafts/${enc(id)}/preview`, { schema: DeliverySchemas.preview, ...sig(signal) }),
  /** Dry run of startRollout: which servers each stage would release. */
  async rolloutPlan(d: ServiceDraft, strategy: RolloutStrategy, signal?: AbortSignal): Promise<RolloutPlan> {
    return (
      await api.request<RolloutPlan>("POST", `/api/v1/drafts/${enc(d.id)}/rollout/preview`, {
        body: { schema: DeliverySchemas.rolloutRequest, strategy },
        schema: DeliverySchemas.rolloutPlan,
        ...sig(signal),
      })
    ).data;
  },
  /** allowUnprotect: the user confirmed the protection this draft removes. */
  async startRollout(d: ServiceDraft, strategy: RolloutStrategy, allowUnprotect = false): Promise<ServiceRollout> {
    return (
      await api.request<ServiceRollout>("POST", `/api/v1/drafts/${enc(d.id)}/rollout`, {
        ...unprotect(allowUnprotect),
        body: { schema: DeliverySchemas.rolloutRequest, strategy },
        ifMatch: d.revision,
        schema: DeliverySchemas.rollout,
      })
    ).data;
  },
  /** The service's latest rollout, null when it never had one. */
  async rollout(serviceId: string, signal?: AbortSignal): Promise<ServiceRollout | null> {
    const r = await api.request<ServiceRollout>("GET", `/api/v1/services/${enc(serviceId)}/rollout`, { acceptStatus: [404], ...sig(signal) });
    return r.status === 404 ? null : r.data;
  },
  /** allowUnprotect: a rollback to a revision without the protection, confirmed by the user. */
  async rolloutAction(r: ServiceRollout, action: RolloutAction, allowUnprotect = false): Promise<ServiceRollout> {
    return (
      await api.request<ServiceRollout>("POST", `/api/v1/services/${enc(r.service_id)}/rollout/${action}`, {
        ...unprotect(allowUnprotect),
        ifMatch: r.revision,
        schema: DeliverySchemas.rollout,
      })
    ).data;
  },
  drift: (serviceId: string, signal?: AbortSignal) =>
    api.get<ServiceDrift>(`/api/v1/services/${enc(serviceId)}/drift`, { schema: DeliverySchemas.drift, ...sig(signal) }),
  async reconcile(serviceId: string): Promise<ServiceDrift> {
    return (await api.request<ServiceDrift>("POST", `/api/v1/services/${enc(serviceId)}/drift/reconcile`, { schema: DeliverySchemas.drift })).data;
  },

  purges: (serviceId: string, signal?: AbortSignal) =>
    api.get<ServiceCache>(`/api/v1/services/${enc(serviceId)}/purges`, { schema: DeliverySchemas.serviceCache, ...sig(signal) }),
  async purge(serviceId: string, req: CachePurgeRequest): Promise<CachePurge> {
    return (
      await api.request<CachePurge>("POST", `/api/v1/services/${enc(serviceId)}/purges`, {
        body: { schema: DeliverySchemas.purgeRequest, ...req },
        schema: DeliverySchemas.purge,
      })
    ).data;
  },
  async purgePreview(serviceId: string, req: CachePurgeRequest): Promise<CachePurgePreview> {
    return (
      await api.request<CachePurgePreview>("POST", `/api/v1/services/${enc(serviceId)}/purges?dry_run=1`, {
        body: { schema: DeliverySchemas.purgeRequest, ...req },
        schema: DeliverySchemas.purgePreview,
      })
    ).data;
  },

  certificates: (signal?: AbortSignal) => all<Certificate>("/api/v1/certificates", signal),
  async createCertificate(req: CertificateRequest): Promise<Certificate> {
    return (
      await api.request<Certificate>("POST", "/api/v1/certificates", {
        body: { schema: DeliverySchemas.certificateRequest, ...req },
        schema: DeliverySchemas.certificate,
      })
    ).data;
  },
  async updateCertificate(c: Certificate, req: CertificateRequest): Promise<Certificate> {
    return (
      await api.request<Certificate>("PUT", `/api/v1/certificates/${enc(c.id)}`, {
        body: { schema: DeliverySchemas.certificateRequest, ...req },
        ifMatch: c.revision,
        schema: DeliverySchemas.certificate,
      })
    ).data;
  },
  async deleteCertificate(c: Certificate): Promise<void> {
    await api.request("DELETE", `/api/v1/certificates/${enc(c.id)}`, { ifMatch: c.revision });
  },
  async renewCertificate(c: Certificate): Promise<Certificate> {
    return (await api.request<Certificate>("POST", `/api/v1/certificates/${enc(c.id)}/renew`, { schema: DeliverySchemas.certificate })).data;
  },
  async rollbackCertificate(c: Certificate): Promise<Certificate> {
    return (
      await api.request<Certificate>("POST", `/api/v1/certificates/${enc(c.id)}/rollback`, { ifMatch: c.revision, schema: DeliverySchemas.certificate })
    ).data;
  },

  zones: (signal?: AbortSignal) => all<ZoneRoute>("/api/v1/zones", signal),
  async createZone(req: ZoneRequest): Promise<ZoneRoute> {
    return (
      await api.request<ZoneRoute>("POST", "/api/v1/zones", { body: { schema: DeliverySchemas.zoneRequest, ...req }, schema: DeliverySchemas.zone })
    ).data;
  },
  async updateZone(id: string, revision: number, req: ZoneRequest): Promise<ZoneRoute> {
    return (
      await api.request<ZoneRoute>("PUT", `/api/v1/zones/${enc(id)}`, {
        body: { schema: DeliverySchemas.zoneRequest, ...req },
        ifMatch: revision,
        schema: DeliverySchemas.zone,
      })
    ).data;
  },
  async deleteZone(id: string, revision: number): Promise<void> {
    await api.request("DELETE", `/api/v1/zones/${enc(id)}`, { ifMatch: revision });
  },
  async testRoute(id: string, path: string, opts: RouteTestOptions = {}): Promise<RouteTest> {
    return (
      await api.request<RouteTest>("POST", `/api/v1/zones/${enc(id)}/test`, {
        body: {
          schema: DeliverySchemas.routeTestRequest,
          path,
          method: opts.method ?? "GET",
          ...(opts.lookupNodeId ? { lookup_node_id: opts.lookupNodeId } : {}),
          ...(opts.simulate ? { simulate: opts.simulate } : {}),
          ...(opts.traceOnly ? { trace_only: true } : {}),
          ...(opts.clientNetwork ? { client_network: opts.clientNetwork } : {}),
          ...(opts.clientIp ? { client_ip: opts.clientIp } : {}),
          ...(opts.clientLocation ? { client_location: opts.clientLocation } : {}),
        },
        schema: DeliverySchemas.routeTest,
        timeoutMs: 30_000,
        ...sig(opts.signal),
      })
    ).data;
  },
  /** Entries directly below dir (a request path ending in /), from a lookup's replica index. */
  files: (id: string, dir: string, signal?: AbortSignal) =>
    api.get<RouteFiles>(`/api/v1/zones/${enc(id)}/files`, { query: { dir }, schema: DeliverySchemas.routeFiles, timeoutMs: 20_000, ...sig(signal) }),

  /** IP geolocation database of global zones (contract v44). */
  geoip: (signal?: AbortSignal) => api.get<GeoIPStatus>("/api/v1/geoip", { schema: DeliverySchemas.geoipStatus, ...sig(signal) }),
  /** Starts a download now (202); poll geoip() for the outcome. */
  async geoipRefresh(): Promise<GeoIPStatus> {
    return (await api.request<GeoIPStatus>("POST", "/api/v1/geoip/refresh", { body: { schema: DeliverySchemas.geoipRefresh }, schema: DeliverySchemas.geoipStatus })).data;
  },

  /** Nodes with role (optionally in site), name-sorted, at most 1000. */
  async nodesWithRole(role: "edge" | "lookup", site?: string, signal?: AbortSignal): Promise<FleetNode[]> {
    const p: FleetPage = await api.fleet({ role, ...(site ? { site } : {}) }, undefined, 1000, signal);
    return p.items;
  },
};
/** "a.example, b.example" -> ["a.example", "b.example"]. */
export function splitList(s: string): string[] {
  return s
    .split(/[\s,]+/)
    .map((x) => x.trim())
    .filter(Boolean);
}
