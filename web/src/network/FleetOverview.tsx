// Overview telemetry (card 36): live fleet charts over a chosen range,
// headline figures and per-site summaries with inbound and outbound link
// health. Missing reports and old data are labeled, never shown as zero.

import { useCallback, useEffect, useRef, useState } from "react";
import type { ApiError } from "../api/client";
import { Empty, ErrorState, Loading } from "../components/States";
import { linkHandler } from "../router";
import { ago, usePoll, type Labels } from "../servers/common";
import { toApiError } from "../setup";
import { TimeChart, type Sample } from "./Chart";
import {
  affected,
  fmtBytes,
  fmtRate,
  isStale,
  net,
  pct,
  RANGES,
  SITE_NONE,
  staleAfter,
  type FleetTelemetry,
  type LinkCounts,
  type LinkHealth,
  type NodePoint,
  type TelemetryRange,
} from "./api";

export const LIVE_MS = 30_000;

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

function series(points: NodePoint[], bucket: number, f: (p: NodePoint) => number | null): Sample[] {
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

export function FleetOverview({ labels }: { labels: Labels }) {
  const [range, setRange] = useState<TelemetryRange>("1h");
  const [live, setLive] = useState(true);
  const { snap, error, reload } = useFleet(range, live);
  const [, tick] = useState(0);
  usePoll(() => tick((t) => t + 1), 10_000); // keep "updated … ago" honest

  const controls = (
    <div className="toolbar" role="group" aria-label="Telemetry range">
      <div className="field inline">
        <label htmlFor="ov-range">Range</label>
        <select id="ov-range" value={range} onChange={(e) => setRange(e.target.value as TelemetryRange)}>
          {RANGES.map((r) => (
            <option key={r.value} value={r.value}>
              {r.label}
            </option>
          ))}
        </select>
      </div>
      <button type="button" aria-pressed={live} onClick={() => setLive(!live)}>
        {live ? "Live · pause" : "Paused · resume live"}
      </button>
      <button type="button" onClick={reload}>
        Refresh
      </button>
      {snap ? <span className="muted small">Updated {ago(new Date(snap.at).toISOString())}</span> : null}
    </div>
  );

  if (!snap) {
    return (
      <section className="panel stack wide" aria-labelledby="area-fleet">
        <h2 id="area-fleet" tabIndex={-1}>
          Fleet activity
        </h2>
        {controls}
        {error ? <ErrorState error={error} onRetry={reload} /> : <Loading label="Loading fleet telemetry" />}
      </section>
    );
  }
  const f = snap.fleet;
  const bucket = f.bucket_seconds;
  const pts = f.points;
  const last = pts.length >= 2 ? pts[pts.length - 2] : pts[pts.length - 1];
  const notReporting = f.nodes - f.reporting;
  const fetchStale = error !== null || Date.now() - snap.at > 2 * LIVE_MS;
  const noRecent = !last || last.missing;
  const req = sum(pts, (p) => p.requests);
  const errs = sum(pts, (p) => p.errors);
  const hits = sum(pts, (p) => p.cache_hits);
  const misses = sum(pts, (p) => p.cache_misses);
  const la = affected(f.link_states);
  const sites = [...(f.sites ?? [])].sort((a, b) => labels.siteName(a.site_id === SITE_NONE ? "" : a.site_id).localeCompare(labels.siteName(b.site_id)));

  return (
    <>
      <section className="panel stack wide" aria-labelledby="area-fleet">
        <h2 id="area-fleet" tabIndex={-1}>
          Fleet activity
        </h2>
        {controls}
        {f.nodes === 0 ? (
          <Empty title="No fleet telemetry yet">Traffic, utilization and replication appear once enrolled servers report in.</Empty>
        ) : (
          <>
            <div className="notices" role="status">
              {fetchStale ? (
                <p className="badge badge-warn">
                  Stale · showing data from {new Date(snap.at).toLocaleTimeString()}
                  {error ? ` (refresh failed: ${error.code})` : ""}
                </p>
              ) : null}
              {noRecent ? <p className="badge badge-warn">Stale · no node reported in the last complete bucket</p> : null}
              {notReporting > 0 ? (
                <p className="badge badge-muted">
                  {notReporting} of {f.nodes} nodes not reporting · their traffic is missing, not zero
                </p>
              ) : null}
              {f.clock_skewed ? <p className="badge badge-muted">{f.clock_skewed} nodes with clock skew (history uses the controller clock)</p> : null}
              {f.dropped ? <p className="badge badge-muted">{f.dropped} reports dropped under load since controller start</p> : null}
            </div>
            <dl className="stats">
              <div>
                <dt>Nodes reporting</dt>
                <dd>
                  {f.reporting} / {f.nodes}
                </dd>
              </div>
              <div>
                <dt>Requests ({range})</dt>
                <dd>{req.toLocaleString()}</dd>
              </div>
              <div>
                <dt>Egress ({range})</dt>
                <dd>{fmtBytes(sum(pts, (p) => p.bytes))}</dd>
              </div>
              <div>
                <dt>Error rate</dt>
                <dd>{pct(errs, req)}</dd>
              </div>
              <div>
                <dt>Cache hit ratio</dt>
                <dd>{pct(hits, hits + misses)}</dd>
              </div>
              <div>
                <dt>Replicated ({range})</dt>
                <dd>{fmtBytes(sum(pts, (p) => p.replicated_bytes))}</dd>
              </div>
              <div>
                <dt>Links affected</dt>
                <dd>
                  <a href="/network#links" onClick={linkHandler("/network#links")}>
                    {la.affected} / {la.observed}
                  </a>
                  {la.unknown ? <span className="muted small"> · {la.unknown} unknown</span> : null}
                </dd>
              </div>
            </dl>
            <div className="charts">
              <TimeChart
                title="Requests per second"
                bucketSeconds={bucket}
                samples={series(pts, bucket, (p) => p.requests / bucket)}
                format={(v) => fmtRate(v)}
                summary={last && !last.missing ? fmtRate(last.requests / bucket) : "no report"}
              />
              <TimeChart
                title="Egress per second"
                bucketSeconds={bucket}
                samples={series(pts, bucket, (p) => p.bytes / bucket)}
                format={(v) => `${fmtBytes(v)}/s`}
                summary={last && !last.missing ? `${fmtBytes(last.bytes / bucket)}/s` : "no report"}
              />
              <TimeChart
                title="Server errors (5xx share)"
                bucketSeconds={bucket}
                samples={series(pts, bucket, (p) => (p.requests ? (100 * p.errors) / p.requests : 0))}
                format={(v) => `${v.toFixed(v >= 10 ? 0 : 1)}%`}
              />
              <TimeChart
                title="Mean request latency"
                bucketSeconds={bucket}
                samples={series(pts, bucket, (p) => (p.requests ? p.latency_ms : null))}
                format={(v) => `${v.toFixed(v >= 10 ? 0 : 1)} ms`}
              />
              <TimeChart
                title="Cache hit ratio"
                bucketSeconds={bucket}
                samples={series(pts, bucket, (p) => (p.cache_hits + p.cache_misses ? (100 * p.cache_hits) / (p.cache_hits + p.cache_misses) : null))}
                format={(v) => `${Math.round(v)}%`}
              />
              <TimeChart
                title="Replication per second"
                bucketSeconds={bucket}
                samples={series(pts, bucket, (p) => p.replicated_bytes / bucket)}
                format={(v) => `${fmtBytes(v)}/s`}
              />
              <TimeChart
                title="Disk used (fleet mean)"
                bucketSeconds={bucket}
                samples={series(pts, bucket, (p) => 100 * p.disk_used_ratio)}
                format={(v) => `${Math.round(v)}%`}
              />
              <TimeChart
                title="Nodes reporting"
                bucketSeconds={bucket}
                samples={series(pts, bucket, (p) => p.nodes ?? 0)}
                format={(v) => String(Math.round(v))}
              />
            </div>
          </>
        )}
      </section>
      <section className="panel stack wide" aria-labelledby="area-sites">
        <h2 id="area-sites" tabIndex={-1}>
          Site summaries
        </h2>
        <p className="muted small">
          Totals over the {RANGES.find((r) => r.value === range)?.label.toLowerCase()}. Links: affected / observed (failing or degraded of those with
          reports) · ? unknown. Outbound = this site sends, inbound = this site receives.
        </p>
        {sites.length === 0 ? (
          <Empty title="No site reports yet" />
        ) : (
          <div className="table-wrap">
            <table className="table compact">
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
                {sites.map((s) => {
                  const name = s.site_id === SITE_NONE ? "No site" : labels.siteName(s.site_id);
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
                      <td className="num">{s.requests ? `${s.latency_ms.toFixed(1)} ms` : "—"}</td>
                      <td className="num">
                        {fmtBytes(s.replicated_bytes)}
                        {s.replication_failures ? <span className="muted small"> · {s.replication_failures} failed</span> : null}
                      </td>
                      <td className="num">{s.disk_used_ratio ? `${Math.round(100 * s.disk_used_ratio)}%` : "—"}</td>
                      <td>
                        <LinkSummary
                          label={`${name} outbound links`}
                          c={countsFor(snap.sites, (l) => (l.from_site_id ?? SITE_NONE) === s.site_id && (l.to_site_id ?? SITE_NONE) !== s.site_id)}
                          href={`/network?from_site=${encodeURIComponent(s.site_id)}#links`}
                        />
                      </td>
                      <td>
                        <LinkSummary
                          label={`${name} inbound links`}
                          c={countsFor(snap.sites, (l) => (l.to_site_id ?? SITE_NONE) === s.site_id && (l.from_site_id ?? SITE_NONE) !== s.site_id)}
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
      </section>
    </>
  );
}
