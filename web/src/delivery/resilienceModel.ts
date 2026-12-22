// Zone resilience (card PG2): pure model behind Resilience.tsx. A failure
// set (down sites, offline/stale edges, offline lookups) becomes one
// combined route-test simulation; a route test becomes a verdict (served
// locally, served by the fallback site, 503, ...); the failure matrix
// lists every single-site and single-edge failure plus site pairs when the
// zone has at most MAX_PAIR_SITES sites to show.

import type { RouteSimulation, RouteTest, RouteTrace, ZoneRoute } from "./api";

export type EdgeFail = "up" | "offline" | "stale";

export const EDGE_FAILS: { value: EdgeFail; label: string }[] = [
  { value: "up", label: "Up" },
  { value: "offline", label: "Offline (no status probes)" },
  { value: "stale", label: "Index stale" },
];

export interface FailureSet {
  /** Sites with every edge offline. */
  sites: string[];
  /** Per-edge failure; missing = up. */
  edges: Record<string, EdgeFail>;
  /** Lookup hosts that do not answer. */
  lookups: string[];
}

export const NO_FAILURES: FailureSet = { sites: [], edges: {}, lookups: [] };

export function isEmpty(f: FailureSet): boolean {
  return f.sites.length === 0 && f.lookups.length === 0 && !Object.values(f.edges).some((v) => v !== "up");
}

const sorted = (xs: Iterable<string>) => [...new Set(xs)].sort();

/** The combined simulation for f (undefined: nothing failed, test normally). */
export function toSimulation(f: FailureSet): RouteSimulation | undefined {
  if (isEmpty(f)) return undefined;
  const by = (k: EdgeFail) => sorted(Object.entries(f.edges).filter(([, v]) => v === k).map(([id]) => id));
  const sim: RouteSimulation = { scenario: "combined" };
  const sites = sorted(f.sites);
  const off = by("offline");
  const stale = by("stale");
  const lookups = sorted(f.lookups);
  if (sites.length) sim.down_site_ids = sites;
  if (off.length) sim.offline_edge_ids = off;
  if (stale.length) sim.stale_edge_ids = stale;
  if (lookups.length) sim.offline_lookup_ids = lookups;
  return sim;
}

export function toggleSite(f: FailureSet, site: string): FailureSet {
  return { ...f, sites: f.sites.includes(site) ? f.sites.filter((s) => s !== site) : [...f.sites, site] };
}

export function toggleLookup(f: FailureSet, id: string): FailureSet {
  return { ...f, lookups: f.lookups.includes(id) ? f.lookups.filter((s) => s !== id) : [...f.lookups, id] };
}

export function setEdge(f: FailureSet, id: string, v: EdgeFail): FailureSet {
  const edges = { ...f.edges };
  if (v === "up") delete edges[id];
  else edges[id] = v;
  return { ...f, edges };
}

// ---- topology ----

export type SiteRole = "primary" | "fallback" | "none";

export interface TopoEdge {
  nodeId: string;
  host: string;
  /** Controller delivery state (serving, held, draining, maintenance). */
  state: string;
}

export interface TopoSite {
  id: string;
  role: SiteRole;
  edges: TopoEdge[];
}

export interface Topology {
  sites: TopoSite[];
  edges: TopoEdge[];
}

/**
 * The zone's sites (own site first, then its one fallback, then the
 * fleet's other sites, which the lookup never consults) with the edges the
 * lookup's trace lists for each. A global zone (contract v44) has no own
 * site: every site of the trace is on its route, in the order tried.
 */
export function topology(zone: Pick<ZoneRoute, "scope" | "site_id" | "fallback_site_id">, trace: RouteTrace | undefined, allSites: readonly string[]): Topology {
  const by = new Map<string, TopoEdge[]>();
  const seen = new Set<string>();
  for (const c of trace?.candidates ?? []) {
    if (seen.has(c.node_id)) continue;
    seen.add(c.node_id);
    const list = by.get(c.site_id) ?? [];
    list.push({ nodeId: c.node_id, host: c.host, state: c.state });
    by.set(c.site_id, list);
  }
  const order: { id: string; role: SiteRole }[] = [];
  if (zone.scope === "global") {
    for (const id of [...(trace?.geo?.sites.map((s) => s.site_id) ?? []), ...by.keys()]) if (!order.some((o) => o.id === id)) order.push({ id, role: "primary" });
  } else {
    order.push({ id: zone.site_id ?? "", role: "primary" });
    if (zone.fallback_site_id) order.push({ id: zone.fallback_site_id, role: "fallback" });
  }
  for (const s of allSites) if (!order.some((o) => o.id === s)) order.push({ id: s, role: "none" });
  const sites = order.map((o) => ({ ...o, edges: [...(by.get(o.id) ?? [])].sort((a, b) => a.host.localeCompare(b.host)) }));
  return { sites, edges: sites.flatMap((s) => s.edges) };
}

