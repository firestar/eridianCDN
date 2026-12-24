// Managed zone DNS records (contract v41; api/v1/zone_dns.go). A zone route
// may name a DNS provider; the controller then keeps the zone hostname
// (-> lookup servers) and each edge host (<edge label>.<edge domain> ->
// that edge) correct through the provider's API. Wire types, the API calls
// and the pure helpers behind the Zones list column, the editor's DNS
// section and the DNS records view (tested in zoneDns.test.ts).

import { api } from "../api/client";
import type { Page } from "../api/types";
import { zoneFor, type DnsProvider, type DnsProviderKind } from "./acmeDns";

export type ZoneDnsFamilies = "dual" | "ipv4";

/** ZoneRoute.dns: absent or null means the operator manages DNS. */
export interface ZoneDns {
  provider_id: string;
  /** Seconds; absent: 300. */
  ttl?: number;
  /** Take over records that already exist with other values. */
  adopt?: boolean;
  /** Absent: dual (A, and AAAA when an IPv6 address is known). */
  families?: ZoneDnsFamilies | "";
}

export type ZoneDnsRole = "zone" | "edge" | "fallback_edge" | "stale";
export type ZoneDnsState = "in_sync" | "pending" | "creating" | "updating" | "removing" | "conflict" | "error" | "no_address";

export interface ZoneDnsRecord {
  name: string;
  type: "A" | "AAAA";
  role: ZoneDnsRole;
  node_ids?: string[];
  node_names?: string[];
  wanted: string[];
  found: string[];
  state: ZoneDnsState;
  reason?: string;
  managed: boolean;
  checked_at?: string;
  changed_at?: string;
}

export interface ZoneDnsStatus {
  schema: string;
  zone_id: string;
  dns?: ZoneDns;
  provider_name?: string;
  provider_kind?: DnsProviderKind;
  records: ZoneDnsRecord[];
  in_sync: number;
  conflicts: number;
  errors: number;
  /** pending, creating, updating, removing and no_address. */
  pending: number;
  last_sync?: string;
  next_sync?: string;
  last_error?: string;
}

export const ZoneDnsSchemas = {
  status: "eridian.zone_dns_status/v1",
  adopt: "eridian.zone_dns_adopt/v1",
} as const;

export const DEFAULT_TTL = 300;

const TTL_CHOICES: { value: number; label: string }[] = [
  { value: 60, label: "60 s" },
  { value: 300, label: "300 s (5 min)" },
  { value: 3600, label: "3600 s (1 h)" },
];

/** The TTLs the console offers, plus the zone's own when it was set elsewhere (API, MCP). */
export function ttlOptions(current: number): { value: number; label: string }[] {
  if (TTL_CHOICES.some((t) => t.value === current)) return TTL_CHOICES;
  return [...TTL_CHOICES, { value: current, label: `${current} s (current)` }].sort((a, b) => a.value - b.value);
}

export const FAMILIES: { value: ZoneDnsFamilies; label: string }[] = [
  { value: "dual", label: "IPv4 and IPv6 when known" },
  { value: "ipv4", label: "IPv4 only" },
];

export const familiesOf = (d: ZoneDns | null | undefined): ZoneDnsFamilies => (d?.families === "ipv4" ? "ipv4" : "dual");
export const ttlOf = (d: ZoneDns | null | undefined): number => d?.ttl || DEFAULT_TTL;

/** One server port's addresses (servers/reach.ts ReachAddress). */
export interface PortAddress {
  role: string;
  lan?: string;
  public?: string;
}

const enc = encodeURIComponent;
const sig = (signal?: AbortSignal) => (signal ? { signal } : {});

