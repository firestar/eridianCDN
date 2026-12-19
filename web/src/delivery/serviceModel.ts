// Service form model (card 29): the editable shape of a ServiceRequest
// (strings for numeric inputs, rows for endpoints) and the conversions
// both ways. Kept free of React so it is unit-tested.

import { splitList, type CachePolicy, type CacheQuery, type EndpointKind, type ListenerKind, type OriginKind, type ServiceRequest } from "./api";

export interface EndpointRow {
  key: number;
  name: string;
  kind: EndpointKind;
  url: string;
  hostHeader: string;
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
  tlsCert: string;
  tlsRedirect: boolean;
  tlsH2: boolean;
  tlsH3: boolean;
  sites: string[];
  groups: string[];
  nodes: string[];
  excludes: string[];
  customerId: string;
}

let rowKey = 0;

export function newEndpoint(kind: EndpointKind = "upstream", n = 1): EndpointRow {
  return { key: ++rowKey, name: n === 1 ? "primary" : `fallback-${n - 1}`, kind, url: "", hostHeader: "", bucket: "", region: "", keyPrefix: "", credentialRef: "", timeout: "" };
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
    tlsCert: req?.tls?.certificate_id ?? "",
    tlsRedirect: !!req?.tls?.redirect_http,
    tlsH2: !!req?.tls?.http2,
    tlsH3: !!req?.tls?.http3,
    sites: [...(req?.targets.site_ids ?? [])],
    groups: [...(req?.targets.group_ids ?? [])],
    nodes: [...(req?.targets.node_ids ?? [])],
    excludes: [...(req?.targets.exclude_node_ids ?? [])],
    customerId: req?.customer_id ?? "",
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

/** The ServiceRequest the form describes. Validation is the server's. */
export function toRequest(f: ServiceFormState): ServiceRequest {
  const req: ServiceRequest = {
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
        if (r.kind === "upstream") set(e, "host_header", r.hostHeader.trim());
        else {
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
        default_ttl_seconds: num(f.cacheDefaultTTL) ?? 0,
        max_ttl_seconds: num(f.cacheMaxTTL) ?? 0,
        query: f.cacheQuery,
        max_object_bytes: num(f.cacheMaxBytes) ?? 0,
      };
      if (f.cacheOverride) c.override_origin = true;
      set(c, "stale_while_revalidate_seconds", num(f.cacheSWR));
      set(c, "stale_if_error_seconds", num(f.cacheSIE));
      if (f.cacheQuery === "allowlist") c.query_params = splitList(f.cacheParams);
      const hs = splitList(f.cacheHeaders);
      if (hs.length) c.key_headers = hs;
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

/** Deep link to one service in Delivery: its row on Services, or its zone routes. */
export function serviceHref(id: string, tab: "services" | "zones" = "services"): string {
  return `/delivery?service=${encodeURIComponent(id)}#${tab}`;
}

/** Services that publish a share (share origin), by name. Replication alone never appears here. */
export function servicesOfShare<T extends Pick<ServiceRequest, "origin" | "name">>(list: T[], shareId: string): T[] {
  return list.filter((s) => s.origin.kind !== "proxy" && s.origin.share_id === shareId).sort((a, b) => a.name.localeCompare(b.name));
}