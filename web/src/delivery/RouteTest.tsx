// Test a URL (cards 17, 29): the controller asks a lookup of the zone with
// a signed trace token, then follows the redirect to the selected edge.
// Shows the lookup's decision (every candidate edge and why it was or
// was not chosen, with live load), the redirect and the edge's final
// response. Failure scenarios are simulated inside the signed trace of
// this one request: production traffic and balancing state never change.

import { useEffect, useState, type FormEvent } from "react";
import type { ApiError } from "../api/client";
import { Combobox } from "../components/Combobox";
import { Empty, Loading } from "../components/States";
import type { Labels } from "../servers/common";
import { nodePath, usePoll } from "../servers/common";
import { linkHandler } from "../router";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import {
  delivery,
  rejectText,
  SCENARIOS,
  STRATEGIES,
  type RouteCandidate,
  type RouteFiles,
  type RouteTest,
  type RouteTestHop,
  type RouteTrace,
  type SimScenario,
  type ZoneRoute,
} from "./api";
import type { DeliveryData } from "./DeliveryPage";
import { MultiPick } from "./MultiPick";
import { useLookups } from "./Zones";

const outcomeText: Record<RouteTest["outcome"], { title: string; tone: string }> = {
  served: { title: "Served", tone: "good" },
  rejected: { title: "Lookup did not redirect", tone: "warn" },
  edge_failed: { title: "Edge failed", tone: "bad" },
  lookup_unreachable: { title: "Lookup unreachable", tone: "bad" },
};

function age(ms: number): string {
  if (ms < 0) return "never";
  if (ms < 1000) return `${ms} ms`;
  const s = Math.round(ms / 1000);
  return s < 120 ? `${s} s` : `${Math.round(s / 60)} min`;
}

