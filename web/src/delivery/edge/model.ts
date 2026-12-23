// Edge settings form model (contract v47 section 15): the editable shape of
// a service's edge features and the conversions both ways. Free of React so
// it is unit-tested.
//
// Two rules hold for every conversion:
//  - A setting the user did not touch goes back exactly as it came, with the
//    fields this form does not show. Opening and saving an existing service
//    changes nothing.
//  - Only a new service gets defaults (compression gzip_br, origin security
//    headers passed on for a proxy origin). The API adds none.

import type {
  AccessRules,
  CompressionMode,
  CORS,
  EdgeFeatures,
  EdgeField,
  HeaderEdits,
  HeaderRules,
  LogClientIP,
  NegativeCache,
  OriginSecurityMode,
  PathCacheMode,
  PathMatchKind,
  PathRule,
  ProtectionChange,
  UnknownCountryMode,
} from "./types";

export interface HeaderRow {
  key: number;
  action: "set" | "remove";
  name: string;
  value: string;
}
export interface TextRow {
  key: number;
  value: string;
}
export type RuleAction = "redirect" | "cache" | "headers" | "cache_headers";
export interface RuleRow {
  key: number;
  name: string;
  matchKind: PathMatchKind;
  path: string;
  action: RuleAction;
  to: string;
  status: string;
  keepRest: boolean;
  keepQuery: boolean;
  cacheMode: PathCacheMode;
  ttl: string;
  headers: HeaderRow[];
}

export interface EdgeFormState {
  /** The settings as they were loaded; untouched ones are written back from here. */
  raw: EdgeFeatures;
  rawNegative: NegativeCache | undefined;
  compression: CompressionMode;
  originSecurity: OriginSecurityMode;
  hstsOn: boolean;
  /** Seconds. */
  hstsMaxAge: string;
  hstsSub: boolean;
  headers: HeaderRow[];
  corsMode: "off" | "any" | "list";
  corsOrigins: TextRow[];
  /** Comma-separated header names. */
  corsAllow: string;
  corsExpose: string;
  signedOn: boolean;
  /** The signing key, then the second key kept while rotating; "" for none. */
  keyIds: [string, string];
  signedLifetime: string;
  denyIps: TextRow[];
  allowIps: TextRow[];
  countryMode: "off" | "allow" | "deny";
  countries: string[];
  /** "": the server default for the mode. */
  unknownCountry: "" | UnknownCountryMode;
  rateOn: boolean;
  rateRequests: string;
  rateWindow: string;
  rules: RuleRow[];
  logOn: boolean;
  logClientIp: LogClientIP;
  logRetention: string;
  logMaxBytes: string;
  /** Seconds; empty: off. */
  notFoundTtl: string;
  redirectTtl: string;
}

let rowKey = 0;
const textRows = (l: readonly string[] | undefined): TextRow[] => (l ?? []).map((value) => ({ key: ++rowKey, value }));
export const newTextRow = (): TextRow => ({ key: ++rowKey, value: "" });
export const newHeaderRow = (): HeaderRow => ({ key: ++rowKey, action: "set", name: "", value: "" });
export function newRule(prefix: string, n: number): RuleRow {
  return { key: ++rowKey, name: `rule-${n}`, matchKind: "prefix", path: prefix || "/", action: "redirect", to: "", status: "308", keepRest: false, keepQuery: true, cacheMode: "ttl", ttl: "3600", headers: [] };
}

const str = (n: number | undefined) => (n ? String(n) : "");

function headerRows(h: HeaderEdits | undefined): HeaderRow[] {
  return [
    ...(h?.set ?? []).map((x) => ({ key: ++rowKey, action: "set" as const, name: x.name, value: x.value })),
    ...(h?.remove ?? []).map((name) => ({ key: ++rowKey, action: "remove" as const, name, value: "" })),
  ];
}

