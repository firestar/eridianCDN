// Site delivery mode in the console (contract v51, docs/site-mode-contract.md
// section 10): the editable shape of a service's `delivery` setting, the
// conversions both ways, what a switch between modes changes, and the plain
// words for the contract's refusals. Free of React so it is unit-tested.
//
// As in the edge settings: a setting the user did not touch goes back as it
// came, and only the console gives a new service defaults.

import { zoneFor, type DnsProvider, type DnsProviderKind } from "../acmeDns";
import type { CachePolicy, DeliveryMode, ServiceDelivery, ServiceRequest } from "../api";
import type { ZoneDns, ZoneDnsFamilies, ZoneDnsRecord, ZoneDnsState } from "../zoneDns";

// ---- limits and known sets (api/v1/site_delivery.go) ----

export const DEFAULT_BODY_BYTES = 32 * 2 ** 20;
export const MIN_BODY_BYTES = 1024;
export const MAX_BODY_BYTES = 2 ** 30;
export const DEFAULT_SITE_TTL = 60;
export const MIN_DNS_TTL = 30;
export const MAX_DNS_TTL = 86400;
/** The methods a site passes to the origin; anything else is answered 405. */
export const SITE_METHODS = ["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"] as const;

export const MODES: { value: DeliveryMode; label: string }[] = [
  { value: "files", label: "Files (cache CDN)" },
  { value: "site", label: "Whole site (pass logins and forms)" },
];

/** What changes in site mode, said under the mode control. */
export const MODE_HELP: Record<DeliveryMode, string> = {
  files: "Serves files: only GET and HEAD are answered, cookies and sign-in headers never reach the origin, and answers are cached for everybody.",
  site: "Puts a whole website behind the edges. Every request method passes to the origin (GET, POST, PUT, PATCH, DELETE and the rest), cookies and sign-in headers are passed to the origin, pages asked for with a cookie are never cached, and the site is served on your own domain without a redirect.",
};

export const isSite = (s: { delivery?: ServiceDelivery | null | undefined } | null | undefined): boolean => s?.delivery?.mode === "site";
export const modeOf = (s: { delivery?: ServiceDelivery | null | undefined } | null | undefined): string => s?.delivery?.mode || "files";
/** "Files (cache CDN)", "Whole site (pass logins and forms)"; a mode this console does not know shows as it is stored. */
export const modeLabel = (mode: string): string => MODES.find((m) => m.value === mode)?.label ?? mode;
/** "Files" or "Whole site" for lists. */
export const modeShort = (mode: string): string => (mode === "site" ? "Whole site" : mode === "files" ? "Files" : mode);

// ---- body size: a number with a unit ----

export type BodyUnit = "B" | "KiB" | "MiB" | "GiB";
const UNIT_BYTES: Record<BodyUnit, number> = { B: 1, KiB: 1024, MiB: 2 ** 20, GiB: 2 ** 30 };
const UNIT_LABEL: Record<BodyUnit, string> = { B: "bytes", KiB: "KiB", MiB: "MiB", GiB: "GiB" };

/** Units offered for the body limit; plain bytes only while a stored value needs them. */
export function bodyUnits(current: BodyUnit): { value: BodyUnit; label: string }[] {
  const units: BodyUnit[] = current === "B" ? ["B", "KiB", "MiB", "GiB"] : ["KiB", "MiB", "GiB"];
  return units.map((value) => ({ value, label: UNIT_LABEL[value] }));
}

/** bytes as the largest unit that holds it exactly: 33554432 -> 32 MiB, 1500 -> 1500 bytes. */
export function splitBytes(bytes: number): { value: string; unit: BodyUnit } {
  for (const unit of ["GiB", "MiB", "KiB"] as const) if (bytes >= UNIT_BYTES[unit] && bytes % UNIT_BYTES[unit] === 0) return { value: String(bytes / UNIT_BYTES[unit]), unit };
  return { value: String(bytes), unit: "B" };
}

/** Bytes of a number and unit; undefined when empty (the server default), NaN when it is not a number. */
export function joinBytes(value: string, unit: BodyUnit): number | undefined {
  const t = value.trim();
  if (!t) return undefined;
  const n = Number(t);
  if (!Number.isFinite(n) || n < 0) return NaN;
  return Math.round(n * UNIT_BYTES[unit]);
}

