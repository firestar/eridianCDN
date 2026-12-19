// Per-share live figures (docs/console-data-contract.md §4): transfer rate
// and open conflicts. Both are optional additions to the share list page
// and a small rates feed; a controller that does not send them, or a
// share no member reported for, simply has no figure (never zero).

import { api } from "../api/client";
import type { ShareDoc } from "../api/shares";
import type { Page } from "../api/types";

export interface ShareStat {
  /** Bytes received per second by the share's members; absent = not reported. */
  transfer_bps?: number;
  /** Open conflicts over the share's members; absent = not reported. */
  conflicts?: number;
}

type StatMap = Record<string, ShareStat>;

interface SharePage extends Page<ShareDoc> {
  stats?: StatMap;
}

export interface ShareList {
  items: ShareDoc[];
  /** null when the controller sends no per-share figures. */
  stats: StatMap | null;
}

/** Keeps only well-formed figures of one page's stats into `into`. */
export function mergeStats(into: StatMap, page: unknown): boolean {
  if (!page || typeof page !== "object") return false;
  for (const [id, raw] of Object.entries(page as Record<string, unknown>)) {
    if (!raw || typeof raw !== "object") continue;
    const r = raw as { transfer_bps?: unknown; conflicts?: unknown };
    const out: ShareStat = {};
    if (typeof r.transfer_bps === "number" && Number.isFinite(r.transfer_bps) && r.transfer_bps >= 0) out.transfer_bps = r.transfer_bps;
    if (typeof r.conflicts === "number" && Number.isFinite(r.conflicts) && r.conflicts >= 0) out.conflicts = r.conflicts;
    into[id] = out;
  }
  return true;
}

/** Every share, with the per-share figures the list pages carry. */
export async function listShares(signal?: AbortSignal, max = 10_000): Promise<ShareList> {
  const items: ShareDoc[] = [];
  const stats: StatMap = {};
  let any = false;
  let after: string | undefined;
  do {
    const p = await api.get<SharePage>("/api/v1/shares", { query: { limit: 1000, after }, ...(signal ? { signal } : {}) });
    items.push(...p.items);
    if (mergeStats(stats, p.stats)) any = true;
    after = p.next_cursor || undefined;
  } while (after && items.length < max);
  return { items, stats: any ? stats : null };
}

/** One share's measured transfer rate; undefined when unknown or unsupported. */
export async function shareRate(id: string, signal?: AbortSignal): Promise<number | undefined> {
  try {
    const r = await api.get<{ items?: { share_id: string; transfer_bps?: number }[] }>("/api/v1/telemetry/shares", signal ? { signal } : {});
    const bps = r.items?.find((i) => i.share_id === id)?.transfer_bps;
    return typeof bps === "number" && Number.isFinite(bps) && bps >= 0 ? bps : undefined;
  } catch {
    return undefined; // older controller or no access: the figure is just absent
  }
}
