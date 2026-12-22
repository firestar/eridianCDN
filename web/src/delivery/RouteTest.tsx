// Test a URL (cards 17, 29): the controller asks a lookup of the zone with
// a signed trace token, then follows the redirect to the selected edge.
// The result reads top to bottom as numbered steps: zone lookup, candidate
// edges (every edge and why it was or was not chosen, with live load), the
// lookup's 307 response, the edge's final response and a plain-language
// retry explanation. Failure scenarios are simulated inside the signed trace
// of this one request: production traffic and balancing state never change.

import { useEffect, useState, type FormEvent } from "react";
import type { ApiError } from "../api/client";
import { Combobox } from "../components/Combobox";
import { Empty } from "../components/States";
import type { Labels } from "../servers/common";
import { nodePath, usePoll } from "../servers/common";
import { linkHandler } from "../router";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { Card, StatusBadge } from "../ui";
import {
  CLIENT_NETWORKS,
  delivery,
  rejectText,
  SCENARIOS,
  STRATEGIES,
  type ClientNetwork,
  type DeliveryService,
  type RouteCandidate,
  type RouteFiles,
  type RouteTest,
  type GeoTrace,
  type RouteTrace,
  type RouteTestOptions,
  type SimScenario,
  type ZoneRoute,
} from "./api";
import { CacheBadge, CacheSessionPanel, cacheOutcome, emptyTally, tallyAdd, type CacheTally } from "./CacheSession";
import type { DeliveryData } from "./DeliveryPage";
import { GeoAttribution } from "./GeoStatus";
import { MultiPick } from "./MultiPick";
import { Facts, formatRate } from "./parts";
import { parseTestUrl, ZONES } from "./serviceModel";
import { useLookups } from "./Zones";
import {
  cityAt,
  CLIENT_CITIES,
  CLIENT_MODES,
  clientLocationText,
  clientOf,
  distanceText,
  geoReasonText,
  isGlobal,
  lookupSiteOf,
  selectedSiteName,
  zoneOptionLabel,
  zoneScopeLabel,
  type ClientForm,
  type ClientMode,
} from "./zoneModel";