/** "32 MiB", "1 GiB", "1.5 MiB", "1500 bytes". */
export function bodyText(bytes: number | undefined): string {
  const b = bytes || DEFAULT_BODY_BYTES;
  const exact = splitBytes(b);
  if (exact.unit !== "B") return `${exact.value} ${exact.unit}`;
  if (b >= 2 ** 20) return `${Math.round((b / 2 ** 20) * 10) / 10} MiB`;
  return `${b} bytes`;
}

// ---- form state ----

export interface SiteFormState {
  /** "files", "site", or a mode stored by a newer controller (kept as it is). */
  mode: string;
  bodyValue: string;
  bodyUnit: BodyUnit;
  /** DNS provider ID; "": DNS is the operator's. */
  dnsProvider: string;
  /** Seconds. */
  dnsTtl: number;
  dnsFamilies: ZoneDnsFamilies;
  dnsAdopt: boolean;
  /** The setting as it was loaded; what the form does not show is written back from here. */
  raw: ServiceDelivery | undefined;
}

export function fromDelivery(d: ServiceDelivery | null | undefined): SiteFormState {
  const body = splitBytes(d?.max_body_bytes || DEFAULT_BODY_BYTES);
  return {
    mode: d?.mode || "files",
    bodyValue: body.value,
    bodyUnit: body.unit,
    dnsProvider: d?.dns?.provider_id ?? "",
    dnsTtl: d?.dns?.ttl || DEFAULT_SITE_TTL,
    dnsFamilies: d?.dns?.families === "ipv4" ? "ipv4" : "dual",
    dnsAdopt: !!d?.dns?.adopt,
    raw: d ?? undefined,
  };
}

function buildDns(s: SiteFormState): ZoneDns | undefined {
  if (!s.dnsProvider) return undefined;
  const was = s.raw?.dns ?? undefined;
  const dns: ZoneDns = { ...(was ?? {}), provider_id: s.dnsProvider, ttl: s.dnsTtl };
  // Written only where it says something, or where the service said it before.
  if (s.dnsAdopt) dns.adopt = true;
  else if (was && "adopt" in was) dns.adopt = false;
  else delete dns.adopt;
  if (s.dnsFamilies === "ipv4") dns.families = "ipv4";
  else if (was?.families) dns.families = "dual";
  else delete dns.families;
  return dns;
}

/**
 * ServiceRequest.delivery for the form. Files mode is absent (the controller
 * stores it that way, so such a service stays a contract v50 service). A mode
 * this console does not know goes back untouched.
 */
export function toDelivery(s: SiteFormState): ServiceDelivery | undefined {
  if (s.mode === "files") return undefined;
  if (s.mode !== "site") return s.raw;
  const { dns: _d, max_body_bytes: _m, mode: _mode, ...rest } = s.raw?.mode === "site" ? s.raw : ({} as ServiceDelivery);
  const out: ServiceDelivery = { ...rest, mode: "site" };
  const bytes = joinBytes(s.bodyValue, s.bodyUnit);
  if (bytes !== undefined) out.max_body_bytes = bytes;
  const dns = buildDns(s);
  if (dns) out.dns = dns;
  return out;
}

/** Why the body limit cannot be saved; undefined when it can (empty: the 32 MiB default). */
export function bodyProblem(s: Pick<SiteFormState, "bodyValue" | "bodyUnit">): string | undefined {
  const bytes = joinBytes(s.bodyValue, s.bodyUnit);
  if (bytes === undefined) return undefined;
  if (Number.isNaN(bytes)) return "Enter a number, for example 32.";
  if (bytes < MIN_BODY_BYTES) return "At least 1 KiB.";
  if (bytes > MAX_BODY_BYTES) return "At most 1 GiB.";
  return undefined;
}

/** What site mode still needs before saving (client-side hints; the server decides). */
export function missingSite(s: SiteFormState, origin: { proxy: boolean; endpointKinds: readonly string[] }): string[] {
  if (s.mode !== "site") return [];
  const out: string[] = [];
  if (!origin.proxy) out.push("a proxy origin for the whole site");
  else if (origin.endpointKinds.some((k) => k !== "upstream")) out.push("HTTP(S) upstream endpoints only for the whole site");
  if (bodyProblem(s)) out.push("a request body limit between 1 KiB and 1 GiB");
  return out;
}

// ---- options that do not apply in site mode ----