export const zoneDns = {
  status: (zoneId: string, signal?: AbortSignal) =>
    api.get<ZoneDnsStatus>(`/api/v1/zones/${enc(zoneId)}/dns`, { schema: ZoneDnsSchemas.status, ...sig(signal) }),
  /** Runs a pass for the zone now and returns its status. */
  async sync(zoneId: string): Promise<ZoneDnsStatus> {
    return (await api.request<ZoneDnsStatus>("POST", `/api/v1/zones/${enc(zoneId)}/dns/sync`, { schema: ZoneDnsSchemas.status, timeoutMs: 60_000 })).data;
  },
  /** Takes over one conflicting record: its values are replaced and Eridian manages it from then on. */
  async adopt(zoneId: string, name: string, type: string): Promise<ZoneDnsStatus> {
    return (
      await api.request<ZoneDnsStatus>("POST", `/api/v1/zones/${enc(zoneId)}/dns/adopt`, {
        body: { schema: ZoneDnsSchemas.adopt, name, type },
        schema: ZoneDnsSchemas.status,
        timeoutMs: 60_000,
      })
    ).data;
  },
  /**
   * Removes the records Eridian kept at the zone's previous DNS provider
   * (contract v48 section 11.1). The controller refuses (failed_precondition,
   * details reason not_in_sync and records) while a replacement record at
   * the new provider is not in sync.
   */
  async removePrevious(zoneId: string): Promise<ZoneDnsStatus> {
    return (
      await api.request<ZoneDnsStatus>("POST", `/api/v1/zones/${enc(zoneId)}/dns/sync`, {
        query: { remove_previous: "true" },
        schema: ZoneDnsSchemas.status,
        timeoutMs: 60_000,
      })
    ).data;
  },
  /** Every server's port addresses by server ID (reach records), for the editor's record preview. */
  async addresses(signal?: AbortSignal): Promise<Record<string, PortAddress[]>> {
    const out: Record<string, PortAddress[]> = {};
    let after: string | undefined;
    let pages = 0;
    do {
      const p = await api.get<Page<{ node_id: string; addresses?: PortAddress[] }>>("/api/v1/reach", { query: { limit: 1000, after }, ...sig(signal) });
      for (const s of p.items) out[s.node_id] = s.addresses ?? [];
      after = p.next_cursor || undefined;
    } while (after && ++pages < 10);
    return out;
  },
};

// ---- pure helpers ----

export type DnsTone = "good" | "warn" | "bad" | "muted" | "accent";

const plural = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;

export const stateInfo: Record<ZoneDnsState, { label: string; tone: DnsTone }> = {
  in_sync: { label: "In sync", tone: "good" },
  pending: { label: "Pending", tone: "muted" },
  creating: { label: "Creating", tone: "accent" },
  updating: { label: "Updating", tone: "accent" },
  removing: { label: "Removing", tone: "accent" },
  conflict: { label: "Conflict", tone: "warn" },
  error: { label: "Error", tone: "bad" },
  no_address: { label: "No address", tone: "muted" },
};

const SETTLING: ReadonlySet<ZoneDnsState> = new Set<ZoneDnsState>(["pending", "creating", "updating", "removing"]);

/**
 * A record Eridian kept at the zone's previous DNS provider after the zone
 * moved (contract v48 section 11.1): role stale, reason naming the previous
 * provider. It stays until the operator removes it (remove_previous).
 */
export function keptAtPrevious(r: Pick<ZoneDnsRecord, "role" | "reason">): boolean {
  return r.role === "stale" && /\bprevious DNS provider\b/.test(r.reason ?? "");
}

/** The zone's records kept at its previous DNS provider. */
export function previousRecords(st: Pick<ZoneDnsStatus, "records"> | undefined | null): ZoneDnsRecord[] {
  return st ? st.records.filter(keptAtPrevious) : [];
}

/** The previous provider's name from a kept record's reason ("" when not named). */
export function previousProviderName(r: Pick<ZoneDnsRecord, "reason">): string {
  return /previous DNS provider (.+?) \(([^)]*)\)/.exec(r.reason ?? "")?.[1] ?? "";
}

/** The replacement records a refused remove_previous names (details reason not_in_sync); null for any other error. */
export function notInSyncRecords(e: { details?: Record<string, string> | undefined } | null | undefined): string[] | null {
  if (!e || e.details?.reason !== "not_in_sync") return null;
  return (e.details.records ?? "")
    .split(",")
    .map((s) => s.trim())
    .filter(Boolean);
}

/**
 * A record is still being checked or written: the view polls faster.
 * Records kept at a previous provider wait for the operator, not a pass.
 */
export function settling(st: Pick<ZoneDnsStatus, "records"> | undefined | null): boolean {
  return !!st && st.records.some((r) => SETTLING.has(r.state) && !keptAtPrevious(r));
}

/**
 * One badge for a zone's DNS: errors first, then conflicts, then work in
 * progress, then in sync. st is undefined while the status is loading.
 */