export function rate(b?: number): string {
  if (!b) return "0 B/s";
  const u = ["B/s", "KiB/s", "MiB/s", "GiB/s"];
  let i = 0;
  let v = b;
  while (v >= 1024 && i < u.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(v < 10 && i ? 1 : 0)} ${u[i]}`;
}

/** Encodes a listing path for a request (keeps /, escapes the rest). */
export function requestPath(p: string): string {
  return p
    .split("/")
    .map((s) => encodeURIComponent(s))
    .join("/");
}

export function RouteTestView({ labels, data, initialZone, initialPath }: { labels: Labels; data: DeliveryData; initialZone: string; initialPath: string }) {
  const [zoneId, setZoneId] = useState(initialZone);
  const [lookup, setLookup] = useState("");
  const [method, setMethod] = useState<"GET" | "HEAD">("GET");
  const [path, setPath] = useState(initialPath || "/");
  const [scenario, setScenario] = useState<SimScenario | "">("");
  const [failNodes, setFailNodes] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [result, setResult] = useState<RouteTest | null>(null);
  const [live, setLive] = useState(false);
  const [liveTrace, setLiveTrace] = useState<RouteTrace | null>(null);
  const [liveErr, setLiveErr] = useState<ApiError | null>(null);
  useEffect(() => {
    if (initialZone) setZoneId(initialZone);
  }, [initialZone]);
  useEffect(() => {
    if (!zoneId && data.zones.length === 1) setZoneId(data.zones[0]!.id);
  }, [zoneId, data.zones]);
  const zone = data.zones.find((z) => z.id === zoneId);
  const svc = data.services.find((s) => s.id === zone?.service_id);
  useEffect(() => {
    setLookup("");
    setResult(null);
    setFailNodes([]);
    if (!initialPath && svc) setPath(svc.path_prefix);
  }, [zoneId]); // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => setFailNodes([]), [scenario]);
  const lookups = useLookups(zone?.site_id ?? "");
  const lookupName = (id: string) => lookups.nodes.find((f) => f.node.id === id)?.node.name ?? id;
  const normPath = () => (path.trim().startsWith("/") ? path.trim() : `/${path.trim()}`);
  const simulate = scenario ? { scenario, ...(failNodes.length ? { node_ids: failNodes } : {}) } : undefined;
  const scheme = svc?.listeners.includes("https") ? "https" : "http";

  const run = async (e?: FormEvent) => {
    e?.preventDefault();
    if (!zone) return;
    setBusy(true);
    setError(null);
    setLiveTrace(null);
    try {
      setResult(await delivery.testRoute(zone.id, normPath(), { method, ...(lookup ? { lookupNodeId: lookup } : {}), ...(simulate ? { simulate } : {}) }));
    } catch (err) {
      setError(toApiError(err));
      setResult(null);
    } finally {
      setBusy(false);
    }
  };
  // Live candidates: re-ask the same lookup (trace only, dry) every 3 s.
  usePoll(
    () => {
      if (!zone || !result) return;
      const lid = result.lookup.node_id || lookup;
      delivery
        .testRoute(zone.id, normPath(), { traceOnly: true, ...(lid ? { lookupNodeId: lid } : {}), ...(simulate && scenario !== "lookup_offline" ? { simulate } : {}) })
        .then(
          (r) => {
            setLiveTrace(r.trace ?? null);
            setLiveErr(null);
          },
          (e: unknown) => setLiveErr(toApiError(e)),
        );
    },
    3000,
    live && !!result,
  );
  const failOptions =
    scenario === "lookup_offline"
      ? (zone?.lookup_node_ids ?? []).map((id) => ({ value: id, label: lookupName(id) }))
      : (result?.trace?.candidates ?? []).filter((c) => !c.fallback || scenario === "edge_offline").map((c) => ({ value: c.node_id, label: c.host, hint: labels.siteName(c.site_id) }));
  const scen = SCENARIOS.find((s) => s.value === scenario);

  return (
    <div className="stack wide">
      <h2 id="area-test" tabIndex={-1}>
        Test a URL
      </h2>
      <p className="muted">
        Sends one real request to a lookup host of the zone and follows its redirect to the selected edge. Only this test passes the
        controller; client traffic goes from lookups straight to edges. Failure scenarios apply to this test request only.
      </p>
      {data.loaded && data.zones.length === 0 ? (
        <Empty
          title="No zones to test"
          action={
            <a className="button" href="/delivery#zones" onClick={linkHandler("/delivery#zones")}>
              Create a zone
            </a>
          }
        />
      ) : (
        <section className="panel stack" aria-labelledby="test-form-h">
          <h3 id="test-form-h">Request</h3>
          <form className="form-grid" onSubmit={run} aria-labelledby="test-form-h">
            <Field label="Zone">
              {(p) => (
                <Combobox
                  id={p.id}
                  value={zoneId}
                  onChange={setZoneId}
                  placeholder="Search zones…"
                  options={data.zones.map((z) => ({ value: z.id, label: z.hostname, hint: `${data.serviceName(z.service_id)} · ${labels.siteName(z.site_id)}` }))}
                />
              )}
            </Field>
            <Field label="Lookup host" hint="Automatic: the first lookup that reported its listener.">
              {(p) => (
                <select {...p} value={lookup} onChange={(e) => setLookup(e.target.value)} disabled={!zone}>
                  <option value="">Automatic</option>
                  {(zone?.lookup_node_ids ?? []).map((id) => (
                    <option key={id} value={id}>
                      {lookupName(id)}
                    </option>
                  ))}
                </select>
              )}
            </Field>
            <Field label="Method">
              {(p) => (
                <select {...p} value={method} onChange={(e) => setMethod(e.target.value as "GET" | "HEAD")}>
                  <option value="GET">GET</option>
                  <option value="HEAD">HEAD</option>
                </select>
              )}
            </Field>
            {zone ? <FilePicker key={zone.id} zone={zone} start={svc?.path_prefix ?? "/"} onPick={(p) => setPath(p)} /> : null}
            <Field label="Path" hint={zone ? `${scheme}://${zone.hostname}${path.startsWith("/") ? path : `/${path}`}` : "Choose a zone."} error={fieldError(error, "path")}>
              {(p) => <input {...p} value={path} spellCheck={false} placeholder="/path/to/file?query" onChange={(e) => setPath(e.target.value)} />}
            </Field>
            <Field label="Failure scenario" hint={scen?.hint} error={fieldError(error, "simulate") ?? fieldError(error, "simulate.node_ids")}>
              {(p) => (
                <select {...p} value={scenario} onChange={(e) => setScenario(e.target.value as SimScenario | "")}>
                  {SCENARIOS.map((s) => (
                    <option key={s.value} value={s.value}>
                      {s.label}
                    </option>
                  ))}
                </select>
              )}
            </Field>
            {scenario && scenario !== "site_unavailable" ? (
              <Field label={scenario === "lookup_offline" ? "Lookups to fail" : "Edges to fail"} hint={failOptions.length ? "Empty: the one normally chosen." : "Run a normal test first to pick specific edges; empty: the one normally chosen."}>
                {(p) => <MultiPick id={p.id} label="nodes to fail" values={failNodes} onChange={setFailNodes} options={failOptions} />}
              </Field>
            ) : null}
            <div className="form-actions">
              <button type="submit" className="primary" disabled={busy || !zone || !path.trim()}>
                {busy ? "Testing…" : scenario ? "Run simulated test" : "Run test"}
              </button>
            </div>
          </form>
          <InlineError error={error} />
        </section>
      )}
      {result ? (
        <Result
          r={result}
          labels={labels}
          live={live}
          onLive={setLive}
          liveTrace={liveTrace}
          liveErr={liveErr}
          lookupName={lookupName}
          zone={zone}
        />
      ) : null}
    </div>
  );
}