/** Why a setting is off in site mode, said where the setting is. */
export const SITE_REASONS = {
  shareOrigin: "Not in Whole site mode: a share folder cannot answer logins and forms.",
  objectEndpoint: "Not in Whole site mode: object storage cannot answer logins and forms.",
  defaultTtl:
    "In Whole site mode an answer is kept only when the origin sends cache headers (max-age, s-maxage or Expires) or a path rule gives it a cache time, and never for a request with a cookie or a sign-in header. There is no default TTL, and the origin's max-age cannot be ignored.",
  cacheShare: "Not available in Whole site mode: a share holds one file per path, and a site's answers also depend on the host name and on http or https.",
  originSecurity: "In Whole site mode the origin's security headers always pass: the application needs its own policy. Remove single headers under Response headers.",
  zones: "A whole site is served on its own domains by every edge that has it, without a lookup redirect, so it cannot have a zone route.",
  hostHeader: "The visitor's host name is sent instead.",
} as const;

// ---- rate limit suggestion ----

export const SUGGESTED_RATE = { requests: "600", window: "60" } as const;

/** Site mode without a rate limit: the editor suggests one (a hint, never forced). */
export function suggestRateLimit(s: { mode: string }, edge: { rateOn: boolean }): boolean {
  return s.mode === "site" && !edge.rateOn;
}

// ---- DNS provider for the domains ----

export interface SiteProviderChoice {
  provider: DnsProvider;
  covers: boolean;
  /** Why it cannot be chosen. */
  reason?: string;
}

/** DNS providers for a site's domains: the ones whose zones contain every domain first, the others with the reason. */
export function siteProviderChoices(providers: readonly DnsProvider[], domains: readonly string[]): SiteProviderChoice[] {
  const names = domains.map((d) => d.trim().toLowerCase().replace(/\.$/, "")).filter(Boolean);
  const out = providers.map((provider): SiteProviderChoice => {
    const missing = names.filter((n) => !zoneFor(provider.zones, n));
    if (missing.length === 0) return { provider, covers: true };
    return { provider, covers: false, reason: missing.length === names.length && names.length > 1 ? "does not cover these domains" : `does not cover ${missing.join(", ")}` };
  });
  return out.sort((a, b) => Number(b.covers) - Number(a.covers) || a.provider.name.localeCompare(b.provider.name));
}

/** One line for a site's DNS setting: "Not kept by Eridian" or provider, TTL, families and adopt. */
export function siteDnsText(d: ZoneDns | null | undefined, providerName: (id: string) => string): string {
  if (!d) return "Not kept by Eridian";
  return `${providerName(d.provider_id)} · TTL ${d.ttl || DEFAULT_SITE_TTL} s · ${d.families === "ipv4" ? "IPv4 only" : "IPv4 and IPv6"} · adopt existing records ${d.adopt ? "on" : "off"}`;
}

// ---- DNS status of a site's domains (GET /api/v1/services/{id}/dns) ----

/** Zone DNS states plus "kept": no edge may serve the site, so the record keeps its last values. */
export type SiteDnsState = ZoneDnsState | "kept";

export interface SiteDnsRecord extends Omit<ZoneDnsRecord, "role" | "state"> {
  /** "site": a domain of the service; "stale": a record still being removed. */
  role: "site" | "stale" | (string & {});
  state: SiteDnsState;
}

export interface ServiceDnsStatus {
  schema: string;
  service_id: string;
  dns?: ZoneDns;
  provider_name?: string;
  provider_kind?: DnsProviderKind;
  records: SiteDnsRecord[];
  in_sync: number;
  conflicts: number;
  errors: number;
  /** pending, creating, updating, removing, no_address and kept. */
  pending: number;
  last_sync?: string;
  next_sync?: string;
  last_error?: string;
}

export type SiteTone = "good" | "warn" | "bad" | "muted" | "accent";

export const siteStateInfo: Record<SiteDnsState, { label: string; tone: SiteTone }> = {
  in_sync: { label: "In sync", tone: "good" },
  pending: { label: "Pending", tone: "muted" },
  creating: { label: "Creating", tone: "accent" },
  updating: { label: "Updating", tone: "accent" },
  removing: { label: "Removing", tone: "accent" },
  conflict: { label: "Conflict", tone: "warn" },
  error: { label: "Error", tone: "bad" },
  no_address: { label: "No address", tone: "muted" },
  kept: { label: "Kept", tone: "warn" },
};

