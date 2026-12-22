// Zone resilience (card PG2): the zone's sites, their edges and its lookup
// hosts with up/down controls. "Send request" runs one real route test
// with every chosen failure combined in one signed simulation (applied by
// the lookup to that request only, dry: balancing state never moves) and
// shows what a client gets: served locally, served by the one fallback
// site, or 503 — with the 307 Location. The failure matrix loops the same
// simulation in trace-only mode over every single-site and single-edge
// failure (and site pairs for small zones).

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { ApiError } from "../api/client";
import { Combobox } from "../components/Combobox";
import { Empty, Loading } from "../components/States";
import type { Labels } from "../servers/common";
import { linkHandler } from "../router";
import { Field, InlineError, toApiError } from "../setup";
import { Card, StatusBadge } from "../ui";
import { delivery, type RouteTest, type ZoneRoute } from "./api";
import type { DeliveryData } from "./DeliveryPage";
import "./resilience.css";
import {
  EDGE_FAILS,
  isEmpty,
  matrixRows,
  NO_FAILURES,
  pool,
  ruleText,
  setEdge,
  toggleLookup,
  toggleSite,
  topology,
  toSimulation,
  verdict,
  VERDICT_TEXT,
  type EdgeFail,
  type FailureSet,
  type MatrixRow,
  type Topology,
  type Verdict,
} from "./resilienceModel";
import { FilePicker } from "./RouteTest";
import { ZONES } from "./serviceModel";
import { isGlobal, lookupSiteOf, zoneOptionLabel } from "./zoneModel";
import { useLookups } from "./Zones";

const slash = (p: string) => (p.trim().startsWith("/") ? p.trim() : `/${p.trim()}`);
const roleText = { primary: "Zone site", fallback: "Fallback site", none: "Not consulted" } as const;

export function ResilienceView({ labels, data, initialZone, initialPath }: { labels: Labels; data: DeliveryData; initialZone: string; initialPath: string }) {
  const [zoneId, setZoneId] = useState(initialZone);
  const [path, setPath] = useState(initialPath || "");
  const zone = data.zones.find((z) => z.id === zoneId);
  const svc = data.services.find((s) => s.id === zone?.service_id);
  useEffect(() => {
    if (!zoneId && data.zones.length === 1) setZoneId(data.zones[0]!.id);
  }, [zoneId, data.zones]);
  useEffect(() => {
    if (initialZone) setZoneId(initialZone);
  }, [initialZone]);
  const pickZone = (id: string) => {
    if (id === zoneId) return;
    setZoneId(id);
    setPath("");
  };
  const reqPath = slash(path || svc?.path_prefix || "/");

  return (
    <div className="stack wide">
      {data.loaded && data.zones.length === 0 ? (
        <Card title="Zone resilience" titleId="area-resilience">
          <Empty
            title="No zones to check"
            action={
              <a className="button" href={`${ZONES}#zones`} onClick={linkHandler(`${ZONES}#zones`)}>
                Create a zone
              </a>
            }
          >
            Resilience checks fail sites, edges and lookups of a zone for one test request at a time.
          </Empty>
        </Card>
      ) : (
        <Card title="Zone resilience" titleId="area-resilience">
          <p className="muted dl-lede">
            Take sites, edges and lookup hosts down for one test request and see what a client gets. Failures are simulated inside the signed trace of
            that request only: real edges, production traffic and balancing never change.
          </p>
          <div className="dl-test-row rs-pick">
            <Field label="Zone">
              {(p) => (
                <Combobox
                  id={p.id}
                  value={zoneId}
                  onChange={(v) => v && pickZone(v)}
                  placeholder="Search zones…"
                  options={data.zones.map((z) => ({ value: z.id, label: zoneOptionLabel(z, labels.siteName), hint: data.serviceName(z.service_id) }))}
                />
              )}
            </Field>
            {zone ? (
              <FilePicker key={zone.id} zone={zone} start={svc?.path_prefix ?? "/"} onPick={(p) => setPath(p)} />
            ) : (
              <Field label="File" hint="Choose a zone.">
                {(p) => <input {...p} disabled placeholder="Search files…" />}
              </Field>
            )}
          </div>
          {zone ? (
            <p className="rs-url mono small">
              GET {svc?.listeners.includes("https") ? "https" : "http"}://{zone.hostname}
              {reqPath}
            </p>
          ) : null}
        </Card>
      )}
      {zone ? <ZoneResilience key={`${zone.id} ${reqPath}`} zone={zone} path={reqPath} labels={labels} /> : null}
    </div>
  );
}

