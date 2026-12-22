// Pure helpers behind the Overview dashboard: the "Needs attention" list,
// the busiest-site ranking, CDN event rows and the figures' formats. Every
// input is controller data; nothing here invents a value.

import type { RankedItem, StreamEvent, Tone } from "../ui";
import { SITE_NONE, type CDNEvent, type LinkHealth, type SiteTelemetry } from "./api";

const enc = encodeURIComponent;

/** Bytes per second as a network rate in bits ("112.4 Gbps"). */
export function fmtBps(bytesPerSecond: number): string {
  if (!Number.isFinite(bytesPerSecond)) return "—";
  let n = bytesPerSecond * 8;
  const u = ["bps", "Kbps", "Mbps", "Gbps", "Tbps"];
  let i = 0;
  while (Math.abs(n) >= 1000 && i < u.length - 1) {
    n /= 1000;
    i++;
  }
  return `${i === 0 ? Math.round(n) : n.toFixed(n >= 100 ? 1 : 2)} ${u[i]}`;
}

/** Requests per second for a headline ("136,032", "4.2", "<0.1"). */
export function fmtRps(v: number): string {
  if (!Number.isFinite(v)) return "—";
  if (v >= 100) return Math.round(v).toLocaleString();
  if (v === 0) return "0";
  return v < 0.1 ? "<0.1" : v.toFixed(1);
}

/** Axis form of the same ("141k req/s"). */
export function fmtRpsAxis(v: number): string {
  return `${v >= 10_000 ? `${Math.round(v / 1000)}k` : fmtRps(v)} req/s`;
}

export function fmtMs(v: number): string {
  return `${v >= 100 ? Math.round(v) : v.toFixed(1)} ms`;
}

const plural = (n: number, one: string, many = `${one}s`) => `${n.toLocaleString()} ${n === 1 ? one : many}`;

/** The connectivity counts of api/v1 FleetCounts. */
export interface ConnCounts {
  online: number;
  stale: number;
  offline: number;
  unknown: number;
}

/**
 * Every server the controller lists (all but decommissioned ones): the
 * population its connectivity counts cover, and the total on the Servers
 * page. Not the approved count: pending and revoked servers are listed and
 * counted as unknown or offline too, so "online / approved" beside
 * "offline · unknown" never added up.
 */
export function listedServers(c: ConnCounts): number {
  return c.online + c.stale + c.offline + c.unknown;
}

/** The "Servers online" figure: online of listed, and where the rest are. */
export function serversOnline(c: ConnCounts): { value: string; sub: string } {
  const n = (v: number) => v.toLocaleString();
  return {
    value: `${n(c.online)} / ${n(listedServers(c))}`,
    sub: `${n(c.offline)} offline · ${n(c.unknown)} unknown${c.stale ? ` · ${n(c.stale)} stale` : ""}`,
  };
}

/** Top sites by requests per second over the range; sites without traffic are left out. */
export function busiestSites(sites: readonly SiteTelemetry[], rangeSeconds: number, name: (id: string) => string, n = 5): RankedItem[] {
  if (rangeSeconds <= 0) return [];
  return sites
    .filter((s) => s.requests > 0)
    .sort((a, b) => b.requests - a.requests)
    .slice(0, n)
    .map((s) => ({
      id: s.site_id,
      label: name(s.site_id),
      value: s.requests / rangeSeconds,
      display: fmtRps(s.requests / rangeSeconds),
      to: `/network?site=${enc(s.site_id)}#sites`,
    }));
}

export interface AttentionItem {
  id: string;
  tone: Extract<Tone, "bad" | "warn">;
  title: string;
  detail: string;
  to: string;
}

export interface AttentionInput {
  /** Per-site telemetry of the chart range. */
  sites: readonly SiteTelemetry[];
  /** Site-to-site links (one per direction). */
  links: readonly LinkHealth[];
  siteName: (id: string) => string;
  /** shares_affected per site ID, where the controller reports it. */
  sharesAffected?: ReadonlyMap<string, number>;
  /** Shares with open conflicts. */
  conflicts?: readonly { id: string; name: string; conflicts: number }[];
  /** Open alerts; null when not loaded. */
  alerts?: { open: number; critical: number } | null;
  /** Servers that failed to apply the current configuration revision. */
  config?: { failed: number; revision: number } | null;
}