export function dnsBadge(dns: ZoneDns | null | undefined, st: ZoneDnsStatus | undefined | null): { tone: DnsTone; text: string } {
  if (!dns) return st && st.records.length ? { tone: "accent", text: "Removing records" } : { tone: "muted", text: "Not managed" };
  if (!st) return { tone: "muted", text: "Checking" };
  if (st.errors > 0) return { tone: "bad", text: plural(st.errors, "error") };
  if (st.last_error) return { tone: "bad", text: "Provider error" };
  if (st.conflicts > 0) return { tone: "warn", text: plural(st.conflicts, "conflict") };
  if (settling(st)) return { tone: "accent", text: "Pending" };
  const kept = previousRecords(st).length;
  if (kept) return { tone: "warn", text: `${plural(kept, "record")} at previous provider` };
  if (st.records.length === 0) return { tone: "muted", text: "No records" };
  if (st.in_sync === 0) return { tone: "muted", text: "No address" };
  return { tone: "good", text: "In sync" };
}

/** The small line under the badge: what is wrong, else provider, record count and last sync. */
export function dnsDetail(dns: ZoneDns | null | undefined, st: ZoneDnsStatus | undefined | null, lastSync: (iso: string) => string): string {
  if (!dns) return st && st.records.length ? `${plural(st.records.length, "record")} left to remove` : "records are yours to keep";
  if (!st) return "";
  const first = (state: ZoneDnsState) => st.records.find((r) => r.state === state);
  const more = (n: number) => (n > 1 ? ` · +${n - 1} more` : "");
  if (st.errors > 0) return `${first("error")?.name ?? "A record"} could not be written${more(st.errors)}`;
  if (st.last_error) return st.last_error;
  if (st.conflicts > 0) return `${first("conflict")?.name ?? "A record"} has another value${more(st.conflicts)}`;
  // A name nobody has a public address for is in no record: say so beside the count.
  const bare = st.records.filter((r) => r.state === "no_address").length;
  const kept = previousRecords(st).length;
  const count = `${plural(st.records.length - kept, "record")}${bare ? ` (${bare} without an address)` : ""}${kept ? `, ${kept} kept at the previous provider` : ""}`;
  return [st.provider_name || dns.provider_id, count, st.last_sync ? lastSync(st.last_sync) : "not synced yet"].join(" · ");
}

/** "DNS: 2 in sync · 1 needs attention" over the managed zones; "" when none is managed. */
export function dnsRollup(zones: readonly { id: string; dns?: ZoneDns | null }[], statuses: Readonly<Record<string, ZoneDnsStatus | undefined>>): string {
  let good = 0;
  let attention = 0;
  let other = 0;
  for (const z of zones) {
    if (!z.dns) continue;
    const tone = dnsBadge(z.dns, statuses[z.id]).tone;
    if (tone === "good") good++;
    else if (tone === "warn" || tone === "bad") attention++;
    else other++;
  }
  if (good + attention + other === 0) return "";
  const parts = [`${good} in sync`];
  if (attention) parts.push(`${attention} need${attention === 1 ? "s" : ""} attention`);
  if (other) parts.push(`${other} pending`);
  return `DNS: ${parts.join(" · ")}`;
}

/** "3 checked, 2 in sync, 1 conflict" for the view's last-sync line. */
export function countsText(st: ZoneDnsStatus): string {
  const parts = [`${st.records.length} checked`, `${st.in_sync} in sync`];
  if (st.conflicts) parts.push(plural(st.conflicts, "conflict"));
  if (st.errors) parts.push(plural(st.errors, "error"));
  // The controller counts names without an address, and records kept at a
  // previous provider, as pending; neither waits for a pass.
  const bare = st.records.filter((r) => r.state === "no_address").length;
  const kept = previousRecords(st);
  const waiting = st.pending - bare - kept.filter((r) => r.state === "removing").length;
  if (waiting > 0) parts.push(`${waiting} pending`);
  if (bare) parts.push(`${bare} without an address`);
  if (kept.length) parts.push(`${kept.length} kept at the previous provider`);
  return parts.join(", ");
}

