// Edge features (contract v47, docs/edge-features-contract.md section 5):
// wire types of the optional service settings edges apply to requests, and
// of the three service endpoints of section 5.4. They mirror
// api/v1/edge_features.go; absent means the behaviour of contract v46.

export type CompressionMode = "off" | "gzip" | "gzip_br";
export type OriginSecurityMode = "drop" | "pass";
export type UnknownCountryMode = "deny" | "allow";
export type PathMatchKind = "prefix" | "suffix" | "exact";
export type PathCacheMode = "bypass" | "ttl";
export type LogClientIP = "full" | "truncated" | "none";
export type RedirectStatus = 301 | 302 | 307 | 308;

export interface HeaderValue {
  name: string;
  value: string;
}
export interface HeaderEdits {
  set?: HeaderValue[];
  remove?: string[];
}
export interface HSTS {
  /** Required; 0 tells browsers to forget the policy. */
  max_age_seconds: number;
  include_subdomains?: boolean;
}
export interface HeaderRules extends HeaderEdits {
  origin_security?: OriginSecurityMode;
  hsts?: HSTS;
}
export interface CORS {
  /** "*" alone, or origins as browsers send them. */
  origins: string[];
  allow_headers?: string[];
  expose_headers?: string[];
  max_age_seconds?: number;
}
export interface SignedURLs {
  /** Stored credentials of kind edge.url_signing; the first signs, every one verifies. */
  key_ids: string[];
  max_lifetime_seconds?: number;
}
export interface AccessRules {
  deny_ips?: string[];
  allow_ips?: string[];
  allow_countries?: string[];
  deny_countries?: string[];
  unknown_country?: UnknownCountryMode;
}
export interface RateLimit {
  requests: number;
  /** 1, 10 or 60. */
  window_seconds: number;
}
export interface PathRule {
  name: string;
  match: { kind: PathMatchKind; path: string };
  redirect?: { to: string; status?: number; keep_rest?: boolean; keep_query?: boolean };
  cache?: { mode: PathCacheMode; ttl_seconds?: number };
  headers?: HeaderEdits;
}
export interface AccessLog {
  enabled: boolean;
  client_ip?: LogClientIP;
  retention_days?: number;
  max_total_bytes?: number;
}
export interface NegativeCache {
  not_found_ttl_seconds?: number;
  redirect_ttl_seconds?: number;
}

/** The edge settings of a service: top-level fields of ServiceRequest and Service. */
export interface EdgeFeatures {
  compression?: { mode: CompressionMode };
  headers?: HeaderRules;
  cors?: CORS;
  signed_urls?: SignedURLs;
  access?: AccessRules;
  rate_limit?: RateLimit;
  rules?: PathRule[];
  access_log?: AccessLog;
}

/** The JSON names of EdgeFeatures, in the order of the editor. */
export const EDGE_FIELDS = ["compression", "headers", "cors", "signed_urls", "access", "rate_limit", "rules", "access_log"] as const;
export type EdgeField = (typeof EDGE_FIELDS)[number];

/** Edge feature names, as edges report them and targets list the missing ones. */
export type EdgeFeature =
  | "signed_urls"
  | "access_rules"
  | "country_rules"
  | "guarded_prefixes"
  | "compression"
  | "headers"
  | "cors"
  | "negative_cache"
  | "path_rules"
  | "rate_limit"
  | "access_log";

/** api/v1 EdgeFeature.Text. */
export const edgeFeatureText: Record<EdgeFeature, string> = {
  signed_urls: "signed URLs",
  access_rules: "IP rules",
  country_rules: "country rules",
  guarded_prefixes: "protected paths of other services",
  compression: "compression",
  headers: "response header settings",
  cors: "CORS settings",
  negative_cache: 'keeping "not found" answers',
  path_rules: "path rules",
  rate_limit: "rate limits",
  access_log: "access logs",
};

/** ServicePreview.protection and the audit events: protecting settings a change adds or removes, as JSON paths. */
export interface ProtectionChange {
  added?: string[];
  removed?: string[];
}

export const CREDENTIAL_KIND_URL_SIGNING = "edge.url_signing";

// ---- section 5.4: service endpoints ----

/** POST /api/v1/services/{id}/signed-links (eridian.signed_link_request/v1). */
export interface SignedLinkRequest {
  path: string;
  query?: string;
  scope: "path" | "prefix";
  expires_in_seconds: number;
  client_ip?: string;
  /** A domain or zone host of the service. */
  host: string;
}
export interface SignedLink {
  url: string;
  expires_at: string;
}

/** POST /api/v1/services/{id}/edge-check (api/v1/edge_check.go): nothing is contacted or written. */
export interface EdgeCheckRequest {
  draft_id?: string;
  url: string;
  method: "GET" | "HEAD" | "OPTIONS";
  client_ip?: string;
  origin?: string;
  accept_encoding?: string;
}
/** not_checked: an edge runs the step but the controller could not; the edge may refuse the request there. */
export type EdgeCheckResult = "pass" | "stop" | "not_used" | "not_checked";
export interface EdgeCheckStep {
  /** route, protected_path, method, suspended, access, rate_limit, https_redirect, cors, prefix_redirect, encoded_slash, signature, rule, content. */
  step: string;
  result: EdgeCheckResult;
  /** A stable code; for refusals the one the edge answers with. */
  reason?: string;
  message?: string;
}
export interface EdgeCheckCache {
  mode: "share" | "uncached" | "bypass" | "cache";
  ttl_seconds?: number;
  /** "rule", "service" or "origin" (then ttl_seconds applies when the origin names no time). */
  ttl_from?: string;
  not_found_ttl_seconds?: number;
  redirect_ttl_seconds?: number;
}
export interface EdgeCheck {
  schema?: string;
  /** The expected status; 200 stands for the content, if it exists. 0: this service does not answer the URL. */
  status: number;
  /** false: a step was not checked, so the edge may still refuse the request. */
  complete: boolean;
  location?: string;
  steps: EdgeCheckStep[];
  rule?: { index: number; name: string };
  cache?: EdgeCheckCache;
  headers: HeaderValue[] | null;
  notes: string[] | null;
}

/** GET /api/v1/services/{id}/access-log (api/v1/edge_log.go, eridian.access_log_list/v1). Logs stay on the edges. */
export interface AccessLogFile {
  name: string;
  size: number;
  started_at?: string;
  ended_at?: string;
  current?: boolean;
}
export interface AccessLogState {
  files: AccessLogFile[] | null;
  total: number;
  total_bytes: number;
  /** Time of the oldest line the edge still has. */
  oldest_at?: string;
  /** Why the edge is not writing right now (e.g. the disk is nearly full); empty: it writes. */
  paused?: string;
  /** Lines the edge dropped (full queue, write error or full disk). */
  dropped?: number;
}
export type AccessLogNodeState = "ok" | "offline" | "unsupported" | "error";
export interface AccessLogNode {
  node_id: string;
  name: string;
  state: AccessLogNodeState;
  message?: string;
  log?: AccessLogState;
}
export interface AccessLogList {
  schema?: string;
  /** Logging is on for the service. */
  enabled: boolean;
  nodes: AccessLogNode[];
}

/** One line of an access log (section 12.2). Never a query string, signature or full Referer. */
export interface AccessLogLine {
  time: string;
  host?: string;
  method?: string;
  path?: string;
  status?: number;
  bytes?: number;
  duration_ms?: number;
  cache?: string;
  encoding?: string;
  protocol?: string;
  tls?: string;
  client_ip?: string;
  country?: string;
  range?: string;
  referer_host?: string;
  user_agent?: string;
  rule?: string;
  refused?: string;
}
