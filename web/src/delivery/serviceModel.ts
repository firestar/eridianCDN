// Service form model (card 29): the editable shape of a ServiceRequest
// (strings for numeric inputs, rows for endpoints) and the conversions
// both ways. Kept free of React so it is unit-tested.

import { splitList, type CachePolicy, type CacheQuery, type CacheSyncMode, type EndpointKind, type ListenerKind, type OriginKind, type ServiceRequest } from "./api";
import { fromEdge, missingEdge, toEdge, type EdgeFormState } from "./edge/model";
import { EDGE_FIELDS } from "./edge/types";
import { fromDelivery, missingSite, toDelivery, type SiteFormState } from "./site/model";

export const DELIVERY = "/delivery";
export const ZONES = "/zones";
/** A draft opened on the Rollouts tab. */
export const rolloutsHref = (draftId: string) => `/delivery?draft=${encodeURIComponent(draftId)}#rollouts`;

export interface EndpointRow {
  key: number;
  name: string;
  kind: EndpointKind;
  url: string;
  hostHeader: string;
  /** Site mode (contract v51): send the visitor's host name to this upstream instead of a fixed one. */
  hostFromClient: boolean;
  bucket: string;
  region: string;
  keyPrefix: string;
  credentialRef: string;
  timeout: string;
}

export interface ServiceFormState {
  name: string;
  description: string;
  domains: string;
  prefix: string;
  listeners: ListenerKind[];
  ttl: string;
  originKind: OriginKind;
  share: string;
  sub: string;
  index: string;
  endpoints: EndpointRow[];
  hcPath: string;
  hcInterval: string;
  hcTimeout: string;
  hcUnhealthy: string;
  hcHealthy: string;
  cacheOn: boolean;
  cacheDefaultTTL: string;
  cacheMaxTTL: string;
  cacheOverride: boolean;
  cacheSWR: string;
  cacheSIE: string;
  cacheQuery: CacheQuery;
  cacheParams: string;
  cacheHeaders: string;
  cacheMaxBytes: string;
  /** Cache sync (v42): push fresh fills to the service's other edges. */
  cacheSyncMode: CacheSyncMode;
  /** The request carried sync settings (kept when the mode is off). */
  cacheSyncSet: boolean;
  /** Bytes; empty: the server default (64 MiB, at most the cache's object limit). */
  cacheSyncMaxBytes: string;
  /** Seconds. */
  cacheSyncMinTTL: string;
  /** Cache to share (v43): the share fresh fills are saved to; empty: off. */
  cacheShareId: string;
  /** Bytes; empty: the server default (64 MiB, at most the cache's object limit). */
  cacheShareMaxBytes: string;
  /** Bytes one edge keeps in the share; empty: the server default (4 GiB). */
  cacheShareMaxTotal: string;
  tlsCert: string;
  tlsRedirect: boolean;
  tlsH2: boolean;
  tlsH3: boolean;
  sites: string[];
  groups: string[];
  nodes: string[];
  excludes: string[];
  customerId: string;
  /** Edge settings (contract v47): compression, headers, CORS, access, path rules, logs. */
  edge: EdgeFormState;
  /** Delivery mode (contract v51): files or a whole site, with the site's body limit and DNS. */
  site: SiteFormState;
  /** Fields of the loaded request and of its cache policy that this form does not show; written back unchanged. */
  extra: Record<string, unknown>;
  extraCache: Record<string, unknown>;
}

const REQUEST_FIELDS = new Set<string>(["schema", "name", "description", "domains", "path_prefix", "listeners", "origin", "targets", "index_document", "policy_ttl_seconds", "customer_id", "cache", "tls", "delivery", ...EDGE_FIELDS]);
const CACHE_FIELDS = new Set<string>(["default_ttl_seconds", "max_ttl_seconds", "override_origin", "stale_while_revalidate_seconds", "stale_if_error_seconds", "query", "query_params", "key_headers", "max_object_bytes", "sync", "share", "negative"]);
const unshown = (o: object | undefined, shown: Set<string>) => Object.fromEntries(Object.entries(o ?? {}).filter(([k]) => !shown.has(k)));

let rowKey = 0;