/** "in 4 min", "in 20 s" or "now" until iso. */
export function until(iso: string, now = Date.now()): string {
  const s = Math.round((Date.parse(iso) - now) / 1000);
  if (!(s > 0)) return "now";
  if (s < 60) return `in ${s} s`;
  if (s < 3600) return `in ${Math.round(s / 60)} min`;
  return `in ${Math.round(s / 3600)} h`;
}

export interface ProviderChoice {
  provider: DnsProvider;
  covers: boolean;
  /** Why it cannot be chosen. */
  reason?: string;
}

/**
 * DNS providers for a zone's names: the ones whose zones contain both the
 * zone hostname and the edge domain first, the others disabled with the
 * reason. Empty names are not checked yet.
 */
export function providerChoices(providers: readonly DnsProvider[], hostname: string, edgeDomain: string): ProviderChoice[] {
  const names = [hostname, edgeDomain].map((n) => n.trim().toLowerCase().replace(/\.$/, "")).filter(Boolean);
  const out = providers.map((provider): ProviderChoice => {
    const missing = names.filter((n) => !zoneFor(provider.zones, n));
    if (missing.length === 0) return { provider, covers: true };
    return { provider, covers: false, reason: missing.length === names.length ? "does not cover these names" : `does not cover ${missing.join(", ")}` };
  });
  return out.sort((a, b) => Number(b.covers) - Number(a.covers) || a.provider.name.localeCompare(b.provider.name));
}

/** "Cloudflare mcbans · mcbans.com" for a provider option. */
export function providerLabel(p: Pick<DnsProvider, "name" | "zones">): string {
  return `${p.name} · ${p.zones.join(", ")}`;
}

/** "1 certificate · 3 zones" for the DNS providers list (used_by counts both). */
export function usedByText(p: Pick<DnsProvider, "used_by"> & { used_by_zones?: number }): string {
  const zones = p.used_by_zones ?? 0;
  const certs = Math.max(0, p.used_by - zones);
  const parts: string[] = [];
  if (certs) parts.push(plural(certs, "certificate"));
  if (zones) parts.push(plural(zones, "zone"));
  return parts.length ? `used by ${parts.join(" · ")}` : "not used";
}

// ---- edge host names (api/v1/routing.go EdgeLabel, EdgeHost) ----

const labelRe = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;
const validLabel = (l: string) => labelRe.test(l) && !/^[0-9]+$/.test(l);

/** The DNS label an edge is addressed by: its name when that is a label, else the first label of its host name; "" when neither is. */
export function edgeLabel(n: { name: string; hostname: string }): string {
  const name = n.name.toLowerCase();
  if (validLabel(name)) return name;
  const first = (n.hostname.split(".")[0] ?? "").toLowerCase();
  return validLabel(first) ? first : "";
}

export function edgeHost(n: { name: string; hostname: string }, domain: string): string {
  const l = edgeLabel(n);
  return l ? `${l}.${domain}` : "";
}

/** Edge host names that change when a server is renamed, one per edge domain of the zones that may route to its site. */
export function renamedHosts(
  n: { name: string; hostname: string; site_id?: string | undefined; roles: readonly string[] },
  newName: string,
  zones: readonly { scope?: string; site_id?: string; site_ids?: string[]; fallback_site_id?: string; edge_domain: string; dns?: ZoneDns | null }[],
): { domain: string; from: string; to: string; managed: boolean }[] {
  if (!n.site_id || !n.roles.includes("edge")) return [];
  const out = new Map<string, { domain: string; from: string; to: string; managed: boolean }>();
  for (const z of zones) {
    // A global zone (contract v44) routes to every site, or to its site_ids.
    const covers = z.scope === "global" ? !z.site_ids?.length || z.site_ids.includes(n.site_id) : z.site_id === n.site_id || z.fallback_site_id === n.site_id;
    if (!covers) continue;
    const from = edgeHost(n, z.edge_domain);
    const to = edgeHost({ name: newName.trim(), hostname: n.hostname }, z.edge_domain);
    if (from === to) continue;
    const prev = out.get(z.edge_domain);
    out.set(z.edge_domain, { domain: z.edge_domain, from, to, managed: !!z.dns || !!prev?.managed });
  }
  return [...out.values()].sort((a, b) => a.domain.localeCompare(b.domain));
}

// ---- record preview (internal/dnsrecords/desired.go) ----

