// Cache sync (v42, api/v1/cachesync.go): a proxy service with
// cache.sync.mode "push" shares fresh origin fills between its edges. The
// editor's options and the detail page's figures, kept free of React so
// they are unit-tested.

import type { CachePolicy, CacheSyncMode, CacheSyncSummary, ValidationProblem } from "./api";

export const SYNC_MODES: { value: CacheSyncMode; label: string }[] = [
  { value: "off", label: "Off" },
  { value: "push", label: "Push on fill" },
];

const MiB = 1 << 20;
/** api/v1 DefaultCacheSyncMaxObjectBytes. */
export const SYNC_DEFAULT_MAX_BYTES = 64 * MiB;
/** api/v1 DefaultCacheSyncMinTTL. */
export const SYNC_DEFAULT_MIN_TTL = 60;
/** api/v1 DefaultMaxObjectBytes: the cache policy's object limit when unset. */
const POLICY_DEFAULT_MAX_BYTES = 1024 * MiB;

const SIZE_PRESETS = [1 * MiB, 8 * MiB, 64 * MiB, 256 * MiB, 1024 * MiB];
const TTL_PRESETS = [30, 60, 300, 900];

/** "64 MiB", "1 GiB", "1.5 MiB", "512 bytes". */
export function bytesText(n: number): string {
  if (n < 1024) return `${n} bytes`;
  const units = ["KiB", "MiB", "GiB", "TiB"];
  let v = n / 1024;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${Number.isInteger(v) ? v : v.toFixed(1)} ${units[i]}`;
}

/** "30 s", "5 min" (the freshness an entry must have left to be synced). */
export function freshnessText(seconds: number): string {
  if (seconds >= 3600 && seconds % 3600 === 0) return `${seconds / 3600} h`;
  if (seconds >= 120 && seconds % 60 === 0) return `${seconds / 60} min`;
  return `${seconds} s`;
}

/** The form's "Max object bytes" text as a number; empty or invalid: the policy default (1 GiB). */
export function policyMaxBytes(text: string): number {
  const n = Math.trunc(Number(text.trim()));
  return text.trim() && Number.isFinite(n) && n > 0 ? n : POLICY_DEFAULT_MAX_BYTES;
}

/** The sync size limit the server applies when none is chosen: 64 MiB, at most the policy's object limit. */
export function syncDefaultMax(policyMax: number): number {
  return Math.min(SYNC_DEFAULT_MAX_BYTES, policyMax);
}

export interface SelectOption {
  value: string;
  label: string;
}

/**
 * Size limits offered for cache.sync.max_object_bytes: the default ("",
 * sent as 0) first, then the presets the policy's object limit allows. A
 * stored value that is no preset stays selectable.
 */
export function syncSizeOptions(policyMax: number, current: string): SelectOption[] {
  const out: SelectOption[] = [{ value: "", label: `Default (${bytesText(syncDefaultMax(policyMax))})` }];
  const sizes = SIZE_PRESETS.filter((s) => s <= policyMax);
  const cur = Number(current);
  if (current && Number.isFinite(cur) && cur > 0 && !sizes.includes(cur)) sizes.push(cur);
  sizes.sort((a, b) => a - b);
  for (const s of sizes) out.push({ value: String(s), label: s > policyMax ? `${bytesText(s)} (above the cache's object limit)` : bytesText(s) });
  return out;
}

/** Minimum freshness choices (30 s, 60 s, 5 min, 15 min); a stored value that is none of them stays selectable. */
export function syncFreshnessOptions(current: string): SelectOption[] {
  const ttls = [...TTL_PRESETS];
  const cur = Number(current);
  if (current && Number.isFinite(cur) && cur > 0 && !ttls.includes(cur)) ttls.push(cur);
  ttls.sort((a, b) => a - b);
  return ttls.map((t) => ({ value: String(t), label: t === SYNC_DEFAULT_MIN_TTL ? `${freshnessText(t)} (default)` : freshnessText(t) }));
}

/** Whether the policy pushes fills to other edges. */
export function syncOn(c: Pick<CachePolicy, "sync"> | undefined): boolean {
  return c?.sync?.mode === "push";
}

/** "Push on fill · objects up to 64 MiB · at least 60 s fresh", or "Off". */
export function syncSummary(c: Pick<CachePolicy, "sync"> | undefined): string {
  const s = c?.sync;
  if (!s || s.mode !== "push") return "Off";
  const parts = ["Push on fill"];
  if (s.max_object_bytes) parts.push(`objects up to ${bytesText(s.max_object_bytes)}`);
  if (s.min_ttl_seconds) parts.push(`at least ${freshnessText(s.min_ttl_seconds)} fresh`);
  return parts.join(" · ");
}

/** The draft preview's problems about cache sync (field cache.sync or below; drafts prefix "spec."). */
export function syncProblems(problems: readonly ValidationProblem[] | undefined): ValidationProblem[] {
  return (problems ?? []).filter((p) => {
    const f = (p.field ?? "").replace(/^spec\./, "");
    return f === "cache.sync" || f.startsWith("cache.sync.");
  });
}

export interface SyncTotals {
  /** Fills announced to peer edges. */
  out: number;
  /** Entries stored from peers. */
  in: number;
  /** Announcements and pulls lost. */
  dropped: number;
  peerHits: number;
  cacheHits: number;
  /** Edges of the service that reported cache activity in the window. */
  reporting: number;
  windowSeconds: number;
}

/**
 * A service's cache sync figures: the summary's counters summed over the
 * service's edges. Edges count sync over all their services, so the sum is
 * exact only while those edges sync no other service. null: no summary
 * (older controller, or nothing reported in the window).
 */
export function syncTotals(summary: CacheSyncSummary | null | undefined, nodeIds: readonly string[]): SyncTotals | null {
  if (!summary) return null;
  const ids = new Set(nodeIds);
  const t: SyncTotals = { out: 0, in: 0, dropped: 0, peerHits: 0, cacheHits: 0, reporting: 0, windowSeconds: summary.window_seconds };
  for (const n of summary.nodes ?? []) {
    if (!ids.has(n.node_id)) continue;
    t.out += n.cache_sync_out;
    t.in += n.cache_sync_in;
    t.dropped += n.cache_sync_dropped;
    t.peerHits += n.peer_hits;
    t.cacheHits += n.cache_hits;
    t.reporting++;
  }
  return t;
}

/** Peer hits as a share of cache hits ("37.5%"); null without cache hits. */
export function peerHitShare(peerHits: number, cacheHits: number): string | null {
  if (cacheHits <= 0) return null;
  const pct = (100 * Math.min(peerHits, cacheHits)) / cacheHits;
  return `${pct >= 10 || Number.isInteger(pct) ? Math.round(pct) : pct.toFixed(1)}%`;
}

/** "Last 1 h", "Last 15 min". */
export function windowText(seconds: number): string {
  return `Last ${freshnessText(seconds)}`;
}