function ruleRow(r: PathRule): RuleRow {
  const action: RuleAction = r.redirect ? "redirect" : r.cache && r.headers ? "cache_headers" : r.headers ? "headers" : "cache";
  return {
    key: ++rowKey,
    name: r.name,
    matchKind: r.match.kind,
    path: r.match.path,
    action,
    to: r.redirect?.to ?? "",
    status: String(r.redirect?.status || 308),
    keepRest: !!r.redirect?.keep_rest,
    keepQuery: !!r.redirect?.keep_query,
    cacheMode: r.cache?.mode ?? "ttl",
    ttl: str(r.cache?.ttl_seconds),
    headers: headerRows(r.headers),
  };
}

/** What a service's settings look like in the form. fresh: a new service, which starts with the console's defaults. */
export function fromEdge(f: EdgeFeatures | undefined, negative?: NegativeCache, fresh = false): EdgeFormState {
  const e = f ?? {};
  const a = e.access;
  const any = e.cors?.origins.length === 1 && e.cors.origins[0] === "*";
  const raw: EdgeFeatures = {};
  for (const k of ["compression", "headers", "cors", "signed_urls", "access", "rate_limit", "rules", "access_log"] as const) if (e[k] !== undefined) (raw as Record<string, unknown>)[k] = e[k];
  return {
    raw,
    rawNegative: negative,
    compression: e.compression?.mode ?? (fresh ? "gzip_br" : "off"),
    originSecurity: e.headers?.origin_security ?? (fresh ? "pass" : "drop"),
    hstsOn: !!e.headers?.hsts,
    hstsMaxAge: String(e.headers?.hsts?.max_age_seconds ?? 86400),
    hstsSub: !!e.headers?.hsts?.include_subdomains,
    headers: headerRows(e.headers),
    corsMode: !e.cors ? "off" : any ? "any" : "list",
    corsOrigins: any ? [] : textRows(e.cors?.origins),
    corsAllow: (e.cors?.allow_headers ?? []).join(", "),
    corsExpose: (e.cors?.expose_headers ?? []).join(", "),
    signedOn: !!e.signed_urls,
    keyIds: [e.signed_urls?.key_ids[0] ?? "", e.signed_urls?.key_ids[1] ?? ""],
    signedLifetime: String(e.signed_urls?.max_lifetime_seconds || 604800),
    denyIps: textRows(a?.deny_ips),
    allowIps: textRows(a?.allow_ips),
    countryMode: a?.allow_countries?.length ? "allow" : a?.deny_countries?.length ? "deny" : "off",
    countries: [...(a?.allow_countries?.length ? a.allow_countries : (a?.deny_countries ?? []))],
    unknownCountry: a?.unknown_country ?? "",
    rateOn: !!e.rate_limit,
    rateRequests: str(e.rate_limit?.requests),
    rateWindow: String(e.rate_limit?.window_seconds || 60),
    rules: (e.rules ?? []).map(ruleRow),
    logOn: !!e.access_log?.enabled,
    logClientIp: e.access_log?.client_ip ?? "truncated",
    logRetention: String(e.access_log?.retention_days || 7),
    logMaxBytes: String(e.access_log?.max_total_bytes || 268435456),
    notFoundTtl: str(negative?.not_found_ttl_seconds),
    redirectTtl: str(negative?.redirect_ttl_seconds),
  };
}

// ---- back to the wire ----

/** The part of the form that edits one setting. */
const slices: Record<EdgeField | "negative", (s: EdgeFormState) => unknown> = {
  compression: (s) => s.compression,
  headers: (s) => [s.originSecurity, s.hstsOn, s.hstsMaxAge, s.hstsSub, s.headers],
  cors: (s) => [s.corsMode, s.corsOrigins, s.corsAllow, s.corsExpose],
  signed_urls: (s) => [s.signedOn, s.keyIds, s.signedLifetime],
  access: (s) => [s.denyIps, s.allowIps, s.countryMode, s.countries, s.unknownCountry],
  rate_limit: (s) => [s.rateOn, s.rateRequests, s.rateWindow],
  rules: (s) => s.rules,
  access_log: (s) => [s.logOn, s.logClientIp, s.logRetention, s.logMaxBytes],
  negative: (s) => [s.notFoundTtl, s.redirectTtl],
};
// Row keys are only React identities.
const plain = (v: unknown) => JSON.stringify(v, (k, x: unknown) => (k === "key" ? undefined : x));