/**
 * What an operator should look at first, worst first: sites with servers
 * that stopped reporting, failing or degraded site links, shares with file
 * conflicts, failed configuration and open alerts.
 */
export function attention(input: AttentionInput): AttentionItem[] {
  const out: AttentionItem[] = [];
  const site = (id?: string) => id || SITE_NONE;
  for (const s of input.sites) {
    const silent = s.nodes - s.reporting;
    if (silent <= 0) continue;
    const affected = input.sharesAffected?.get(s.site_id) ?? 0;
    out.push({
      id: `site:${s.site_id}`,
      tone: s.reporting === 0 ? "bad" : "warn",
      title: `${input.siteName(s.site_id)} · ${silent.toLocaleString()} not reporting`,
      detail: `${s.reporting.toLocaleString()} of ${plural(s.nodes, "server")} reporting${affected ? ` · ${plural(affected, "share")} affected` : ""}`,
      to: s.site_id === SITE_NONE ? "/servers?site=none#inventory" : `/servers?site=${enc(s.site_id)}#inventory`,
    });
  }
  for (const l of input.links) {
    if (l.state !== "failing" && l.state !== "degraded") continue;
    const from = site(l.from_site_id);
    const to = site(l.to_site_id);
    if (from === to) continue;
    out.push({
      id: `link:${from}|${to}`,
      tone: l.state === "failing" ? "bad" : "warn",
      title: `${input.siteName(from)} → ${input.siteName(to)}`,
      detail: `${l.state === "failing" ? "Failing" : "Degraded"} link${l.reason ? ` · ${l.reason}` : ""}`,
      to: `/network?from_site=${enc(from)}&to_site=${enc(to)}#links`,
    });
  }
  for (const c of input.conflicts ?? []) {
    if (c.conflicts <= 0) continue;
    out.push({
      id: `share:${c.id}`,
      tone: "warn",
      title: `${c.name} · ${plural(c.conflicts, "file conflict")}`,
      detail: "Review the conflicting versions",
      to: `/shares/${enc(c.id)}#conflicts`,
    });
  }
  if (input.config && input.config.failed > 0) {
    out.push({
      id: "config",
      tone: "bad",
      title: `Configuration · ${plural(input.config.failed, "server")} failed revision r${input.config.revision}`,
      detail: "Open the rollout to see each server's error",
      to: "/protocols",
    });
  }
  if (input.alerts && input.alerts.open > 0) {
    out.push({
      id: "alerts",
      tone: input.alerts.critical > 0 ? "bad" : "warn",
      title: plural(input.alerts.open, "open alert"),
      detail: input.alerts.critical > 0 ? `${input.alerts.critical.toLocaleString()} critical on this page of alerts` : "Review and acknowledge",
      to: "/alerts?state=open#alerts",
    });
  }
  // Stable: worst tone first, source order inside a tone.
  return out.map((it, i) => ({ it, i })).sort((a, b) => Number(b.it.tone === "bad") - Number(a.it.tone === "bad") || a.i - b.i).map((x) => x.it);
}

const eventTitle: Record<CDNEvent["kind"], string> = {
  "latency.open": "Latency above threshold",
  "latency.escalate": "Latency critical",
  "latency.recover": "Latency recovered",
};

/** A latency incident as an event-stream row with the site's figures. */
export function cdnEventRow(e: CDNEvent, siteName: (id: string) => string): StreamEvent {
  const tone: Tone = e.kind === "latency.recover" ? "good" : e.severity === "critical" ? "bad" : e.severity === "warning" ? "warn" : "muted";
  const latency = e.latency_p95_ms !== undefined ? `p95 ${fmtMs(e.latency_p95_ms)}` : `mean ${fmtMs(e.latency_ms)}`;
  return {
    id: e.id,
    time: e.at,
    tone,
    title: eventTitle[e.kind] ?? "Latency event",
    detail: `${siteName(e.site_id)} · ${latency} · threshold ${fmtMs(e.threshold_ms)} · ${plural(e.requests, "request")}`,
    to: `/network?site=${enc(e.site_id)}#sites`,
  };
}
