// Pure helpers of the Shares views (card 25): formatting, the policy form
// <-> api/v1 SharePolicy mapping, and the placement figures the views show
// (coverage, repair progress, planned movement). The controller validates
// and decides everything; these only present what it reports.

import type { MemberState, ShareMember, ShareRole } from "../api/types";
import {
  Limits,
  WEEKDAYS,
  type PlacementNode,
  type PlacementStatus,
  type ScheduleMode,
  type ScheduleWindow,
  type SharePlacement,
  type SharePolicy,
  type Weekday,
} from "../api/shares";

export const SHARES = "/shares";
export const sharePath = (id: string, tab?: string) => `${SHARES}/${encodeURIComponent(id)}${tab ? `#${tab}` : ""}`;

export const roleText: Record<ShareRole, string> = {
  read_write: "Read and write",
  receive_only: "Receive only",
  send_only: "Send only",
};

export const memberStateText: Record<MemberState, string> = {
  pending: "Pending report",
  active: "Active",
  paused: "Paused",
  rejected: "Folder rejected",
  unavailable: "Folder unavailable",
};

export function memberTone(s: MemberState): "good" | "warn" | "bad" | "muted" {
  return s === "active" ? "good" : s === "paused" || s === "pending" ? "warn" : "bad";
}

export const lostText: Record<string, string> = {
  offline: "Offline",
  never_connected: "Never connected",
  folder_unavailable: "Folder unavailable",
};

export const scheduleText: Record<ScheduleMode, string> = {
  continuous: "Continuous",
  manual: "Manual only",
  windows: "Time windows (UTC)",
};

// ---- formatting ----

const UNITS = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];

export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return "0 B";
  let i = 0;
  let v = n;
  while (v >= 1024 && i < UNITS.length - 1) {
    v /= 1024;
    i++;
  }
  return `${i === 0 ? v : v < 10 ? v.toFixed(1) : Math.round(v)} ${UNITS[i]}`;
}

export function formatCount(n: number): string {
  return n.toLocaleString("en-US");
}

/** Bytes per second as MiB/s text ("Unlimited" for 0). */
export function formatRate(bps?: number): string {
  if (!bps) return "Unlimited";
  return `${formatBytes(bps)}/s`;
}
/** Measured transfer rate ("12 MiB/s"); undefined when no member reported one. */
export function transferText(bps?: number): string | undefined {
  if (bps === undefined || !Number.isFinite(bps) || bps < 0) return undefined;
  return bps === 0 ? "0 B/s" : `${formatBytes(bps)}/s`;
}

/** MiB/s form value -> bytes/s (0 = unlimited); NaN when invalid. */
export function parseMiBs(text: string): number {
  const t = text.trim();
  if (t === "" || t === "0") return 0;
  const v = Number(t);
  if (!Number.isFinite(v) || v < 0) return NaN;
  return Math.round(v * 1024 * 1024);
}

export function mibs(bps?: number): string {
  if (!bps) return "";
  const v = bps / (1024 * 1024);
  return String(Math.round(v * 1000) / 1000);
}

export function percent(part: number, whole: number): number {
  if (whole <= 0) return 0;
  return Math.max(0, Math.min(100, Math.round((part / whole) * 100)));
}

// ---- policy form ----

export interface PolicyForm {
  mode: ScheduleMode;
  windows: { days: Weekday[]; start: string; end: string }[];
  perTransfer: string; // MiB/s, "" = unlimited
  perNode: string;
  retentionDays: string;
  retentionVersions: string;
  exclusions: string; // one pattern per line
}

export function policyToForm(p: SharePolicy): PolicyForm {
  return {
    mode: p.schedule.mode,
    windows: (p.schedule.windows ?? []).map((w) => ({ days: [...(w.days ?? [])], start: w.start, end: w.end })),
    perTransfer: mibs(p.bandwidth.per_transfer_bytes_per_second),
    perNode: mibs(p.bandwidth.per_node_bytes_per_second),
    retentionDays: String(p.retention.days),
    retentionVersions: String(p.retention.versions),
    exclusions: (p.exclusions ?? []).join("\n"),
  };
}

