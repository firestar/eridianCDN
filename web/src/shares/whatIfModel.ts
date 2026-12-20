// Placement what-if (PG6): pure helpers over the engine's what-if answer
// (POST /shares/{id}/placement/whatif, api/v1 PlacementWhatIf). Every byte
// and copy figure comes from the engine (internal/placement); these only
// shape the request, pick ranges and format. whatIfModel.test.ts checks
// them against testdata/placement_whatif.engine.json, which the engine's
// own test writes.

import { Limits, type PlacementScenario, type PlacementStatus, type PlacementWhatIfRequest, type SharePlacement } from "../api/shares";
import { normalizePlacement } from "./model";

/** Copy counts always compared side by side (0 = full replication). */
export const COMPARE_COPIES: readonly number[] = [0, 1, 2, 3];

export interface WhatIfForm {
  copies: number;
  /** Zone filter; empty = every zone. */
  siteIds: string[];
  /** Hypothetical servers per site ID. */
  extra: Record<string, number>;
}

export function whatIfForm(p?: SharePlacement | null): WhatIfForm {
  return { copies: p?.copies ?? 0, siteIds: [...(p?.site_ids ?? [])], extra: {} };
}

export function extraTotal(f: WhatIfForm): number {
  return Object.values(f.extra).reduce((n, x) => n + (x > 0 ? x : 0), 0);
}

/** Sets site's hypothetical servers to n (0 removes), keeping the total within the API limit. */
export function setExtra(f: WhatIfForm, site: string, n: number): WhatIfForm {
  const others = extraTotal(f) - Math.max(0, f.extra[site] ?? 0);
  const v = Math.max(0, Math.min(Math.floor(Number.isFinite(n) ? n : 0), Limits.maxWhatIfServers - others));
  const extra = { ...f.extra };
  if (v > 0) extra[site] = v;
  else delete extra[site];
  return { ...f, extra };
}

/** The policy a form proposes (null = plain full replication), with the share's group filter kept. */
export function formPlacement(f: WhatIfForm, groupIds: string[] = []): SharePlacement | null {
  return normalizePlacement({ copies: f.copies, site_ids: f.siteIds, group_ids: groupIds });
}

/**
 * The what-if request of a form. Hypothetical servers join groupIds, so a
 * policy's group filter does not silently exclude them.
 */
export function whatIfRequest(f: WhatIfForm, groupIds: string[] = []): PlacementWhatIfRequest {
  const placement = formPlacement(f, groupIds);
  const groups = [...new Set(groupIds)].sort();
  const extra = Object.entries(f.extra)
    .filter(([, n]) => n > 0)
    .sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
    .map(([site_id, count]) => ({ site_id, count, ...(groups.length ? { group_ids: groups } : {}) }));
  const compare = [...new Set([...COMPARE_COPIES, f.copies])].sort((a, b) => a - b);
  return { ...(placement ? { placement } : {}), ...(extra.length ? { extra_servers: extra } : {}), compare_copies: compare };
}

// ---- figures ----

export interface WhatIfSummary {
  copies: number;
  fullBytes: number;
  plannedBytes: number;
  /** Percent saved against full replication, one decimal. */
  saved: number;
  savedBytes: number;
  /** Copies of each file across the share. */
  holders: number;
  /** Available eligible servers (candidates for copies). */
  servers: number;
  /** Zones with at least one available eligible server. */
  sites: number;
  /** Zones short of servers for the copies. */
  short: number;
  /** Share fraction (0..1) and planned bytes of each server, lowest and highest zone. */
  fracLo: number;
  fracHi: number;
  bytesLo: number;
  bytesHi: number;
}

export function savedPercent(full: number, planned: number): number {
  if (full <= 0) return 0;
  return Math.max(0, Math.min(100, Math.round((1 - planned / full) * 1000) / 10));
}

interface ZoneFigures {
  available: number;
  effective: number;
  serverBytes: number;
}