const ipv4Re = /^(25[0-5]|2[0-4][0-9]|1?[0-9]?[0-9])(\.(25[0-5]|2[0-4][0-9]|1?[0-9]?[0-9])){3}$/;

function hostOf(addr: string): string {
  if (addr.startsWith("[")) return addr.slice(1, addr.indexOf("]") < 0 ? undefined : addr.indexOf("]"));
  const colons = addr.split(":").length - 1;
  return colons === 1 ? addr.slice(0, addr.indexOf(":")) : addr;
}

const ROLE_ORDER = ["control", "peer", "lookup_http", "edge_http", "edge_https", "dns"];

/** A server's public IPv4 and IPv6 address: the preferred port's first, then any other port's. Host names are skipped. */
export function publicAddrs(addresses: readonly PortAddress[] | undefined, prefer: string): { v4: string; v6: string } {
  let v4 = "";
  let v6 = "";
  for (const role of [prefer, ...ROLE_ORDER]) {
    for (const a of addresses ?? []) {
      if (a.role !== role || !a.public) continue;
      const host = hostOf(a.public).toLowerCase();
      if (ipv4Re.test(host)) v4 ||= host;
      else if (host.includes(":") && /^[0-9a-f:.]+$/.test(host)) v6 ||= host;
    }
  }
  return { v4, v6 };
}

export interface PreviewNode {
  id: string;
  name: string;
  hostname: string;
  site_id?: string | undefined;
  membership: string;
  roles: readonly string[];
}

export interface PreviewInput {
  hostname: string;
  edgeDomain: string;
  siteId: string;
  fallbackSiteId?: string;
  /** Global zone (contract v44): edges of every site, or of siteIds when set. */
  global?: boolean;
  siteIds?: readonly string[];
  lookupIds: readonly string[];
  families: ZoneDnsFamilies;
}

export interface PreviewRecord {
  name: string;
  type: "A" | "AAAA";
  role: ZoneDnsRole;
  nodeNames: string[];
  /** Sorted; empty: no server of the name has a public address of the family. */
  wanted: string[];
}

const roleRank: Record<ZoneDnsRole, number> = { zone: 0, edge: 1, fallback_edge: 2, stale: 3 };

/**
 * The records a zone would manage, computed like the controller does: the
 * zone hostname at its approved lookup servers and one edge host per
 * approved edge of the site and the fallback site. An A record per name
 * (empty when no address is known), AAAA only when an IPv6 address is.
 */
export function previewRecords(input: PreviewInput, nodes: readonly PreviewNode[], reach: Readonly<Record<string, readonly PortAddress[] | undefined>>): PreviewRecord[] {
  const hostname = input.hostname.trim().toLowerCase();
  const domain = input.edgeDomain.trim().toLowerCase();
  if (!hostname || !domain || (!input.siteId && !input.global)) return [];
  const byId = new Map(nodes.map((n) => [n.id, n]));
  const ok = (n: PreviewNode, role: string) => n.membership === "approved" && n.roles.includes(role);
  const groups: { role: ZoneDnsRole; name: string; nodes: PreviewNode[]; prefer: string }[] = [
    { role: "zone", name: hostname, prefer: "lookup_http", nodes: input.lookupIds.map((id) => byId.get(id)).filter((n): n is PreviewNode => !!n && ok(n, "lookup")) },
  ];
  const taken = new Set([hostname]);
  for (const n of [...byId.values()].sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0))) {
    if (!n.site_id || !ok(n, "edge")) continue;
    const role: ZoneDnsRole | "" = input.global
      ? !input.siteIds?.length || input.siteIds.includes(n.site_id)
        ? "edge"
        : ""
      : n.site_id === input.siteId
        ? "edge"
        : input.fallbackSiteId && n.site_id === input.fallbackSiteId
          ? "fallback_edge"
          : "";
    if (!role) continue;
    const host = edgeHost(n, domain);
    if (!host || taken.has(host)) continue;
    taken.add(host);
    groups.push({ role, name: host, nodes: [n], prefer: "edge_http" });
  }
  const out: PreviewRecord[] = [];
  for (const g of groups) {
    const v4 = new Set<string>();
    const v6 = new Set<string>();
    for (const n of g.nodes) {
      const a = publicAddrs(reach[n.id], g.prefer);
      if (a.v4) v4.add(a.v4);
      if (a.v6) v6.add(a.v6);
    }
    const nodeNames = g.nodes.map((n) => n.name);
    out.push({ name: g.name, type: "A", role: g.role, nodeNames, wanted: [...v4].sort() });
    if (input.families !== "ipv4" && v6.size) out.push({ name: g.name, type: "AAAA", role: g.role, nodeNames, wanted: [...v6].sort() });
  }
  return out.sort((a, b) => roleRank[a.role] - roleRank[b.role] || a.name.localeCompare(b.name) || a.type.localeCompare(b.type));
}