export function newEndpoint(kind: EndpointKind = "upstream", n = 1): EndpointRow {
  return { key: ++rowKey, name: n === 1 ? "primary" : `fallback-${n - 1}`, kind, url: "", hostHeader: "", hostFromClient: false, bucket: "", region: "", keyPrefix: "", credentialRef: "", timeout: "" };
}

const str = (n: number | undefined) => (n ? String(n) : "");

export function emptyForm(): ServiceFormState {
  return fromRequest(undefined);
}

/** Form state of req (undefined: a new share service). */
export function fromRequest(req: ServiceRequest | undefined): ServiceFormState {
  const o = req?.origin ?? {};
  const c = req?.cache;
  const hc = o.health_check;
  return {
    name: req?.name ?? "",
    description: req?.description ?? "",
    domains: (req?.domains ?? []).join(", "),
    prefix: req?.path_prefix ?? "/",
    listeners: req?.listeners?.length ? [...req.listeners] : ["http"],
    ttl: str(req?.policy_ttl_seconds),
    originKind: o.kind === "proxy" ? "proxy" : "share",
    share: o.share_id ?? "",
    sub: o.path ?? "",
    index: req ? (req.index_document ?? "") : "index.html",
    endpoints: (o.endpoints ?? []).map((e) => ({
      key: ++rowKey,
      name: e.name,
      kind: e.kind,
      url: e.url,
      hostHeader: e.host_header ?? "",
      hostFromClient: !!e.host_from_client,
      bucket: e.bucket ?? "",
      region: e.region ?? "",
      keyPrefix: e.key_prefix ?? "",
      credentialRef: e.credential_ref ?? "",
      timeout: str(e.timeout_seconds),
    })),
    hcPath: hc?.path ?? "",
    hcInterval: str(hc?.interval_seconds),
    hcTimeout: str(hc?.timeout_seconds),
    hcUnhealthy: str(hc?.unhealthy_threshold),
    hcHealthy: str(hc?.healthy_threshold),
    cacheOn: !!c,
    cacheDefaultTTL: c ? String(c.default_ttl_seconds) : "300",
    cacheMaxTTL: str(c?.max_ttl_seconds),
    cacheOverride: !!c?.override_origin,
    cacheSWR: str(c?.stale_while_revalidate_seconds),
    cacheSIE: str(c?.stale_if_error_seconds),
    cacheQuery: c?.query ?? "all",
    cacheParams: (c?.query_params ?? []).join(", "),
    cacheHeaders: (c?.key_headers ?? []).join(", "),
    cacheMaxBytes: str(c?.max_object_bytes),
    cacheSyncMode: c?.sync?.mode === "push" ? "push" : "off",
    cacheSyncSet: !!c?.sync,
    cacheSyncMaxBytes: str(c?.sync?.max_object_bytes),
    cacheSyncMinTTL: c?.sync?.min_ttl_seconds ? String(c.sync.min_ttl_seconds) : "60",
    cacheShareId: c?.share?.share_id ?? "",
    cacheShareMaxBytes: str(c?.share?.max_object_bytes),
    cacheShareMaxTotal: str(c?.share?.max_total_bytes),
    tlsCert: req?.tls?.certificate_id ?? "",
    tlsRedirect: !!req?.tls?.redirect_http,
    tlsH2: !!req?.tls?.http2,
    tlsH3: !!req?.tls?.http3,
    sites: [...(req?.targets.site_ids ?? [])],
    groups: [...(req?.targets.group_ids ?? [])],
    nodes: [...(req?.targets.node_ids ?? [])],
    excludes: [...(req?.targets.exclude_node_ids ?? [])],
    customerId: req?.customer_id ?? "",
    edge: fromEdge(req, c?.negative, !req),
    site: fromDelivery(req?.delivery),
    extra: unshown(req, REQUEST_FIELDS),
    extraCache: unshown(c, CACHE_FIELDS),
  };
}

/** Non-negative integer of s; undefined when empty (server default). */
function num(s: string): number | undefined {
  const t = s.trim();
  if (!t) return undefined;
  const n = Number(t);
  return Number.isFinite(n) ? Math.trunc(n) : NaN;
}

function set<T extends object, K extends keyof T>(o: T, k: K, v: T[K] | undefined): void {
  if (v !== undefined && v !== "" && !(typeof v === "number" && v === 0)) o[k] = v;
}