const outcomeText: Record<RouteTest["outcome"], { title: string; tone: "good" | "warn" | "bad" }> = {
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

export const rate = formatRate;

/** Encodes a listing path for a request (keeps /, escapes the rest). */
export function requestPath(p: string): string {
  return p
    .split("/")
    .map((s) => encodeURIComponent(s))
    .join("/");
}

const schemeOf = (svc: DeliveryService | undefined) => (svc?.listeners.includes("https") ? "https" : "http");
const slash = (p: string) => (p.trim().startsWith("/") ? p.trim() : `/${p.trim()}`);

export function RouteTestView({ labels, data, initialZone, initialPath }: { labels: Labels; data: DeliveryData; initialZone: string; initialPath: string }) {
  const [zoneId, setZoneId] = useState(initialZone);
  const [lookup, setLookup] = useState("");
  const [method, setMethod] = useState<"GET" | "HEAD">("GET");
  const [path, setPath] = useState(initialPath || "/");
  const [url, setUrl] = useState("");
  const [scenario, setScenario] = useState<SimScenario | "">("");
  const [clientNet, setClientNet] = useState<ClientNetwork | "">("");
  const [failNodes, setFailNodes] = useState<string[]>([]);
  // Global zones (contract v44): where the test client is.
  const [client, setClient] = useState<ClientForm>({ mode: "", ip: "", lat: "", lon: "" });
  const [clientError, setClientError] = useState("");
  const editClient = (patch: Partial<ClientForm>) => {
    setClient((c) => ({ ...c, ...patch }));
    setClientError("");
  };
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [urlError, setUrlError] = useState("");
  const [result, setResult] = useState<RouteTest | null>(null);
  const [live, setLive] = useState(false);
  const [liveTrace, setLiveTrace] = useState<RouteTrace | null>(null);
  const [liveErr, setLiveErr] = useState<ApiError | null>(null);
  const [tally, setTally] = useState<CacheTally>(emptyTally());
  const [lastReq, setLastReq] = useState<{ zoneId: string; path: string; opts: RouteTestOptions } | null>(null);

  const svcOf = (z: ZoneRoute | undefined) => data.services.find((s) => s.id === z?.service_id);
  /** Switches zone: lookups, picked nodes and the last result belong to the old one. */
  const pickZone = (id: string, nextPath?: string) => {
    if (id !== zoneId) {
      setLookup("");
      setResult(null);
      setFailNodes([]);
    }
    setZoneId(id);
    const z = data.zones.find((x) => x.id === id);
    setPath(nextPath ?? svcOf(z)?.path_prefix ?? "/");
  };
  useEffect(() => {
    if (initialZone) pickZone(initialZone, initialPath || undefined);
  }, [initialZone, data.loaded]); // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => {
    if (!zoneId && data.zones.length === 1) pickZone(data.zones[0]!.id, initialPath || undefined);
  }, [zoneId, data.zones]); // eslint-disable-line react-hooks/exhaustive-deps
  const zone = data.zones.find((z) => z.id === zoneId);
  const svc = svcOf(zone);
  const scheme = schemeOf(svc);
  // The URL field mirrors the zone and path chosen below it.
  useEffect(() => {
    if (zone) {
      setUrl(`${scheme}://${zone.hostname}${slash(path)}`);
      setUrlError("");
    }
  }, [zone?.id, zone?.hostname, path, scheme]); // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => setFailNodes([]), [scenario]);
  const lookups = useLookups(lookupSiteOf(zone));
  const lookupName = (id: string) => lookups.nodes.find((f) => f.node.id === id)?.node.name ?? id;
  const simulate = scenario ? { scenario, ...(failNodes.length ? { node_ids: failNodes } : {}) } : undefined;

  const typeUrl = (text: string) => {
    setUrl(text);
    setUrlError("");
    const hit = parseTestUrl(text, data.zones);
    if (hit) pickZone(hit.zone.id, hit.path || "/");
  };

  const run = async (e?: FormEvent) => {
    e?.preventDefault();
    // A typed URL must address a zone hostname; the zone and path pickers always do.
    const hit = url.trim() ? parseTestUrl(url, data.zones) : null;
    if (url.trim() && !hit) {
      setUrlError("No zone answers this hostname. Enter a full http:// or https:// URL of a zone, or choose a zone below.");
      return;
    }
    const z = hit?.zone ?? zone;
    if (!z) return;
    const p = slash(hit?.path ?? path);
    // Only a global zone ranks sites by the client's position.
    const from = isGlobal(z) ? clientOf(client) : {};
    if (from.error) {
      setClientError(from.error);
      return;
    }
    await send(z.id, p, {
      method,
      ...(lookup ? { lookupNodeId: lookup } : {}),
      ...(simulate ? { simulate } : {}),
      ...(clientNet ? { clientNetwork: clientNet } : {}),
      ...(from.clientIp ? { clientIp: from.clientIp } : {}),
      ...(from.clientLocation ? { clientLocation: from.clientLocation } : {}),
    });
  };
  /** Runs one test; Send again repeats the last one and the cache tally counts it. */
  const send = async (zid: string, p: string, opts: RouteTestOptions) => {
    setBusy(true);
    setError(null);
    setLiveTrace(null);
    setLastReq({ zoneId: zid, path: p, opts });
    try {
      const res = await delivery.testRoute(zid, p, opts);
      setResult(res);
      setTally((t) => tallyAdd(t, `${zid} ${opts.method ?? "GET"} ${p}`, res, data.services.find((s) => s.id === res.service_id)));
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
        .testRoute(zone.id, slash(path), {
          traceOnly: true,
          ...(lid ? { lookupNodeId: lid } : {}),
          ...(simulate && scenario !== "lookup_offline" ? { simulate } : {}),
          ...(lastReq?.opts.clientNetwork ? { clientNetwork: lastReq.opts.clientNetwork } : {}),
          ...(lastReq?.opts.clientIp ? { clientIp: lastReq.opts.clientIp } : {}),
          ...(lastReq?.opts.clientLocation ? { clientLocation: lastReq.opts.clientLocation } : {}),
        })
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
  const zonesHref = `${ZONES}#zones`;

  return (
    <div className="stack wide">
      {data.loaded && data.zones.length === 0 ? (
        <Card title="URL tester" titleId="area-test">
          <Empty
            title="No zones to test"
            action={
              <a className="button" href={zonesHref} onClick={linkHandler(zonesHref)}>
                Create a zone
              </a>
            }
          >
            A test sends one request to a lookup server of a zone and follows its redirect.
          </Empty>
        </Card>
      ) : (
        <Card title="URL tester" titleId="area-test">
          <p className="muted dl-lede">
            One real {method} through a zone lookup and its redirect. Only this test passes the controller; client traffic goes from lookups straight to edges.
            Failure scenarios apply to this request only.
          </p>
          <form className="stack wide" onSubmit={run} aria-labelledby="area-test">
            <Field label="Request URL" error={urlError || fieldError(error, "path")}>
              {(p) => <input {...p} type="url" value={url} spellCheck={false} placeholder="http://zone.cdn.example.com/path/to/file" onChange={(e) => typeUrl(e.target.value)} />}
            </Field>
            <div className="dl-test-row dl-test-row-4">
              <Field label="Zone">
                {(p) => (
                  <Combobox
                    id={p.id}
                    value={zoneId}
                    onChange={(v) => pickZone(v)}
                    placeholder="Search zones…"
                    options={data.zones.map((z) => ({ value: z.id, label: zoneOptionLabel(z, labels.siteName), hint: data.serviceName(z.service_id) }))}
                  />
                )}
              </Field>
              {zone && svc?.origin.kind === "proxy" ? (
                <Field label="Path" hint="Proxy service: any path; edges fetch it from the origin or their cache.">
                  {(p) => <input {...p} value={path} spellCheck={false} onChange={(e) => setPath(e.target.value)} placeholder={`${svc.path_prefix}file`} />}
                </Field>
              ) : zone ? (
                <FilePicker key={zone.id} zone={zone} start={svc?.path_prefix ?? "/"} onPick={(p) => setPath(p)} />
              ) : (
                <Field label="File" hint="Choose a zone.">
                  {(p) => <input {...p} disabled placeholder="Search files…" />}
                </Field>
              )}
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
              <Field label="Client network" hint={CLIENT_NETWORKS.find((c) => c.value === clientNet)?.hint} error={fieldError(error, "client_network")}>
                {(p) => (
                  <select {...p} value={clientNet} onChange={(e) => setClientNet(e.target.value as ClientNetwork | "")}>
                    {CLIENT_NETWORKS.map((c) => (
                      <option key={c.value} value={c.value}>
                        {c.label}
                      </option>
                    ))}
                  </select>
                )}
              </Field>
              <button type="submit" className="primary dl-test-run" disabled={busy || (!zone && !url.trim())}>
                {busy ? "Testing…" : scenario ? "Run simulated test" : "Run test"}
              </button>
            </div>
            {isGlobal(zone) ? (
              <div className="dl-test-row dl-geo-row">
                <Field label="Client" hint={CLIENT_MODES.find((m) => m.value === client.mode)?.hint} error={clientError || undefined}>
                  {(p) => (
                    <select {...p} value={client.mode} onChange={(e) => editClient({ mode: e.target.value as ClientMode })}>
                      {CLIENT_MODES.map((m) => (
                        <option key={m.value} value={m.value}>
                          {m.label}
                        </option>
                      ))}
                    </select>
                  )}
                </Field>
                {client.mode === "ip" ? (
                  <Field label="Client IP address" hint="IPv4 or IPv6; a public address also tests as a public client." error={fieldError(error, "client_ip")}>
                    {(p) => <input {...p} value={client.ip} spellCheck={false} autoComplete="off" placeholder="203.0.113.5" onChange={(e) => editClient({ ip: e.target.value })} />}
                  </Field>
                ) : null}
                {client.mode === "location" ? (
                  <>
                    <Field label="City" hint="Fills the coordinates." error={fieldError(error, "client_location")}>
                      {(p) => (
                        <select
                          {...p}
                          value={cityAt(client.lat, client.lon)}
                          onChange={(e) => {
                            const c = CLIENT_CITIES.find((x) => x.id === e.target.value);
                            if (c) editClient({ lat: String(c.latitude), lon: String(c.longitude) });
                          }}
                        >
                          <option value="">Custom coordinates</option>
                          {CLIENT_CITIES.map((c) => (
                            <option key={c.id} value={c.id}>
                              {c.label}
                            </option>
                          ))}
                        </select>
                      )}
                    </Field>
                    <Field label="Latitude">
                      {(p) => <input {...p} type="number" min={-90} max={90} step="any" value={client.lat} placeholder="50.11" onChange={(e) => editClient({ lat: e.target.value })} />}
                    </Field>
                    <Field label="Longitude">
                      {(p) => <input {...p} type="number" min={-180} max={180} step="any" value={client.lon} placeholder="8.68" onChange={(e) => editClient({ lon: e.target.value })} />}
                    </Field>
                  </>
                ) : null}
              </div>
            ) : null}
            <details className="dl-more-options">
              <summary>More options</summary>
              <div className="form-grid">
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
                {scenario && scenario !== "site_unavailable" ? (
                  <Field
                    label={scenario === "lookup_offline" ? "Lookups to fail" : "Edges to fail"}
                    hint={failOptions.length ? "Empty: the one normally chosen." : "Run a normal test first to pick specific edges; empty: the one normally chosen."}
                  >
                    {(p) => <MultiPick id={p.id} label="nodes to fail" values={failNodes} onChange={setFailNodes} options={failOptions} />}
                  </Field>
                ) : null}
              </div>
            </details>
          </form>
          <InlineError error={error} />
        </Card>
      )}
      {result && lastReq && result.edge ? (
        <CacheSessionPanel t={tally} busy={busy} onSend={() => void send(lastReq.zoneId, lastReq.path, lastReq.opts)} onReset={() => setTally(emptyTally(tally.key))} />
      ) : null}
      {result ? (
        <Result
          r={result}
          labels={labels}
          live={live}
          onLive={setLive}
          liveTrace={liveTrace}
          liveErr={liveErr}
          lookupName={lookupName}
          zone={data.zones.find((z) => z.id === result.zone_id)}
          svc={data.services.find((s) => s.id === result.service_id)}
        />
      ) : null}
    </div>
  );
}

/** Browses the zone's files from a lookup's replica index. */
export function FilePicker({ zone, start, onPick }: { zone: ZoneRoute; start: string; onPick: (path: string) => void }) {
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
          placeholder={loading ? "Loading…" : `Search ${list?.entries.length ?? 0} files…`}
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

const strategyLabel = (s: string | undefined) => STRATEGIES.find((x) => x.value === s)?.label ?? (s || "—");

function Result({
  r,
  labels,
  live,
  onLive,
  liveTrace,
  liveErr,
  lookupName,
  zone,
  svc,
}: {
  r: RouteTest;
  labels: Labels;
  live: boolean;
  onLive: (v: boolean) => void;
  liveTrace: RouteTrace | null;
  liveErr: ApiError | null;
  lookupName: (id: string) => string;
  zone: ZoneRoute | undefined;
  svc?: DeliveryService;
}) {
  const o = outcomeText[r.outcome];
  const t = r.trace;
  const selected = t?.candidates.find((c) => c.selected);
  const scen = r.simulation ? SCENARIOS.find((s) => s.value === r.simulation!.scenario) : undefined;
  const liveSel = liveTrace?.candidates.find((c) => c.selected);
  const global = isGlobal(zone);
  // A global zone has no local site: every candidate counts.
  const local = (t?.candidates ?? []).filter((c) => global || !c.fallback);
  const localReady = local.filter((c) => c.eligible).length;
  const siteName = zone ? zoneScopeLabel(zone, labels.siteName) : labels.siteName(undefined);
  const inSites = global ? "the zone's sites" : siteName;
  const proxyOrigin = svc?.origin.kind === "proxy";
  const failed = r.simulation
    ? r.simulation.scenario === "site_unavailable"
      ? `Every edge of ${global ? "the nearest site" : siteName}`
      : (r.simulation.node_ids ?? []).map((id) => (r.simulation!.scenario === "lookup_offline" ? lookupName(id) : (t?.candidates.find((c) => c.node_id === id)?.host ?? id))).join(", ") || "The one normally chosen"
    : "";
  const lookupOk = !r.lookup.error && r.lookup.status !== undefined;
  const e = r.edge;
  const edgeOk = !!e && !e.error && e.status !== undefined && e.status < 400;
  const list = live && liveTrace ? liveTrace.candidates : (t?.candidates ?? []);

  return (
    <div className="stack wide route-result" aria-live="polite">
      <Card
        title="1 · Zone lookup"
        level={3}
        actions={
          <>
            <StatusBadge tone={o.tone}>{o.title}</StatusBadge>
            <StatusBadge tone={scen ? "warn" : "muted"}>{scen ? `Simulated: ${scen.label}` : "Normal"}</StatusBadge>
          </>
        }
      >
        <Facts
          rows={[
            { label: "Request", value: `${r.method} ${r.url}`, mono: true },
            { label: "Zone", value: zone ? `${siteName} · ${zone.hostname}` : "—" },
            zone && { label: "Lookup servers", value: zone.lookup_node_ids.map(lookupName).join(", ") || "None configured", tone: zone.lookup_node_ids.length ? undefined : "warn" },
            zone && { label: global ? "Fallback" : "Fallback zone", value: global ? "Every site, nearest first" : zone.fallback_site_id ? labels.siteName(zone.fallback_site_id) : "None" },
            r.client_network ? { label: "Client network", value: r.client_network === "public" ? "Public (internet): internal-only edges refused" : "Internal (private network)" } : null,
            r.skipped_lookups?.length ? { label: "Not answering", value: r.skipped_lookups.map(lookupName).join(", "), tone: "bad" as const } : null,
            {
              label: "Answered by",
              value: lookupOk ? (
                <>
                  {r.lookup.node_id ? (
                    <a href={nodePath(r.lookup.node_id)} onClick={linkHandler(nodePath(r.lookup.node_id))}>
                      {r.lookup.name || r.lookup.node_id}
                    </a>
                  ) : (
                    "Lookup"
                  )}
                  {r.lookup.address ? ` · ${r.lookup.address}` : ""} · {r.lookup.elapsed_ms} ms
                </>
              ) : (
                (r.lookup.error ?? "No lookup server reachable")
              ),
              tone: lookupOk ? undefined : "bad",
            },
            r.simulation && { label: "Failed for this request only", value: failed, tone: "warn" as const },
            t && { label: "Strategy", value: strategyLabel(t.strategy) },
            t && { label: proxyOrigin ? "Request path" : "Resolved file", value: t.key || "—", mono: true },
            t && {
              label: proxyOrigin ? `Edges ready in ${inSites} (proxy origin, no replica index)` : `File replicas in ${inSites}`,
              value: `${localReady} ready · ${local.length - localReady} not ready`,
              tone: localReady ? undefined : ("warn" as const),
            },
            t && { label: "Snapshot", value: `Revision ${t.snapshot_revision}` },
            { label: "Tested", value: new Date(r.tested_at).toLocaleTimeString() },
          ]}
        />
        {r.simulation ? <p className="muted small">Production traffic is unchanged.</p> : null}
      </Card>

      {t?.geo ? (
        <SiteDecision geo={t.geo} labels={labels} />
      ) : global && t ? (
        <Card title="Site decision" level={3}>
          <p className="muted">This lookup sent no site decision: it predates global zones (lookups need Eridian 1.1.11 or newer).</p>
        </Card>
      ) : null}

      <Card
        title="2 · Candidates"
        level={3}
        flush
        actions={
          t ? (
            <label className="check dl-live">
              <input type="checkbox" checked={live} onChange={(ev) => onLive(ev.target.checked)} />
              Live load · refresh every 3 s
            </label>
          ) : undefined
        }
      >
        {t ? (
          <>
            {live && liveTrace ? (
              <p className="small dl-live-note" role="status">
                Updated {new Date(liveTrace.time).toLocaleTimeString()}
                {liveSel && liveSel.node_id !== selected?.node_id ? <span className="tone-warn"> · Load shifted · Next request would go to {liveSel.host}</span> : null}
              </p>
            ) : null}
            {live && liveErr ? (
              <div className="ui-card-body">
                <InlineError error={liveErr} />
              </div>
            ) : null}
            <Candidates list={list} labels={labels} proxy={proxyOrigin} global={global || !!t.geo} />
          </>
        ) : (
          <div className="ui-card-body">
            <p className="muted">{r.lookup.address && !r.lookup.error ? "The lookup sent no trace (older version or unverified token)." : "No lookup answered, so no candidates were evaluated."}</p>
          </div>
        )}
      </Card>

      <Card
        title="3 · Lookup response"
        level={3}
        actions={
          r.lookup.status !== undefined ? (
            <StatusBadge tone={r.lookup.status === 307 ? "good" : "bad"}>
              {r.lookup.status} · {t?.message || (r.lookup.status === 307 ? "Temporary Redirect" : "No redirect")}
              {t?.fallback ? " · Fallback" : ""}
            </StatusBadge>
          ) : (
            <StatusBadge tone="bad">No response</StatusBadge>
          )
        }
      >
        <Facts
          rows={[
            t?.location ? { label: "Location", value: t.location, mono: true } : { label: "Redirect", value: "None issued", tone: "bad" as const },
            selected && {
              label: "Target",
              value: (
                <>
                  <a href={nodePath(selected.node_id)} onClick={linkHandler(nodePath(selected.node_id))}>
                    {selected.host}
                  </a>{" "}
                  · {labels.siteName(selected.site_id)}
                  {t?.fallback ? " (fallback zone)" : ""}
                </>
              ),
              tone: t?.fallback ? ("warn" as const) : undefined,
            },
            r.lookup.error ? { label: "Error", value: r.lookup.error, tone: "bad" as const } : null,
            ...Object.entries(r.lookup.headers ?? {})
              .filter(([k]) => k.toLowerCase() !== "location")
              .map(([k, v]) => ({ label: k, value: v, mono: true })),
          ]}
        />
      </Card>

      <Card
        title="4 · Final response"
        level={3}
        actions={
          e ? (
            <>
              <StatusBadge tone={edgeOk ? "good" : "bad"}>{e.status !== undefined ? `${e.status} · ${edgeOk ? "OK" : "Failed"}` : "No response"}</StatusBadge>
              <CacheBadge o={cacheOutcome(r, svc)} />
            </>
          ) : (
            <StatusBadge tone="muted">Not requested</StatusBadge>
          )
        }
      >
        {e ? (
          <>
            <pre className="dl-response" aria-label="Final response" tabIndex={0}>
              {[`${r.method} ${e.url}`, e.status !== undefined ? `HTTP ${e.status}` : "", ...Object.entries(e.headers ?? {}).map(([k, v]) => `${k}: ${v}`)].filter(Boolean).join("\n")}
            </pre>
            <Facts
              rows={[
                {
                  label: "Edge",
                  value: e.node_id ? (
                    <a href={nodePath(e.node_id)} onClick={linkHandler(nodePath(e.node_id))}>
                      {e.name || e.node_id}
                    </a>
                  ) : (
                    "—"
                  ),
                },
                { label: "Connected to", value: e.address || "—", mono: true },
                { label: "Time", value: `${e.elapsed_ms} ms` },
                { label: "Body", value: `${e.body_bytes.toLocaleString()} bytes${e.truncated ? " (truncated)" : ""}` },
                e.sha256 ? { label: "SHA-256", value: e.sha256, mono: true } : null,
                e.error ? { label: "Error", value: e.error, tone: "bad" as const } : null,
              ]}
            />
            {e.preview ? (
              <pre className="preview" aria-label="Response body preview" tabIndex={0}>
                {e.preview}
              </pre>
            ) : null}
          </>
        ) : (
          <p className="muted">
            {r.outcome === "lookup_unreachable" ? "No lookup answered, so no edge was asked." : `The lookup answered ${t?.status ?? r.lookup.status ?? "without a redirect"}; no edge was asked.`}
          </p>
        )}
      </Card>

      <Explanation r={r} labels={labels} lookupName={lookupName} />
    </div>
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
        text: `${STRATEGIES.find((s) => s.value === t.strategy)?.label ?? "The strategy"} picks ${sel.host}${
          t.geo ? ` in ${selectedSiteName(t.geo, labels.siteName) || labels.siteName(sel.site_id)} (${geoReasonText(t.geo)})` : t.fallback ? ` in fallback site ${labels.siteName(sel.site_id)}` : ""
        }; the client follows the 307.`,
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
  const clean = !r.simulation && r.outcome === "served";
  const summary = r.simulation
    ? recovered
      ? "Recovered without a client error · The failure is absorbed before the redirect."
      : "Not recoverable inside the zone · Clients get an error until the failure is fixed."
    : clean
      ? steps.some((s) => s.tone === "warn")
        ? "Served · Some edges were skipped before the redirect."
        : "No retry needed · First choice served the request."
      : "Not served.";
  return (
    <Card title="Retry explanation" level={3}>
      <p className={recovered || clean ? "muted" : "tone-bad"}>{summary}</p>
      <ol className="dl-steps">
        {steps.map((s, i) => (
          <li key={i} className={`tone-${s.tone}`}>
            {s.text}
          </li>
        ))}
      </ol>
    </Card>
  );
}

/** A global zone's site decision (contract v44): the client's location, every site by distance in the order tried, and why. */
function SiteDecision({ geo, labels }: { geo: GeoTrace; labels: Labels }) {
  const chosen = selectedSiteName(geo, labels.siteName);
  const at = geo.sites.findIndex((s) => s.selected || (!!geo.selected_site_id && s.site_id === geo.selected_site_id));
  return (
    <Card title="Site decision" level={3} actions={<StatusBadge tone={chosen ? "good" : "bad"}>{chosen ? `Chosen site: ${chosen}` : "No site can serve"}</StatusBadge>}>
      <Facts
        rows={[
          { label: "Chosen site", value: chosen || "None", tone: chosen ? undefined : "bad" },
          { label: "Reason", value: geoReasonText(geo) },
          { label: "Client location", value: clientLocationText(geo.client_location) },
          geo.database ? { label: "Database version", value: geo.database, mono: true } : null,
        ]}
      />
      <div className="table-wrap dl-geo-sites">
        <table className="table compact cand-table">
          <caption className="muted small">Sites in the order tried, by distance from {geo.client_location ? "the client" : "the lookup's site"}</caption>
          <thead>
            <tr>
              <th scope="col">Order</th>
              <th scope="col">Site</th>
              <th scope="col" className="num">
                Distance
              </th>
              <th scope="col">Result</th>
            </tr>
          </thead>
          <tbody>
            {geo.sites.map((s, i) => (
              <tr key={s.site_id} className={i === at ? "selected" : undefined}>
                <td data-label="Order">{i + 1}</td>
                <td data-label="Site">{s.name || labels.siteName(s.site_id)}</td>
                <td data-label="Distance" className="num">
                  {distanceText(s.distance_km)}
                </td>
                <td data-label="Result">
                  {i === at ? (
                    <StatusBadge tone="good">Selected</StatusBadge>
                  ) : at < 0 || i < at ? (
                    <StatusBadge tone="warn">No edge can serve</StatusBadge>
                  ) : (
                    <span className="muted">Not needed</span>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <p className="small geo-attr-line">
        <GeoAttribution />
      </p>
    </Card>
  );
}

/** Utilization 0-100 of an edge's last probe (rate / capacity). */
export function utilization(c: Pick<RouteCandidate, "bytes_per_second" | "capacity_bytes_per_second">): number | null {
  if (!c.capacity_bytes_per_second) return null;
  return Math.max(0, Math.min(100, Math.round(((c.bytes_per_second ?? 0) * 100) / c.capacity_bytes_per_second)));
}

const order = (c: RouteCandidate) => (c.selected ? 0 : c.eligible ? 1 : c.reason === "fallback_not_needed" ? 3 : 2);

/** Shown in replica-index columns for proxy routes: lookup consults no replica index there. */
export const PROXY_NA = "n/a (proxy)";

/** "Holds file" cell text; proxy routes have no replica index, so the lookup's holds_file=true is not meaningful. */
export function holdsFileText(c: Pick<RouteCandidate, "holds_file">, proxy: boolean): string {
  if (proxy) return PROXY_NA;
  return c.holds_file ? "Yes" : "No";
}

/** global: a global zone's candidates (contract v44) have no fallback site; later sites are simply not needed. */
function Candidates({ list, labels, proxy = false, global = false }: { list: RouteCandidate[]; labels: Labels; proxy?: boolean; global?: boolean }) {
  if (list.length === 0)
    return (
      <div className="ui-card-body">
        <p className="tone-warn">The route has no candidate edges.</p>
      </div>
    );
  const sorted = [...list].sort((a, b) => order(a) - order(b) || a.host.localeCompare(b.host));
  const eligible = list.filter((c) => c.eligible).length;
  const rejected = list.length - eligible;
  return (
    <>
      <p className="dl-counts">
        <b className="tone-good">{eligible} eligible</b>
        <b className={rejected ? "tone-warn" : "tone-muted"}>{rejected} rejected or not consulted</b>
      </p>
      <div className="table-wrap">
        <table className="table cand-table">
          <caption className="visually-hidden">Candidate edges ({list.length})</caption>
          <thead>
            <tr>
              <th scope="col">Server</th>
              <th scope="col">Site</th>
              <th scope="col">Decision</th>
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
                  <td data-label="Server">
                    <a className="mono" href={nodePath(c.node_id)} onClick={linkHandler(nodePath(c.node_id))}>
                      {c.host}
                    </a>
                  </td>
                  <td data-label="Site">
                    {labels.siteName(c.site_id)}
                    {c.fallback && !global ? <span className="muted small"> (fallback)</span> : null}
                  </td>
                  <td data-label="Decision">
                    {c.selected ? (
                      <b className="tone-good">Selected</b>
                    ) : c.eligible ? (
                      <span className="tone-good">Eligible</span>
                    ) : c.reason === "fallback_not_needed" ? (
                      <span className="muted">Not consulted · {global ? "A nearer site serves" : rejectText[c.reason]}</span>
                    ) : (
                      <span className={c.simulated ? "tone-bad" : "tone-warn"}>
                        {c.simulated ? "Simulated failure" : "Rejected"}
                        {c.reason ? ` · ${rejectText[c.reason] ?? c.reason}` : ""}
                        {c.detail ? <span className="muted small"> · {c.detail}</span> : null}
                      </span>
                    )}
                  </td>
                  <td data-label="Holds file">{holdsFileText(c, proxy)}</td>
                  <td data-label="Index age">{proxy ? PROXY_NA : age(c.index_age_ms)}</td>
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
                        {c.in_flight ?? 0} in flight · {formatRate(c.bytes_per_second)}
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
    </>
  );
}