export type PreviewChange = "none" | "create" | "adopt" | "update" | "takeover" | "conflict" | "remove" | "no_address" | "unknown";

export const changeInfo: Record<PreviewChange, { label: string; tone: DnsTone }> = {
  none: { label: "No change", tone: "muted" },
  create: { label: "Create", tone: "accent" },
  adopt: { label: "Adopt", tone: "accent" },
  update: { label: "Update", tone: "accent" },
  takeover: { label: "Take over", tone: "warn" },
  conflict: { label: "Conflict", tone: "warn" },
  remove: { label: "Remove", tone: "accent" },
  no_address: { label: "No address", tone: "muted" },
  unknown: { label: "Checked on save", tone: "muted" },
};

const same = (a: readonly string[], b: readonly string[]) => a.length === b.length && [...a].sort().join() === [...b].sort().join();

/**
 * What saving does to one record. known is what the last check of the name
 * found (absent or never checked: unknown until the first pass); adopt is
 * the zone's "take over existing records".
 */
export function previewChange(wanted: readonly string[], known: Pick<ZoneDnsRecord, "found" | "managed" | "checked_at"> | undefined, adopt: boolean): PreviewChange {
  if (wanted.length === 0) return known?.managed && known.found.length ? "remove" : "no_address";
  if (!known || !known.checked_at) return "unknown";
  if (same(known.found, wanted)) return known.managed ? "none" : "adopt";
  if (known.found.length === 0) return "create";
  if (known.managed) return "update";
  return adopt ? "takeover" : "conflict";
}

/** "Lookup sfo-lookup-01, sfo-lookup-02", "Edge sfo-edge-01", "Fallback edge lax-edge-01". */
export function roleText(r: { role: ZoneDnsRole; node_names?: readonly string[] | undefined }): string {
  const names = (r.node_names ?? []).join(", ");
  switch (r.role) {
    case "zone":
      return names ? `Lookup ${names}` : "Zone hostname · no approved lookup server";
    case "edge":
      return `Edge ${names}`.trim();
    case "fallback_edge":
      return `Fallback edge ${names}`.trim();
    default:
      return "Created by Eridian; no longer wanted";
  }
}

/** The Why column: the controller's reason for conflicts, errors and missing addresses, else what the record is for. */
export function recordWhy(r: Pick<ZoneDnsRecord, "state" | "reason" | "role" | "node_names" | "managed">): string {
  if (r.state === "conflict") return "Existing record not created by Eridian; take over is off.";
  if (r.state === "error" || r.state === "no_address") return r.reason || roleText(r);
  if (keptAtPrevious(r)) {
    const prev = previousProviderName(r);
    return `Kept at the previous DNS provider${prev ? ` ${prev}` : ""}: resolvers use it until the domain's delegation moves. Remove it once it has.`;
  }
  if (r.role === "stale") return r.reason || "Created by Eridian; nothing wants it any more.";
  return roleText(r);
}

/** Found values split into the ones Eridian wants (kept) and the others (shown struck through). */
export function foundParts(r: Pick<ZoneDnsRecord, "wanted" | "found">): { value: string; differs: boolean }[] {
  return r.found.map((value) => ({ value, differs: !r.wanted.includes(value) }));
}

/** One line for a zone's DNS setting (review step): "Not managed" or provider, TTL, families and take-over. */
export function dnsSettingText(d: ZoneDns | null | undefined, providerName: (id: string) => string): string {
  if (!d) return "Not managed";
  return `${providerName(d.provider_id)} · TTL ${ttlOf(d)} s · ${familiesOf(d) === "ipv4" ? "IPv4 only" : "IPv4 and IPv6"} · take over ${d.adopt ? "on" : "off"}`;
}