function summarize(copies: number, full: number, planned: number, short: number, zones: ZoneFigures[]): WhatIfSummary {
  const held = zones.filter((z) => z.available > 0);
  const fr = held.map((z) => z.effective / z.available);
  const by = held.map((z) => z.serverBytes);
  return {
    copies,
    fullBytes: full,
    plannedBytes: planned,
    saved: savedPercent(full, planned),
    savedBytes: Math.max(0, full - planned),
    holders: zones.reduce((n, z) => n + z.effective, 0),
    servers: held.reduce((n, z) => n + z.available, 0),
    sites: held.length,
    short,
    fracLo: fr.length ? Math.min(...fr) : 0,
    fracHi: fr.length ? Math.max(...fr) : 0,
    bytesLo: by.length ? Math.min(...by) : 0,
    bytesHi: by.length ? Math.max(...by) : 0,
  };
}

/** Figures of one compared copy count. */
export function scenarioSummary(sc: PlacementScenario): WhatIfSummary {
  return summarize(
    sc.copies,
    sc.full_bytes,
    sc.planned_bytes,
    sc.insufficient_zones,
    sc.zones.map((z) => ({ available: z.available, effective: z.effective_copies, serverBytes: z.server_bytes })),
  );
}

/** Figures of a full plan (same as scenarioSummary of its copy count). */
export function planSummary(st: PlacementStatus): WhatIfSummary {
  return summarize(
    st.mode === "hashed" ? st.placement.copies : 0,
    st.full_bytes,
    st.planned_bytes,
    st.insufficient_zones,
    st.zones.map((z) => ({
      available: z.available,
      effective: z.effective_copies,
      serverBytes: z.nodes.find((n) => n.eligible && !n.lost)?.expected_bytes ?? 0,
    })),
  );
}

/** "40%", "6.7%", "100%" (the site playground's rounding). */
export function shareText(f: number): string {
  const v = f * 100;
  return `${v >= 10 || v === Math.round(v) ? Math.round(v) : v.toFixed(1)}%`;
}

export function rangeText(lo: number, hi: number, fmt: (n: number) => string): string {
  return lo === hi ? fmt(lo) : `${fmt(lo)} to ${fmt(hi)}`;
}

export function copiesLabel(c: number): string {
  return c === 0 ? "Full" : `${c} ${c === 1 ? "copy" : "copies"}`;
}

// ---- site distribution map ----

export type CellKind = "holder" | "hypothetical" | "lost" | "ineligible";

export interface SiteCell {
  id: string;
  name: string;
  kind: CellKind;
  /** Share fraction the server is planned to keep (0 when it keeps nothing new). */
  fraction: number;
  bytes: number;
}

export interface SiteTile {
  siteId: string;
  name: string;
  members: number;
  hypothetical: number;
  eligible: number;
  available: number;
  effective: number;
  copies: number;
  fraction: number;
  serverBytes: number;
  insufficient: boolean;
  /** No eligible member: the filters leave this zone out. */
  notPlaced: boolean;
  cells: SiteCell[];
}

const kindOrder: Record<CellKind, number> = { holder: 0, hypothetical: 1, lost: 2, ineligible: 3 };

export function siteDistribution(st: PlacementStatus): SiteTile[] {
  return st.zones.map((z) => {
    const fraction = z.available > 0 ? z.effective_copies / z.available : 0;
    const cells: SiteCell[] = z.nodes
      .map((n) => {
        const kind: CellKind = !n.eligible ? "ineligible" : n.lost ? "lost" : n.hypothetical ? "hypothetical" : "holder";
        const holds = n.eligible && !n.lost;
        return { id: n.node_id, name: n.name || n.node_id, kind, fraction: holds ? fraction : 0, bytes: holds ? n.expected_bytes : 0 };
      })
      .sort((a, b) => kindOrder[a.kind] - kindOrder[b.kind] || a.name.localeCompare(b.name, undefined, { numeric: true }));
    return {
      siteId: z.site_id,
      name: z.site_name || z.site_id || "No site",
      members: z.members,
      hypothetical: z.nodes.filter((n) => n.hypothetical).length,
      eligible: z.eligible,
      available: z.available,
      effective: z.effective_copies,
      copies: z.copies,
      fraction,
      serverBytes: cells.find((c) => c.kind === "holder" || c.kind === "hypothetical")?.bytes ?? 0,
      insufficient: !!z.insufficient,
      notPlaced: z.eligible === 0,
      cells,
    };
  });
}
