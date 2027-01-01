// Service editor (card 29): origin selection (share folder or proxy
// endpoints with health checks and cache policy), domains and listeners,
// TLS options and placement targets. Used to publish a new service and to
// edit drafts of existing ones (changes then go out as a staged rollout).

import { useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from "react";
import { api, type ApiError } from "../api/client";
import type { FleetNode } from "../api/types";
import { Combobox } from "../components/Combobox";
import type { Labels } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { CACHE_QUERY, certCovers, delivery, ENDPOINT_KINDS, LISTENERS, splitList, type Certificate, type DeliveryService, type EndpointKind, type ValidationProblem } from "./api";
import { shareProblems, shareSizeOptions, shareTotalOptions } from "./cacheShare";
import { policyMaxBytes, SYNC_MODES, syncFreshnessOptions, syncProblems, syncSizeOptions } from "./cacheSync";
import { EdgeSections, NegativeCacheFields, ProblemNotes } from "./edge/EdgeSections";
import { MultiPick } from "./MultiPick";
import { missing, newEndpoint, type EndpointRow, type ServiceFormState } from "./serviceModel";
import { plainSiteError } from "./site/errors";
import { SITE_REASONS, type ErrorNames } from "./site/model";
import { DeliveryModeFields, HostChoice } from "./site/SiteFields";

/** Edge-role servers for placement pickers (at most 1000). */
export function useEdges(): { nodes: FleetNode[]; error: ApiError | null } {
  const [state, setState] = useState<{ nodes: FleetNode[]; error: ApiError | null }>({ nodes: [], error: null });
  useEffect(() => {
    const ctl = new AbortController();
    delivery.nodesWithRole("edge", undefined, ctl.signal).then(
      (nodes) => !ctl.signal.aborted && setState({ nodes, error: null }),
      (e: unknown) => !ctl.signal.aborted && setState({ nodes: [], error: toApiError(e) }),
    );
    return () => ctl.abort();
  }, []);
  return state;
}

/** Field errors arrive as "x" from services and "spec.x" from drafts. */
export function errFor(e: ApiError | null, f: string): string | undefined {
  return fieldError(e, f) ?? fieldError(e, `spec.${f}`);
}

/**
 * After a refusal, moves focus to the first field it marks (else to the
 * message) inside the returned ref's element and scrolls it into view. On a
 * phone the field is otherwise below the fold and the form seems to have
 * done nothing.
 */
export function useRevealError<T extends HTMLElement>(error: ApiError | null) {
  const ref = useRef<T>(null);
  useEffect(() => {
    const root = ref.current;
    if (!error || !root) return;
    const el = root.querySelector<HTMLElement>('[aria-invalid="true"]') ?? root.querySelector<HTMLElement>(".field-error, .form-error");
    if (!el) return;
    if (el.matches("input, select, textarea, button")) el.focus({ preventScroll: true });
    // The whole field: its label, control and message.
    (el.closest<HTMLElement>(".field") ?? el).scrollIntoView({ block: "center" });
  }, [error]);
  return ref;
}

/** What every section of the service editor works on. */
export interface SectionProps {
  f: ServiceFormState;
  up: (patch: Partial<ServiceFormState>) => void;
  error: ApiError | null;
  labels: Labels;
  certificates: Certificate[];
  edges: FleetNode[];
  /** The saved draft's preview problems (drafts only); undefined: no preview. */
  problems?: readonly ValidationProblem[] | undefined;
  /** The published service a draft changes (drafts of an existing service only): the editor says when the delivery mode differs from it. */
  live?: DeliveryService | undefined;
}

/** Name, domains, path prefix, policy lifetime and listeners. */
export function ServiceBasics({ f, up, error, problems }: SectionProps) {
  const fe = (k: string) => errFor(error, k);
  return (
    <div className="form-grid">
      <Field label="Service name" error={fe("name")}>
        {(p) => <input {...p} value={f.name} maxLength={128} required onChange={(e) => up({ name: e.target.value })} />}
      </Field>
      <Field label="Description" error={fe("description")}>
        {(p) => <input {...p} value={f.description} onChange={(e) => up({ description: e.target.value })} />}
      </Field>
      <Field label="Domains" hint="Comma-separated host names, e.g. cdn.example.com." error={fe("domains")}>
        {(p) => <input {...p} value={f.domains} required spellCheck={false} onChange={(e) => up({ domains: e.target.value })} />}
      </Field>
      <Field label="Path prefix" hint="Starts and ends with /." error={fe("path_prefix")}>
        {(p) => <input {...p} value={f.prefix} spellCheck={false} onChange={(e) => up({ prefix: e.target.value })} />}
      </Field>
      {/* Another service on the domain that must refuse this one's protected paths, or that would answer them: said at the path (v47). */}
      <div className="eg-wide">
        <ProblemNotes problems={problems} at={["path_prefix", "listeners"]} />
      </div>
      <Field label="Policy lifetime (s)" hint="Edges stop serving after this long without controller contact. Empty: 3600." error={fe("policy_ttl_seconds")}>
        {(p) => <input {...p} inputMode="numeric" value={f.ttl} placeholder="3600" onChange={(e) => up({ ttl: e.target.value })} />}
      </Field>
      <fieldset className="field">
        <legend>Listeners</legend>
        {LISTENERS.map((l) => (
          <label key={l.value} className="check">
            <input
              type="checkbox"
              checked={f.listeners.includes(l.value)}
              onChange={(e) => up({ listeners: e.target.checked ? [...f.listeners, l.value] : f.listeners.filter((x) => x !== l.value) })}
            />
            {l.label}
          </label>
        ))}
        {fe("listeners") ? <p className="field-error">{fe("listeners")}</p> : null}
      </fieldset>
    </div>
  );
}

/** Origin type with the share folder or the proxy endpoints, health check and cache. */
export function ServiceOriginFields({ f, up, error, labels, problems, live }: SectionProps) {
  const fe = (k: string) => errFor(error, k);
  const site = f.site.mode === "site";
  return (
    <>
      <DeliveryModeFields f={f} up={up} error={error} problems={problems} live={live} />
      <div className="form-grid">
        <Field
          label="Origin type"
          hint={site ? "A whole site needs a proxy origin: the edges pass each request to your web server." : "A replicated share folder, or upstream servers and buckets fetched by the edges."}
          error={fe("origin.kind") ?? (site && f.originKind === "share" ? SITE_REASONS.shareOrigin : undefined)}
        >
          {(p) => (
            <select
              {...p}
              value={f.originKind}
              onChange={(e) => {
                const k = e.target.value as ServiceFormState["originKind"];
                up({ originKind: k, ...(k === "proxy" && f.endpoints.length === 0 ? { endpoints: [newEndpoint()] } : {}) });
              }}
            >
              <option value="share" disabled={site && f.originKind !== "share"}>
                Share folder{site ? " (not in Whole site mode)" : ""}
              </option>
              <option value="proxy">Proxy (upstream or object storage)</option>
            </select>
          )}
        </Field>
        {f.originKind === "share" ? (
          <>
            <Field label="Share" hint="The replicated share whose folder is served." error={fe("origin.share_id")}>
              {(p) => (
                <Combobox
                  id={p.id}
                  value={f.share}
                  onChange={(v) => up({ share: v })}
                  placeholder="Search shares…"
                  options={labels.shares.map((s) => ({ value: s.id, label: s.name, hint: s.id }))}
                  {...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {})}
                  {...(p["aria-invalid"] ? { invalid: true } : {})}
                />
              )}
            </Field>
            <Field label="Subfolder" hint="Optional share-relative folder; nothing outside it is reachable." error={fe("origin.path")}>
              {(p) => <input {...p} value={f.sub} placeholder="(whole share)" onChange={(e) => up({ sub: e.target.value })} />}
            </Field>
            <Field label="Index document" hint="Served for directory requests; empty: directories are 404." error={fe("index_document")}>
              {(p) => <input {...p} value={f.index} spellCheck={false} onChange={(e) => up({ index: e.target.value })} />}
            </Field>
          </>
        ) : null}
      </div>
      {f.originKind === "proxy" ? <ProxyOrigin f={f} up={up} error={error} problems={problems} labels={labels} /> : null}
    </>
  );
}

