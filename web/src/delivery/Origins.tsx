// Origins (cards 26, 29): where each service's content comes from — share
// folder or proxy endpoints in fallback order with health checks and the
// edge cache policy — and scoped cache purges. Origin changes are made
// through a draft (Change… on Services) so they roll out in stages.

import { useEffect, useState, type FormEvent } from "react";
import { can } from "../access";
import type { ApiError } from "../api/client";
import type { Session } from "../api/types";
import { Combobox } from "../components/Combobox";
import { Empty } from "../components/States";
import { when, type Labels } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { linkHandler } from "../router";
import {
  delivery,
  splitList,
  type CachePurge,
  type CachePurgePreview,
  type CachePurgeRequest,
  type DeliveryService,
  type ServiceCache,
  type ZoneRoute,
} from "./api";
import { syncSummary } from "./cacheSync";
import { shareSummary } from "./cacheShare";
import { zoneTestHref } from "./serviceModel";
import type { DeliveryData } from "./DeliveryPage";
import { OriginCredentialsPanel } from "./OriginCredentials";
import { useEdges } from "./ServiceForm";

export function OriginsView({ session, labels, data }: { session: Session; labels: Labels; data: DeliveryData }) {
  const edit = can(session, "service.edit");
  const [svc, setSvc] = useState("");
  useEffect(() => {
    if (!svc && data.services.length) setSvc(data.services[0]!.id);
  }, [svc, data.services]);
  const s = data.services.find((x) => x.id === svc);
  // Origin credential edges and import candidates by server name (ST3 follow-up).
  const edges = useEdges();
  const nodeName = (id: string) => edges.nodes.find((n) => n.node.id === id)?.node.name ?? id;
  const proxies = data.services.filter((x) => x.origin.kind === "proxy").length;
  return (
    <div className="stack wide">
      <h2 id="area-origins" tabIndex={-1}>
        Origins
      </h2>
      <p className="muted">
        {data.services.length - proxies} share and {proxies} proxy service(s). Edges use the first healthy endpoint of a proxy service and fall
        back in order. Change an origin with Change… on the service; it rolls out in stages.
      </p>
      {data.loaded && data.services.length === 0 ? <Empty title="No services">Publish a service first.</Empty> : null}
      {data.services.length ? (
        <section className="panel stack wide" aria-labelledby="origin-h">
          <h3 id="origin-h">Service origin</h3>
          <Field label="Service">
            {(p) => (
              <Combobox
                id={p.id}
                value={svc}
                onChange={setSvc}
                placeholder="Search services…"
                options={data.services.map((x) => ({ value: x.id, label: x.name, hint: `${x.origin.kind === "proxy" ? "proxy" : "share"} · ${x.domains.join(", ")}` }))}
              />
            )}
          </Field>
          {s ? <OriginDetail s={s} labels={labels} /> : null}
          {s && s.origin.kind === "proxy" ? <Purges key={s.id} s={s} edit={!!edit} zones={data.zones} /> : null}
          {s && s.origin.kind !== "proxy" ? (
            <p className="muted small" data-testid="share-purge-note">
              Cache purges do not apply: edges serve this service from their local share copy and keep no cache, so a changed file is served as
              soon as it replicates.
            </p>
          ) : null}
        </section>
      ) : null}
      {can(session, "cluster.read") ? <OriginCredentialsPanel edit={!!can(session, "cluster.edit")} nodeName={nodeName} /> : null}
    </div>
  );
}