/** Whether the user changed the setting since it was loaded. */
export function touched(s: EdgeFormState, field: EdgeField | "negative"): boolean {
  return plain(slices[field](s)) !== plain(slices[field](fromEdge(s.raw, s.rawNegative)));
}

/** Integer of s; undefined when empty. Not a number: NaN, which the server refuses on the field. */
function num(s: string): number | undefined {
  const t = s.trim();
  if (!t) return undefined;
  const n = Number(t);
  return Number.isFinite(n) ? Math.trunc(n) : NaN;
}
const list = (s: string) =>
  s
    .split(/[\s,]+/)
    .map((x) => x.trim())
    .filter(Boolean);
const values = (rows: readonly TextRow[]) => rows.map((r) => r.value.trim()).filter(Boolean);

function edits(rows: readonly HeaderRow[]): HeaderEdits {
  const out: HeaderEdits = {};
  const set = rows.filter((r) => r.action === "set" && r.name.trim()).map((r) => ({ name: r.name.trim(), value: r.value }));
  const remove = rows.filter((r) => r.action === "remove" && r.name.trim()).map((r) => r.name.trim());
  if (set.length) out.set = set;
  if (remove.length) out.remove = remove;
  return out;
}

function buildHeaders(s: EdgeFormState, proxy: boolean): HeaderRules | undefined {
  const { origin_security: was, hsts: _h, set: _s, remove: _r, ...rest } = s.raw.headers ?? {};
  const h: HeaderRules = { ...rest, ...edits(s.headers) };
  // "pass" needs a proxy origin; "drop" is written only where the service said so before.
  if (proxy && s.originSecurity === "pass") h.origin_security = "pass";
  else if (proxy && was) h.origin_security = "drop";
  if (s.hstsOn) h.hsts = { max_age_seconds: num(s.hstsMaxAge) ?? 0, ...(s.hstsSub ? { include_subdomains: true } : {}) };
  return Object.keys(h).length ? h : undefined;
}

function buildCors(s: EdgeFormState): CORS | undefined {
  if (s.corsMode === "off") return undefined;
  const { allow_headers: _a, expose_headers: _e, ...rest } = s.raw.cors ?? { origins: [] };
  const c: CORS = { ...rest, origins: s.corsMode === "any" ? ["*"] : values(s.corsOrigins) };
  if (list(s.corsAllow).length) c.allow_headers = list(s.corsAllow);
  if (list(s.corsExpose).length) c.expose_headers = list(s.corsExpose);
  return c;
}

function buildAccess(s: EdgeFormState): AccessRules | undefined {
  const a: AccessRules = {};
  if (values(s.denyIps).length) a.deny_ips = values(s.denyIps);
  if (values(s.allowIps).length) a.allow_ips = values(s.allowIps);
  if (s.countryMode !== "off" && s.countries.length) {
    a[s.countryMode === "allow" ? "allow_countries" : "deny_countries"] = [...s.countries];
    if (s.unknownCountry) a.unknown_country = s.unknownCountry;
  }
  return Object.keys(a).length ? a : undefined;
}