/** A state a newer controller sends still gets a badge. */
export const siteState = (state: string): { label: string; tone: SiteTone } => siteStateInfo[state as SiteDnsState] ?? { label: state.replace(/_/g, " "), tone: "muted" };

const SETTLING = new Set<string>(["pending", "creating", "updating", "removing"]);
/** A record is still being checked or written: the view polls faster. */
export const siteDnsSettling = (st: Pick<ServiceDnsStatus, "records"> | null | undefined): boolean => !!st && st.records.some((r) => SETTLING.has(r.state));

const plural = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;

/** One badge for a site's DNS: errors first, then conflicts, kept records, work in progress, in sync. */
export function siteDnsBadge(dns: ZoneDns | null | undefined, st: ServiceDnsStatus | null | undefined): { tone: SiteTone; text: string } {
  if (!dns) return st && st.records.length ? { tone: "accent", text: "Removing records" } : { tone: "muted", text: "Not kept by Eridian" };
  if (!st) return { tone: "muted", text: "Checking" };
  if (st.errors > 0) return { tone: "bad", text: plural(st.errors, "error") };
  if (st.last_error) return { tone: "bad", text: "Provider error" };
  if (st.conflicts > 0) return { tone: "warn", text: plural(st.conflicts, "conflict") };
  if (st.records.some((r) => r.state === "kept")) return { tone: "warn", text: "No edge serving" };
  if (siteDnsSettling(st)) return { tone: "accent", text: "Pending" };
  if (st.records.length === 0) return { tone: "muted", text: "No records" };
  if (st.in_sync === 0) return { tone: "muted", text: "No address" };
  return { tone: "good", text: "In sync" };
}

/** The Why column of one record, in plain words. */
export function siteRecordWhy(r: Pick<SiteDnsRecord, "state" | "reason" | "role" | "node_names">): string {
  const edges = (r.node_names ?? []).join(", ");
  switch (r.state) {
    case "conflict":
      return "A record Eridian did not create is already there, and adopting existing records is off. Adopt it to let Eridian replace it.";
    case "error":
      return r.reason || "The DNS provider refused the change. Eridian tries again.";
    case "kept":
      return "No edge can serve the site right now, so the record keeps its last addresses instead of sending visitors nowhere.";
    case "no_address":
      return r.reason || "No serving edge has a public address of this kind.";
  }
  if (r.role === "stale") return r.reason || "Created by Eridian; no longer wanted, so it is removed.";
  return edges ? `Edges serving the site: ${edges}` : "Edges serving the site";
}

export interface DomainDns {
  domain: string;
  records: SiteDnsRecord[];
  /** The worst state among the domain's records. */
  state: string;
}

const STATE_RANK: Record<string, number> = { error: 0, conflict: 1, kept: 2, no_address: 3, pending: 4, creating: 4, updating: 4, removing: 4, in_sync: 9 };

/** The status list per domain: the service's domains in their order, then names still being removed. */
export function byDomain(domains: readonly string[], st: Pick<ServiceDnsStatus, "records"> | null | undefined): DomainDns[] {
  const records = st?.records ?? [];
  const norm = (d: string) => d.trim().toLowerCase().replace(/\.$/, "");
  const names = [...new Set([...domains.map(norm), ...records.map((r) => norm(r.name))])].filter(Boolean);
  return names.map((domain) => {
    const mine = records.filter((r) => norm(r.name) === domain).sort((a, b) => a.type.localeCompare(b.type));
    const state = mine.length ? mine.map((r) => r.state as string).sort((a, b) => (STATE_RANK[a] ?? 5) - (STATE_RANK[b] ?? 5))[0]! : "pending";
    return { domain, records: mine, state };
  });
}

// ---- switching a live service between modes ----

type Spec = Pick<ServiceRequest, "domains" | "origin" | "cache" | "delivery" | "headers" | "signed_urls" | "rate_limit">;

export interface ModeSwitch {
  from: string;
  to: string;
  /** What visitors and the origin notice. */
  requests: string[];
  /** What changes in caching. */
  cache: string[];
  /** What happens to DNS records. */
  dns: string[];
  /** Things to settle first or soon. */
  notes: string[];
}

const ttl = (seconds: number) => (seconds % 3600 === 0 ? `${seconds / 3600} h` : seconds % 60 === 0 ? `${seconds / 60} min` : `${seconds} s`);