export type FormErrors = Partial<Record<"windows" | "perTransfer" | "perNode" | "retentionDays" | "retentionVersions" | "exclusions", string>>;

const CLOCK = /^([01][0-9]|2[0-3]):[0-5][0-9]$|^24:00$/;

const minutes = (hhmm: string) => Number(hhmm.slice(0, 2)) * 60 + Number(hhmm.slice(3, 5));

/**
 * Builds a SharePolicy from the form, keeping fields the form does not
 * edit (placement) from base. Returns the errors the console can see
 * before the controller does; the controller remains authoritative.
 */
export function formToPolicy(f: PolicyForm, base: SharePolicy): { policy: SharePolicy; errors: FormErrors } {
  const errors: FormErrors = {};
  const windows: ScheduleWindow[] = [];
  if (f.mode === "windows") {
    if (f.windows.length === 0) errors.windows = "Add at least one window, or choose another schedule.";
    if (f.windows.length > Limits.maxWindows) errors.windows = `At most ${Limits.maxWindows} windows.`;
    for (const w of f.windows) {
      if (!CLOCK.test(w.start) || !CLOCK.test(w.end) || w.start === "24:00") errors.windows = "Times use HH:MM (UTC); end may be 24:00.";
      else if (minutes(w.start) === minutes(w.end) % 1440) errors.windows = "A window must not be empty or a full day; use Continuous instead.";
      const days = WEEKDAYS.filter((d) => w.days.includes(d));
      windows.push({ ...(days.length && days.length < 7 ? { days } : {}), start: w.start, end: w.end });
    }
  }
  const rate = (text: string, key: "perTransfer" | "perNode") => {
    const v = parseMiBs(text);
    if (Number.isNaN(v)) errors[key] = "Enter MiB/s as a number, or leave empty for unlimited.";
    else if (v > 0 && v < Limits.minBandwidth) errors[key] = "Limits start at 0.0625 MiB/s (64 KiB/s).";
    return Number.isNaN(v) ? 0 : v;
  };
  const perTransfer = rate(f.perTransfer, "perTransfer");
  const perNode = rate(f.perNode, "perNode");
  if (perNode && perTransfer > perNode && !errors.perTransfer) errors.perTransfer = "The per-transfer limit must not exceed the per-server limit.";
  const int = (text: string, max: number, key: "retentionDays" | "retentionVersions") => {
    const v = Number(text.trim());
    if (text.trim() === "" || !Number.isInteger(v) || v < 0 || v > max) errors[key] = `Whole number from 0 to ${max}.`;
    return Number.isInteger(v) ? v : 0;
  };
  const days = int(f.retentionDays, Limits.maxRetentionDays, "retentionDays");
  const versions = int(f.retentionVersions, Limits.maxRetentionVersions, "retentionVersions");
  const exclusions = parseExclusions(f.exclusions);
  if (exclusions.length > Limits.maxExclusions) errors.exclusions = `At most ${Limits.maxExclusions} patterns.`;
  else if (exclusions.some((e) => e.length > 256)) errors.exclusions = "Patterns are at most 256 characters.";

  const bandwidth: SharePolicy["bandwidth"] = {};
  if (perTransfer) bandwidth.per_transfer_bytes_per_second = perTransfer;
  if (perNode) bandwidth.per_node_bytes_per_second = perNode;
  const policy: SharePolicy = {
    schedule: { mode: f.mode, ...(f.mode === "windows" ? { windows } : {}) },
    bandwidth,
    retention: { days, versions },
    ...(exclusions.length ? { exclusions } : {}),
    ...(base.placement ? { placement: base.placement } : {}),
  };
  return { policy, errors };
}