/** Browses the zone's files from a lookup's replica index. */
function FilePicker({ zone, start, onPick }: { zone: ZoneRoute; start: string; onPick: (path: string) => void }) {
  const [dir, setDir] = useState(start.endsWith("/") ? start : `${start}/`);
  const [list, setList] = useState<RouteFiles | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [loading, setLoading] = useState(false);
  useEffect(() => {
    const ctl = new AbortController();
    setLoading(true);
    setError(null);
    delivery.files(zone.id, requestPath(dir), ctl.signal).then(
      (l) => {
        if (ctl.signal.aborted) return;
        setList(l);
        setLoading(false);
      },
      (e: unknown) => {
        if (ctl.signal.aborted) return;
        setList(null);
        setError(toApiError(e));
        setLoading(false);
      },
    );
    return () => ctl.abort();
  }, [zone.id, dir]);
  const root = start.endsWith("/") ? start : `${start}/`;
  const up = dir !== root && dir.length > root.length ? dir.replace(/[^/]+\/$/, "") : "";
  const opts = [
    ...(up ? [{ value: `dir:${up}`, label: "../", hint: `up to ${up}` }] : []),
    ...(list?.entries ?? []).map((e) => ({
      value: `${e.dir ? "dir" : "file"}:${e.path}`,
      label: e.path.slice(dir.length) || e.path,
      hint: e.dir ? `folder · ${e.edges} edge(s)` : `held by ${e.edges} edge(s)`,
    })),
  ];
  return (
    <Field
      label="File"
      hint={
        loading
          ? "Reading the lookup's replica index…"
          : error
            ? `File list unavailable: ${error.message}. Type a path instead.`
            : `${dir} · ${list?.entries.length ?? 0} entries${list?.truncated ? " (first 500)" : ""}`
      }
    >
      {(p) => (
        <Combobox
          id={p.id}
          value=""
          options={opts}
          placeholder={loading ? "Loading…" : "Search files…"}
          {...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {})}
          onChange={(v) => {
            const [kind, ...rest] = v.split(":");
            const target = rest.join(":");
            if (kind === "dir") setDir(target);
            else onPick(requestPath(target));
          }}
        />
      )}
    </Field>
  );
}