/** Certificate and HTTPS options; renders nothing without the HTTPS listener. */
export function ServiceTlsFields({ f, up, error, certificates }: SectionProps) {
  const fe = (k: string) => errFor(error, k);
  if (!f.listeners.includes("https")) return null;
  const domains = splitList(f.domains);
  const certOpts = [
    { value: "", label: "Edge-local certificates", hint: "edge.certificates files on each edge" },
    ...certificates.map((c) => {
      const covers = domains.length > 0 && domains.every((d) => certCovers(c.current?.dns_names ?? c.domains, d));
      return { value: c.id, label: c.name, hint: `${c.state}${covers ? " · covers all domains" : domains.length ? " · does not cover every domain" : ""} · ${c.domains.join(", ")}` };
    }),
  ];
  return (
    <div className="form-grid">
      <Field label="Certificate" hint="Must cover every domain. Manage certificates under Domains." error={fe("tls.certificate_id")}>
        {(p) => (
          <Combobox
            id={p.id}
            value={f.tlsCert}
            onChange={(v) => up({ tlsCert: v })}
            placeholder="Search certificates…"
            options={certOpts}
            {...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {})}
          />
        )}
      </Field>
      <fieldset className="field">
        <legend>HTTPS options</legend>
        <label className="check">
          <input type="checkbox" checked={f.tlsRedirect} disabled={!f.listeners.includes("http")} onChange={(e) => up({ tlsRedirect: e.target.checked })} />
          Redirect HTTP to HTTPS (308){f.listeners.includes("http") ? "" : " · needs the HTTP listener"}
        </label>
        <label className="check">
          <input type="checkbox" checked={f.tlsH2} onChange={(e) => up({ tlsH2: e.target.checked })} />
          HTTP/2
        </label>
        <label className="check">
          <input type="checkbox" checked={f.tlsH3} onChange={(e) => up({ tlsH3: e.target.checked })} />
          HTTP/3 (edge.quic_listen, Alt-Svc)
        </label>
        {fe("tls") || fe("tls.redirect_http") ? <p className="field-error">{fe("tls") ?? fe("tls.redirect_http")}</p> : null}
      </fieldset>
    </div>
  );
}

