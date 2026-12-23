// Route preview (card PG1): wire types of api/v1/routepreview.go, the
// POST /api/v1/zones/{id}/route-preview call and the pure helpers the
// replay view uses (burst generation, running tallies, "why this edge").
// The lookup runs its real edge selection on a private copy of its
// balancing state: previews never move production counters or reach edges.

import { api } from "../api/client";
import { rejectText, STRATEGIES, type ClientNetwork, type RejectReason, type RoutingStrategy } from "./api";

export const PreviewSchemas = {
  request: "eridian.route_preview_request/v1",
  preview: "eridian.route_preview/v1",
} as const;

/** apiv1.MaxPreviewPaths. */
export const MAX_PREVIEW_PATHS = 100;

export interface RoutePreviewRequest {
  strategy?: RoutingStrategy;
  strategies?: RoutingStrategy[];
  paths: string[];
  drained_node_ids?: string[];
  lookup_node_id?: string;
  /** Replay as a client on this network (card PD3 gap); omitted: as the controller. */
  client_network?: ClientNetwork;
}

export interface RoutePreviewMetrics {
  in_flight: number;
  utilization: number;
  bytes_per_second: number;
  capacity_bytes_per_second: number;
  weight: number;
  wrr_current: number;
  hash_score: string;
}

export interface RoutePreviewCandidate {
  node_id: string;
  site_id: string;
  host: string;
  fallback?: boolean;
  state: string;
  holds_file: boolean;
  eligible: boolean;
  selected?: boolean;
  drained?: boolean;
  reason?: RejectReason;
  detail?: string;
  metrics?: RoutePreviewMetrics;
}

export interface RoutePreviewStep {
  path: string;
  key?: string;
  status: number;
  message?: string;
  selected_node_id?: string;
  fallback?: boolean;
  candidates: RoutePreviewCandidate[];
}

export interface RoutePreviewTotal {
  node_id: string;
  site_id: string;
  host: string;
  requests: number;
  share: number;
}

export interface RoutePreviewRun {
  strategy: RoutingStrategy;
  steps: RoutePreviewStep[];
  totals: RoutePreviewTotal[];
  unrouted: number;
}

export interface RoutePreview {
  schema: string;
  zone_id: string;
  service_id?: string;
  lookup_node_id: string;
  lookup_name?: string;
  route_strategy?: RoutingStrategy;
  generated_at: string;
  snapshot_revision: number;
  drained_node_ids?: string[];
  runs: RoutePreviewRun[];
  candidates_truncated?: boolean;
  /** Network the lookup treated the burst's client as (card PD3 gap, contract v41). */
  client_network?: ClientNetwork;
}

export async function previewRoute(zoneId: string, req: RoutePreviewRequest, signal?: AbortSignal): Promise<RoutePreview> {
  return (
    await api.request<RoutePreview>("POST", `/api/v1/zones/${encodeURIComponent(zoneId)}/route-preview`, {
      body: { schema: PreviewSchemas.request, ...req },
      schema: PreviewSchemas.preview,
      timeoutMs: 40_000,
      ...(signal ? { signal } : {}),
    })
  ).data;
}

// ---- bursts ----

export type BurstKind = "hot" | "mixed" | "custom";
export const BURSTS: { value: BurstKind; label: string; hint: string }[] = [
  { value: "hot", label: "Hot file burst", hint: "Most requests ask for one file: shows how a strategy spreads a hot object." },
  { value: "mixed", label: "Mixed files", hint: "Requests cycle through the zone's files in a shuffled order." },
  { value: "custom", label: "Custom paths", hint: "One request path per line, replayed in order." },
];
export const BURST_SIZES = [10, 25, 50, 100] as const;

/** The burst a zone can replay. A proxy zone never lists files (its edges fetch from the origin on request), so it always takes custom paths. */
export function burstFor(proxy: boolean, chosen: BurstKind): BurstKind {
  return proxy ? "custom" : chosen;
}