const trimSlashes = (s: string) => s.trim().replace(/^\/+|\/+$/g, "");

/**
 * What choosing a delivery mode changes in the rest of the form. A whole
 * site needs a proxy origin, so a share origin becomes a proxy with one
 * empty endpoint; nothing else is rewritten, so switching back restores the
 * form as it was (the settings site mode does not use are only left out of
 * the request, see toRequest).
 */
export function withMode(f: ServiceFormState, mode: string): Partial<ServiceFormState> {
  const site = { ...f.site, mode };
  if (mode !== "site" || f.originKind === "proxy") return { site };
  return { site, originKind: "proxy", ...(f.endpoints.length === 0 ? { endpoints: [newEndpoint()] } : {}) };
}

/** The ServiceRequest the form describes. Validation is the server's. */
export function toRequest(f: ServiceFormState): ServiceRequest {
  const site = f.site.mode === "site";
  const req: ServiceRequest = {
    ...(f.extra as Partial<ServiceRequest>),
    name: f.name.trim(),
    domains: splitList(f.domains),
    path_prefix: f.prefix.trim() || "/",
    listeners: [...f.listeners],
    origin: {},
    targets: {},
  };
  set(req, "description", f.description.trim());
  set(req, "policy_ttl_seconds", num(f.ttl));
  set(req, "customer_id", f.customerId);
  if (f.originKind === "share") {
    req.origin = { share_id: f.share };
    set(req.origin, "path", trimSlashes(f.sub));
    set(req, "index_document", f.index.trim());
  } else {
    req.origin = {
      kind: "proxy",
      endpoints: f.endpoints.map((r) => {
        const e: NonNullable<ServiceRequest["origin"]["endpoints"]>[number] = { name: r.name.trim(), kind: r.kind, url: r.url.trim() };
        if (r.kind === "upstream") {
          // Either the visitor's host name (site mode only) or a fixed one, never both.
          if (site && r.hostFromClient) e.host_from_client = true;
          else set(e, "host_header", r.hostHeader.trim());
        } else {
          set(e, "bucket", r.bucket.trim());
          set(e, "region", r.region.trim());
          set(e, "key_prefix", trimSlashes(r.keyPrefix));
          set(e, "credential_ref", r.credentialRef.trim());
        }
        set(e, "timeout_seconds", num(r.timeout));
        return e;
      }),
    };
    const hc: NonNullable<ServiceRequest["origin"]["health_check"]> = {};
    set(hc, "path", trimSlashes(f.hcPath));
    set(hc, "interval_seconds", num(f.hcInterval));
    set(hc, "timeout_seconds", num(f.hcTimeout));
    set(hc, "unhealthy_threshold", num(f.hcUnhealthy));
    set(hc, "healthy_threshold", num(f.hcHealthy));
    if (Object.keys(hc).length) req.origin.health_check = hc;
    if (f.cacheOn) {
      const c: CachePolicy = {
        ...(f.extraCache as Partial<CachePolicy>),
        // A whole site has no default cache time (contract v51 section 4.2).
        default_ttl_seconds: site ? 0 : (num(f.cacheDefaultTTL) ?? 0),
        max_ttl_seconds: num(f.cacheMaxTTL) ?? 0,
        query: f.cacheQuery,
        max_object_bytes: num(f.cacheMaxBytes) ?? 0,
      };
      if (f.cacheOverride && !site) c.override_origin = true;
      set(c, "stale_while_revalidate_seconds", num(f.cacheSWR));
      set(c, "stale_if_error_seconds", num(f.cacheSIE));
      if (f.cacheQuery === "allowlist") c.query_params = splitList(f.cacheParams);
      const hs = splitList(f.cacheHeaders);
      if (hs.length) c.key_headers = hs;
      // Off without stored sync settings stays absent, so untouched services round-trip unchanged.
      if (f.cacheSyncMode === "push" || f.cacheSyncSet)
        c.sync = { mode: f.cacheSyncMode, max_object_bytes: num(f.cacheSyncMaxBytes) ?? 0, min_ttl_seconds: num(f.cacheSyncMinTTL) ?? 0 };
      // Not in site mode: a share holds one file per path.
      if (f.cacheShareId && !site) c.share = { share_id: f.cacheShareId, max_object_bytes: num(f.cacheShareMaxBytes) ?? 0, max_total_bytes: num(f.cacheShareMaxTotal) ?? 0 };
      req.cache = c;
    }
  }
  if (f.listeners.includes("https")) {
    const t: NonNullable<ServiceRequest["tls"]> = {};
    set(t, "certificate_id", f.tlsCert);
    if (f.tlsRedirect && f.listeners.includes("http")) t.redirect_http = true;
    if (f.tlsH2) t.http2 = true;
    if (f.tlsH3) t.http3 = true;
    if (Object.keys(t).length) req.tls = t;
  }
  const t = req.targets;
  if (f.sites.length) t.site_ids = [...f.sites];
  if (f.groups.length) t.group_ids = [...f.groups];
  if (f.nodes.length) t.node_ids = [...f.nodes];
  if (f.excludes.length) t.exclude_node_ids = [...f.excludes];
  const edge = toEdge(f.edge, f.originKind === "proxy");
  Object.assign(req, edge.features);
  if (req.cache && edge.negative) req.cache.negative = edge.negative;
  // Files mode is absent, so a service that never was a site stays byte for byte what it was.
  const d = toDelivery(f.site);
  if (d) req.delivery = d;
  return req;
}