type Cell = Verdict | ApiError | "running" | undefined;
const isVerdict = (c: Cell): c is Verdict => typeof c === "object" && "kind" in c;

function ZoneResilience({ zone, path, labels }: { zone: ZoneRoute; path: string; labels: Labels }) {
  const lookups = useLookups(lookupSiteOf(zone));
  const lookupName = (id: string) => lookups.nodes.find((f) => f.node.id === id)?.node.name ?? id;
  const [base, setBase] = useState<RouteTest | null>(null);
  const [baseErr, setBaseErr] = useState<ApiError | null>(null);
  const [fails, setFails] = useState<FailureSet>(NO_FAILURES);
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<{ rt: RouteTest; fails: FailureSet } | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [cells, setCells] = useState<Record<string, Cell>>({});
  const run = useRef(0);
  const siteIds = useMemo(() => labels.sites.map((s) => s.id), [labels.sites]);
  const topo: Topology | null = useMemo(() => (base ? topology(zone, base.trace, siteIds) : null), [base, zone, siteIds]);
  const rows = useMemo(() => (topo ? matrixRows(topo) : []), [topo]);
  const hostOf = (id: string) => topo?.edges.find((e) => e.nodeId === id)?.host ?? id;

  // Baseline: one dry trace (no simulation) lists the sites' edges.
  const loadBase = useCallback(async () => {
    setBaseErr(null);
    try {
      setBase(await delivery.testRoute(zone.id, path, { traceOnly: true }));
    } catch (e) {
      setBaseErr(toApiError(e));
    }
  }, [zone.id, path]);
  useEffect(() => {
    void loadBase();
  }, [loadBase]);

  const buildMatrix = useCallback(async () => {
    const id = ++run.current;
    setCells(Object.fromEntries(rows.map((r) => [r.key, "running" as const])));
    await pool(rows, 3, async (r: MatrixRow) => {
      let c: Cell;
      try {
        const sim = toSimulation(r.failures);
        c = verdict(await delivery.testRoute(zone.id, path, { traceOnly: true, ...(sim ? { simulate: sim } : {}) }));
      } catch (e) {
        c = toApiError(e);
      }
      if (run.current === id) setCells((m) => ({ ...m, [r.key]: c }));
    });
  }, [rows, zone.id, path]);
  useEffect(() => {
    if (rows.length) void buildMatrix();
    return () => {
      run.current++;
    };
  }, [buildMatrix, rows.length]);

  const send = async () => {
    setBusy(true);
    setError(null);
    const sent = fails;
    try {
      const sim = toSimulation(sent);
      setResult({ rt: await delivery.testRoute(zone.id, path, sim ? { simulate: sim } : {}), fails: sent });
    } catch (e) {
      setError(toApiError(e));
      setResult(null);
    } finally {
      setBusy(false);
    }
  };
  const reset = () => {
    setFails(NO_FAILURES);
    setResult(null);
    setError(null);
  };
  const failureLabel = (f: FailureSet) =>
    [
      ...f.sites.map((s) => `${labels.siteName(s)} down`),
      ...Object.entries(f.edges)
        .filter(([, v]) => v !== "up")
        .map(([id, v]) => `${hostOf(id)} ${v === "stale" ? "index stale" : "offline"}`),
      ...f.lookups.map((id) => `${lookupName(id)} down`),
    ].join(" + ") || "Nothing failed";

  if (baseErr) {
    return (
      <Card title="Sites and edges" titleId="area-resilience-sites">
        <InlineError error={baseErr} />
        <button type="button" onClick={() => void loadBase()}>
          Retry
        </button>
      </Card>
    );
  }
  if (!topo) return <Loading label="Asking a lookup for the zone's edges" />;
  const routeSites = topo.sites.filter((s) => s.role !== "none");
  const others = topo.sites.filter((s) => s.role === "none");

  return (
    <>
      <Card
        title="Sites and edges"
        titleId="area-resilience-sites"
        actions={
          <>
            <button type="button" className="primary" onClick={() => void send()} disabled={busy}>
              {busy ? "Sending…" : "Send request"}
            </button>
            <button type="button" onClick={reset} disabled={busy || (isEmpty(fails) && !result)}>
              Reset
            </button>
          </>
        }
      >
        <p className="rs-rule" role="note">
          <strong>{isGlobal(zone) ? "Nearest site first." : "One fallback is the limit."}</strong> {ruleText(zone, labels.siteName)}
        </p>
        <div className="rs-sites">
          {routeSites.map((s) => (
            <SiteBox key={s.id} site={s} fails={fails} onFails={setFails} labels={labels} />
          ))}
        </div>
        {others.length ? (
          <details className="rs-others">
            <summary>
              Other sites ({others.length}) —{" "}
              {isGlobal(zone) ? "not on this zone's route" : zone.fallback_site_id ? "never consulted by this zone" : "this zone names no fallback"}
            </summary>
            <div className="rs-sites">
              {others.map((s) => (
                <SiteBox key={s.id} site={s} fails={fails} onFails={setFails} labels={labels} />
              ))}
            </div>
          </details>
        ) : null}
        <fieldset className="rs-lookups">
          <legend>Lookup hosts of {zone.hostname}</legend>
          {zone.lookup_node_ids.map((id) => {
            const up = !fails.lookups.includes(id);
            return (
              <Switch key={id} on={up} label={lookupName(id)} onToggle={() => setFails((f) => toggleLookup(f, id))} />
            );
          })}
        </fieldset>
        <InlineError error={error} />
      </Card>
      <div aria-live="polite">{result ? <Outcome rt={result.rt} label={failureLabel(result.fails)} zone={zone} labels={labels} /> : null}</div>
      <Card
        title="Failure matrix"
        titleId="area-resilience-matrix"
        meta={`${rows.length} dry trace${rows.length === 1 ? "" : "s"}`}
        actions={
          <button type="button" onClick={() => void buildMatrix()} disabled={Object.values(cells).includes("running")}>
            Rebuild
          </button>
        }
      >
        <p className="muted small">
          Each row asks a lookup once with that failure simulated (trace only, no edge request, no balancing change).
          {topo.sites.length > 6 ? " Site pairs are listed for zones showing at most 6 sites." : ""}
        </p>
        <div className="table-wrap">
          <table className="table compact rs-matrix">
            <caption className="visually-hidden">Outcome of every single-site and single-edge failure{topo.sites.length <= 6 ? " and site pair" : ""}</caption>
            <thead>
              <tr>
                <th scope="col">Failure</th>
                <th scope="col">Outcome</th>
                <th scope="col">Answer</th>
                <th scope="col">
                  <span className="dl-sr">Apply</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {rows.map((r) => {
                const c = cells[r.key];
                const label = failureLabel(r.failures);
                return (
                  <tr key={r.key} data-kind={r.kind}>
                    <th scope="row" data-label="Failure">
                      {label}
                    </th>
                    <td data-label="Outcome">
                      {c === "running" || c === undefined ? (
                        <span className="muted">Asking…</span>
                      ) : isVerdict(c) ? (
                        <StatusBadge tone={VERDICT_TEXT[c.kind].tone}>{VERDICT_TEXT[c.kind].title}</StatusBadge>
                      ) : (
                        <span className="badge badge-bad">{c.message}</span>
                      )}
                    </td>
                    <td data-label="Answer" className="mono small">
                      {isVerdict(c) ? (c.location ? `307 → ${c.host ?? c.location}` : c.status ? `${c.status}${c.message ? ` · ${c.message}` : ""}` : (c.message ?? "—")) : ""}
                    </td>
                    <td className="rs-apply">
                      <button type="button" className="small-btn" aria-label={`Set controls to: ${label}`} onClick={() => setFails(r.failures)}>
                        Set
                      </button>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      </Card>
    </>
  );
}

/** Accessible on/off switch: a button with role switch and its state in words. */
function Switch({ on, label, onToggle, disabled }: { on: boolean; label: string; onToggle: () => void; disabled?: boolean }) {
  return (
    <button type="button" role="switch" aria-checked={on} className={`rs-switch ${on ? "is-on" : "is-off"}`} onClick={onToggle} disabled={disabled}>
      <span className="rs-knob" aria-hidden="true" />
      <span className="rs-switch-label">{label}</span>
      <span className="rs-switch-state">{on ? "Online" : "Down"}</span>
    </button>
  );
}

function SiteBox({ site, fails, onFails, labels }: { site: Topology["sites"][number]; fails: FailureSet; onFails: (f: (x: FailureSet) => FailureSet) => void; labels: Labels }) {
  const down = fails.sites.includes(site.id);
  const name = labels.siteName(site.id);
  return (
    <section className={`rs-site rs-${site.role}${down ? " is-down" : ""}`} aria-label={`${name} · ${roleText[site.role]}`}>
      <header className="rs-site-head">
        <Switch on={!down} label={name} onToggle={() => onFails((f) => toggleSite(f, site.id))} />
        <StatusBadge tone={site.role === "primary" ? "accent" : site.role === "fallback" ? "warn" : "muted"}>{roleText[site.role]}</StatusBadge>
      </header>
      {site.edges.length ? (
        <ul className="rs-edges">
          {site.edges.map((e) => {
            const v: EdgeFail = fails.edges[e.nodeId] ?? "up";
            const id = `rs-edge-${e.nodeId}`;
            return (
              <li key={e.nodeId}>
                <label htmlFor={id} className="mono small">
                  {e.host}
                </label>
                {e.state !== "serving" ? <StatusBadge tone="muted">{e.state}</StatusBadge> : null}
                <select id={id} value={down ? "offline" : v} disabled={down} onChange={(ev) => onFails((f) => setEdge(f, e.nodeId, ev.target.value as EdgeFail))}>
                  {EDGE_FAILS.map((o) => (
                    <option key={o.value} value={o.value}>
                      {o.label}
                    </option>
                  ))}
                </select>
              </li>
            );
          })}
        </ul>
      ) : (
        <p className="muted small">{site.role === "none" ? "Not on this zone's route." : "No edges of this site are on the route."}</p>
      )}
    </section>
  );
}

function Outcome({ rt, label, zone, labels }: { rt: RouteTest; label: string; zone: ZoneRoute; labels: Labels }) {
  const v = verdict(rt);
  const text = VERDICT_TEXT[v.kind];
  const global = isGlobal(zone);
  const own = global ? "the nearest site" : labels.siteName(zone.site_id);
  const fb = zone.fallback_site_id ? labels.siteName(zone.fallback_site_id) : "";
  const at = v.siteId ? labels.siteName(v.siteId) : "a site";
  const why = global
    ? v.kind === "served" || v.kind === "fallback"
      ? `Nearest site first: ${v.host ?? "an edge"} in ${at} holds the file and passes every check. Sites are tried in order of distance from the client.`
      : v.kind === "unavailable"
        ? "No site of this global zone has an edge that can serve: every site was tried, nearest first. Bring any site back to recover."
        : v.kind === "lookup_down"
          ? "Every lookup host of the zone is down: clients resolving the zone hostname get no answer at all."
          : (v.message ?? "")
    : v.kind === "served"
      ? `Local site first: ${v.host ?? "an edge"} in ${own} holds the file and passes every check.${fb ? ` ${fb} stands by and gets no traffic.` : ""}`
      : v.kind === "fallback"
        ? `Fallback took over: no ${own} edge can serve, so the lookup redirects to ${fb}, the one fallback site this zone names. The client still asks for the same URL.`
        : v.kind === "unavailable"
          ? fb
            ? `One fallback is the limit: neither ${own} nor ${fb} has an edge that can serve, and the lookup never tries a third site. Bring either back to recover.`
            : `This zone names no fallback site: with no ${own} edge able to serve, clients get 503.`
          : v.kind === "lookup_down"
            ? "Every lookup host of the zone is down: clients resolving the zone hostname get no answer at all."
            : (v.message ?? "");
  return (
    <Card title="Request outcome" titleId="area-resilience-outcome" meta={label}>
      <p className="rs-verdict">
        <StatusBadge tone={text.tone}>{text.title}</StatusBadge>
        {rt.trace?.simulated ? <StatusBadge tone="muted">Simulated for this request</StatusBadge> : null}
      </p>
      <ul className="rs-wire mono small" aria-label="Requests and answers">
        <li>
          {rt.method} {rt.url}
          {rt.lookup.name ? <span className="muted"> · via {rt.lookup.name}</span> : null}
          {rt.skipped_lookups?.length ? <span className="muted"> · {rt.skipped_lookups.length} lookup(s) skipped</span> : null}
        </li>
        {v.kind === "lookup_down" ? (
          <li>no answer{v.message ? ` · ${v.message}` : ""}</li>
        ) : (
          <li>
            <b>{v.status ?? "—"}</b>
            {v.location ? ` Location: ${v.location}` : ""}
            {v.status === 503 && rt.lookup.headers?.["Retry-After"] ? ` Retry-After: ${rt.lookup.headers["Retry-After"]}` : ""}
            {v.status !== 307 && v.message ? ` · ${v.message}` : ""}
          </li>
        )}
        {rt.edge ? (
          <li>
            <b>{rt.edge.status ?? "—"}</b> from {rt.edge.name ?? rt.edge.url}
            {rt.edge.error ? ` · ${rt.edge.error}` : ""}
          </li>
        ) : null}
      </ul>
      <p className="rs-why">{why}</p>
    </Card>
  );
}