function buildRule(r: RuleRow): PathRule {
  const out: PathRule = { name: r.name.trim(), match: { kind: r.matchKind, path: r.path.trim() } };
  if (r.action === "redirect") {
    out.redirect = { to: r.to.trim(), status: num(r.status) ?? 308 };
    if (r.keepRest && r.matchKind === "prefix") out.redirect.keep_rest = true;
    if (r.keepQuery) out.redirect.keep_query = true;
    return out;
  }
  if (r.action !== "headers") out.cache = r.cacheMode === "ttl" ? { mode: "ttl", ttl_seconds: num(r.ttl) ?? 0 } : { mode: "bypass" };
  if (r.action !== "cache") out.headers = edits(r.headers);
  return out;
}

/**
 * The edge settings the form describes. proxy: the origin is a proxy (origin
 * security headers and the negative cache exist only there).
 */
export function toEdge(s: EdgeFormState, proxy: boolean): { features: EdgeFeatures; negative: NegativeCache | undefined } {
  const out: EdgeFeatures = {};
  const put = <K extends EdgeField>(k: K, build: () => EdgeFeatures[K], force = false) => {
    const v = touched(s, k) || force ? build() : s.raw[k];
    if (v !== undefined) out[k] = v;
  };
  put("compression", () => (s.compression === "off" && !s.raw.compression ? undefined : { mode: s.compression }));
  // A service that passed the origin's headers and became a share service must not keep "pass".
  put("headers", () => buildHeaders(s, proxy), !proxy && s.raw.headers?.origin_security === "pass");
  put("cors", () => buildCors(s));
  put("signed_urls", () => (s.signedOn ? { key_ids: s.keyIds.filter(Boolean), max_lifetime_seconds: num(s.signedLifetime) ?? 0 } : undefined));
  put("access", () => buildAccess(s));
  put("rate_limit", () => (s.rateOn ? { requests: num(s.rateRequests) ?? 0, window_seconds: num(s.rateWindow) ?? 0 } : undefined));
  put("rules", () => (s.rules.length ? s.rules.map(buildRule) : undefined));
  put("access_log", () =>
    s.logOn ? { enabled: true, client_ip: s.logClientIp, retention_days: num(s.logRetention) ?? 0, max_total_bytes: num(s.logMaxBytes) ?? 0 } : undefined,
  );
  let negative = s.rawNegative;
  if (touched(s, "negative")) {
    const n: NegativeCache = {};
    if (num(s.notFoundTtl)) n.not_found_ttl_seconds = num(s.notFoundTtl)!;
    if (num(s.redirectTtl)) n.redirect_ttl_seconds = num(s.redirectTtl)!;
    negative = Object.keys(n).length ? n : undefined;
  }
  return { features: out, negative: proxy ? negative : undefined };
}

/** What the edge settings still need before saving (client-side hints; the server decides). */
export function missingEdge(s: EdgeFormState): string[] {
  const out: string[] = [];
  if (s.signedOn && !s.keyIds.some(Boolean)) out.push("a signing key");
  if (s.corsMode === "list" && !values(s.corsOrigins).length) out.push("a site for CORS");
  if (s.rateOn && !s.rateRequests.trim()) out.push("a number of requests for the rate limit");
  if (s.countryMode !== "off" && !s.countries.length) out.push("a country");
  return out;
}

// ---- known sets ----