function Result({
  r,
  labels,
  live,
  onLive,
  liveTrace,
  liveErr,
  lookupName,
  zone,
}: {
  r: RouteTest;
  labels: Labels;
  live: boolean;
  onLive: (v: boolean) => void;
  liveTrace: RouteTrace | null;
  liveErr: ApiError | null;
  lookupName: (id: string) => string;
  zone: ZoneRoute | undefined;
}) {
  const o = outcomeText[r.outcome];
  const t = r.trace;
  const selected = t?.candidates.find((c) => c.selected);
  const scen = r.simulation ? SCENARIOS.find((s) => s.value === r.simulation!.scenario) : undefined;
  const liveSel = liveTrace?.candidates.find((c) => c.selected);
  return (
    <section className="panel stack wide route-result" aria-labelledby="result-h" aria-live="polite">
      <h3 id="result-h">
        Result <span className={`badge badge-${o.tone}`}>{o.title}</span>
        {scen ? <span className="badge badge-warn">Simulated: {scen.label}</span> : null}
      </h3>
      <p className="mono small break">
        {r.method} {r.url} · {new Date(r.tested_at).toLocaleTimeString()}
      </p>
      {r.simulation ? (
        <p className="small">
          Failed for this request only:{" "}
          {r.simulation.scenario === "site_unavailable"
            ? `every edge of ${labels.siteName(zone?.site_id)}`
            : (r.simulation.node_ids ?? []).map((id) => (r.simulation!.scenario === "lookup_offline" ? lookupName(id) : (t?.candidates.find((c) => c.node_id === id)?.host ?? id))).join(", ") || "—"}
          . Production traffic is unchanged.
        </p>
      ) : null}
      <ol className="hops">
        <li>
          <Hop title="1 · Lookup" hop={r.lookup} kind="lookup" />
          {t ? (
            <div className="stack">
              <dl className="kv compact">
                <div>
                  <dt>Decision</dt>
                  <dd>
                    {t.status} {t.message ?? (t.status === 307 ? "redirect" : "")}
                  </dd>
                </div>
                <div>
                  <dt>Selected edge</dt>
                  <dd>
                    {selected ? (
                      <>
                        <strong className="mono">{selected.host}</strong> · {labels.siteName(selected.site_id)}
                        {t.fallback ? <span className="badge badge-warn">fallback site</span> : null}
                      </>
                    ) : (
                      "none"
                    )}
                  </dd>
                </div>
                {t.location ? (
                  <div>
                    <dt>Redirect</dt>
                    <dd className="mono break">307 → {t.location}</dd>
                  </div>
                ) : null}
                <div>
                  <dt>Resolved file</dt>
                  <dd className="mono">{t.key || "—"}</dd>
                </div>
                <div>
                  <dt>Strategy</dt>
                  <dd>{STRATEGIES.find((s) => s.value === t.strategy)?.label ?? (t.strategy || "—")}</dd>
                </div>
                <div>
                  <dt>Snapshot</dt>
                  <dd>revision {t.snapshot_revision}</dd>
                </div>
              </dl>
              <div className="row-between">
                <label className="check">
                  <input type="checkbox" checked={live} onChange={(e) => onLive(e.target.checked)} />
                  Live candidate load (refresh every 3 s)
                </label>
                {live && liveTrace ? (
                  <span className="small" role="status">
                    Updated {new Date(liveTrace.time).toLocaleTimeString()}
                    {liveSel && liveSel.node_id !== selected?.node_id ? (
                      <span className="badge badge-warn"> load shifted · next request would go to {liveSel.host}</span>
                    ) : null}
                  </span>
                ) : null}
              </div>
              <InlineError error={live ? liveErr : null} />
              <Candidates list={live && liveTrace ? liveTrace.candidates : t.candidates} labels={labels} />
            </div>
          ) : r.lookup.address && !r.lookup.error ? (
            <p className="muted small">The lookup sent no trace (older version or unverified token).</p>
          ) : null}
        </li>
        {r.edge ? (
          <li>
            <Hop title="2 · Edge" hop={r.edge} kind="edge" />
          </li>
        ) : null}
      </ol>
      <Explanation r={r} labels={labels} lookupName={lookupName} />
    </section>
  );
}

