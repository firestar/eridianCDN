// Cache to share (v43, api/v1/cacheshare.go): a proxy service with
// cache.share writes its edges' fresh origin fills into a share; the share
// replicates them and member edges serve misses from their local copy
// (X-Cache-Fill: share). The editor's options and the detail page's
// figures, kept free of React so they are unit-tested.

import type { CachePolicy, CacheSyncSummary, ServiceRequest, ValidationProblem } from "./api";
import { bytesText, type SelectOption } from "./cacheSync";

const MiB = 1 << 20;
const GiB = 1024 * MiB;
/** api/v1 DefaultCacheShareMaxObjectBytes. */
export const SHARE_DEFAULT_MAX_BYTES = 64 * MiB;
/** api/v1 DefaultCacheShareMaxTotalBytes: what one edge keeps in the share. */
export const SHARE_DEFAULT_MAX_TOTAL = 4 * GiB;

const SIZE_PRESETS = [1 * MiB, 8 * MiB, 64 * MiB, 256 * MiB, 1024 * MiB];
const TOTAL_PRESETS = [1 * GiB, 2 * GiB, 4 * GiB, 8 * GiB, 16 * GiB, 64 * GiB, 256 * GiB];

/** Whether the policy saves fills to a share. */
export function shareOn(c: Pick<CachePolicy, "share"> | undefined): boolean {
  return !!c?.share?.share_id;
}

/** The object size limit the server applies when none is chosen: 64 MiB, at most the policy's object limit. */
export function shareDefaultMax(policyMax: number): number {
  return Math.min(SHARE_DEFAULT_MAX_BYTES, policyMax);
}

/**
 * Size limits offered for cache.share.max_object_bytes: the default ("",
 * sent as 0) first, then the presets the policy's object limit allows. A
 * stored value that is no preset stays selectable.
 */
export function shareSizeOptions(policyMax: number, current: string): SelectOption[] {
  const out: SelectOption[] = [{ value: "", label: `Default (${bytesText(shareDefaultMax(policyMax))})` }];
  const sizes = SIZE_PRESETS.filter((s) => s <= policyMax);
  const cur = Number(current);
  if (current && Number.isFinite(cur) && cur > 0 && !sizes.includes(cur)) sizes.push(cur);
  sizes.sort((a, b) => a - b);
  for (const s of sizes) out.push({ value: String(s), label: s > policyMax ? `${bytesText(s)} (above the cache's object limit)` : bytesText(s) });
  return out;
}

/**
 * Caps offered for cache.share.max_total_bytes (per edge): the default
 * ("", sent as 0: 4 GiB) first, then 1 GiB to 256 GiB. A stored value that
 * is no preset stays selectable.
 */
export function shareTotalOptions(current: string): SelectOption[] {
  const out: SelectOption[] = [{ value: "", label: `Default (${bytesText(SHARE_DEFAULT_MAX_TOTAL)})` }];
  const caps = [...TOTAL_PRESETS];
  const cur = Number(current);
  if (current && Number.isFinite(cur) && cur > 0 && !caps.includes(cur)) caps.push(cur);
  caps.sort((a, b) => a - b);
  for (const s of caps) out.push({ value: String(s), label: bytesText(s) });
  return out;
}

/** "objects up to 64 MiB · cap 4 GiB" (unset limits are left out); "" when off. */
export function shareLimitsText(c: Pick<CachePolicy, "share"> | undefined): string {
  const s = c?.share;
  if (!s?.share_id) return "";
  const parts: string[] = [];
  if (s.max_object_bytes) parts.push(`objects up to ${bytesText(s.max_object_bytes)}`);
  if (s.max_total_bytes) parts.push(`cap ${bytesText(s.max_total_bytes)}`);
  return parts.join(" · ");
}

/** "Saved to share media-cache · objects up to 64 MiB · cap 4 GiB", or "Off". */
export function shareSummary(c: Pick<CachePolicy, "share"> | undefined, shareName: (id: string) => string): string {
  const s = c?.share;
  if (!s?.share_id) return "Off";
  const limits = shareLimitsText(c);
  return `Saved to share ${shareName(s.share_id)}${limits ? ` · ${limits}` : ""}`;
}

/** The draft preview's problems about cache to share (field cache.share or below; drafts prefix "spec."). */
export function shareProblems(problems: readonly ValidationProblem[] | undefined): ValidationProblem[] {
  return (problems ?? []).filter((p) => {
    const f = (p.field ?? "").replace(/^spec\./, "");
    return f === "cache.share" || f.startsWith("cache.share.");
  });
}

export interface ShareTotals {
  /** Fills written into the share. */
  written: number;
  /** Cache hits on objects loaded from the share (part of cacheHits). */
  hits: number;
  /** Writes lost (queue full, write failed). */
  dropped: number;
  /** Files an edge deleted to stay under its cap. */
  evicted: number;
  cacheHits: number;
  /** Edges of the service that reported cache activity in the window. */
  reporting: number;
  windowSeconds: number;
}

/**
 * A service's cache to share figures: the summary's counters summed over
 * the service's edges. Edges count all their services together, so the sum
 * is exact only while those edges save no other service to a share. null:
 * no summary (older controller, or nothing reported in the window).
 */
export function shareTotals(summary: CacheSyncSummary | null | undefined, nodeIds: readonly string[]): ShareTotals | null {
  if (!summary) return null;
  const ids = new Set(nodeIds);
  const t: ShareTotals = { written: 0, hits: 0, dropped: 0, evicted: 0, cacheHits: 0, reporting: 0, windowSeconds: summary.window_seconds };
  for (const n of summary.nodes ?? []) {
    if (!ids.has(n.node_id)) continue;
    t.written += n.cache_share_written ?? 0;
    t.hits += n.cache_share_hits ?? 0;
    t.dropped += n.cache_share_dropped ?? 0;
    t.evicted += n.cache_share_evicted ?? 0;
    t.cacheHits += n.cache_hits ?? 0;
    t.reporting++;
  }
  return t;
}

/** Proxy services that save their cache into a share (cache.share), by name. */
export function servicesCachingToShare<T extends Pick<ServiceRequest, "origin" | "name" | "cache">>(list: readonly T[], shareId: string): T[] {
  return list.filter((s) => s.origin.kind === "proxy" && s.cache?.share?.share_id === shareId).sort((a, b) => a.name.localeCompare(b.name));
}