export function parseExclusions(text: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const line of text.split(/\r?\n/)) {
    const t = line.trim();
    if (t && !seen.has(t)) {
      seen.add(t);
      out.push(t);
    }
  }
  return out;
}

export function scheduleSummary(p: SharePolicy): string {
  if (p.schedule.mode !== "windows") return scheduleText[p.schedule.mode];
  const ws = p.schedule.windows ?? [];
  if (!ws.length) return "Time windows (none)";
  const one = (w: ScheduleWindow) => `${w.days?.length ? w.days.join(",") : "daily"} ${w.start}–${w.end}`;
  return `${ws.slice(0, 2).map(one).join("; ")}${ws.length > 2 ? ` +${ws.length - 2} more` : ""} UTC`;
}

/** Bandwidth limits in words: "80 MiB/s per transfer · 200 MiB/s per server" or "Unlimited". */
export function bandwidthSummary(p: SharePolicy): string {
  const t = p.bandwidth.per_transfer_bytes_per_second;
  const n = p.bandwidth.per_node_bytes_per_second;
  if (!t && !n) return "Unlimited bandwidth";
  return [t ? `${formatRate(t)} per transfer` : "", n ? `${formatRate(n)} per server` : ""].filter(Boolean).join(" · ");
}

/** Retention in words: "10 versions · 14 days retained". */
export function retentionSummary(p: SharePolicy): string {
  const { versions, days } = p.retention;
  if (!versions || !days) return "No versions retained";
  return `${versions} ${versions === 1 ? "version" : "versions"} · ${days} ${days === 1 ? "day" : "days"} retained`;
}

/** Copy count alone, in the design's words: "Full replication" or "2 copies per zone". */
export function copiesSummary(p?: SharePlacement): string {
  if (!p || p.copies === 0) return "Full replication";
  return `${p.copies} ${p.copies === 1 ? "copy" : "copies"} per zone`;
}

export function placementSummary(p?: SharePlacement): string {
  if (!p || p.copies === 0) {
    const f = filterText(p);
    return `Full replication${f ? ` · ${f}` : ""}`;
  }
  const f = filterText(p);
  return `${p.copies} ${p.copies === 1 ? "copy" : "copies"} per site${f ? ` · ${f}` : ""}`;
}

function filterText(p?: SharePlacement): string {
  const parts: string[] = [];
  if (p?.site_ids?.length) parts.push(`${p.site_ids.length} ${p.site_ids.length === 1 ? "site" : "sites"}`);
  if (p?.group_ids?.length) parts.push(`${p.group_ids.length} ${p.group_ids.length === 1 ? "group" : "groups"}`);
  return parts.join(", ");
}

/** Placement as the API stores it: null for plain full replication. */
export function normalizePlacement(p: SharePlacement): SharePlacement | null {
  const site_ids = [...new Set(p.site_ids ?? [])].sort();
  const group_ids = [...new Set(p.group_ids ?? [])].sort();
  if (p.copies === 0 && !site_ids.length && !group_ids.length) return null;
  return { copies: p.copies, ...(site_ids.length ? { site_ids } : {}), ...(group_ids.length ? { group_ids } : {}) };
}

export function samePlacement(a: SharePlacement | null | undefined, b: SharePlacement | null | undefined): boolean {
  const na = a ? normalizePlacement(a) : null;
  const nb = b ? normalizePlacement(b) : null;
  return JSON.stringify(na) === JSON.stringify(nb);
}

// ---- placement figures ----

export function allNodes(st: PlacementStatus): (PlacementNode & { site_id: string; site_name: string })[] {
  return st.zones.flatMap((z) => z.nodes.map((n) => ({ ...n, site_id: z.site_id, site_name: z.site_name || (z.site_id ? z.site_id : "No site") })));
}

export interface Repair {
  /** Planned bytes on available, eligible members. */
  expected: number;
  /** Of those, bytes already held (capped per member at its plan). */
  held: number;
  /** Paths still waiting for replication work, summed over members. */
  pending: number;
  /** Members with pending work. */
  repairing: number;
  surplus: number;
  progress: number; // 0..100
}