/** Plain-language account of how the request was (or was not) served. */
function Explanation({ r, labels, lookupName }: { r: RouteTest; labels: Labels; lookupName: (id: string) => string }) {
  const t = r.trace;
  const steps: { tone: string; text: string }[] = [];
  if (r.skipped_lookups?.length) {
    steps.push({ tone: "bad", text: `Lookup ${r.skipped_lookups.map(lookupName).join(", ")} does not answer; a client resolving the zone hostname tries another address.` });
  }
  if (r.outcome === "lookup_unreachable") {
    steps.push({ tone: "bad", text: r.lookup.error ?? "No lookup host could be reached." });
  } else {
    steps.push({ tone: "good", text: `Lookup ${r.lookup.name || r.lookup.node_id || ""} answers HTTP ${r.lookup.status ?? "?"}.` });
  }
  if (t) {
    const base = r.baseline_node_id && !r.skipped_lookups?.length ? t.candidates.find((c) => c.node_id === r.baseline_node_id) : undefined;
    if (base && !base.selected) steps.push({ tone: "warn", text: `${base.host} is the normal choice; here it is rejected: ${base.reason ? (rejectText[base.reason] ?? base.reason) : "not chosen"}.` });
    const rejected = t.candidates.filter((c) => !c.eligible && c.reason !== "fallback_not_needed" && c.node_id !== base?.node_id).length;
    if (rejected) steps.push({ tone: "warn", text: `${rejected} other edge(s) rejected; see the candidates above.` });
    const sel = t.candidates.find((c) => c.selected);
    if (sel) {
      steps.push({
        tone: "good",
        text: `${STRATEGIES.find((s) => s.value === t.strategy)?.label ?? "The strategy"} picks ${sel.host}${t.fallback ? ` in fallback site ${labels.siteName(sel.site_id)}` : ""}; the client follows the 307.`,
      });
    } else {
      steps.push({
        tone: "bad",
        text: `Client receives ${t.status}${t.message ? ` (${t.message})` : ""}. ${t.status === 503 ? "Clients retry after recovery." : t.status === 404 ? "Check the path and published file." : ""}`,
      });
    }
  }
  if (r.edge) {
    steps.push(r.outcome === "served" ? { tone: "good", text: `Edge ${r.edge.name ?? ""} answers HTTP ${r.edge.status}.` } : { tone: "bad", text: `Edge ${r.edge.name ?? ""} fails: ${r.edge.error ?? `HTTP ${r.edge.status}`}.` });
  }
  const recovered = r.simulation && (r.outcome === "served" || (t?.status === 307 && !r.edge));
  const summary = r.simulation
    ? recovered
      ? "Recovered without a client error: the failure is absorbed before the redirect."
      : "Not recoverable inside the zone: clients get an error until the failure is fixed."
    : r.outcome === "served"
      ? "Served."
      : "Not served.";
  return (
    <div className="stack">
      <h4>What happens</h4>
      <p className={recovered || (!r.simulation && r.outcome === "served") ? "muted" : "bad-text"}>{summary}</p>
      <ol className="steps-plain">
        {steps.map((s, i) => (
          <li key={i} className={s.tone === "bad" ? "bad-text" : s.tone === "good" ? "ok-text" : undefined}>
            {s.text}
          </li>
        ))}
      </ol>
    </div>
  );
}

function Hop({ title, hop, kind }: { title: string; hop: RouteTestHop; kind: "lookup" | "edge" }) {
  const ok = !hop.error && hop.status !== undefined && (kind === "lookup" ? hop.status === 307 : hop.status < 400);
  return (
    <div className="stack">
      <h4>
        {title}{" "}
        {hop.status ? <span className={`badge badge-${ok ? "good" : "warn"}`}>HTTP {hop.status}</span> : null}
        {hop.error ? <span className="badge badge-bad">error</span> : null}
      </h4>
      <dl className="kv compact">
        <div>
          <dt>Node</dt>
          <dd>
            {hop.node_id ? (
              <a href={nodePath(hop.node_id)} onClick={linkHandler(nodePath(hop.node_id))}>
                {hop.name || hop.node_id}
              </a>
            ) : (
              "—"
            )}
          </dd>
        </div>
        <div>
          <dt>Connected to</dt>
          <dd className="mono">{hop.address || "—"}</dd>
        </div>
        <div>
          <dt>URL</dt>
          <dd className="mono break">{hop.url || "—"}</dd>
        </div>
        <div>
          <dt>Time</dt>
          <dd>{hop.elapsed_ms} ms</dd>
        </div>
        {hop.error ? (
          <div>
            <dt>Error</dt>
            <dd className="field-error">{hop.error}</dd>
          </div>
        ) : null}
        {Object.entries(hop.headers ?? {}).map(([k, v]) => (
          <div key={k}>
            <dt>{k}</dt>
            <dd className="mono break">{v}</dd>
          </div>
        ))}
        {kind === "edge" ? (
          <>
            <div>
              <dt>Body</dt>
              <dd>
                {hop.body_bytes} bytes{hop.truncated ? " (truncated)" : ""}
              </dd>
            </div>
            {hop.sha256 ? (
              <div>
                <dt>SHA-256</dt>
                <dd className="mono break">{hop.sha256}</dd>
              </div>
            ) : null}
          </>
        ) : null}
      </dl>
      {hop.preview ? (
        <pre className="preview" aria-label={`${title} response body preview`} tabIndex={0}>
          {hop.preview}
        </pre>
      ) : null}
    </div>
  );
}