function cacheToSite(c: CachePolicy | undefined): string[] {
  if (!c) return ["Nothing is cached: edge caching is off, so every request goes to the origin."];
  const out = ["Requests with a cookie or a sign-in header always go to the origin and are never answered from the cache."];
  out.push(
    c.default_ttl_seconds > 0
      ? `The default cache time of ${ttl(c.default_ttl_seconds)} ends: an answer without cache headers is no longer kept. Only answers with max-age, s-maxage or Expires, or matched by a path rule with a cache time, are cached.`
      : "Only answers with max-age, s-maxage or Expires, or matched by a path rule with a cache time, are cached.",
  );
  if (c.override_origin) out.push("“Ignore origin max-age” ends with the default cache time.");
  if (c.share) out.push("Saving cached files to a share ends: it is not available for a whole site.");
  out.push("Answers that set a cookie, or say private, no-store or no-cache, are never kept.");
  return out;
}

/**
 * What switching a live service between files and site mode changes, from
 * the two specs alone (the preview adds what only the controller knows:
 * servers too old, other services on the domain). null: the mode stays.
 */
export function modeSwitch(current: Spec | null | undefined, next: Spec, names: { provider: (id: string) => string; zones: readonly string[] }): ModeSwitch | null {
  if (!current) return null;
  const from = modeOf(current);
  const to = modeOf(next);
  if (from === to || (from !== "site" && to !== "site")) return null;
  const domains = next.domains.join(", ") || "the service's domains";
  if (to === "site") {
    const dns = next.delivery?.dns;
    const notes: string[] = [];
    if (names.zones.length)
      notes.push(`Zone routes still point at this service (${names.zones.join(", ")}). The controller refuses the switch until they are removed: a whole site is served without a lookup redirect.`);
    if (!next.rate_limit) notes.push("No rate limit is set. POST floods reach the origin; consider one under Access.");
    if (next.signed_urls) notes.push("Signed links stay on: every request needs a signature, also the pages' own requests for scripts and API calls.");
    if (next.headers?.origin_security !== "pass") notes.push("The origin's security headers (Content-Security-Policy and similar) now pass to visitors whatever the setting says.");
    return {
      from,
      to,
      requests: [
        `Every request method passes to the origin (${SITE_METHODS.join(", ")}), with the request body up to ${bodyText(next.delivery?.max_body_bytes)}.`,
        "Cookies and sign-in headers are passed to the origin, and the cookies it sets are passed back.",
        `The site is served on ${domains} by every edge that has it, without a redirect to a server name.`,
        "WebSocket and other protocol upgrades are answered 501.",
      ],
      cache: cacheToSite(next.cache ?? current.cache),
      dns: dns
        ? [
            `Eridian keeps an address record for ${domains} at ${names.provider(dns.provider_id)} (TTL ${dns.ttl || DEFAULT_SITE_TTL} s) that lists the edges serving the site.`,
            dns.adopt ? "Records that already exist for these names are replaced." : "Records that already exist with other values are left alone and reported as conflicts.",
          ]
        : [`DNS stays yours: point ${domains} at the edges that serve the site.`],
      notes,
    };
  }
  const c = next.cache;
  return {
    from,
    to,
    requests: [
      "Only GET and HEAD are answered. POST, PUT, PATCH and DELETE get 405, so logins and forms stop working.",
      "Cookies and sign-in headers are no longer passed to the origin, and cookies the origin sets are dropped.",
    ],
    cache: c
      ? [
          c.default_ttl_seconds > 0
            ? `Answers without cache headers are kept for the default cache time of ${ttl(c.default_ttl_seconds)}, for everybody.`
            : "Answers are cached by the origin's cache headers, for everybody.",
          "Requests with a cookie are answered from the cache like any other. Do not switch while pages differ per visitor.",
        ]
      : ["Nothing is cached: edge caching is off."],
    dns: current.delivery?.dns
      ? [`Eridian stops keeping the DNS records of ${current.domains.join(", ") || "the domains"} and removes the ones it created at ${names.provider(current.delivery.dns.provider_id)}. Point the domains yourself, or add a zone route.`]
      : ["DNS is not touched."],
    notes: [],
  };
}

/** What a DNS record of the service does when the draft goes out. */
export interface DnsChange {
  name: string;
  type: string;
  change: "create" | "adopt" | "conflict" | "update" | "remove" | "keep";
  detail: string;
}

/**
 * The DNS records that change with a draft: the live service's records
 * (status, when there is one) against the draft's domains and DNS setting.
 */