/** Target sites, groups and servers, and exclusions. */
export function ServicePlacementFields({ f, up, error, labels, edges }: SectionProps) {
  const fe = (k: string) => errFor(error, k);
  const nodeOpts = edges.map((n) => ({ value: n.node.id, label: n.node.name, hint: `${labels.siteName(n.node.site_id)} · ${n.node.hostname}` }));
  for (const id of [...f.nodes, ...f.excludes]) if (!nodeOpts.some((o) => o.value === id)) nodeOpts.push({ value: id, label: id, hint: "not an edge" });
  return (
    <>
      <p className="muted small">Edges in any chosen site or group, plus chosen servers, minus exclusions. Only edge-role servers serve.</p>
      <div className="form-grid">
        <Field label="Target sites" error={fe("targets.site_ids")}>
          {(p) => (
            <MultiPick id={p.id} label="sites" values={f.sites} onChange={(v) => up({ sites: v })} options={labels.sites.map((s) => ({ value: s.id, label: s.name, hint: s.id }))} />
          )}
        </Field>
        <Field label="Target groups" error={fe("targets.group_ids")}>
          {(p) => (
            <MultiPick id={p.id} label="groups" values={f.groups} onChange={(v) => up({ groups: v })} options={labels.groups.map((g) => ({ value: g.id, label: g.name, hint: g.id }))} />
          )}
        </Field>
        <Field label="Target servers" hint="Individual edges added to the selection." error={fe("targets.node_ids")}>
          {(p) => <MultiPick id={p.id} label="servers" values={f.nodes} onChange={(v) => up({ nodes: v })} options={nodeOpts} />}
        </Field>
        <Field label="Excluded servers" hint="Never serve this service, even when selected." error={fe("targets.exclude_node_ids")}>
          {(p) => <MultiPick id={p.id} label="excluded servers" values={f.excludes} onChange={(v) => up({ excludes: v })} options={nodeOpts} />}
        </Field>
      </div>
    </>
  );
}