/** Utilization 0-100 of an edge's last probe (rate / capacity). */
export function utilization(c: Pick<RouteCandidate, "bytes_per_second" | "capacity_bytes_per_second">): number | null {
  if (!c.capacity_bytes_per_second) return null;
  return Math.max(0, Math.min(100, Math.round(((c.bytes_per_second ?? 0) * 100) / c.capacity_bytes_per_second)));
}

const order = (c: RouteCandidate) => (c.selected ? 0 : c.eligible ? 1 : c.reason === "fallback_not_needed" ? 3 : 2);

function Candidates({ list, labels }: { list: RouteCandidate[]; labels: Labels }) {
  if (list.length === 0) return <p className="muted small">The route has no candidate edges.</p>;
  const sorted = [...list].sort((a, b) => order(a) - order(b) || a.host.localeCompare(b.host));
  const eligible = list.filter((c) => c.eligible).length;
  return (
    <div className="table-wrap">
      <table className="table cand-table">
        <caption className="muted small">
          Candidate edges ({list.length}): {eligible} eligible, {list.length - eligible} rejected or not consulted
        </caption>
        <thead>
          <tr>
            <th scope="col">Edge</th>
            <th scope="col">Site</th>
            <th scope="col">Result</th>
            <th scope="col">Holds file</th>
            <th scope="col">Index age</th>
            <th scope="col">Status age</th>
            <th scope="col">Load</th>
          </tr>
        </thead>
        <tbody>
          {sorted.map((c) => {
            const u = utilization(c);
            return (
              <tr key={`${c.node_id}-${c.fallback ? "f" : "l"}`} className={c.selected ? "selected" : undefined}>
                <td data-label="Edge">
                  <a className="mono" href={nodePath(c.node_id)} onClick={linkHandler(nodePath(c.node_id))}>
                    {c.host}
                  </a>
                </td>
                <td data-label="Site">
                  {labels.siteName(c.site_id)}
                  {c.fallback ? <span className="muted small"> (fallback)</span> : null}
                </td>
                <td data-label="Result">
                  {c.selected ? (
                    <span className="badge badge-good">Selected</span>
                  ) : c.eligible ? (
                    <span className="badge badge-muted">Eligible, not chosen</span>
                  ) : (
                    <span>
                      <span className={`badge badge-${c.simulated ? "bad" : "warn"}`}>{c.simulated ? "Simulated failure" : "Rejected"}</span>{" "}
                      {c.reason ? (rejectText[c.reason] ?? c.reason) : ""}
                      {c.detail ? <span className="muted small"> · {c.detail}</span> : null}
                    </span>
                  )}
                </td>
                <td data-label="Holds file">{c.holds_file ? "Yes" : "No"}</td>
                <td data-label="Index age">{age(c.index_age_ms)}</td>
                <td data-label="Status age">{age(c.health_age_ms)}</td>
                <td data-label="Load" className="small">
                  {c.health_age_ms >= 0 ? (
                    <span className="load-cell">
                      {u !== null ? (
                        <span className="meter" role="img" aria-label={`${u}% of capacity`}>
                          <span style={{ width: `${u}%` }} className={u > 85 ? "hot" : undefined} />
                        </span>
                      ) : null}
                      {u !== null ? `${u}% · ` : ""}
                      {c.in_flight ?? 0} in flight · {rate(c.bytes_per_second)}
                    </span>
                  ) : (
                    "—"
                  )}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