/** What blocks submitting (client-side hints; the server decides). */
export function missing(f: ServiceFormState): string[] {
  const out: string[] = [];
  if (!f.name.trim()) out.push("a name");
  if (!splitList(f.domains).length) out.push("a domain");
  if (!f.listeners.length) out.push("a listener");
  if (f.originKind === "share" && !f.share) out.push("a share");
  if (f.originKind === "proxy" && (!f.endpoints.length || f.endpoints.some((e) => !e.url.trim() || !e.name.trim()))) out.push("an endpoint name and URL");
  if (!f.sites.length && !f.groups.length && !f.nodes.length) out.push("a target");
  out.push(...missingEdge(f.edge));
  out.push(...missingSite(f.site, { proxy: f.originKind === "proxy", endpointKinds: f.endpoints.map((e) => e.kind) }));
  return out;
}

/** Human summary of an origin for lists. */
export function originSummary(req: Pick<ServiceRequest, "origin">, shareName: (id: string) => string): string {
  const o = req.origin;
  if (o.kind === "proxy") {
    const eps = o.endpoints ?? [];
    return `Proxy · ${eps.map((e) => `${e.name} (${e.kind === "object" ? `bucket ${e.bucket ?? ""}` : e.url})`).join(" → ") || "no endpoints"}`;
  }
  return `Share ${o.share_id ? shareName(o.share_id) : "—"}${o.path ? ` / ${o.path}` : ""}`;
}

/** Deep link to one service: its detail on Delivery, or its zone routes on the Zones page. */
export function serviceHref(id: string, tab: "services" | "zones" = "services"): string {
  return tab === "zones" ? `/zones?service=${encodeURIComponent(id)}#zones` : `/delivery?service=${encodeURIComponent(id)}#services`;
}

/** Test a URL on the Zones page, preselecting a zone (and path). */
export function zoneTestHref(zoneId = "", path = ""): string {
  const q = new URLSearchParams();
  if (zoneId) q.set("zone", zoneId);
  if (path) q.set("path", path);
  const s = q.toString();
  return `/zones${s ? `?${s}` : ""}#test`;
}

/** The DNS records view of one zone on the Zones page (optionally keeping the service filter). */
export function zoneDnsHref(zoneId: string, serviceId = ""): string {
  const q = new URLSearchParams();
  if (serviceId) q.set("service", serviceId);
  q.set("dns", zoneId);
  return `/zones?${q.toString()}#zones`;
}
/** "HTTP → HTTPS", "HTTP + HTTPS", "HTTPS" or "HTTP". */
export function listenerText(s: Pick<ServiceRequest, "listeners" | "tls">): string {
  const http = s.listeners.includes("http");
  const https = s.listeners.includes("https");
  if (http && https) return s.tls?.redirect_http ? "HTTP → HTTPS" : "HTTP + HTTPS";
  return https ? "HTTPS" : http ? "HTTP" : "No listener";
}

