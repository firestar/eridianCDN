// Edge cache view of route tests (card PG4): the X-Cache state of the
// final response (proxy services) or "served from local share copy"
// (share services), and a session tally kept while "Send again" repeats
// the same request. Edge hops are real requests and can fill the cache;
// the lookup step stays a dry trace.

import type { DeliveryService, RouteTest } from "./api";
import { StatusBadge } from "../ui";

export type CacheState = "HIT" | "MISS" | "STALE" | "REVALIDATED" | "BYPASS";
const STATES: readonly string[] = ["HIT", "MISS", "STALE", "REVALIDATED", "BYPASS"];

/** How the edge answered one route test, from the service origin and X-Cache. */
export type CacheOutcome =
  | { kind: "share" }
  | { kind: "proxy"; state: CacheState; age?: number }
  | { kind: "proxy"; state: "" } // proxy edge answered without X-Cache (error before the cache)
  | { kind: "none" }; // no edge answer, or service unknown

/** Header lookup ignoring case (headers are canonical, but be lenient). */
function header(h: Record<string, string> | undefined, name: string): string | undefined {
  if (!h) return undefined;
  const k = Object.keys(h).find((x) => x.toLowerCase() === name.toLowerCase());
  return k === undefined ? undefined : h[k];
}

export function cacheOutcome(r: RouteTest, svc: DeliveryService | undefined): CacheOutcome {
  const e = r.edge;
  if (!svc || !e || e.status === undefined || e.error) return { kind: "none" };
  if (svc.origin.kind !== "proxy") return { kind: "share" };
  const x = (header(e.headers, "X-Cache") ?? "").trim().toUpperCase();
  if (!STATES.includes(x)) return { kind: "proxy", state: "" };
  const age = Number.parseInt(header(e.headers, "Age") ?? "", 10);
  return { kind: "proxy", state: x as CacheState, ...(Number.isFinite(age) ? { age } : {}) };
}

/** Served from the edge's cache (HIT, STALE) or fetched from the origin (MISS, REVALIDATED, BYPASS). */
export const fromCache = (s: CacheState) => s === "HIT" || s === "STALE";

const tone: Record<CacheState, "good" | "warn" | "bad" | "muted" | "accent"> = {
  HIT: "good",
  STALE: "warn",
  REVALIDATED: "accent",
  MISS: "muted",
  BYPASS: "muted",
};

/** The edge → origin path one answer took, in words. */
export function pathTaken(o: CacheOutcome): string {
  if (o.kind === "share") return "edge → local share copy (replicated file; no cache, no origin)";
  if (o.kind === "none") return "no edge answer";
  switch (o.state) {
    case "HIT":
      return "edge → edge cache (origin not contacted)";
    case "STALE":
      return "edge → expired cached copy (refreshing in the background, or the origin is failing)";
    case "REVALIDATED":
      return "edge → origin (conditional request, not modified) → cached copy refreshed";
    case "MISS":
      return "edge → origin → stored in edge cache → client";
    case "BYPASS":
      return "edge → origin, passed through uncached";
    default:
      return "edge answered without X-Cache (failed before the cache)";
  }
}

export function CacheBadge({ o }: { o: CacheOutcome }) {
  if (o.kind === "share") return <StatusBadge tone="good">Served from local share copy</StatusBadge>;
  if (o.kind !== "proxy") return null;
  if (!o.state) return <StatusBadge tone="muted">No X-Cache</StatusBadge>;
  return (
    <StatusBadge tone={tone[o.state]}>
      X-Cache {o.state}
      {o.age !== undefined && fromCache(o.state) ? ` · age ${o.age} s` : ""}
    </StatusBadge>
  );
}

export interface CacheTally {
  /** The request the tally counts (zone, method, path); a different one starts over. */
  key: string;
  requests: number;
  hits: number;
  originFetches: number;
  localServes: number;
  /** Latest answers first (at most 10). */
  recent: { at: string; outcome: CacheOutcome; node?: string }[];
}

export const emptyTally = (key = ""): CacheTally => ({ key, requests: 0, hits: 0, originFetches: 0, localServes: 0, recent: [] });

/** Adds one route test to t (restarting when its key differs). */
export function tallyAdd(t: CacheTally, key: string, r: RouteTest, svc: DeliveryService | undefined): CacheTally {
  const base = t.key === key ? t : emptyTally(key);
  const o = cacheOutcome(r, svc);
  const n = { ...base, requests: base.requests + 1 };
  if (o.kind === "share") n.localServes++;
  else if (o.kind === "proxy" && o.state) {
    if (fromCache(o.state)) n.hits++;
    else n.originFetches++;
  }
  n.recent = [{ at: r.tested_at, outcome: o, ...(r.edge?.name ? { node: r.edge.name } : {}) }, ...base.recent].slice(0, 10);
  return n;
}

/** The session tally with Send again (repeats the last request). */
export function CacheSessionPanel({ t, busy, onSend, onReset }: { t: CacheTally; busy: boolean; onSend: () => void; onReset: () => void }) {
  const last = t.recent[0];
  return (
    <section className="panel stack" aria-labelledby="cache-session-h" data-testid="cache-session">
      <div className="row-between">
        <h3 id="cache-session-h">Edge cache · this session</h3>
        <div className="form-actions">
          <button type="button" className="primary" onClick={onSend} disabled={busy}>
            {busy ? "Sending…" : "Send again"}
          </button>
          <button type="button" onClick={onReset} disabled={busy || !t.requests}>
            Reset tally
          </button>
        </div>
      </div>
      <p className="muted small">
        Send again repeats the same URL. The lookup step stays a dry trace, but each edge hop is a real request: it can fill the edge cache and
        reach your origin.
      </p>
      <dl className="kv compact" aria-label="Session tally">
        <div>
          <dt>Requests</dt>
          <dd data-testid="tally-requests">{t.requests}</dd>
        </div>
        <div>
          <dt>Cache hits</dt>
          <dd data-testid="tally-hits">{t.hits}</dd>
        </div>
        <div>
          <dt>Origin fetches</dt>
          <dd data-testid="tally-origin">{t.originFetches}</dd>
        </div>
        <div>
          <dt>Local share serves</dt>
          <dd data-testid="tally-local">{t.localServes}</dd>
        </div>
      </dl>
      {last ? (
        <p className="small">
          <strong>Path taken:</strong> <span data-testid="cache-path">{pathTaken(last.outcome)}</span>
          {last.node ? <span className="muted"> · {last.node}</span> : null}
        </p>
      ) : null}
      {t.recent.length > 1 ? (
        <ol className="small cache-recent" aria-label="Recent answers, latest first">
          {t.recent.map((x, i) => (
            <li key={`${x.at}-${i}`}>
              {new Date(x.at).toLocaleTimeString()} · {x.outcome.kind === "share" ? "local share copy" : x.outcome.kind === "proxy" ? x.outcome.state || "no X-Cache" : "no answer"}
            </li>
          ))}
        </ol>
      ) : null}
    </section>
  );
}