export function ServiceForm({
  labels,
  certificates,
  edges,
  initial,
  submitLabel,
  busyLabel,
  onSubmit,
  idPrefix,
  extraActions,
  problems,
  live,
  names,
}: {
  labels: Labels;
  certificates: Certificate[];
  edges: FleetNode[];
  initial: ServiceFormState;
  submitLabel: string;
  busyLabel: string;
  /** Resolves when saved; throws to show the error. */
  onSubmit: (f: ServiceFormState) => Promise<void>;
  idPrefix: string;
  extraActions?: ReactNode;
  /** The saved draft's preview problems; the cache sync section shows its own. */
  problems?: readonly ValidationProblem[] | undefined;
  /** The published service this draft changes. */
  live?: DeliveryService | undefined;
  /** Names of zones and services the user may see, for refusals that point at one. */
  names?: Pick<ErrorNames, "zone" | "service"> | undefined;
}) {
  const [f, setF] = useState(initial);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  useEffect(() => setF(initial), [initial]);
  const up = (patch: Partial<ServiceFormState>) => setF((s) => ({ ...s, ...patch }));

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      await onSubmit(f);
    } catch (err) {
      // Site-mode refusals (contract v51) are said in plain words next to their field.
      setError(plainSiteError(toApiError(err), { ...names, domains: splitList(f.domains), site: f.site.mode === "site" }));
    } finally {
      setBusy(false);
    }
  };
  const lacking = missing(f);
  const sp: SectionProps = { f, up, error, labels, certificates, edges, problems, live };
  const h = `${idPrefix}-form-h`;

  return (
    <form className="stack" onSubmit={submit} aria-labelledby={h}>
      <h4 id={h} className="visually-hidden">
        {submitLabel}
      </h4>
      <fieldset className="panel stack">
        <legend>Service</legend>
        <ServiceBasics {...sp} />
      </fieldset>

      <fieldset className="panel stack">
        <legend>Origin</legend>
        <ServiceOriginFields {...sp} />
      </fieldset>

      {f.listeners.includes("https") ? (
        <fieldset className="panel stack">
          <legend>TLS</legend>
          <ServiceTlsFields {...sp} />
        </fieldset>
      ) : null}

      <fieldset className="panel stack">
        <legend>Delivery and access</legend>
        <EdgeSections f={f} up={up} error={error} problems={problems} />
      </fieldset>
      <fieldset className="panel stack">
        <legend>Placement</legend>
        <ServicePlacementFields {...sp} />
      </fieldset>

      <InlineError error={error} />
      <div className="form-actions">
        <button type="submit" className="primary" disabled={busy || lacking.length > 0}>
          {busy ? busyLabel : submitLabel}
        </button>
        {extraActions}
        {lacking.length ? <span className="muted small">Needs {lacking.join(", ")}.</span> : null}
      </div>
    </form>
  );
}
function ProxyOrigin({
  f,
  up,
  error,
  problems,
  labels,
}: {
  f: ServiceFormState;
  up: (p: Partial<ServiceFormState>) => void;
  error: ApiError | null;
  problems: readonly ValidationProblem[] | undefined;
  labels: Labels;
}) {
  const setRow = (key: number, patch: Partial<EndpointRow>) => up({ endpoints: f.endpoints.map((r) => (r.key === key ? { ...r, ...patch } : r)) });
  const move = (i: number, d: number) => {
    const a = [...f.endpoints];
    const [r] = a.splice(i, 1);
    a.splice(i + d, 0, r!);
    up({ endpoints: a });
  };
  const fe = (k: string) => errFor(error, k);
  const site = f.site.mode === "site";
  const domains = splitList(f.domains);
  return (
    <div className="stack">
      <h4>Endpoints</h4>
      <p className="muted small">Tried in order: the first healthy endpoint serves, later ones are fallbacks. Credentials stay in each edge's config (credential reference).</p>
      {fe("origin.endpoints") ? <p className="field-error">{fe("origin.endpoints")}</p> : null}
      <ol className="service-list">
        {f.endpoints.map((r, i) => {
          const pre = `origin.endpoints[${i}]`;
          return (
            <li key={r.key} className="service-row">
              <div className="service-main">
                <strong>
                  {i + 1}. {r.name || "endpoint"} {i === 0 ? <span className="badge badge-good">primary</span> : <span className="badge badge-muted">fallback</span>}
                </strong>
                <div className="actions">
                  <button type="button" disabled={i === 0} onClick={() => move(i, -1)} aria-label={`Move ${r.name || `endpoint ${i + 1}`} up`}>
                    Up
                  </button>
                  <button type="button" disabled={i === f.endpoints.length - 1} onClick={() => move(i, 1)} aria-label={`Move ${r.name || `endpoint ${i + 1}`} down`}>
                    Down
                  </button>
                  <button type="button" className="danger" onClick={() => up({ endpoints: f.endpoints.filter((x) => x.key !== r.key) })} aria-label={`Remove ${r.name || `endpoint ${i + 1}`}`}>
                    Remove
                  </button>
                </div>
              </div>
              <div className="form-grid">
                <Field label="Name" hint="Lowercase letters, digits, -." error={fe(`${pre}.name`)}>
                  {(p) => <input {...p} value={r.name} spellCheck={false} onChange={(e) => setRow(r.key, { name: e.target.value })} />}
                </Field>
                <Field label="Type" error={fe(`${pre}.kind`) ?? (site && r.kind === "object" ? SITE_REASONS.objectEndpoint : undefined)}>
                  {(p) => (
                    <select {...p} value={r.kind} onChange={(e) => setRow(r.key, { kind: e.target.value as EndpointKind })}>
                      {ENDPOINT_KINDS.map((k) => (
                        <option key={k.value} value={k.value} disabled={site && k.value === "object" && r.kind !== "object"}>
                          {k.label}
                          {site && k.value === "object" ? " (not in Whole site mode)" : ""}
                        </option>
                      ))}
                    </select>
                  )}
                </Field>
                <Field
                  label={r.kind === "object" ? "Storage endpoint URL" : "Base URL"}
                  hint={r.kind === "object" ? "Without path, e.g. https://s3.eu-west-1.amazonaws.com" : "e.g. https://origin.example.com/assets"}
                  error={fe(`${pre}.url`)}
                >
                  {(p) => <input {...p} value={r.url} spellCheck={false} onChange={(e) => setRow(r.key, { url: e.target.value })} />}
                </Field>
                {r.kind === "upstream" ? (
                  <>
                    {site ? <HostChoice r={r} domains={domains} error={fe(`${pre}.host_from_client`)} onChange={(patch) => setRow(r.key, patch)} /> : null}
                    {/* The visitor's host name replaces the fixed one: the field is hidden, its value kept for switching back. */}
                    {site && r.hostFromClient ? null : (
                      <Field label="Host header" hint="Optional; default: the URL host." error={fe(`${pre}.host_header`)}>
                        {(p) => <input {...p} value={r.hostHeader} spellCheck={false} onChange={(e) => setRow(r.key, { hostHeader: e.target.value })} />}
                      </Field>
                    )}
                  </>
                ) : (
                  <>
                    <Field label="Bucket" error={fe(`${pre}.bucket`)}>
                      {(p) => <input {...p} value={r.bucket} spellCheck={false} onChange={(e) => setRow(r.key, { bucket: e.target.value })} />}
                    </Field>
                    <Field label="Region" hint="Empty: us-east-1." error={fe(`${pre}.region`)}>
                      {(p) => <input {...p} value={r.region} spellCheck={false} onChange={(e) => setRow(r.key, { region: e.target.value })} />}
                    </Field>
                    <Field label="Key prefix" error={fe(`${pre}.key_prefix`)}>
                      {(p) => <input {...p} value={r.keyPrefix} spellCheck={false} onChange={(e) => setRow(r.key, { keyPrefix: e.target.value })} />}
                    </Field>
                    <Field
                      label="Credential"
                      hint="A name registered in Settings › Origins (origin credential owners) for this service's customer, or a stored origin credential; None: public bucket."
                      error={fe(`${pre}.credential_ref`)}
                    >
                      {(p) => <CredentialRefPicker id={p.id} customerId={f.customerId} value={r.credentialRef} onChange={(v) => setRow(r.key, { credentialRef: v })} />}
                    </Field>
                  </>
                )}
                <Field label="Timeout (s)" hint="Connect and response headers. Empty: 30." error={fe(`${pre}.timeout_seconds`)}>
                  {(p) => <input {...p} inputMode="numeric" value={r.timeout} placeholder="30" onChange={(e) => setRow(r.key, { timeout: e.target.value })} />}
                </Field>
              </div>
            </li>
          );
        })}
      </ol>
      <div>
        <button type="button" disabled={f.endpoints.length >= 8} onClick={() => up({ endpoints: [...f.endpoints, newEndpoint("upstream", f.endpoints.length + 1)] })}>
          Add endpoint
        </button>
      </div>

      <h4>Health check</h4>
      <div className="form-grid">
        <Field label="Probe path" hint="Relative, e.g. healthz. Empty: passive checks only." error={fe("origin.health_check.path")}>
          {(p) => <input {...p} value={f.hcPath} spellCheck={false} onChange={(e) => up({ hcPath: e.target.value })} />}
        </Field>
        <Field label="Interval (s)" error={fe("origin.health_check.interval_seconds")}>
          {(p) => <input {...p} inputMode="numeric" value={f.hcInterval} placeholder="10" onChange={(e) => up({ hcInterval: e.target.value })} />}
        </Field>
        <Field label="Probe timeout (s)" error={fe("origin.health_check.timeout_seconds")}>
          {(p) => <input {...p} inputMode="numeric" value={f.hcTimeout} placeholder="5" onChange={(e) => up({ hcTimeout: e.target.value })} />}
        </Field>
        <Field label="Unhealthy after" hint="Consecutive failures." error={fe("origin.health_check.unhealthy_threshold")}>
          {(p) => <input {...p} inputMode="numeric" value={f.hcUnhealthy} placeholder="3" onChange={(e) => up({ hcUnhealthy: e.target.value })} />}
        </Field>
        <Field label="Healthy after" hint="Consecutive successes." error={fe("origin.health_check.healthy_threshold")}>
          {(p) => <input {...p} inputMode="numeric" value={f.hcHealthy} placeholder="2" onChange={(e) => up({ hcHealthy: e.target.value })} />}
        </Field>
      </div>

      <h4>Edge cache</h4>
      <label className="check">
        <input type="checkbox" checked={f.cacheOn} onChange={(e) => up({ cacheOn: e.target.checked })} />
        Cache responses on edges
      </label>
      {f.cacheOn && site ? (
        <p className="eg-fixed" role="note">
          {SITE_REASONS.defaultTtl}
        </p>
      ) : null}
      {f.cacheOn ? (
        <div className="form-grid">
          {/* No default TTL in site mode (contract v51 section 4.2); the value is kept for switching back. */}
          {site ? null : (
            <Field label="Default TTL (s)" hint="Without origin freshness headers; 0: not cached." error={fe("cache.default_ttl_seconds")}>
              {(p) => <input {...p} inputMode="numeric" value={f.cacheDefaultTTL} onChange={(e) => up({ cacheDefaultTTL: e.target.value })} />}
            </Field>
          )}
          <Field label="Max TTL (s)" hint="Empty: 30 days." error={fe("cache.max_ttl_seconds")}>
            {(p) => <input {...p} inputMode="numeric" value={f.cacheMaxTTL} onChange={(e) => up({ cacheMaxTTL: e.target.value })} />}
          </Field>
          <Field label="Stale while revalidate (s)" error={fe("cache.stale_while_revalidate_seconds")}>
            {(p) => <input {...p} inputMode="numeric" value={f.cacheSWR} onChange={(e) => up({ cacheSWR: e.target.value })} />}
          </Field>
          <Field label="Stale if error (s)" error={fe("cache.stale_if_error_seconds")}>
            {(p) => <input {...p} inputMode="numeric" value={f.cacheSIE} onChange={(e) => up({ cacheSIE: e.target.value })} />}
          </Field>
          <Field label="Query in cache key" error={fe("cache.query")}>
            {(p) => (
              <select {...p} value={f.cacheQuery} onChange={(e) => up({ cacheQuery: e.target.value as ServiceFormState["cacheQuery"] })}>
                {CACHE_QUERY.map((q) => (
                  <option key={q.value} value={q.value}>
                    {q.label}
                  </option>
                ))}
              </select>
            )}
          </Field>
          {f.cacheQuery === "allowlist" ? (
            <Field label="Query parameters" hint="Comma-separated." error={fe("cache.query_params")}>
              {(p) => <input {...p} value={f.cacheParams} spellCheck={false} onChange={(e) => up({ cacheParams: e.target.value })} />}
            </Field>
          ) : null}
          <Field label="Key headers" hint="e.g. Accept-Language. Credentials refused." error={fe("cache.key_headers")}>
            {(p) => <input {...p} value={f.cacheHeaders} spellCheck={false} onChange={(e) => up({ cacheHeaders: e.target.value })} />}
          </Field>
          <Field label="Max object bytes" hint="Larger responses stream uncached. Empty: 1 GiB." error={fe("cache.max_object_bytes")}>
            {(p) => <input {...p} inputMode="numeric" value={f.cacheMaxBytes} onChange={(e) => up({ cacheMaxBytes: e.target.value })} />}
          </Field>
          <NegativeCacheFields f={f} up={up} error={error} problems={problems} />
          {site ? null : (
            <fieldset className="field">
              <legend>Origin freshness</legend>
              <label className="check">
                <input type="checkbox" checked={f.cacheOverride} onChange={(e) => up({ cacheOverride: e.target.checked })} />
                Ignore origin max-age (no-store and private still honoured)
              </label>
            </fieldset>
          )}
        </div>
      ) : null}
      {f.cacheOn ? <CacheSyncFields f={f} up={up} error={error} problems={problems} /> : null}
      {f.cacheOn && !site ? <CacheShareFields f={f} up={up} error={error} problems={problems} labels={labels} /> : null}
      {f.cacheOn && site ? (
        <div className="dl-sync" role="group" aria-label="Save cached files to a share">
          <h4>Save cached files to a share</h4>
          <p className="muted small">
            {SITE_REASONS.cacheShare}
            {f.cacheShareId ? " The share chosen before is left out of the request and comes back if you switch to Files." : ""}
          </p>
          {fe("cache.share") ? <p className="field-error">{fe("cache.share")}</p> : null}
        </div>
      ) : null}
    </div>
  );
}