/** "5 min", "1 h", "45 s": a cache or policy lifetime. */
export function ttlText(seconds: number): string {
  if (seconds <= 0) return "0 s";
  if (seconds % 86400 === 0) return `${seconds / 86400} d`;
  if (seconds % 3600 === 0) return `${seconds / 3600} h`;
  if (seconds % 60 === 0) return `${seconds / 60} min`;
  return `${seconds} s`;
}

export type StatusTone = "good" | "warn" | "bad" | "muted";
/**
 * A target that was never meant to serve: a server without the edge role
 * (the lookups of a targeted site, "not_edge") or one the placement
 * excludes on purpose ("excluded"). No count or status includes them.
 * Held, draining, offline and other blocked edges are meant to serve and
 * do count.
 */
export function neverServes(state: string | undefined): boolean {
  return state === "not_edge" || state === "excluded";
}

/** The targets that are meant to serve (see neverServes). */
export function edgeTargets<T extends { state: string }>(targets: readonly T[]): T[] {
  return targets.filter((t) => !neverServes(t.state));
}

/** "Ready edges" of a resolution: how many serve, out of the edge-role servers the placement selects. */
export function readyEdges(res: { serving: number; targets: readonly { state: string }[] }): { serving: number; total: number } {
  return { serving: res.serving, total: edgeTargets(res.targets).length };
}

/** Service state from where it is served (undefined: not resolved yet). */
export function serviceStatus(res: { serving: number; targets: readonly { state: string }[]; suspended?: string } | undefined): { text: string; tone: StatusTone } {
  if (!res) return { text: "Checking", tone: "muted" };
  if (res.suspended) return { text: "Suspended", tone: "bad" };
  const { serving, total } = readyEdges(res);
  if (total === 0) return { text: "No targets", tone: "warn" };
  if (serving === 0) return { text: "Not serving", tone: "bad" };
  if (serving < total) return { text: "Partly serving", tone: "warn" };
  return { text: "Serving", tone: "good" };
}

/** Lookup redundancy of a zone: assigned hosts against how many are healthy (null: health unknown). */
export function lookupState(assigned: number, healthy: number | null): { text: string; tone: StatusTone; weak: boolean } {
  if (assigned === 0) return { text: "No lookup", tone: "bad", weak: true };
  if (healthy === 0) return { text: "All lookups down", tone: "bad", weak: true };
  if (assigned === 1) return { text: "Single lookup", tone: "warn", weak: true };
  if (healthy !== null && healthy < assigned) return { text: `${assigned - healthy} down`, tone: "warn", weak: healthy < 2 };
  return { text: "", tone: "good", weak: false };
}

/** The zone and request path a full URL addresses; null when it is not an http(s) URL of a known zone hostname. */
export function parseTestUrl<Z extends { id: string; hostname: string }>(text: string, zones: readonly Z[]): { zone: Z; path: string } | null {
  let u: URL;
  try {
    u = new URL(text.trim());
  } catch {
    return null;
  }
  if (u.protocol !== "http:" && u.protocol !== "https:") return null;
  const zone = zones.find((z) => z.hostname.toLowerCase() === u.hostname.toLowerCase());
  return zone ? { zone, path: `${u.pathname}${u.search}` } : null;
}

/** Services that publish a share (share origin), by name. Replication alone never appears here. */
export function servicesOfShare<T extends Pick<ServiceRequest, "origin" | "name">>(list: T[], shareId: string): T[] {
  return list.filter((s) => s.origin.kind !== "proxy" && s.origin.share_id === shareId).sort((a, b) => a.name.localeCompare(b.name));
}

/**
 * A refusal that names another service by ID ("… is already bound by
 * service svc_…", detail service_id), with the ID replaced by the service's
 * name. Only a service in `visible` (the list this user may read) is named;
 * any other ID stays as it is, so the name of another customer's service is
 * never shown and never asked for.
 */
export function nameServiceInMessage(message: string, serviceId: string | undefined, visible: readonly { id: string; name: string }[]): string {
  const s = serviceId ? visible.find((x) => x.id === serviceId) : undefined;
  if (!s || !s.name || !message.includes(s.id)) return message;
  return message.split(s.id).join(`“${s.name}”`);
}
/** A proxy service that caches nothing on its edges (the default for a new one): the review step says so plainly. */
export function proxyCacheOff(req: Pick<ServiceRequest, "origin" | "cache">): boolean {
  return req.origin.kind === "proxy" && !req.cache;
}