/**
 * Repair progress from members' reports: how much of the planned bytes on
 * available eligible members is already held. Members that have not
 * reported count as holding nothing.
 */
export function repairProgress(st: PlacementStatus): Repair {
  let expected = 0;
  let held = 0;
  let pending = 0;
  let repairing = 0;
  let surplus = 0;
  for (const z of st.zones) {
    for (const n of z.nodes) {
      surplus += n.surplus;
      if (!n.eligible || n.lost) continue;
      expected += n.expected_bytes;
      held += Math.min(n.bytes, n.expected_bytes);
      pending += n.pending;
      if (n.pending > 0) repairing++;
    }
  }
  const progress = expected > 0 ? Math.floor((held / expected) * 100) : pending > 0 ? 0 : 100;
  return { expected, held, pending, repairing, surplus, progress };
}

export type ZoneHealth = "healthy" | "repairing" | "insufficient" | "not_placed" | "unavailable";

export function zoneHealth(z: PlacementStatus["zones"][number]): ZoneHealth {
  if (z.eligible === 0) return "not_placed";
  if (z.available === 0) return "unavailable";
  if (z.insufficient) return "insufficient";
  if (z.nodes.some((n) => n.eligible && !n.lost && n.pending > 0)) return "repairing";
  return "healthy";
}

export const zoneHealthText: Record<ZoneHealth, { text: string; tone: "good" | "warn" | "bad" | "muted" }> = {
  healthy: { text: "Healthy", tone: "good" },
  repairing: { text: "Repairing", tone: "warn" },
  insufficient: { text: "Under-replicated", tone: "bad" },
  not_placed: { text: "Not placed", tone: "muted" },
  unavailable: { text: "No available member", tone: "bad" },
};

export interface Movement {
  node_id: string;
  name: string;
  site_name: string;
  before: number;
  after: number;
  delta: number;
  /** Member becomes (in)eligible under the plan. */
  eligibility: "same" | "gains" | "loses";
  overCapacity: boolean;
}

export interface MovementSummary {
  rows: Movement[];
  /** Bytes members must fetch (sum of positive deltas). */
  inbound: number;
  /** Bytes members may free once new copies verify (sum of negative deltas). */
  freed: number;
  plannedBefore: number;
  plannedAfter: number;
  fullBytes: number;
}

/**
 * Planned movement between the current placement and a dry-run plan:
 * per member, the planned bytes before and after. Copies only move after
 * the new holders verify theirs, so "freed" is released later, never
 * first.
 */
export function planMovement(current: PlacementStatus, plan: PlacementStatus): MovementSummary {
  const before = new Map(allNodes(current).map((n) => [n.node_id, n]));
  const rows: Movement[] = [];
  let inbound = 0;
  let freed = 0;
  for (const n of allNodes(plan)) {
    const b = before.get(n.node_id);
    const was = b?.expected_bytes ?? 0;
    const delta = n.expected_bytes - was;
    if (delta > 0) inbound += delta;
    else freed -= delta;
    const wasEligible = b?.eligible ?? false;
    const eligibility = wasEligible === n.eligible ? "same" : n.eligible ? "gains" : "loses";
    if (delta !== 0 || eligibility !== "same" || n.over_capacity) {
      rows.push({
        node_id: n.node_id,
        name: n.name || n.node_id,
        site_name: n.site_name,
        before: was,
        after: n.expected_bytes,
        delta,
        eligibility,
        overCapacity: !!n.over_capacity,
      });
    }
  }
  rows.sort((a, b) => Math.abs(b.delta) - Math.abs(a.delta) || a.name.localeCompare(b.name));
  return { rows, inbound, freed, plannedBefore: current.planned_bytes, plannedAfter: plan.planned_bytes, fullBytes: plan.full_bytes };
}