/**
 * Cache sync (v42): push fresh origin fills to the service's edges in other
 * sites. The warnings are the saved draft's preview problems for field
 * cache.sync (edges without the agent role, fewer than two edges).
 */
function CacheSyncFields({
  f,
  up,
  error,
  problems,
}: {
  f: ServiceFormState;
  up: (p: Partial<ServiceFormState>) => void;
  error: ApiError | null;
  problems: readonly ValidationProblem[] | undefined;
}) {
  const fe = (k: string) => errFor(error, k);
  const h = useId();
  const on = f.cacheSyncMode === "push";
  const warnings = on ? syncProblems(problems) : [];
  const policyMax = policyMaxBytes(f.cacheMaxBytes);
  return (
    <div className="dl-sync" role="group" aria-labelledby={h}>
      <h4 id={h}>Sync cached objects to other zones</h4>
      <p className="muted small">
        When an edge fetches an object from the origin, it pushes the object to this service's edges in the other sites, so their first visitor gets a cache hit instead of
        another origin request.
      </p>
      <div className="form-grid">
        <Field label="Sync mode" error={fe("cache.sync.mode") ?? fe("cache.sync")}>
          {(p) => (
            <select {...p} value={f.cacheSyncMode} onChange={(e) => up({ cacheSyncMode: e.target.value as ServiceFormState["cacheSyncMode"] })}>
              {SYNC_MODES.map((m) => (
                <option key={m.value} value={m.value}>
                  {m.label}
                </option>
              ))}
            </select>
          )}
        </Field>
        {on ? (
          <>
            <Field label="Max object size" hint="Larger objects are not synced; each edge fetches them itself." error={fe("cache.sync.max_object_bytes")}>
              {(p) => (
                <select {...p} value={f.cacheSyncMaxBytes} onChange={(e) => up({ cacheSyncMaxBytes: e.target.value })}>
                  {syncSizeOptions(policyMax, f.cacheSyncMaxBytes).map((o) => (
                    <option key={o.value} value={o.value}>
                      {o.label}
                    </option>
                  ))}
                </select>
              )}
            </Field>
            <Field label="Minimum freshness" hint="Objects that expire sooner are not sent." error={fe("cache.sync.min_ttl_seconds")}>
              {(p) => (
                <select {...p} value={f.cacheSyncMinTTL} onChange={(e) => up({ cacheSyncMinTTL: e.target.value })}>
                  {syncFreshnessOptions(f.cacheSyncMinTTL).map((o) => (
                    <option key={o.value} value={o.value}>
                      {o.label}
                    </option>
                  ))}
                </select>
              )}
            </Field>
          </>
        ) : null}
      </div>
      {on ? (
        <p className="muted small">
          Never synced: responses that set cookies, <code>Cache-Control: private</code> or <code>no-store</code>, requests with <code>Authorization</code>, responses that{" "}
          <code>Vary</code> beyond the cache key headers, and objects over the size limit. Only edges with the agent role take part.
        </p>
      ) : null}
      {warnings.length ? (
        <div className="notice dl-sync-warn" role="status">
          <strong>{warnings.length === 1 ? "Cache sync warning" : `${warnings.length} cache sync warnings`}</strong> <span className="muted small">· from the saved draft</span>
          <ul>
            {warnings.map((w, i) => (
              <li key={i}>{w.message}</li>
            ))}
          </ul>
        </div>
      ) : null}
      {on && problems === undefined ? <p className="muted small">Save as a draft to preview which edges take part.</p> : null}
    </div>
  );
}

