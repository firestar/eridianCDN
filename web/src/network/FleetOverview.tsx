// Overview dashboard (v25 design): CDN delivery strip, Performance chart,
// busiest sites, CDN events, KPI band, Needs attention, Share activity and
// the configuration card. Every figure is controller data: a value the
// controller does not report is "—" or its widget is left out, never zero.
// The older per-site table and secondary charts live under "Fleet detail".

import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { can } from "../access";
import { api, type ApiError } from "../api/client";
import { shares as sharesApi } from "../api/shares";
import type { FleetCounts, Session } from "../api/types";
import { Empty, ErrorState, Loading } from "../components/States";
import { delivery } from "../delivery/api";
import { ops } from "../ops/api";
import { linkHandler } from "../router";
import { ago, usePoll, type Labels } from "../servers/common";
import { toApiError } from "../setup";
import { Card, EntryList, EntryRow, EventStream, Kpi, KpiBand, PerformanceChart, RankedBars, StatLine, StatusBadge, type PerfMetric, type SegOption } from "../ui";
import { TimeChart, type Sample } from "./Chart";
import {
  affected,
  fmtBytes,
  isStale,
  net,
  pct,
  SITE_NONE,
  staleAfter,
  type CDNEvent,
  type ConfigRetry,
  type FleetTelemetry,
  type LinkCounts,
  type LinkHealth,
  type NodePoint,
  type ShareLive,
  type ShareOverview,
  type SiteGeo,
  type TelemetryRange,
  type Transport,
} from "./api";
import { attention, busiestSites, cdnEventRow, fmtBps, fmtMs, fmtRps, fmtRpsAxis } from "./overviewModel";
import "./network.css";

export const LIVE_MS = 30_000;
const SLOW_MS = 60_000;

const ALL_RANGES: SegOption<TelemetryRange>[] = [
  { value: "15m", label: "15m" },
  { value: "1h", label: "1h" },
  { value: "6h", label: "6h" },
  { value: "24h", label: "24h" },
];

interface Snapshot {
  fleet: FleetTelemetry;
  sites: LinkHealth[];
  at: number;
}