export function dnsChanges(current: Spec | null | undefined, next: Spec, st: Pick<ServiceDnsStatus, "records"> | null | undefined): DnsChange[] {
  const was = current && isSite(current) ? (current.delivery?.dns ?? null) : null;
  const will = isSite(next) ? (next.delivery?.dns ?? null) : null;
  const norm = (d: string) => d.trim().toLowerCase().replace(/\.$/, "");
  const wanted = will ? next.domains.map(norm).filter(Boolean) : [];
  const records = st?.records ?? [];
  const out: DnsChange[] = [];
  const moved = !!was && !!will && was.provider_id !== will.provider_id;
  for (const r of records) {
    if (!r.managed) continue;
    const stays = wanted.includes(norm(r.name)) && !moved && !(will?.families === "ipv4" && r.type === "AAAA");
    if (!stays) out.push({ name: r.name, type: r.type, change: "remove", detail: `${r.found.join(", ") || "the record"} is removed` });
    else if (was && will && (was.ttl || DEFAULT_SITE_TTL) !== (will.ttl || DEFAULT_SITE_TTL)) out.push({ name: r.name, type: r.type, change: "update", detail: `TTL ${was.ttl || DEFAULT_SITE_TTL} s becomes ${will.ttl || DEFAULT_SITE_TTL} s` });
  }
  for (const d of wanted) {
    const types = will?.families === "ipv4" ? ["A"] : ["A", "AAAA"];
    for (const type of types) {
      const known = records.find((r) => norm(r.name) === d && r.type === type);
      if (known?.managed && !moved) continue;
      const foreign = known && !known.managed && known.found.length > 0;
      out.push({
        name: d,
        type,
        change: foreign ? (will?.adopt ? "adopt" : "conflict") : "create",
        detail: foreign
          ? will?.adopt
            ? `${known.found.join(", ")} is replaced by the edges serving the site`
            : `${known.found.join(", ")} is already there and is left alone: reported as a conflict until you adopt it`
          : type === "AAAA"
            ? "created when a serving edge has an IPv6 address"
            : "created with the addresses of the edges serving the site",
      });
    }
  }
  return out.sort((a, b) => a.name.localeCompare(b.name) || a.type.localeCompare(b.type));
}

export const dnsChangeInfo: Record<DnsChange["change"], { label: string; tone: SiteTone }> = {
  create: { label: "Create", tone: "accent" },
  adopt: { label: "Adopt", tone: "warn" },
  conflict: { label: "Conflict", tone: "warn" },
  update: { label: "Update", tone: "accent" },
  remove: { label: "Remove", tone: "warn" },
  keep: { label: "No change", tone: "muted" },
};

// ---- the contract's refusals in plain words ----

export interface ErrorNames {
  /** The request's domains, to name domains[i]. */
  domains?: readonly string[];
  /** Name of a zone or service the user may see; undefined otherwise (the ID is then not shown either). */
  zone?: (id: string) => string | undefined;
  service?: (id: string) => string | undefined;
  /** The request is in site mode (cache and origin refusals then have a site-mode reason). */
  site?: boolean;
}

interface Refusal {
  code?: string | undefined;
  field?: string | undefined;
  message: string;
  details?: Record<string, string> | undefined;
}

const indexOf = (field: string) => {
  const m = /\[(\d+)\]/.exec(field);
  return m ? Number(m[1]) : -1;
};

/**
 * A refusal of contract v51 (sections 5.1, 6 and 8.2) in plain words, for
 * the place next to its field. undefined: not a site-mode refusal, show the
 * controller's own message.
 */