/**
 * Cache to share (v43): write fresh origin fills into a share, which
 * replicates them to its other members. The warnings are the saved draft's
 * preview problems for field cache.share (edges that are not members,
 * members without the agent role, receive-only members).
 */
function CacheShareFields({
  f,
  up,
  error,
  problems,
  labels,
}: {
  f: ServiceFormState;
  up: (p: Partial<ServiceFormState>) => void;
  error: ApiError | null;
  problems: readonly ValidationProblem[] | undefined;
  labels: Labels;
}) {
  const fe = (k: string) => errFor(error, k);
  const h = useId();
  const on = !!f.cacheShareId;
  const warnings = on ? shareProblems(problems) : [];
  const policyMax = policyMaxBytes(f.cacheMaxBytes);
  const options = [
    { value: "", label: "Off", hint: "Not saved to a share" },
    ...labels.shares.map((s) => ({ value: s.id, label: s.name, hint: s.id })),
    // A stored share that is no longer listed stays selected.
    ...(on && !labels.shares.some((s) => s.id === f.cacheShareId) ? [{ value: f.cacheShareId, label: f.cacheShareId, hint: "Share not found" }] : []),
  ];
  return (
    <div className="dl-sync" role="group" aria-labelledby={h}>
      <h4 id={h}>Save cached files to a share</h4>
      <p className="muted small">
        Origin fills are written into the share folder and replicated to the share's other members. On a miss, an edge serves its copy from the share if it is still fresh (
        <code>X-Cache-Fill: share</code>) instead of asking the origin.
      </p>
      <div className="form-grid">
        <Field label="Share" hint="Every edge of the service should be a member that can write. Off: nothing is saved." error={fe("cache.share.share_id") ?? fe("cache.share")}>
          {(p) => (
            <Combobox
              id={p.id}
              value={f.cacheShareId}
              onChange={(v) => up({ cacheShareId: v })}
              placeholder="Search shares…"
              options={options}
              {...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {})}
              {...(p["aria-invalid"] ? { invalid: true } : {})}
            />
          )}
        </Field>
        {on ? (
          <>
            <Field label="Max object size" hint="Larger objects are not saved; each edge fetches them itself." error={fe("cache.share.max_object_bytes")}>
              {(p) => (
                <select {...p} value={f.cacheShareMaxBytes} onChange={(e) => up({ cacheShareMaxBytes: e.target.value })}>
                  {shareSizeOptions(policyMax, f.cacheShareMaxBytes).map((o) => (
                    <option key={o.value} value={o.value}>
                      {o.label}
                    </option>
                  ))}
                </select>
              )}
            </Field>
            <Field label="Total cap per edge" hint="Over the cap, an edge deletes the files it wrote that were used least recently." error={fe("cache.share.max_total_bytes")}>
              {(p) => (
                <select {...p} value={f.cacheShareMaxTotal} onChange={(e) => up({ cacheShareMaxTotal: e.target.value })}>
                  {shareTotalOptions(f.cacheShareMaxTotal).map((o) => (
                    <option key={o.value} value={o.value}>
                      {o.label}
                    </option>
                  ))}
                </select>
              )}
            </Field>
          </>
        ) : null}
      </div>
      {on && f.cacheSyncMode === "push" ? (
        <p className="muted small">
          Cache sync is also on. Both copy fills across regions, so one is enough: turn cache sync off while fills are saved to a share.
        </p>
      ) : null}
      {warnings.length ? (
        <div className="notice dl-sync-warn" role="status">
          <strong>{warnings.length === 1 ? "Cache to share warning" : `${warnings.length} cache to share warnings`}</strong> <span className="muted small">· from the saved draft</span>
          <ul>
            {warnings.map((w, i) => (
              <li key={i}>{w.message}</li>
            ))}
          </ul>
        </div>
      ) : null}
      {on && problems === undefined ? <p className="muted small">Save as a draft to preview which edges are members of the share.</p> : null}
    </div>
  );
}