function OriginDetail({ s, labels }: { s: DeliveryService; labels: Labels }) {
  const o = s.origin;
  if (o.kind !== "proxy") {
    return (
      <dl className="kv compact">
        <div>
          <dt>Type</dt>
          <dd>Share folder</dd>
        </div>
        <div>
          <dt>Share</dt>
          <dd>{o.share_id ? labels.shareName(o.share_id) : "—"}</dd>
        </div>
        <div>
          <dt>Subfolder</dt>
          <dd className="mono">{o.path || "(whole share)"}</dd>
        </div>
        <div>
          <dt>Index document</dt>
          <dd className="mono">{s.index_document || "none (directories 404)"}</dd>
        </div>
      </dl>
    );
  }
  const hc = o.health_check;
  const c = s.cache;
  return (
    <div className="stack">
      <div className="table-wrap">
        <table className="table">
          <caption className="muted small">Endpoints in fallback order</caption>
          <thead>
            <tr>
              <th scope="col">#</th>
              <th scope="col">Name</th>
              <th scope="col">Type</th>
              <th scope="col">Address</th>
              <th scope="col">Credential</th>
              <th scope="col">Timeout</th>
            </tr>
          </thead>
          <tbody>
            {(o.endpoints ?? []).map((e, i) => (
              <tr key={e.name}>
                <td>{i === 0 ? "1 (primary)" : `${i + 1} (fallback)`}</td>
                <td className="mono nowrap">{e.name}</td>
                <td>{e.kind === "object" ? "Object storage" : "Upstream"}</td>
                <td className="mono small break">
                  {e.url}
                  {e.kind === "object" ? ` · bucket ${e.bucket ?? ""}${e.key_prefix ? `/${e.key_prefix}` : ""} · ${e.region || "us-east-1"}` : e.host_header ? ` · Host ${e.host_header}` : ""}
                </td>
                <td className="mono small">{e.kind === "object" ? e.credential_ref || "anonymous" : "—"}</td>
                <td>{e.timeout_seconds ?? 30}s</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <dl className="kv compact">
        <div>
          <dt>Health check</dt>
          <dd>
            {hc?.path
              ? `GET ${hc.path} every ${hc.interval_seconds ?? 10}s, timeout ${hc.timeout_seconds ?? 5}s, down after ${hc.unhealthy_threshold ?? 3}, up after ${hc.healthy_threshold ?? 2}`
              : `Passive: ${hc?.unhealthy_threshold ?? 3} failed requests mark an endpoint down`}
          </dd>
        </div>
        <div>
          <dt>Edge cache</dt>
          <dd>
            {c
              ? `TTL ${c.default_ttl_seconds}s (max ${c.max_ttl_seconds}s)${c.override_origin ? ", origin max-age ignored" : ""}${c.stale_while_revalidate_seconds ? `, stale-while-revalidate ${c.stale_while_revalidate_seconds}s` : ""}${c.stale_if_error_seconds ? `, stale-if-error ${c.stale_if_error_seconds}s` : ""}`
              : "Not cached"}
          </dd>
        </div>
        {c ? (
          <div>
            <dt>Cache key</dt>
            <dd>
              query {c.query}
              {c.query === "allowlist" ? ` (${(c.query_params ?? []).join(", ")})` : ""}
              {c.key_headers?.length ? ` · headers ${c.key_headers.join(", ")}` : ""} · objects up to {c.max_object_bytes} bytes
            </dd>
          </div>
        ) : null}
        {c ? (
          <div>
            <dt>Cache sync</dt>
            <dd>{syncSummary(c)}</dd>
          </div>
        ) : null}
        {c ? (
          <div>
            <dt>Cache to share</dt>
            <dd>{shareSummary(c, labels.shareName)}</dd>
          </div>
        ) : null}
      </dl>
    </div>
  );
}

/** What a purge request covers, as one line. */
export function purgeScopeText(p: { all?: boolean; paths?: string[]; prefixes?: string[] }): string {
  return p.all ? "everything" : [...(p.paths ?? []), ...(p.prefixes ?? []).map((x) => `${x}*`)].join(", ");
}

const scopeLabel: Record<CachePurgePreview["scope"], string> = {
  all: "Everything",
  paths: "Exact paths (every query variant)",
  prefixes: "Path prefixes",
  mixed: "Paths and prefixes",
};

/**
 * Cache purges (cards 26, PG4): Preview runs the controller's dry run
 * (POST .../purges?dry_run=1, nothing recorded) and shows what is affected
 * and the next sequence; Confirm purge then sends the same request.
 */
export function Purges({ s, edit, zones = [] }: { s: DeliveryService; edit: boolean; zones?: ZoneRoute[] }) {
  const [cache, setCache] = useState<ServiceCache | null>(null);
  const [mode, setMode] = useState<"paths" | "prefixes" | "all">("paths");
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [done, setDone] = useState<CachePurge | null>(null);
  const [preview, setPreview] = useState<{ req: CachePurgeRequest; p: CachePurgePreview } | null>(null);
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    const ctl = new AbortController();
    delivery.purges(s.id, ctl.signal).then(
      (c) => !ctl.signal.aborted && setCache(c),
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [s.id, nonce]);
  // Any edit of the form invalidates a shown preview.
  useEffect(() => setPreview(null), [mode, text]);
  const request = (): CachePurgeRequest => {
    const list = splitList(text);
    return mode === "all" ? { all: true } : mode === "paths" ? { paths: list } : { prefixes: list };
  };
  const act = async (fn: () => Promise<void>) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const submit = (e: FormEvent) => {
    e.preventDefault();
    setDone(null);
    const req = request();
    void act(async () => setPreview({ req, p: await delivery.purgePreview(s.id, req) }));
  };
  const confirm = () =>
    preview &&
    act(async () => {
      const p = await delivery.purge(s.id, preview.req);
      setDone(p);
      setPreview(null);
      setText("");
      setNonce((n) => n + 1);
    });
  const zone = zones.find((z) => z.service_id === s.id);
  const retest = done && zone ? zoneTestHref(zone.id, done.paths?.[0] ?? done.prefixes?.[0] ?? s.path_prefix) : "";
  return (
    <div className="stack">
      <h4>Cache purges</h4>
      {!s.cache ? <p className="muted small">This service does not cache (every answer is X-Cache BYPASS); purges have nothing to drop.</p> : null}
      {edit ? (
        <form className="form-grid" onSubmit={submit} aria-label={`Purge cache of ${s.name}`}>
          <Field label="Scope">
            {(p) => (
              <select {...p} value={mode} onChange={(e) => setMode(e.target.value as typeof mode)}>
                <option value="paths">Exact paths (every query variant)</option>
                <option value="prefixes">Path prefixes</option>
                <option value="all">Everything</option>
              </select>
            )}
          </Field>
          {mode !== "all" ? (
            <Field label={mode === "paths" ? "Paths" : "Prefixes"} hint={`Request paths including ${s.path_prefix}, comma or space separated.`} error={fieldError(error, mode)}>
              {(p) => <input {...p} value={text} spellCheck={false} placeholder={`${s.path_prefix}img/logo.png`} onChange={(e) => setText(e.target.value)} />}
            </Field>
          ) : null}
          <div className="form-actions">
            <button type="submit" disabled={busy || (mode !== "all" && !splitList(text).length)}>
              {busy && !preview ? "Checking…" : "Preview purge"}
            </button>
          </div>
        </form>
      ) : null}
      {preview ? (
        <section className="panel stack" aria-labelledby="purge-preview-h" data-testid="purge-preview">
          <h5 id="purge-preview-h">{preview.p.applies ? `Purge ${preview.p.next_seq} preview — nothing purged yet` : "Purge does not apply"}</h5>
          <dl className="kv compact">
            <div>
              <dt>Scope</dt>
              <dd>{scopeLabel[preview.p.scope]}</dd>
            </div>
            <div>
              <dt>Affected</dt>
              <dd className="mono small break">{purgeScopeText(preview.p)}</dd>
            </div>
            <div>
              <dt>Domains</dt>
              <dd className="small break">{preview.p.domains.join(", ") || "—"}</dd>
            </div>
            <div>
              <dt>Sequence</dt>
              <dd>{preview.p.applies ? `${preview.p.current_seq} → ${preview.p.next_seq}` : `${preview.p.current_seq} (unchanged)`}</dd>
            </div>
          </dl>
          <ul className="small">
            {preview.p.summary.map((x) => (
              <li key={x}>{x}</li>
            ))}
          </ul>
          {preview.p.warnings?.length ? (
            <ul className="small tone-warn" role="note">
              {preview.p.warnings.map((x) => (
                <li key={x}>{x}</li>
              ))}
            </ul>
          ) : null}
          <div className="form-actions">
            {preview.p.applies ? (
              <button type="button" className="danger" disabled={busy} onClick={() => void confirm()}>
                {busy ? "Purging…" : `Confirm purge ${preview.p.next_seq}`}
              </button>
            ) : null}
            <button type="button" disabled={busy} onClick={() => setPreview(null)}>
              Cancel
            </button>
          </div>
        </section>
      ) : null}
      <InlineError error={error} />
      {done ? (
        <p className="form-ok" role="status">
          Purge {done.seq} accepted; edges drop matching entries with their next snapshot.{" "}
          {retest ? (
            <a href={retest} onClick={linkHandler(retest)}>
              Test the URL again (expect X-Cache MISS)
            </a>
          ) : null}
        </p>
      ) : null}
      {cache ? (
        cache.purges.length ? (
          <div className="table-wrap">
            <table className="table">
              <caption className="muted small">
                Latest purges (sequence {cache.seq}
                {cache.floor ? `, older than ${cache.floor} folded into the floor` : ""})
              </caption>
              <thead>
                <tr>
                  <th scope="col">#</th>
                  <th scope="col">Scope</th>
                  <th scope="col">When</th>
                  <th scope="col">By</th>
                </tr>
              </thead>
              <tbody>
                {[...cache.purges].reverse().map((p) => (
                  <tr key={p.seq}>
                    <td>{p.seq}</td>
                    <td className="mono small break">{purgeScopeText(p)}</td>
                    <td>{when(p.created_at)}</td>
                    <td className="small">{p.actor.kind}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : (
          <p className="muted small">No purges yet.</p>
        )
      ) : null}
    </div>
  );
}
