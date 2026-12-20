// Catch-up model (PG7): texts, tones and figures for the per-server
// catch-up view of a share and of a server. Pure functions, unit-tested.

import type { CatchupMember, CatchupStatus, CatchupTransfer, ShareCatchupStatus } from "../api/shares";
import type { Tone } from "../ui";
import { formatBytes, formatCount } from "./model";

export const CATCHUP_STATUSES: CatchupStatus[] = ["syncing", "behind", "offline", "unknown", "caught_up", "sending"];

export const catchupStatusText: Record<CatchupStatus, string> = {
  syncing: "Syncing",
  behind: "Behind",
  offline: "Offline",
  unknown: "Not reported",
  caught_up: "Caught up",
  sending: "Sends only",
};

export const catchupStatusTone: Record<CatchupStatus, Tone> = {
  syncing: "accent",
  behind: "warn",
  offline: "bad",
  unknown: "muted",
  caught_up: "good",
  sending: "muted",
};

const plural = (n: number, one: string, many = `${one}s`) => `${formatCount(n)} ${n === 1 ? one : many}`;

/** Whole percent, never 100 before the work is done. */
export function percentOf(fraction: number): number {
  if (!Number.isFinite(fraction) || fraction <= 0) return 0;
  if (fraction >= 1) return 100;
  return Math.min(99, Math.floor(fraction * 100));
}

/** Progress of one transfer in progress, in whole percent. */
export function transferPercent(t: CatchupTransfer): number {
  return t.chunks > 0 ? percentOf(t.chunks_done / t.chunks) : 0;
}

/** A row's bar, in whole percent: never 100 while a transfer runs or the
 * server is still behind its sources. */
export function catchupPercent(r: CatchupMember): number {
  const p = percentOf(r.progress);
  return r.status === "syncing" || (r.status === "behind" && r.versions_behind > 0) ? Math.min(p, 99) : p;
}

/** "3 files · 12.0 MiB · 4 chunks" still to fetch, or what the row is. */
export function remainingText(r: CatchupMember): string {
  const c = r.catchup;
  if (r.status === "sending") return "Sends changes; never fetches";
  if (!c) return r.status === "offline" ? "No figures reported before it went away" : "Waiting for its first report";
  if (!c.files) {
    if (r.status === "offline") return "Nothing left from before it went away";
    // Start of a burst: transfers run before the next figure refresh counts them.
    const n = c.active?.length ?? 0;
    if (r.status === "syncing" || n > 0) return n ? `Fetching ${plural(n, "file")} · totals at the next report` : "Fetching · totals at the next report";
    // Behind its sources, but the changes are not in the figures yet.
    if (r.status === "behind" && r.versions_behind > 0) return `${plural(r.versions_behind, "change")} to fetch · totals at the next report`;
    return "Nothing to fetch";
  }
  const more = c.partial ? "at least " : "";
  return `${more}${plural(c.files, "file")} · ${formatBytes(c.bytes)} · ${plural(c.chunks, "chunk")}`;
}

/** Phone line for the Behind column: "5 changes behind · 3 to skip", or "". */
export function behindText(r: CatchupMember): string {
  const parts: string[] = [];
  if (r.versions_behind > 0) parts.push(`${plural(r.versions_behind, "change")} behind`);
  if (r.will_skip > 0) parts.push(`${formatCount(r.will_skip)} to skip`);
  return parts.join(" · ");
}

/** What staging keeps across a cut, or "". */
export function stagedText(r: CatchupMember): string {
  const c = r.catchup;
  if (!c?.staged_chunks) return "";
  return `${plural(c.staged_chunks, "chunk")} staged (${formatBytes(c.staged_bytes ?? 0)}) — kept and resumed, not fetched again`;
}

/** One line on versions: behind its sources, and those it will skip. */
export function versionsText(r: CatchupMember): string {
  const parts: string[] = [];
  if (r.versions_behind > 0) parts.push(`${plural(r.versions_behind, "change")} behind its sources`);
  if (r.will_skip > 0) parts.push(`${plural(r.will_skip, "intermediate version")} will be skipped`);
  const skipped = r.catchup?.skipped_versions ?? 0;
  if (skipped > 0) parts.push(`${plural(skipped, "intermediate version")} skipped so far`);
  return parts.join(" · ");
}

/** For an offline server: what it fetches when it comes back. */
export function reconnectText(r: CatchupMember): string {
  if (r.status !== "offline") return "";
  const parts: string[] = [];
  const c = r.catchup;
  if (c?.files) parts.push(`${plural(c.files, "file")} (${formatBytes(c.bytes)}) still to fetch`);
  const ch = r.changed_since_seen;
  if (ch?.files) parts.push(`at least ${plural(ch.files, "file")} (${formatBytes(ch.bytes)}) changed since it was last seen`);
  if (c?.staged_chunks) parts.push(`${plural(c.staged_chunks, "staged chunk")} resumed`);
  if (r.will_skip > 0) parts.push(`${plural(r.will_skip, "intermediate version")} skipped — only current versions are fetched`);
  return parts.length ? `On reconnect: ${parts.join(" · ")}.` : "On reconnect: nothing known to fetch.";
}

/** Poll fast while something syncs, slower otherwise. */
export function catchupPollMs(rows: CatchupMember[] | undefined): number {
  return rows?.some((r) => r.status === "syncing") ? 3_000 : 10_000;
}

/** Rows matching a name/ID query and a status ("" = all). */
export function filterCatchup(rows: CatchupMember[], q: string, status: "" | CatchupStatus): CatchupMember[] {
  const needle = q.trim().toLowerCase();
  return rows.filter(
    (r) =>
      (!status || r.status === status) &&
      (!needle || (r.name ?? "").toLowerCase().includes(needle) || r.node_id.toLowerCase().includes(needle) || (r.share_name ?? "").toLowerCase().includes(needle)),
  );
}

/** Headline of a share's catch-up. */
export function catchupSummary(doc: ShareCatchupStatus): string {
  const t = doc.totals;
  const parts = [`${formatCount(t.caught_up)} of ${plural(t.members, "server")} caught up`];
  if (t.syncing) parts.push(`${formatCount(t.syncing)} syncing`);
  if (t.behind) parts.push(`${formatCount(t.behind)} behind`);
  if (t.offline) parts.push(`${formatCount(t.offline)} offline`);
  if (t.bytes) parts.push(`${formatBytes(t.bytes)} to fetch`);
  return parts.join(" · ");
}

/** Counts per status, for the filter. */
export function statusCounts(rows: CatchupMember[]): Record<CatchupStatus, number> {
  const out = Object.fromEntries(CATCHUP_STATUSES.map((s) => [s, 0])) as Record<CatchupStatus, number>;
  for (const r of rows) out[r.status]++;
  return out;
}