// ---- verdicts ----

export type VerdictKind = "served" | "fallback" | "unavailable" | "not_found" | "lookup_down" | "edge_failed" | "rejected";

export interface Verdict {
  kind: VerdictKind;
  /** The lookup's status (what a client gets first). */
  status?: number;
  /** The 307 Location (absent without a redirect). */
  location?: string;
  nodeId?: string;
  host?: string;
  siteId?: string;
  message?: string;
}

export const VERDICT_TEXT: Record<VerdictKind, { title: string; tone: "good" | "warn" | "bad" }> = {
  served: { title: "Served locally", tone: "good" },
  fallback: { title: "Served by fallback site", tone: "warn" },
  unavailable: { title: "503 Service Unavailable", tone: "bad" },
  not_found: { title: "404 Not found", tone: "bad" },
  lookup_down: { title: "No lookup answers", tone: "bad" },
  edge_failed: { title: "Edge failed", tone: "bad" },
  rejected: { title: "Lookup did not redirect", tone: "warn" },
};

/** What a client gets for route test rt. */
export function verdict(rt: RouteTest): Verdict {
  const t = rt.trace;
  if (rt.outcome === "lookup_unreachable") return { kind: "lookup_down", ...(rt.lookup.error ? { message: rt.lookup.error } : {}) };
  const status = rt.lookup.status ?? t?.status;
  const location = rt.lookup.headers?.["Location"] ?? t?.location;
  const sel = t?.candidates.find((c) => c.selected);
  const base: Verdict = {
    kind: "rejected",
    ...(status !== undefined ? { status } : {}),
    ...(location ? { location } : {}),
    ...(sel ? { nodeId: sel.node_id, host: sel.host, siteId: sel.site_id } : {}),
    ...(t?.message ? { message: t.message } : {}),
  };
  if (status === 307) {
    if (rt.outcome === "edge_failed") return { ...base, kind: "edge_failed", ...(rt.edge?.error ? { message: rt.edge.error } : {}) };
    return { ...base, kind: t?.fallback ? "fallback" : "served" };
  }
  if (status === 503) return { ...base, kind: "unavailable" };
  if (status === 404) return { ...base, kind: "not_found" };
  return base;
}

// ---- failure matrix ----

/** Site pairs are listed when the zone has at most this many sites to show. */
export const MAX_PAIR_SITES = 6;

export interface MatrixRow {
  key: string;
  kind: "site" | "edge" | "pair";
  failures: FailureSet;
}

/**
 * Every single-site and single-edge (offline) failure, plus site pairs when
 * the zone shows at most MAX_PAIR_SITES sites. Sites the lookup never
 * consults are included only then too (in a large fleet they would add one
 * request each to prove they change nothing).
 */
export function matrixRows(topo: Topology): MatrixRow[] {
  const rows: MatrixRow[] = [];
  const small = topo.sites.length <= MAX_PAIR_SITES;
  const ids = topo.sites.filter((s) => small || s.role !== "none").map((s) => s.id);
  for (const s of ids) rows.push({ key: `site:${s}`, kind: "site", failures: { ...NO_FAILURES, sites: [s] } });
  for (const e of topo.edges) rows.push({ key: `edge:${e.nodeId}`, kind: "edge", failures: { ...NO_FAILURES, edges: { [e.nodeId]: "offline" } } });
  if (small) {
    for (let i = 0; i < ids.length; i++)
      for (let j = i + 1; j < ids.length; j++) rows.push({ key: `pair:${ids[i]}+${ids[j]}`, kind: "pair", failures: { ...NO_FAILURES, sites: [ids[i]!, ids[j]!] } });
  }
  return rows;
}
/** Runs fn over items with at most n in flight, results in item order. */

export async function pool<T, R>(items: readonly T[], n: number, fn: (item: T, i: number) => Promise<R>): Promise<R[]> {
  const out = new Array<R>(items.length);
  let next = 0;
  const worker = async () => {
    while (next < items.length) {
      const i = next++;
      out[i] = await fn(items[i]!, i);
    }
  };
  await Promise.all(Array.from({ length: Math.min(n, items.length) }, worker));
  return out;
}

/** Plain-language account of the zone's failover rule. */
export function ruleText(zone: Pick<ZoneRoute, "scope" | "site_id" | "fallback_site_id">, siteName: (id: string) => string): string {
  if (zone.scope === "global")
    return "The lookup tries every site of this global zone, nearest to the client first. Clients get 503 only when no site has an edge that can serve.";
  const own = siteName(zone.site_id ?? "");
  return zone.fallback_site_id
    ? `The lookup tries ${own} first, then ${siteName(zone.fallback_site_id)} — one fallback site only. If neither has an edge that can serve, clients get 503 even when other sites are healthy.`
    : `The lookup tries ${own} only: this zone names no fallback site, so losing every ${own} edge means 503.`;
}