/** Origin credential names usable by the service's customer (setting
 * origins.credentials, card ST2) plus stored origin.s3 credentials. A
 * value no longer offered (e.g. a deprecated name) stays selectable. */
function CredentialRefPicker({ id, customerId, value, onChange }: { id: string; customerId: string; value: string; onChange: (v: string) => void }) {
  const [opts, setOpts] = useState<{ value: string; label: string; hint?: string }[]>([]);
  useEffect(() => {
    const ctl = new AbortController();
    const names = api
      .get<{ names: string[] }>("/api/v1/origin-credentials", { query: customerId ? { customer_id: customerId } : {}, signal: ctl.signal })
      .then((p) => (p.names ?? []).map((n) => ({ value: n, label: n, hint: customerId ? "registered for this customer" : "operator credential" })))
      .catch(() => []);
    const stored = api
      .get<{ items: { id: string; name: string }[] }>("/api/v1/credentials", { query: { kind: "origin.s3" }, signal: ctl.signal })
      .then((p) => (p.items ?? []).map((c) => ({ value: c.id, label: `${c.name} (stored)`, hint: c.id })))
      .catch(() => []);
    Promise.all([names, stored]).then(([a, b]) => !ctl.signal.aborted && setOpts([...a, ...b]));
    return () => ctl.abort();
  }, [customerId]);
  const all = [{ value: "", label: "None (public bucket)" }, ...opts];
  if (value && !all.some((o) => o.value === value)) all.push({ value, label: `${value} (not registered for this customer)` });
  return <Combobox id={id} value={value} options={all} onChange={onChange} placeholder="Search credentials…" />;
}