/** Paged slice for long tables. */
export function pageOf<T>(items: T[], page: number, size: number): { items: T[]; page: number; pages: number } {
  const pages = Math.max(1, Math.ceil(items.length / size));
  const p = Math.min(Math.max(0, page), pages - 1);
  return { items: items.slice(p * size, p * size + size), page: p, pages };
}

/** Case-insensitive match of q against any of the fields. */
export function matches(q: string, ...fields: (string | undefined)[]): boolean {
  const t = q.trim().toLowerCase();
  if (!t) return true;
  return fields.some((f) => (f ?? "").toLowerCase().includes(t));
}

/** api/v1 share names: a letter, then up to 63 letters, digits, '_' or '-'. */
export function validShareName(name: string): boolean {
  return /^[A-Za-z][A-Za-z0-9_-]{0,63}$/.test(name);
}

/** Paths go to the node as typed; this only catches obvious mistakes. */
export function pathHint(os: string, path: string): string | undefined {
  const p = path.trim();
  if (!p) return "Enter the folder on the server.";
  if (os === "windows") return /^[A-Za-z]:[\\/]./.test(p) ? undefined : "Windows paths start with a drive, like D:\\Sync\\share (no UNC paths).";
  return p.startsWith("/") ? undefined : "Linux paths are absolute, like /srv/eridian/share.";
}

/** One member folder change in a bulk path edit. */
export interface PathChange {
  node_id: string;
  name: string;
  os: string;
  from: string;
  to: string;
  revision: number;
  /** Set when the resolved folder looks wrong; such changes are not applied. */
  hint?: string;
}

/** Folder templates per platform; an empty template leaves that platform alone. */
export interface PathTemplates {
  linux: string;
  windows: string;
}

/** Fills {server} and {site} with safe single path segments. */
export function resolvePath(template: string, server: string, site: string): string {
  const seg = (s: string) => {
    const v = s.trim().replace(/[^A-Za-z0-9._-]+/g, "-").replace(/^-+|-+$/g, "");
    return v && !/^\.+$/.test(v) ? v : "none";
  };
  return template.trim().replaceAll("{server}", seg(server)).replaceAll("{site}", seg(site));
}
/** Fills {share} in a folder template used for several shares at once. */
export function shareFolder(template: string, shareName: string): string {
  return template.trim().replaceAll("{share}", shareName);
}


/**
 * Folder changes for the chosen members: each member's platform template
 * resolved for that server. Unchanged folders and platforms without a
 * template are skipped; invalid folders carry a hint.
 */
export function planPathChanges(
  members: ShareMember[],
  t: PathTemplates,
  info: (id: string) => { name: string; site: string },
): PathChange[] {
  const out: PathChange[] = [];
  for (const m of members) {
    const tpl = m.os === "windows" ? t.windows : t.linux;
    if (!tpl.trim()) continue;
    const i = info(m.node_id);
    const to = resolvePath(tpl, i.name, i.site);
    if (to === m.path) continue;
    const hint = pathHint(m.os, to);
    out.push({ node_id: m.node_id, name: i.name, os: m.os, from: m.path, to, revision: m.revision, ...(hint ? { hint } : {}) });
  }
  return out.sort((a, b) => a.name.localeCompare(b.name));
}

/** Runs fn over items with at most `limit` in flight; never rejects. */
export async function settleLimited<T, R>(items: T[], limit: number, fn: (t: T) => Promise<R>): Promise<PromiseSettledResult<R>[]> {
  const out: PromiseSettledResult<R>[] = new Array(items.length);
  let next = 0;
  const worker = async () => {
    while (next < items.length) {
      const i = next++;
      try {
        out[i] = { status: "fulfilled", value: await fn(items[i]!) };
      } catch (reason) {
        out[i] = { status: "rejected", reason };
      }
    }
  };
  await Promise.all(Array.from({ length: Math.min(limit, items.length) }, worker));
  return out;
}