export interface Option<V extends string = string> {
  value: V;
  label: string;
}
export const COMPRESSION_MODES: Option<CompressionMode>[] = [
  { value: "off", label: "Off" },
  { value: "gzip", label: "gzip" },
  { value: "gzip_br", label: "gzip and Brotli" },
];
export const ORIGIN_SECURITY: Option<OriginSecurityMode>[] = [
  { value: "drop", label: "Remove them" },
  { value: "pass", label: "Pass them on" },
];
export const HSTS_AGES: Option[] = [
  { value: "0", label: "Off: browsers forget it" },
  { value: "86400", label: "1 day" },
  { value: "2592000", label: "30 days" },
  { value: "31536000", label: "1 year" },
];
export const LINK_LIFETIMES: Option[] = [
  { value: "3600", label: "1 hour" },
  { value: "86400", label: "1 day" },
  { value: "604800", label: "7 days" },
  { value: "2592000", label: "30 days" },
  { value: "31536000", label: "1 year" },
];
export const RATE_WINDOWS: Option[] = [
  { value: "1", label: "second" },
  { value: "10", label: "10 seconds" },
  { value: "60", label: "minute" },
];
export const MATCH_KINDS: Option<PathMatchKind>[] = [
  { value: "prefix", label: "starts with" },
  { value: "suffix", label: "ends with" },
  { value: "exact", label: "is exactly" },
];
export const RULE_ACTIONS: Option<RuleAction>[] = [
  { value: "redirect", label: "Redirect" },
  { value: "cache", label: "Change caching" },
  { value: "headers", label: "Change headers" },
  { value: "cache_headers", label: "Change caching and headers" },
];
export const REDIRECT_STATUS: Option[] = [
  { value: "308", label: "308 permanent" },
  { value: "301", label: "301 permanent (may turn POST into GET)" },
  { value: "307", label: "307 temporary" },
  { value: "302", label: "302 temporary (may turn POST into GET)" },
];
export const CACHE_MODES: Option<PathCacheMode>[] = [
  { value: "ttl", label: "Keep for a set time" },
  { value: "bypass", label: "Never cache" },
];
export const LOG_ADDRESS: Option<LogClientIP>[] = [
  { value: "truncated", label: "Shortened (IPv4 /24, IPv6 /48)" },
  { value: "full", label: "Full address" },
  { value: "none", label: "Not written" },
];
export const LOG_RETENTION: Option[] = ["1", "7", "14", "30", "90"].map((d) => ({ value: d, label: d === "1" ? "1 day" : `${d} days` }));
export const LOG_SIZES: Option[] = [
  { value: String(64 << 20), label: "64 MiB" },
  { value: String(256 << 20), label: "256 MiB" },
  { value: String(1 << 30), label: "1 GiB" },
  { value: String(4 * 2 ** 30), label: "4 GiB" },
];
export const UNKNOWN_COUNTRY: Option<"" | UnknownCountryMode>[] = [
  { value: "", label: "Default for the list" },
  { value: "deny", label: "Refuse" },
  { value: "allow", label: "Let in" },
];
/** Response header names offered when adding a header; any other token can be typed. */
export const COMMON_HEADERS = [
  "Cache-Control",
  "Content-Disposition",
  "Content-Security-Policy",
  "Cross-Origin-Resource-Policy",
  "Permissions-Policy",
  "Referrer-Policy",
  "Timing-Allow-Origin",
  "X-Content-Type-Options",
  "X-Frame-Options",
  "X-Robots-Tag",
];

/** opts plus the stored value when it is not among them, so a value set through the API stays selected. */
export function withCurrent(opts: readonly Option[], value: string, label: (v: string) => string): Option[] {
  return !value || opts.some((o) => o.value === value) ? [...opts] : [...opts, { value, label: label(value) }];
}

/** "90 s", "5 min", "1 h", "30 d". */
export function secondsText(v: string | number): string {
  const n = Number(v);
  if (!Number.isFinite(n) || n <= 0) return "0 s";
  if (n % 86400 === 0) return `${n / 86400} d`;
  if (n % 3600 === 0) return `${n / 3600} h`;
  if (n % 60 === 0) return `${n / 60} min`;
  return `${n} s`;
}
export function bytesText(v: string | number): string {
  const n = Number(v);
  if (!Number.isFinite(n) || n <= 0) return "0";
  if (n % 2 ** 30 === 0) return `${n / 2 ** 30} GiB`;
  if (n % 2 ** 20 === 0) return `${n / 2 ** 20} MiB`;
  return `${Math.round(n / 2 ** 20)} MiB`;
}

// ---- one line per section: what is on ----

const count = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;
const line = (parts: (string | false)[], none: string) => parts.filter(Boolean).join(" · ") || none;