/** The hint under the Burst field: neutral for a proxy zone, which is not missing anything. */
export function burstHint(proxy: boolean, chosen: BurstKind): string {
  if (proxy) return "A proxy zone has no file list: its edges fetch from the origin on request. Enter the request paths to replay.";
  return BURSTS.find((b) => b.value === chosen)?.hint ?? "";
}

/** Small deterministic generator (mulberry32) so a burst replays identically. */
function rng(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

/**
 * Burst of n request paths over files. hot: about 80% the first file, the
 * rest spread over the others; mixed: every file in turn, shuffled.
 */
export function makeBurst(kind: Exclude<BurstKind, "custom">, files: string[], n: number, seed = 1): string[] {
  const size = Math.max(0, Math.min(MAX_PREVIEW_PATHS, Math.floor(n)));
  if (!files.length || !size) return [];
  const rand = rng(seed);
  if (kind === "hot") {
    const rest = files.slice(1);
    return Array.from({ length: size }, () => (rest.length && rand() >= 0.8 ? rest[Math.floor(rand() * rest.length)]! : files[0]!));
  }
  const out: string[] = [];
  while (out.length < size) {
    const round = [...files];
    for (let i = round.length - 1; i > 0; i--) {
      const j = Math.floor(rand() * (i + 1));
      [round[i], round[j]] = [round[j]!, round[i]!];
    }
    out.push(...round);
  }
  return out.slice(0, size);
}

/** Custom paths: one per line; blank lines dropped, a missing leading / added. */
export function parsePaths(text: string): string[] {
  return text
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter(Boolean)
    .map((p) => (p.startsWith("/") ? p : `/${p}`));
}

/** First problem with custom paths, or "" (mirrors apiv1.ValidPreviewPath). */
export function pathsError(paths: string[]): string {
  if (!paths.length) return "Enter at least one request path.";
  if (paths.length > MAX_PREVIEW_PATHS) return `A burst has at most ${MAX_PREVIEW_PATHS} paths (${paths.length} given).`;
  const bad = paths.findIndex((p) => p.length > 2048 || /[\s#\\]/.test(p) || /[\u0000-\u001f\u007f]/.test(p));
  return bad >= 0 ? `Line ${bad + 1}: paths cannot contain spaces, # or \\.` : "";
}

// ---- replay ----

export interface EdgeRef {
  node_id: string;
  site_id: string;
  host: string;
  fallback: boolean;
}

/** Every edge any request of the preview considered, local before fallback, by host. */
export function previewEdges(p: RoutePreview): EdgeRef[] {
  const seen = new Map<string, EdgeRef>();
  for (const run of p.runs)
    for (const st of run.steps)
      for (const c of st.candidates) if (!seen.has(c.node_id)) seen.set(c.node_id, { node_id: c.node_id, site_id: c.site_id, host: c.host, fallback: !!c.fallback });
  for (const run of p.runs)
    for (const t of run.totals) if (!seen.has(t.node_id)) seen.set(t.node_id, { node_id: t.node_id, site_id: t.site_id, host: t.host, fallback: false });
  return [...seen.values()].sort((a, b) => Number(a.fallback) - Number(b.fallback) || a.host.localeCompare(b.host));
}

export interface Tally {
  /** Requests per node among the first `upto` steps. */
  counts: Record<string, number>;
  routed: number;
  unrouted: number;
}

/** Selections of the first upto steps of run. */
export function tally(run: RoutePreviewRun, upto: number): Tally {
  const out: Tally = { counts: {}, routed: 0, unrouted: 0 };
  for (const st of run.steps.slice(0, Math.max(0, upto))) {
    if (st.selected_node_id) {
      out.counts[st.selected_node_id] = (out.counts[st.selected_node_id] ?? 0) + 1;
      out.routed++;
    } else out.unrouted++;
  }
  return out;
}

export const strategyLabel = (s: string | undefined) => STRATEGIES.find((x) => x.value === s)?.label ?? (s || "—");

const pct = (u: number) => `${Math.round(u * 1000) / 10}%`;
const mib = (b: number) => `${Math.round((b / (1 << 20)) * 10) / 10} MiB/s`;

/** The metric a strategy compares, as short text for one candidate. */
export function metricText(s: RoutingStrategy, m: RoutePreviewMetrics, burstSent = 0): string {
  switch (s) {
    case "least_connections":
      return burstSent ? `${m.in_flight - burstSent} reported + ${burstSent} sent by this burst = ${m.in_flight} in flight` : `${m.in_flight} in flight`;
    case "weighted_round_robin":
      return `counter ${m.wrr_current - Math.max(1, m.weight)} + weight ${m.weight} = ${m.wrr_current}`;
    case "consistent_hash":
      return `score 0x${m.hash_score}`;
    default:
      return `${pct(m.utilization)} of capacity (${mib(m.bytes_per_second)} of ${mib(m.capacity_bytes_per_second)})`;
  }
}

/** 0..1 bar length for a candidate's metric relative to the others of the step. */
export function metricBar(s: RoutingStrategy, m: RoutePreviewMetrics, all: RoutePreviewMetrics[]): number {
  switch (s) {
    case "least_connections": {
      const mx = Math.max(1, ...all.map((x) => x.in_flight));
      return Math.max(0, m.in_flight) / mx;
    }
    case "weighted_round_robin": {
      const mx = Math.max(1, ...all.map((x) => x.wrr_current));
      return Math.max(0, m.wrr_current) / mx;
    }
    case "consistent_hash":
      return parseInt(m.hash_score.slice(0, 4) || "0", 16) / 0xffff;
    default:
      return Math.min(1, Math.max(0, m.utilization));
  }
}

/** Requests this run sent node before step i (least_connections counts them). */
export function sentBefore(run: RoutePreviewRun, i: number, node: string): number {
  let n = 0;
  for (const st of run.steps.slice(0, i)) if (st.selected_node_id === node) n++;
  return n;
}

/** Plain-language reason for the choice at step i of run. */
export function whyText(run: RoutePreviewRun, i: number): string {
  const st = run.steps[i];
  if (!st) return "";
  const sel = st.candidates.find((c) => c.selected);
  if (!st.selected_node_id || !sel) {
    const drained = st.candidates.filter((c) => c.drained).length;
    return `No edge: clients get HTTP ${st.status}${st.message ? ` (${st.message})` : ""}.${drained ? ` ${drained} edge${drained === 1 ? "" : "s"} drained for this preview.` : ""}`;
  }
  const others = st.candidates.filter((c) => c.eligible && !c.selected && c.metrics);
  const where = st.fallback ? " in the fallback site (no local edge could serve)" : "";
  const m = sel.metrics;
  if (!m) return `${sel.host}${where} is selected.`;
  const vs = others.length ? ` over ${others.length} other eligible edge${others.length === 1 ? "" : "s"}` : " (the only eligible edge)";
  switch (run.strategy) {
    case "least_connections":
      return `${sel.host}${where} has the fewest requests in flight: ${metricText(run.strategy, m, sentBefore(run, i, sel.node_id))}${vs}.`;
    case "weighted_round_robin": {
      const total = [sel, ...others].reduce((a, c) => a + Math.max(1, c.metrics?.weight ?? 1), 0);
      return `${sel.host}${where} has the highest round robin value: ${metricText(run.strategy, m)}${vs}; it then pays the total weight ${total}.`;
    }
    case "consistent_hash":
      return `${sel.host}${where} has the highest rendezvous score for ${st.key ?? st.path}: 0x${m.hash_score}${vs}. The same file keeps this edge while it is eligible.`;
    default:
      return `${sel.host}${where} has the lowest utilization: ${metricText(run.strategy, m)}${vs}.`;
  }
}

/** Why a candidate did not take part (rejected) or lost (eligible). */
export function candidateText(run: RoutePreviewRun, i: number, c: RoutePreviewCandidate): string {
  if (c.drained) return "Drained for this preview";
  if (!c.eligible) return `${c.reason ? (rejectText[c.reason] ?? c.reason) : "Rejected"}${c.detail ? ` · ${c.detail}` : ""}`;
  if (!c.metrics) return c.selected ? "Selected" : "Eligible";
  return metricText(run.strategy, c.metrics, sentBefore(run, i, c.node_id));
}