/** Fleet history and site links, polled while live. Keeps the last good data on failure. */
export function useFleet(range: TelemetryRange, live: boolean) {
  const [snap, setSnap] = useState<Snapshot | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [nonce, setNonce] = useState(0);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  const seq = useRef(0);
  useEffect(() => {
    const ctl = new AbortController();
    const mine = ++seq.current;
    Promise.all([net.fleet(range, ctl.signal), net.siteLinks({}, undefined, 1000, ctl.signal)]).then(
      ([fleet, sites]) => {
        if (ctl.signal.aborted || mine !== seq.current) return;
        setSnap({ fleet, sites: sites.items, at: Date.now() });
        setError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [range, nonce]);
  usePoll(reload, LIVE_MS, live);
  return { snap, error, reload };
}

interface Extra {
  counts: FleetCounts | null;
  shares: ShareOverview | null;
  transport: Transport | null;
  alerts: { open: number; critical: number } | null;
  /** Published services; null without service.read or before the first answer. */
  services: number | null;
  /** Latency incidents; null when the controller has no feed. */
  events: CDNEvent[] | null;
}

const NO_EXTRA: Extra = { counts: null, shares: null, transport: null, alerts: null, services: null, events: null };

/**
 * The slower figures around the chart. Each source is independent: one that
 * fails keeps its last value (or stays unknown) without hiding the others.
 */
function useExtra(readServices: boolean, live: boolean) {
  const [extra, setExtra] = useState<Extra>(NO_EXTRA);
  const [nonce, setNonce] = useState(0);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  useEffect(() => {
    const ctl = new AbortController();
    const put = <K extends keyof Extra>(key: K, p: Promise<Extra[K]>) =>
      p.then(
        (v) => !ctl.signal.aborted && setExtra((x) => ({ ...x, [key]: v })),
        () => undefined,
      );
    put("counts", api.fleet({}, undefined, 1, ctl.signal).then((p) => p.counts));
    put("shares", net.shareOverview(ctl.signal));
    put("transport", net.transport(ctl.signal));
    put(
      "alerts",
      ops.alerts({ state: "open" }, undefined, ctl.signal).then((p) => ({ open: p.counts.open, critical: p.items.filter((a) => a.severity === "critical").length })),
    );
    if (readServices) put("services", delivery.services(ctl.signal).then((l) => l.length));
    put("events", net.cdnEvents(20, ctl.signal).then((p) => p.items));
    return () => ctl.abort();
  }, [readServices, nonce]);
  usePoll(reload, SLOW_MS, live);
  return { extra, reload };
}

/** Member counts of the shares on screen (one small request per share). */
function useMemberCounts(ids: readonly string[]): ReadonlyMap<string, number> {
  const [counts, setCounts] = useState<ReadonlyMap<string, number>>(new Map());
  const key = ids.join("|");
  useEffect(() => {
    if (!key) return;
    const ctl = new AbortController();
    for (const id of key.split("|")) {
      sharesApi.members(id, ctl.signal).then(
        (m) => !ctl.signal.aborted && setCounts((c) => new Map(c).set(id, m.length)),
        () => undefined,
      );
    }
    return () => ctl.abort();
  }, [key]);
  return counts;
}

function series(points: NodePoint[], f: (p: NodePoint) => number | null): Sample[] {
  return points.map((p) => ({ at: p.at, value: p.missing ? null : f(p), ...(p.gap ? { gap: true } : {}) }));
}

function sum(points: NodePoint[], f: (p: NodePoint) => number) {
  return points.reduce((n, p) => n + (p.missing ? 0 : f(p)), 0);
}

function countsFor(list: LinkHealth[], match: (l: LinkHealth) => boolean): LinkCounts {
  const c: LinkCounts = { healthy: 0, degraded: 0, failing: 0, idle: 0, unknown: 0 };
  for (const l of list) if (match(l)) c[l.state]++;
  return c;
}

function LinkSummary({ c, href, label }: { c: LinkCounts; href: string; label: string }) {
  const a = affected(c);
  if (a.observed + a.unknown === 0) return <span className="muted">—</span>;
  const tone = c.failing ? "bad" : c.degraded ? "warn" : a.unknown ? "muted" : "good";
  return (
    <a href={href} onClick={linkHandler(href)} aria-label={`${label}: ${a.affected} affected of ${a.observed} observed, ${a.unknown} unknown`}>
      <span className={`badge badge-${tone}`}>
        {a.affected}/{a.observed}
        {a.unknown ? ` · ${a.unknown}?` : ""}
      </span>
    </a>
  );
}

function ButtonLink({ to, primary, children }: { to: string; primary?: boolean; children: ReactNode }) {
  return (
    <a className={primary ? "button primary" : "button"} href={to} onClick={linkHandler(to)}>
      {children}
    </a>
  );
}

// ---- entry rows (Needs attention, Share activity, Recent activity) ----

export interface EntryProps {
  to?: string;
  tone?: "good" | "warn" | "bad" | "muted";
  title: ReactNode;
  detail?: ReactNode;
  /** Badge or figure at the right; rows without one show a chevron when they link. */
  trailing?: ReactNode;
}

/** A shared EntryRow whose right side is a badge, or a chevron when the row only links. */
export function Entry({ to, tone, title, detail, trailing }: EntryProps) {
  const chevron = to ? (
    <span className="ov-entry-chev" aria-hidden="true">
      ›
    </span>
  ) : undefined;
  return <EntryRow primary={title} secondary={detail} meta={trailing ?? chevron} {...(tone ? { tone } : {})} {...(to ? { to } : {})} />;
}

export { EntryList };
// ---- cards ----

function DeliveryStrip({ extra, session }: { extra: Extra; session: Session }) {
  const c = extra.counts;
  const parts: string[] = [];
  if (extra.services !== null) parts.push(`${extra.services.toLocaleString()} published ${extra.services === 1 ? "route" : "routes"}`);
  if (c) parts.push(`${c.active.toLocaleString()} serving ${c.active === 1 ? "edge" : "edges"}`, `${c.draining.toLocaleString()} drained`);
  return (
    <section className="ui-card ov-strip" aria-labelledby="area-delivery">
      <div>
        <h2 id="area-delivery" tabIndex={-1}>
          CDN delivery
        </h2>
        <p className="muted small">{parts.length ? parts.join(" · ") : "—"}</p>
      </div>
      <div className="actions">
        {can(session, "service.read") ? <ButtonLink to="/delivery#services">Manage routes</ButtonLink> : null}
        {can(session, "cluster.edit") ? (
          <ButtonLink to="/provisioning" primary>
            Provision servers
          </ButtonLink>
        ) : null}
      </div>
    </section>
  );
}

function CdnEvents({ events, siteName }: { events: CDNEvent[]; siteName: (id: string) => string }) {
  const [history, setHistory] = useState(false);
  const rows = useMemo(() => events.slice(0, history ? 20 : 3).map((e) => cdnEventRow(e, siteName)), [events, history, siteName]);
  return (
    <Card
      title="CDN events"
      titleId="area-events"
      meta="UTC"
      actions={
        events.length > 3 ? (
          <button type="button" className="link" aria-expanded={history} onClick={() => setHistory(!history)}>
            {history ? "Hide history" : "Show history"}
          </button>
        ) : undefined
      }
    >
      {rows.length ? <EventStream events={rows} label="CDN events" log={history} /> : <p className="muted small ov-quiet">No latency incidents since the controller started.</p>}
    </Card>
  );
}

function ShareActivity({ shares }: { shares: ShareLive[] }) {
  const shown = useMemo(
    () =>
      [...shares]
        .sort((a, b) => Number((b.conflicts ?? 0) > 0) - Number((a.conflicts ?? 0) > 0) || (b.transfer_bps ?? -1) - (a.transfer_bps ?? -1) || a.name.localeCompare(b.name))
        .slice(0, 6),
    [shares],
  );
  const members = useMemberCounts(shown.map((s) => s.id));
  return (
    <Card title="Share activity" titleId="area-shares" flush actions={<a href="/shares" onClick={linkHandler("/shares")}>All shares</a>}>
      {shown.length === 0 ? (
        <Empty title="No shares yet" />
      ) : (
        <EntryList label="Share activity">
          {shown.map((s) => {
            const n = members.get(s.id);
            const badge =
              (s.conflicts ?? 0) > 0 ? (
                <StatusBadge tone="warn">Conflict</StatusBadge>
              ) : s.paused ? (
                <StatusBadge tone="muted">Paused</StatusBadge>
              ) : s.transfer_bps !== undefined ? (
                <StatusBadge tone={s.transfer_bps > 0 ? "good" : "muted"}>{s.transfer_bps > 0 ? `${fmtBytes(s.transfer_bps)}/s` : "Idle"}</StatusBadge>
              ) : undefined;
            return (
              <Entry
                key={s.id}
                to={`/shares/${encodeURIComponent(s.id)}`}
                title={s.name}
                detail={n === undefined ? "—" : `${n.toLocaleString()} ${n === 1 ? "member" : "members"}`}
                trailing={badge}
              />
            );
          })}
        </EntryList>
      )}
    </Card>
  );
}

function Configuration({ t, canEdit, onChanged }: { t: Transport; canEdit: boolean; onChanged: () => void }) {
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<ConfigRetry | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const pending = t.counts.pending;
  const rev = t.current.revision;
  const retry = () => {
    setBusy(true);
    setError(null);
    net.retryReachable().then(
      (r) => {
        setResult(r);
        setBusy(false);
        onChanged();
      },
      (e: unknown) => {
        setError(toApiError(e));
        setBusy(false);
      },
    );
  };
  return (
    <Card title="Configuration" titleId="area-configuration">
      <p className="ov-config">
        {pending > 0 ? `${pending.toLocaleString()} ${pending === 1 ? "server" : "servers"} pending revision r${rev}` : `Every reachable server runs revision r${rev}`}
        {t.counts.offline > 0 ? <span className="muted"> · {t.counts.offline.toLocaleString()} offline</span> : null}
        {t.counts.failed > 0 ? <span className="tone-bad"> · {t.counts.failed.toLocaleString()} failed</span> : null}
      </p>
      {result ? (
        <p className="muted small" role="status">
          {result.retried.length.toLocaleString()} woken to fetch revision r{result.revision} · {result.skipped.length.toLocaleString()} skipped
        </p>
      ) : null}
      {error ? (
        <p className="tone-bad small" role="alert">
          Retry failed: {error.message}
        </p>
      ) : null}
      <div className="actions">
        <ButtonLink to="/protocols">Review rollout</ButtonLink>
        {canEdit && pending > 0 ? (
          <button type="button" onClick={retry} disabled={busy}>
            {busy ? "Retrying…" : "Retry reachable"}
          </button>
        ) : null}
      </div>
    </Card>
  );
}

// ---- page body ----

export function FleetOverview({
  labels,
  session,
  controller,
  activity,
}: {
  labels: Labels;
  session: Session;
  /** Controller card (health and build), rendered in the side column. */
  controller?: ReactNode;
  /** Recent activity card (audit.read), rendered under Needs attention. */
  activity?: ReactNode;
}) {
  const [range, setRange] = useState<TelemetryRange>("15m");
  const [no15, setNo15] = useState(false);
  const [live, setLive] = useState(true);
  const { snap, error, reload } = useFleet(range, live);
  const { extra, reload: reloadExtra } = useExtra(can(session, "service.read"), live);
  const [, tick] = useState(0);
  usePoll(() => tick((t) => t + 1), 10_000); // keep "updated … ago" honest

  // Controllers older than the 15-minute range reject it: fall back to the hour.
  useEffect(() => {
    if (range === "15m" && error && (error.status === 400 || error.status === 422)) {
      setNo15(true);
      setRange("1h");
    }
  }, [range, error]);
  const ranges = useMemo(() => (no15 ? ALL_RANGES.filter((r) => r.value !== "15m") : ALL_RANGES), [no15]);

  const siteName = useCallback((id: string) => (id === SITE_NONE || !id ? "No site" : labels.siteName(id)), [labels]);
  const sharesAffected = useMemo(() => {
    const m = new Map<string, number>();
    for (const s of labels.sites as (Labels["sites"][number] & SiteGeo)[]) if (s.shares_affected) m.set(s.id, s.shares_affected);
    return m;
  }, [labels.sites]);

  const f = snap?.fleet;
  const siteLinks = snap?.sites ?? [];
  const issues = useMemo(
    () =>
      attention({
        sites: f?.sites ?? [],
        links: snap?.sites ?? [],
        siteName,
        sharesAffected,
        conflicts: (extra.shares?.shares ?? []).filter((s) => (s.conflicts ?? 0) > 0).map((s) => ({ id: s.id, name: s.name, conflicts: s.conflicts ?? 0 })),
        alerts: extra.alerts,
        config: extra.transport ? { failed: extra.transport.counts.failed, revision: extra.transport.current.revision } : null,
      }),
    [f, snap, siteName, sharesAffected, extra.shares, extra.alerts, extra.transport],
  );

  const refresh = () => {
    reload();
    reloadExtra();
  };
  const controls = (
    <>
      {snap ? <span className="muted small ov-updated">Updated {ago(new Date(snap.at).toISOString())}</span> : null}
      <button type="button" aria-pressed={live} onClick={() => setLive(!live)} title={live ? "Pause live updates" : "Resume live updates"}>
        {live ? "Live" : "Paused"}
      </button>
      <button type="button" onClick={refresh}>
        Refresh
      </button>
    </>
  );

  const bucket = f?.bucket_seconds ?? 300;
  const pts = f?.points ?? [];
  const rangeSeconds = bucket * pts.length;
  // The newest bucket is still filling and would drag the line down: the
  // Performance chart draws complete buckets only (its headline is `last`).
  const done = pts.length >= 2 ? pts.slice(0, -1) : pts;
  const last = done[done.length - 1];
  const hits = sum(pts, (p) => p.cache_hits);
  const misses = sum(pts, (p) => p.cache_misses);
  const req = sum(pts, (p) => p.requests);
  const errs = sum(pts, (p) => p.errors);
  const hasP95 = pts.some((p) => !p.missing && p.latency_p95_ms !== undefined);
  const lastOk = last && !last.missing ? last : undefined;
  const metrics: PerfMetric[] = [
    {
      id: "rps",
      label: "RPS",
      value: lastOk ? fmtRps(lastOk.requests / bucket) : "—",
      samples: series(done, (p) => p.requests / bucket),
      format: fmtRpsAxis,
    },
    {
      id: "egress",
      label: "Egress",
      value: lastOk ? fmtBps(lastOk.bytes / bucket) : "—",
      samples: series(done, (p) => p.bytes / bucket),
      format: fmtBps,
    },
    {
      id: "hit",
      label: "Cache hit",
      value: hits + misses ? `${((100 * hits) / (hits + misses)).toFixed(2)}%` : "—",
      samples: series(done, (p) => (p.cache_hits + p.cache_misses ? (100 * p.cache_hits) / (p.cache_hits + p.cache_misses) : null)),
      format: (v) => `${v.toFixed(1)}%`,
      cap: 100,
    },
    hasP95
      ? {
          id: "latency",
          label: "p95 latency",
          value: lastOk?.latency_p95_ms !== undefined ? fmtMs(lastOk.latency_p95_ms) : "—",
          samples: series(done, (p) => p.latency_p95_ms ?? null),
          format: fmtMs,
        }
      : {
          id: "latency",
          label: "Mean latency",
          value: lastOk && lastOk.requests ? fmtMs(lastOk.latency_ms) : "—",
          samples: series(done, (p) => (p.requests ? p.latency_ms : null)),
          format: fmtMs,
        },
  ];

  const siteRows = [...(f?.sites ?? [])].sort((a, b) => siteName(a.site_id).localeCompare(siteName(b.site_id)));
  const busiest = busiestSites(f?.sites ?? [], rangeSeconds, siteName);
  const la = f ? affected(f.link_states) : null;
  const c = extra.counts;
  const shares = extra.shares;
  const paused = shares ? shares.shares.filter((s) => s.paused).length : 0;
  const t = extra.transport;
  const notReporting = f ? f.nodes - f.reporting : 0;
  const fetchStale = snap !== null && (error !== null || Date.now() - snap.at > 2 * LIVE_MS);
  const rangeLabel = ranges.find((r) => r.value === range)?.label ?? range;

  return (
    <div className="ov">
      <DeliveryStrip extra={extra} session={session} />

      {f && f.nodes > 0 ? (
        <div className="notices" role="status">
          {fetchStale && snap ? (
            <p className="badge badge-warn">
              Stale · showing data from {new Date(snap.at).toLocaleTimeString()}
              {error ? ` (refresh failed: ${error.code})` : ""}
            </p>
          ) : null}
          {!lastOk ? <p className="badge badge-warn">Stale · no server reported in the last complete bucket</p> : null}
          {notReporting > 0 ? (
            <p className="badge badge-muted">
              {notReporting} of {f.nodes} servers not reporting · their traffic is missing, not zero
            </p>
          ) : null}
          {f.clock_skewed ? <p className="badge badge-muted">{f.clock_skewed} servers with clock skew (history uses the controller clock)</p> : null}
          {f.dropped ? <p className="badge badge-muted">{f.dropped} reports dropped under load since controller start</p> : null}
        </div>
      ) : null}

      {!f ? (
        <Card title="Performance" titleId="area-fleet" actions={controls}>
          {error ? <ErrorState error={error} onRetry={reload} /> : <Loading label="Loading fleet telemetry" />}
        </Card>
      ) : f.nodes === 0 ? (
        <Card title="Performance" titleId="area-fleet" actions={controls}>
          <Empty title="No fleet telemetry yet">Traffic, utilization and replication appear once enrolled servers report in.</Empty>
        </Card>
      ) : (
        <div className="ov-top">
          <PerformanceChart titleId="area-fleet" metrics={metrics} ranges={ranges} range={range} onRange={setRange} bucketSeconds={bucket} actions={controls} />
          <Card title="Busiest sites" titleId="area-sites" meta="Requests/s" className="ov-busiest">
            {busiest.length ? <RankedBars items={busiest} label="Busiest sites by requests per second" /> : <p className="muted small ov-quiet">No site served requests in the last {rangeLabel}.</p>}
            <StatLine label="Origin misses" value={rangeSeconds ? `${fmtRps(misses / rangeSeconds)} req/s` : "—"} />
            <StatLine label="Replication" value={rangeSeconds ? fmtBps(sum(pts, (p) => p.replicated_bytes) / rangeSeconds) : "—"} />
          </Card>
        </div>
      )}

      {extra.events ? <CdnEvents events={extra.events} siteName={siteName} /> : null}

      <KpiBand label="Cluster status">
        <Kpi
          label="Servers online"
          value={c ? `${c.online.toLocaleString()} / ${c.approved.toLocaleString()}` : "—"}
          sub={c ? `${c.offline.toLocaleString()} offline · ${c.unknown.toLocaleString()} unknown${c.stale ? ` · ${c.stale.toLocaleString()} stale` : ""}` : undefined}
          to="/servers#inventory"
        />
        <Kpi
          label="Shares"
          value={shares ? shares.shares.length.toLocaleString() : "—"}
          sub={shares ? `${shares.withConflicts !== undefined ? `${shares.withConflicts.toLocaleString()} with conflicts · ` : ""}${paused.toLocaleString()} paused` : undefined}
          to="/shares"
        />
        <Kpi
          label="Degraded links"
          value={la ? la.affected.toLocaleString() : "—"}
          sub={f ? `${f.link_states.failing.toLocaleString()} failing · ${la?.unknown.toLocaleString()} unknown` : undefined}
          {...(la && la.affected > 0 ? { tone: f && f.link_states.failing > 0 ? ("bad" as const) : ("warn" as const) } : {})}
          to="/network#links"
        />
        <Kpi
          label="Pending updates"
          value={t ? t.counts.pending.toLocaleString() : "—"}
          sub={t ? `Target revision r${t.current.revision}` : undefined}
          {...(t && t.counts.pending > 0 ? { tone: "warn" as const } : {})}
          to="/protocols"
        />
      </KpiBand>

      <div className="ov-cols">
        <div className="ov-col">
          <Card
            title="Needs attention"
            titleId="area-attention"
            flush
            actions={issues.length ? <StatusBadge tone="warn">{issues.length === 1 ? "1 issue" : `${issues.length.toLocaleString()} issues`}</StatusBadge> : <StatusBadge tone="good">All clear</StatusBadge>}
          >
            {issues.length ? (
              <EntryList label="Needs attention">
                {issues.slice(0, 6).map((it) => (
                  <Entry key={it.id} to={it.to} tone={it.tone} title={it.title} detail={it.detail} />
                ))}
              </EntryList>
            ) : (
              <p className="muted small ov-quiet ov-pad">{f ? "Every site is reporting and no link, share or alert needs action." : "Waiting for fleet telemetry."}</p>
            )}
            {issues.length > 6 ? <p className="muted small ov-pad ov-more-line">{(issues.length - 6).toLocaleString()} more — open Network or Alerts for the full list.</p> : null}
          </Card>
          {activity}
        </div>
        <div className="ov-col">
          {shares ? <ShareActivity shares={shares.shares} /> : null}
          {t ? <Configuration t={t} canEdit={can(session, "cluster.edit")} onChanged={reloadExtra} /> : null}
          {controller}
        </div>
      </div>

      {f && f.nodes > 0 ? (
        <details className="ui-card ov-detail">
          <summary>
            <span>Fleet detail</span>
            <span className="muted small">Totals, secondary charts and every site · last {rangeLabel}</span>
          </summary>
          <div className="ov-detail-body">
            <dl className="stats">
              <div>
                <dt>Servers reporting</dt>
                <dd>
                  {f.reporting} / {f.nodes}
                </dd>
              </div>
              <div>
                <dt>Requests ({rangeLabel})</dt>
                <dd>{req.toLocaleString()}</dd>
              </div>
              <div>
                <dt>Egress ({rangeLabel})</dt>
                <dd>{fmtBytes(sum(pts, (p) => p.bytes))}</dd>
              </div>
              <div>
                <dt>Error rate</dt>
                <dd>{pct(errs, req)}</dd>
              </div>
              <div>
                <dt>Replicated ({rangeLabel})</dt>
                <dd>{fmtBytes(sum(pts, (p) => p.replicated_bytes))}</dd>
              </div>
            </dl>
            <div className="charts">
              <TimeChart
                title="Server errors (5xx share)"
                bucketSeconds={bucket}
                samples={series(pts, (p) => (p.requests ? (100 * p.errors) / p.requests : 0))}
                format={(v) => `${v.toFixed(v >= 10 ? 0 : 1)}%`}
              />
              <TimeChart title="Replication per second" bucketSeconds={bucket} samples={series(pts, (p) => p.replicated_bytes / bucket)} format={(v) => `${fmtBytes(v)}/s`} />
              <TimeChart title="Disk used (fleet mean)" bucketSeconds={bucket} samples={series(pts, (p) => 100 * p.disk_used_ratio)} format={(v) => `${Math.round(v)}%`} />
              <TimeChart title="Servers reporting" bucketSeconds={bucket} samples={series(pts, (p) => p.nodes ?? 0)} format={(v) => String(Math.round(v))} />
            </div>
            <h3 id="site-summaries-h">Site summaries</h3>
            <p className="muted small">
              Links: affected / observed (failing or degraded of those with reports) · ? unknown. Outbound = this site sends, inbound = this site receives.
            </p>
            {siteRows.length === 0 ? (
              <Empty title="No site reports yet" />
            ) : (
              <div className="table-wrap">
                <table className="table compact" aria-labelledby="site-summaries-h">
                  <thead>
                    <tr>
                      <th scope="col">Site</th>
                      <th scope="col" className="num">
                        Reporting
                      </th>
                      <th scope="col" className="num">
                        Requests
                      </th>
                      <th scope="col" className="num">
                        Egress
                      </th>
                      <th scope="col" className="num">
                        Errors
                      </th>
                      <th scope="col" className="num">
                        Latency
                      </th>
                      <th scope="col" className="num">
                        Replicated
                      </th>
                      <th scope="col" className="num">
                        Disk
                      </th>
                      <th scope="col">Outbound</th>
                      <th scope="col">Inbound</th>
                      <th scope="col">Last report</th>
                    </tr>
                  </thead>
                  <tbody>
                    {siteRows.map((s) => {
                      const name = siteName(s.site_id);
                      const stale = isStale(s.last_sample_at, staleAfter(bucket));
                      const siteHref = `/network?site=${encodeURIComponent(s.site_id)}#sites`;
                      return (
                        <tr key={s.site_id}>
                          <th scope="row">
                            <a href={siteHref} onClick={linkHandler(siteHref)}>
                              {name}
                            </a>
                          </th>
                          <td className="num">
                            {s.reporting}/{s.nodes}
                          </td>
                          <td className="num">{s.requests.toLocaleString()}</td>
                          <td className="num">{fmtBytes(s.bytes)}</td>
                          <td className="num">{pct(s.errors, s.requests)}</td>
                          <td className="num">{s.requests ? (s.latency_p95_ms !== undefined ? `p95 ${fmtMs(s.latency_p95_ms)}` : fmtMs(s.latency_ms)) : "—"}</td>
                          <td className="num">
                            {fmtBytes(s.replicated_bytes)}
                            {s.replication_failures ? <span className="muted small"> · {s.replication_failures} failed</span> : null}
                          </td>
                          <td className="num">{s.disk_used_ratio ? `${Math.round(100 * s.disk_used_ratio)}%` : "—"}</td>
                          <td>
                            <LinkSummary
                              label={`${name} outbound links`}
                              c={countsFor(siteLinks, (l) => (l.from_site_id ?? SITE_NONE) === s.site_id && (l.to_site_id ?? SITE_NONE) !== s.site_id)}
                              href={`/network?from_site=${encodeURIComponent(s.site_id)}#links`}
                            />
                          </td>
                          <td>
                            <LinkSummary
                              label={`${name} inbound links`}
                              c={countsFor(siteLinks, (l) => (l.to_site_id ?? SITE_NONE) === s.site_id && (l.from_site_id ?? SITE_NONE) !== s.site_id)}
                              href={`/network?to_site=${encodeURIComponent(s.site_id)}#links`}
                            />
                          </td>
                          <td>
                            {s.last_sample_at ? ago(s.last_sample_at) : "never"}
                            {stale ? <span className="badge badge-warn"> stale</span> : null}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        </details>
      ) : null}
    </div>
  );
}