export function deliverySummary(s: EdgeFormState, proxy: boolean, https: boolean): string {
  return line(
    [
      s.compression !== "off" && `Compression ${s.compression === "gzip" ? "gzip" : "gzip and Brotli"}`,
      proxy && s.originSecurity === "pass" && "origin security headers passed on",
      s.hstsOn && https && (num(s.hstsMaxAge) ? `HTTPS only for ${secondsText(s.hstsMaxAge)}` : "HTTPS-only being undone"),
      // A row without a name is not sent, so it is not counted.
      s.headers.some((h) => h.name.trim()) && count(s.headers.filter((h) => h.name.trim()).length, "header change"),
      s.corsMode === "any" && "any site may read",
      s.corsMode === "list" && `${count(values(s.corsOrigins).length, "site")} may read`,
    ],
    "Nothing on",
  );
}

export function accessSummary(s: EdgeFormState): string {
  const ips = values(s.denyIps).length;
  const allowed = values(s.allowIps).length;
  return line(
    [
      s.signedOn && "Signed links only",
      ips > 0 && `${count(ips, "address", "addresses")} blocked`,
      allowed > 0 && `${count(allowed, "address", "addresses")} allowed`,
      s.countryMode === "allow" && `only ${count(s.countries.length, "country", "countries")}`,
      s.countryMode === "deny" && `${count(s.countries.length, "country", "countries")} blocked`,
      s.rateOn && `${s.rateRequests.trim() || "?"} requests per ${RATE_WINDOWS.find((w) => w.value === s.rateWindow)?.label ?? `${s.rateWindow} s`}`,
    ],
    "Open to everyone",
  );
}

export function rulesSummary(s: EdgeFormState): string {
  if (!s.rules.length) return "No rules";
  const redirects = s.rules.filter((r) => r.action === "redirect").length;
  return `${count(s.rules.length, "rule")}${redirects ? ` · ${count(redirects, "redirect")}` : ""}`;
}

export function logsSummary(s: EdgeFormState): string {
  if (!s.logOn) return "Off";
  const addr = s.logClientIp === "full" ? "full addresses" : s.logClientIp === "none" ? "no addresses" : "shortened addresses";
  return `On · ${addr} · kept ${s.logRetention === "1" ? "1 day" : `${s.logRetention} days`}, at most ${bytesText(s.logMaxBytes)} per server`;
}