export function siteErrorText(e: Refusal, names: ErrorNames = {}): string | undefined {
  const field = (e.field ?? "").replace(/^spec\./, "");
  const reason = e.details?.["reason"] ?? "";
  const domain = field.startsWith("domains") ? (names.domains?.[indexOf(field)] ?? "This domain") : "";
  const zoneName = (id: string | undefined) => (id ? names.zone?.(id) : undefined);
  const svcName = (id: string | undefined) => (id ? names.service?.(id) : undefined);
  const quoted = (name: string | undefined, what: string) => (name ? `${what} “${name}”` : `another ${what}`);

  switch (reason) {
    case "feature_not_built":
      return "This controller cannot serve whole sites yet. Upgrade the controller first, then the servers, and switch the mode after that.";
    case "site_has_zones": {
      const ids = (e.details?.["zone_ids"] ?? "").split(",").map((s) => s.trim()).filter(Boolean);
      const list = ids.map((id) => zoneName(id) ?? id).join(", ");
      return `Zone routes still point at this service${list ? ` (${list})` : ""}. Remove them first: a whole site is served on its own domains, without a lookup redirect.`;
    }
    case "site_mode":
      return "This service is a whole site. It is served on its own domains and cannot have a zone route.";
    case "zone_hostname":
      // A zone is known by its hostname, which is this domain: naming it again says nothing.
      return `${domain} is already the hostname of a zone route. A whole site cannot share a domain with a zone route: remove the zone route or use another domain.`;
    case "edge_domain":
      return `${domain} sits one level below the edge domain of ${quoted(zoneName(e.details?.["zone_id"]), "zone")}, where server names live. Use another domain for the site.`;
    case "domain_dns_owner":
      return `${domain} already has its DNS records kept by ${quoted(svcName(e.details?.["service_id"]), "service")}. Only one service can keep the DNS records of a domain.`;
    case "site_domain":
      return field === "edge_domain"
        ? `A domain of whole-site ${quoted(svcName(e.details?.["service_id"]), "service")} sits one level below this edge domain. Use another edge domain.`
        : `This hostname is a domain of whole-site ${quoted(svcName(e.details?.["service_id"]), "service")}. Use another hostname.`;
    case "unsupported":
      if (field === "delivery.mode") return "No server in the placement can serve a whole site. Upgrade the servers first.";
      break;
  }
  if (field === "delivery.mode") return "Choose Files or Whole site.";
  if (field === "delivery.max_body_bytes") return /site only/.test(e.message) ? "A request body limit only applies in Whole site mode." : "The request body limit must be between 1 KiB and 1 GiB.";
  if (field === "delivery.dns") return "DNS for the domains is only kept in Whole site mode. Zones have their own DNS setting.";
  if (field === "delivery.dns.provider_id") return "This DNS provider cannot be used: it no longer exists, or its zones do not contain every domain of the service. Choose one that covers them all.";
  if (field === "delivery.dns.ttl") return `The DNS TTL must be between ${MIN_DNS_TTL} and ${MAX_DNS_TTL} seconds.`;
  if (field === "delivery.dns.families") return "Choose IPv4 and IPv6, or IPv4 only.";
  if (/^origin\.endpoints\[\d+\]\.host_from_client$/.test(field)) {
    if (/needs delivery mode site/.test(e.message)) return "The visitor's host name can only be sent in Whole site mode.";
    if (/host_header/.test(e.message)) return "Choose a fixed host name or the visitor's host name, not both.";
    return "The visitor's host name can only be sent to HTTP(S) upstreams, in Whole site mode, and not together with a fixed host name.";
  }
  const site = names.site || /delivery mode site/.test(e.message);
  if (!site) return undefined;
  if (field === "origin.kind") return "Whole site mode needs a proxy origin: the edges pass each request to your web server.";
  if (/^origin\.endpoints\[\d+\]\.kind$/.test(field)) return "Whole site mode needs HTTP(S) upstream endpoints. Object storage cannot answer logins and forms.";
  if (field === "cache.default_ttl_seconds") return "In Whole site mode there is no default cache time: only answers with cache headers, or matched by a path rule with a cache time, are kept. Set it to 0.";
  if (field === "cache.share") return "Saving cached files to a share is not available in Whole site mode.";
  return undefined;
}

/** The preview problems that belong in the mode switch confirmation: servers too old, other services on the domain, and the site notes. */
export function switchProblems<P extends { field?: string; code: string; details?: Record<string, string> }>(problems: readonly P[]): P[] {
  return problems.filter((p) => {
    const f = (p.field ?? "").replace(/^spec\./, "");
    const reason = p.details?.["reason"] ?? "";
    return f === "delivery" || f.startsWith("delivery.") || reason.startsWith("site_") || reason === "unsupported" || p.code === "unsupported" || p.code.startsWith("site_");
  });
}

/**
 * A preview problem in the words the editor shows. An error of the contract
 * gets plain words; a warning keeps the controller's message, which names
 * the servers or services it is about.
 */
export function siteProblemText(p: Refusal & { severity?: string }, names: ErrorNames = {}): string {
  if (p.severity === "warning") return p.message;
  return siteErrorText(p, names) ?? p.message;
}
