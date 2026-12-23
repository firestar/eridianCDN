// Traffic replay (card PG1): replays a burst of zone requests through a
// lookup's real edge selection on live edge health and replica indexes,
// under the zone's strategy or several strategies side by side, with edges
// drained for the preview only. Step or play the burst to watch each
// decision and the per-edge shares build up; "Why this edge" shows the
// scores the strategy compared. The lookup computes on a private copy of
// its balancing state: nothing reaches an edge and no counter moves.

import { useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import type { ApiError } from "../api/client";
import { Combobox } from "../components/Combobox";
import type { Labels } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { Card } from "../ui";
import { CLIENT_NETWORKS, delivery, STRATEGIES, type ClientNetwork, type RoutingStrategy, type ZoneRoute } from "./api";
import type { DeliveryData } from "./DeliveryPage";
import { MultiPick } from "./MultiPick";
import {
  BURST_SIZES,
  BURSTS,
  burstFor,
  burstHint,
  candidateText,
  makeBurst,
  MAX_PREVIEW_PATHS,
  metricBar,
  parsePaths,
  pathsError,
  previewEdges,
  previewRoute,
  strategyLabel,
  tally,
  whyText,
  type BurstKind,
  type EdgeRef,
  type RoutePreview,
  type RoutePreviewRun,
} from "./routePreview";
import "./routePreview.css";
import { requestPath } from "./RouteTest";
import { useLookups } from "./Zones";
import { lookupSiteOf, zoneOptionLabel } from "./zoneModel";

/** Toggle buttons up to this many edges; a searchable picker beyond. */
const TOGGLE_EDGES = 8;
const PLAY_MS = 450;

type Compare = "" | RoutingStrategy | "all";

/** Up to 40 files of the zone from a lookup's replica index (start dir, then a few subdirectories). */
async function zoneFiles(zone: ZoneRoute, start: string, signal: AbortSignal): Promise<string[]> {
  const dir = start.endsWith("/") ? start : `${start}/`;
  const root = await delivery.files(zone.id, dir, signal);
  const files = root.entries.filter((e) => !e.dir).map((e) => e.path);
  for (const d of root.entries.filter((e) => e.dir).slice(0, 4)) {
    if (files.length >= 40) break;
    try {
      const sub = await delivery.files(zone.id, d.path, signal);
      files.push(...sub.entries.filter((e) => !e.dir).map((e) => e.path));
    } catch {
      // A subdirectory that fails to list only narrows the choice.
    }
  }
  return files.slice(0, 40);
}

export function RoutePreviewView({ labels, data, initialZone }: { labels: Labels; data: DeliveryData; initialZone: string }) {
  const [zoneId, setZoneId] = useState(initialZone);
  const [lookup, setLookup] = useState("");
  const [clientNet, setClientNet] = useState<ClientNetwork | "">("");
  const [burst, setBurst] = useState<BurstKind>("hot");
  const [size, setSize] = useState<number>(25);
  const [custom, setCustom] = useState("");
  const [compare, setCompare] = useState<Compare>("all");
  const [drained, setDrained] = useState<string[]>([]);
  const [files, setFiles] = useState<string[] | null>(null);
  const [filesErr, setFilesErr] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [customErr, setCustomErr] = useState("");
  const [result, setResult] = useState<RoutePreview | null>(null);
  const [paths, setPaths] = useState<string[]>([]);
  const [step, setStep] = useState(0);
  const [playing, setPlaying] = useState(false);
  const [focus, setFocus] = useState(0);
  const seq = useRef(0);

  useEffect(() => {
    if (initialZone) setZoneId(initialZone);
  }, [initialZone]);
  useEffect(() => {
    if (!zoneId && data.zones.length) setZoneId(data.zones[0]!.id);
  }, [zoneId, data.zones]);
  const zone = data.zones.find((z) => z.id === zoneId);
  const svc = data.services.find((s) => s.id === zone?.service_id);
  const start = svc?.path_prefix ?? "/";
  // A proxy zone never lists files: it replays the paths the operator enters.
  const proxy = svc?.origin.kind === "proxy";
  const kind = burstFor(proxy, burst);
  const lookups = useLookups(lookupSiteOf(zone));
  const lookupName = (id: string) => lookups.nodes.find((f) => f.node.id === id)?.node.name ?? id;

  useEffect(() => {
    setFiles(null);
    setFilesErr(null);
    if (!zone || proxy) return;
    const ctl = new AbortController();
    zoneFiles(zone, start, ctl.signal).then(
      (f) => setFiles(f),
      (e: unknown) => {
        if (!ctl.signal.aborted) {
          setFiles([]);
          setFilesErr(toApiError(e));
        }
      },
    );
    return () => ctl.abort();
  }, [zone?.id, start, proxy]); // eslint-disable-line react-hooks/exhaustive-deps

  const pickZone = (id: string) => {
    if (id === zoneId) return;
    setZoneId(id);
    setLookup("");
    setDrained([]);
    setResult(null);
    setPlaying(false);
    setStep(0);
  };

  const strategies = (): { strategy?: RoutingStrategy; strategies?: RoutingStrategy[] } =>
    compare === "all" ? { strategies: STRATEGIES.map((s) => s.value) } : compare ? { strategy: compare } : {};

  const run = async (ps: string[], drain: string[], keepStep: boolean) => {
    if (!zone) return;
    const my = ++seq.current;
    setBusy(true);
    setError(null);
    try {
      const res = await previewRoute(zone.id, {
        paths: ps,
        ...strategies(),
        ...(drain.length ? { drained_node_ids: drain } : {}),
        ...(lookup ? { lookup_node_id: lookup } : {}),
        ...(clientNet ? { client_network: clientNet } : {}),
      });
      if (my !== seq.current) return;
      setResult(res);
      setPaths(ps);
      setFocus((f) => Math.min(f, res.runs.length - 1));
      setStep((s) => (keepStep ? Math.min(s, ps.length) : 0));
      if (!keepStep) setPlaying(false);
    } catch (e) {
      if (my !== seq.current) return;
      setError(toApiError(e));
      if (!keepStep) setResult(null);
    } finally {
      if (my === seq.current) setBusy(false);
    }
  };

  const submit = (e?: FormEvent) => {
    e?.preventDefault();
    let ps: string[];
    if (kind === "custom") {
      ps = parsePaths(custom);
      const err = pathsError(ps);
      setCustomErr(err);
      if (err) return;
    } else {
      ps = makeBurst(kind, (files ?? []).map(requestPath), size, Date.now() % 100000);
      if (!ps.length) return;
    }
    void run(ps, drained, false);
  };

  const toggleDrain = (ids: string[]) => {
    setDrained(ids);
    if (result && paths.length) void run(paths, ids, true);
  };

  // Playback: one request per tick until the end.
  const total = result ? paths.length : 0;
  useEffect(() => {
    if (!playing) return;
    if (step >= total) {
      setPlaying(false);
      return;
    }
    const t = setTimeout(() => setStep((s) => Math.min(total, s + 1)), PLAY_MS);
    return () => clearTimeout(t);
  }, [playing, step, total]);

  const edges = useMemo(() => (result ? previewEdges(result) : []), [result]);
  const noFiles = kind !== "custom" && files !== null && files.length === 0;
  const kindHint = burstHint(proxy, burst);
  const compareLabel = zone ? `Zone strategy (${strategyLabel(zone.strategy)})` : "Zone strategy";

  if (data.loaded && data.zones.length === 0) return null;
  return (
    <div className="stack wide">
      <Card title="Traffic replay" titleId="area-route-preview">
        <p className="muted dl-lede">
          Replays a burst of requests through a lookup's real edge selection on its live edge health and replica index. Compare strategies and drain edges
          for the preview only: nothing reaches an edge and no balancing counter moves.
        </p>
        <form className="stack wide" onSubmit={submit} aria-labelledby="area-route-preview">
          <div className="rp-controls">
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
            <Field label="Burst" hint={kindHint}>
              {(p) => (
                <select {...p} value={kind} disabled={proxy} onChange={(e) => setBurst(e.target.value as BurstKind)}>
                  {BURSTS.map((b) => (
                    <option key={b.value} value={b.value}>
                      {b.label}
                    </option>
                  ))}
                </select>
              )}
            </Field>
            {kind !== "custom" ? (
              <Field
                label="Requests"
                hint={files === null ? "Reading the zone's files…" : files.length ? `${files.length} files from the lookup's replica index.` : undefined}
                error={noFiles ? (filesErr ? `Files unavailable: ${filesErr.message}` : "The zone lists no files yet; use custom paths.") : undefined}
              >
                {(p) => (
                  <select {...p} value={size} onChange={(e) => setSize(Number(e.target.value))}>
                    {BURST_SIZES.map((n) => (
                      <option key={n} value={n}>
                        {n} requests
                      </option>
                    ))}
                  </select>
                )}
              </Field>
            ) : null}
            <Field label="Strategy" error={fieldError(error, "strategy") ?? fieldError(error, "strategies")}>
              {(p) => (
                <select {...p} value={compare} onChange={(e) => setCompare(e.target.value as Compare)}>
                  <option value="all">Compare all strategies</option>
                  <option value="">{compareLabel}</option>
                  {STRATEGIES.map((s) => (
                    <option key={s.value} value={s.value}>
                      {s.label}
                    </option>
                  ))}
                </select>
              )}
            </Field>
            <Field label="Lookup host" error={fieldError(error, "lookup_node_id")}>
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
          </div>
          {kind === "custom" ? (
            <Field label="Request paths" hint={`One per line, at most ${MAX_PREVIEW_PATHS}. Replayed in order.`} error={customErr || fieldError(error, "paths")}>
              {(p) => (
                <textarea
                  {...p}
                  rows={5}
                  spellCheck={false}
                  value={custom}
                  placeholder={`${start}index.html\n${start}assets/app.css`}
                  onChange={(e) => {
                    setCustom(e.target.value);
                    setCustomErr("");
                  }}
                />
              )}
            </Field>
          ) : null}
          <div>
            <button type="submit" className="primary" disabled={busy || !zone || (kind !== "custom" && (files === null || noFiles))}>
              {busy && !result ? "Replaying…" : "Replay burst"}
            </button>
          </div>
        </form>
        <InlineError error={error} />
      </Card>
      {result && zone ? (
        <Replay
          key={result.zone_id}
          result={result}
          paths={paths}
          step={step}
          setStep={setStep}
          playing={playing}
          setPlaying={setPlaying}
          edges={edges}
          drained={drained}
          onDrain={toggleDrain}
          busy={busy}
          labels={labels}
          focus={focus}
          setFocus={setFocus}
        />
      ) : null}
    </div>
  );
}

function Replay({
  result,
  paths,
  step,
  setStep,
  playing,
  setPlaying,
  edges,
  drained,
  onDrain,
  busy,
  labels,
  focus,
  setFocus,
}: {
  result: RoutePreview;
  paths: string[];
  step: number;
  setStep: (n: number | ((n: number) => number)) => void;
  playing: boolean;
  setPlaying: (b: boolean) => void;
  edges: EdgeRef[];
  drained: string[];
  onDrain: (ids: string[]) => void;
  busy: boolean;
  labels: Labels;
  focus: number;
  setFocus: (n: number) => void;
}) {
  const total = paths.length;
  const cur = step - 1; // index of the request last replayed
  const edgeLabel = (e: EdgeRef) => `${e.host} · ${labels.siteName(e.site_id)}${e.fallback ? " (fallback)" : ""}`;
  const toggle = (id: string) => onDrain(drained.includes(id) ? drained.filter((x) => x !== id) : [...drained, id]);
  const focused = result.runs[Math.min(focus, result.runs.length - 1)];
  return (
    <Card
      title={`Replay · ${total} request${total === 1 ? "" : "s"}`}
      meta={`lookup ${result.lookup_name ?? result.lookup_node_id} · snapshot ${result.snapshot_revision}`}
      className="rp-result"
    >
      <div className="rp-player" role="group" aria-label="Replay controls">
        <button type="button" onClick={() => (setPlaying(false), setStep(0))} disabled={step === 0}>
          Reset
        </button>
        <button type="button" onClick={() => (setPlaying(false), setStep((s) => Math.max(0, s - 1)))} disabled={step === 0}>
          Back
        </button>
        <button
          type="button"
          className="primary"
          aria-pressed={playing}
          onClick={() => {
            if (!playing && step >= total) setStep(0);
            setPlaying(!playing);
          }}
        >
          {playing ? "Pause" : step >= total ? "Replay" : "Play"}
        </button>
        <button type="button" onClick={() => (setPlaying(false), setStep((s) => Math.min(total, s + 1)))} disabled={step >= total}>
          Step
        </button>
        <button type="button" onClick={() => (setPlaying(false), setStep(total))} disabled={step >= total}>
          End
        </button>
        <label className="rp-scrub">
          <span className="visually-hidden">Request</span>
          <input type="range" min={0} max={total} value={step} onChange={(e) => (setPlaying(false), setStep(Number(e.target.value)))} aria-valuetext={`${step} of ${total} requests`} />
        </label>
        <span className="rp-pos" aria-live={playing ? "off" : "polite"}>
          {step === 0 ? `0 of ${total}: press Play or Step` : `Request ${step} of ${total}: `}
          {step > 0 ? <code>{paths[cur]}</code> : null}
        </span>
      </div>

      <section className="rp-drain" aria-labelledby="rp-drain-h">
        <h3 id="rp-drain-h">Drain for this preview</h3>
        {edges.length === 0 ? (
          <p className="muted">The zone has no candidate edges.</p>
        ) : edges.length <= TOGGLE_EDGES ? (
          <ul className="rp-toggles">
            {edges.map((e) => (
              <li key={e.node_id}>
                <button type="button" aria-pressed={drained.includes(e.node_id)} onClick={() => toggle(e.node_id)} disabled={busy}>
                  {drained.includes(e.node_id) ? "Drained · " : ""}
                  {edgeLabel(e)}
                </button>
              </li>
            ))}
          </ul>
        ) : (
          <Field label="Edges to drain" hint="Search by host; drained edges are rejected as draining in this preview only.">
            {(p) => <MultiPick id={p.id} label="drained edges" values={drained} onChange={onDrain} options={edges.map((e) => ({ value: e.node_id, label: e.host, hint: labels.siteName(e.site_id) }))} />}
          </Field>
        )}
        {busy ? <p className="muted small" role="status">Recomputing…</p> : null}
      </section>

      <div className="rp-compare">
        {result.runs.map((r, i) => (
          <RunColumn key={r.strategy} run={r} step={step} edges={edges} drained={drained} zoneStrategy={result.route_strategy} focused={i === focus} onFocus={() => setFocus(i)} />
        ))}
      </div>
      {result.candidates_truncated ? <p className="tone-warn small">Candidate details were cut short for the largest bursts; selections are complete.</p> : null}

      {focused ? (
        <section className="rp-why" aria-labelledby="rp-why-h">
          <div className="rp-why-head">
            <h3 id="rp-why-h">Why this edge</h3>
            {result.runs.length > 1 ? (
              <Field label="Strategy">
                {(p) => (
                  <select {...p} value={focus} onChange={(e) => setFocus(Number(e.target.value))}>
                    {result.runs.map((r, i) => (
                      <option key={r.strategy} value={i}>
                        {strategyLabel(r.strategy)}
                      </option>
                    ))}
                  </select>
                )}
              </Field>
            ) : null}
          </div>
          {cur < 0 ? <p className="muted">Step or play the burst to see each decision.</p> : <Why run={focused} i={cur} labels={labels} />}
        </section>
      ) : null}
    </Card>
  );
}

function RunColumn({
  run,
  step,
  edges,
  drained,
  zoneStrategy,
  focused,
  onFocus,
}: {
  run: RoutePreviewRun;
  step: number;
  edges: EdgeRef[];
  drained: string[];
  zoneStrategy: RoutingStrategy | undefined;
  focused: boolean;
  onFocus: () => void;
}) {
  const t = tally(run, step);
  const st = step > 0 ? run.steps[step - 1] : undefined;
  const sel = st?.candidates.find((c) => c.selected);
  const shown = edges.filter((e) => (t.counts[e.node_id] ?? 0) > 0 || !e.fallback || drained.includes(e.node_id));
  return (
    <section className={`rp-run${focused ? " focused" : ""}`} aria-label={`${strategyLabel(run.strategy)} replay`}>
      <header>
        <h4>{strategyLabel(run.strategy)}</h4>
        {run.strategy === zoneStrategy ? <span className="badge">zone strategy</span> : null}
      </header>
      <p className="rp-now">
        {!st ? (
          <span className="muted">Waiting for the first request</span>
        ) : st.selected_node_id ? (
          <>
            → <b>{sel?.host ?? st.selected_node_id}</b>
            {st.fallback ? <span className="muted small"> (fallback)</span> : null}
          </>
        ) : (
          <span className="tone-bad">
            HTTP {st.status}
            {st.message ? ` · ${st.message}` : ""}
          </span>
        )}
      </p>
      <ul className="rp-bars" aria-label={`${strategyLabel(run.strategy)} share per edge`}>
        {shown.map((e) => {
          const n = t.counts[e.node_id] ?? 0;
          const share = step ? n / step : 0;
          const isCur = st?.selected_node_id === e.node_id;
          return (
            <li key={e.node_id} className={isCur ? "current" : undefined}>
              <span className="rp-host mono">
                {e.host}
                {drained.includes(e.node_id) ? <span className="muted small"> · drained</span> : null}
              </span>
              <span className="rp-bar" aria-hidden="true">
                <span style={{ width: `${Math.round(share * 100)}%` }} />
              </span>
              <span className="rp-count">
                {n} · {Math.round(share * 100)}%
              </span>
            </li>
          );
        })}
        {t.unrouted ? (
          <li className="unrouted">
            <span className="rp-host">No edge (error)</span>
            <span className="rp-bar" aria-hidden="true">
              <span style={{ width: `${Math.round((t.unrouted / Math.max(1, step)) * 100)}%` }} />
            </span>
            <span className="rp-count">
              {t.unrouted} · {Math.round((t.unrouted / Math.max(1, step)) * 100)}%
            </span>
          </li>
        ) : null}
      </ul>
      <button type="button" className="link-btn small" onClick={onFocus} aria-pressed={focused}>
        {focused ? "Explained below" : "Explain this strategy"}
      </button>
    </section>
  );
}

function Why({ run, i, labels }: { run: RoutePreviewRun; i: number; labels: Labels }) {
  const st = run.steps[i];
  if (!st) return null;
  const metrics = st.candidates.flatMap((c) => (c.metrics ? [c.metrics] : []));
  const order = (c: (typeof st.candidates)[number]) => (c.selected ? 0 : c.eligible ? 1 : 2);
  const rows = [...st.candidates].sort((a, b) => order(a) - order(b) || a.host.localeCompare(b.host));
  return (
    <>
      <p className={st.selected_node_id ? "" : "tone-bad"}>
        <code>{st.path}</code>
        {st.key ? <span className="muted small"> → file {st.key}</span> : null}
        <br />
        {whyText(run, i)}
      </p>
      {rows.length ? (
        <div className="table-wrap">
          <table className="table cand-table rp-table">
            <caption className="visually-hidden">
              Candidates for request {i + 1} under {strategyLabel(run.strategy)}
            </caption>
            <thead>
              <tr>
                <th scope="col">Edge</th>
                <th scope="col">Site</th>
                <th scope="col">Decision</th>
                <th scope="col">Compared value</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((c) => (
                <tr key={`${c.node_id}-${c.fallback ? "f" : "l"}`} className={c.selected ? "selected" : undefined}>
                  <td data-label="Edge" className="mono">
                    {c.host}
                  </td>
                  <td data-label="Site">
                    {labels.siteName(c.site_id)}
                    {c.fallback ? <span className="muted small"> (fallback)</span> : null}
                  </td>
                  <td data-label="Decision">
                    {c.selected ? (
                      <b className="tone-good">Selected</b>
                    ) : c.eligible ? (
                      <span>Eligible</span>
                    ) : c.reason === "fallback_not_needed" ? (
                      <span className="muted">Not consulted</span>
                    ) : (
                      <span className={c.drained ? "tone-bad" : "tone-warn"}>{c.drained ? "Drained (preview)" : "Rejected"}</span>
                    )}
                  </td>
                  <td data-label="Compared value">
                    {c.metrics ? (
                      <span className="rp-metric">
                        <span className="rp-bar" aria-hidden="true">
                          <span style={{ width: `${Math.round(metricBar(run.strategy, c.metrics, metrics) * 100)}%` }} />
                        </span>
                        <span>{candidateText(run, i, c)}</span>
                      </span>
                    ) : (
                      <span className="muted">{candidateText(run, i, c)}</span>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : null}
    </>
  );
}