/** The section of the editor a field of a server error or preview problem belongs to. */
export type EdgeSection = "delivery" | "access" | "rules" | "logs";
export function sectionOfField(field: string | undefined): EdgeSection | null {
  const f = (field ?? "").replace(/^spec\./, "");
  const top = f.split(/[.[]/)[0];
  if (top === "compression" || top === "headers" || top === "cors") return "delivery";
  if (top === "signed_urls" || top === "access" || top === "rate_limit") return "access";
  if (top === "rules") return "rules";
  if (top === "access_log") return "logs";
  return null;
}

/** Whether a problem or error field is at or below one of the JSON paths. */
export function fieldAt(field: string | undefined, ...paths: string[]): boolean {
  const f = (field ?? "").replace(/^spec\./, "");
  return paths.some((p) => f === p || f.startsWith(`${p}.`) || f.startsWith(`${p}[`));
}

// ---- protection (sections 4.1 and 13.3) ----

export interface Protection {
  /** JSON path of the setting. */
  field: string;
  /** What it does, for a badge title. */
  text: string;
}

/** The settings that protect a service: an edge without them must not serve it. */
export function protections(f: EdgeFeatures): Protection[] {
  const out: Protection[] = [];
  if (f.signed_urls) out.push({ field: "signed_urls", text: "signed links only" });
  const a = f.access;
  if (a?.deny_ips?.length) out.push({ field: "access.deny_ips", text: "blocked addresses" });
  if (a?.allow_ips?.length) out.push({ field: "access.allow_ips", text: "allowed addresses" });
  if (a?.allow_countries?.length) out.push({ field: "access.allow_countries", text: "allowed countries" });
  if (a?.deny_countries?.length) out.push({ field: "access.deny_countries", text: "blocked countries" });
  return out;
}

/** The protecting settings of cur that next lacks, as the server names them (publish.lostProtection). */
export function lostProtection(cur: EdgeFeatures | undefined, next: EdgeFeatures | undefined): string[] {
  if (!cur) return [];
  const n = next ?? {};
  const out: string[] = [];
  if (cur.signed_urls && !n.signed_urls) out.push("signed_urls");
  if (!cur.access) return out;
  if (!n.access) return [...out, "access"];
  for (const k of ["deny_ips", "allow_ips", "allow_countries", "deny_countries"] as const) if (cur.access[k]?.length && !n.access[k]?.length) out.push(`access.${k}`);
  return out;
}

/** What a change adds to and takes from the protection (ServicePreview.protection). */
export function protectionChange(cur: EdgeFeatures | undefined, next: EdgeFeatures): ProtectionChange | null {
  const added = lostProtection(next, cur ?? {});
  const removed = lostProtection(cur, next);
  return added.length || removed.length ? { ...(added.length ? { added } : {}), ...(removed.length ? { removed } : {}) } : null;
}

const publicText: Record<string, string> = {
  signed_urls: "Signed links are no longer needed. Anyone who knows or guesses an address can open the files.",
  access: "Every address and country rule goes. Visitors from any address and any country are let in.",
  "access.deny_ips": "The blocked addresses can reach the service again.",
  "access.allow_ips": "The list of allowed addresses goes. Visitors from other addresses are no longer refused by it.",
  "access.allow_countries": "Visitors from every country are let in, not only from the listed ones.",
  "access.deny_countries": "Visitors from the blocked countries can reach the service again.",
  path_prefix: "Another service on the same domain will answer the paths this service protected, without the protection.",
};
export const protectionName: Record<string, string> = {
  signed_urls: "Signed links",
  access: "Address and country rules",
  "access.deny_ips": "Blocked addresses",
  "access.allow_ips": "Allowed addresses",
  "access.allow_countries": "Allowed countries",
  "access.deny_countries": "Blocked countries",
  path_prefix: "Protected path",
};

/** For each removed protection: its name and what becomes public, in plain words. */
export function becomesPublic(fields: readonly string[]): { field: string; name: string; effect: string }[] {
  return fields.map((field) => ({ field, name: protectionName[field] ?? field, effect: publicText[field] ?? `The protection ${field} is removed.` }));
}

/**
 * The fields of a refusal that asks for allow_unprotect (failed_precondition,
 * details.reason "unprotect"); null for any other error.
 */
export function unprotectFields(e: { code?: string; field?: string; details?: Record<string, string> } | null | undefined): string[] | null {
  if (!e || e.code !== "failed_precondition" || e.details?.["reason"] !== "unprotect") return null;
  const l = (e.details["fields"] ?? e.field ?? "").split(",").filter(Boolean);
  return l.length ? l : ["access"];
}

// ---- signing keys (section 9.4) ----

/** base64url without padding. */
export function base64url(bytes: Uint8Array): string {
  let bin = "";
  for (const b of bytes) bin += String.fromCharCode(b);
  return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

/** A new signing key: 32 random bytes from the browser, as the stored credential wants them. */
export function newSigningKey(random: (b: Uint8Array) => Uint8Array = (b) => crypto.getRandomValues(b)): string {
  return base64url(random(new Uint8Array(32)));
}

/** The hosts a signed link may name: the service's domains and its zone hostnames. */
export function linkHosts(domains: readonly string[], zones: readonly { service_id: string; hostname: string }[], serviceId: string): string[] {
  return [...new Set([...domains, ...zones.filter((z) => z.service_id === serviceId).map((z) => z.hostname)])];
}
