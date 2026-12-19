// Zones (card 13 API, cards 17 and 29 console): a zone hostname answered
// by the lookup hosts of one site, redirecting to that site's edges
// (explicit fallback site only). Every field is editable; the redundancy
// check asks each lookup host separately, so a dead or lagging lookup
// shows before clients notice.

import { useEffect, useState, type FormEvent } from "react";
import type { ApiError } from "../api/client";
import type { FleetNode, Session } from "../api/types";
import { Combobox, type ComboOption } from "../components/Combobox";
import { Empty, Loading } from "../components/States";
import { linkHandler, navigate } from "../router";
import { canEdit, ConfirmButton, ConnLabel, nodePath, type Labels } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { delivery, STRATEGIES, type RouteTest, type RoutingStrategy, type ZoneRequest, type ZoneRoute } from "./api";
import type { DeliveryData } from "./DeliveryPage";
import { MultiPick } from "./MultiPick";
import { serviceHref } from "./serviceModel";

const MAX_LOOKUPS = 16;

/** Lookup-role servers of site, for the lookup host picker. */
export function useLookups(site: string): { nodes: FleetNode[]; error: ApiError | null; loading: boolean; reload: () => void } {
  const [state, setState] = useState<{ nodes: FleetNode[]; error: ApiError | null; loading: boolean }>({ nodes: [], error: null, loading: false });
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    if (!site) {
      setState({ nodes: [], error: null, loading: false });
      return;
    }
    const ctl = new AbortController();
    setState((s) => ({ ...s, loading: true }));
    delivery.nodesWithRole("lookup", site, ctl.signal).then(
      (nodes) => !ctl.signal.aborted && setState({ nodes, error: null, loading: false }),
      (e: unknown) => !ctl.signal.aborted && setState({ nodes: [], error: toApiError(e), loading: false }),
    );
    return () => ctl.abort();
  }, [site, nonce]);
  return { ...state, reload: () => setNonce((n) => n + 1) };
}

function lookupOptions(nodes: FleetNode[]): ComboOption[] {
  return nodes
    .filter((f) => f.node.membership === "approved" || f.node.membership === "pending")
    .map((f) => ({ value: f.node.id, label: f.node.name, hint: `${f.node.hostname} · ${f.health.connectivity}` }));
}

export function ZonesView({ session, labels, data, serviceId = "" }: { session: Session; labels: Labels; data: DeliveryData; serviceId?: string }) {
  const edit = canEdit(session);
  // ?service=… narrows the list to one service's zones (preview "Zone routing" per service).
  const shown = serviceId ? data.zones.filter((z) => z.service_id === serviceId) : data.zones;
  const serviceOptions: ComboOption[] = [
    { value: "", label: "All services" },
    ...data.services.map((s) => ({ value: s.id, label: s.name, hint: `${s.domains.join(", ")}${s.path_prefix}` })),
  ];
  return (
    <div className="stack wide">
      <h2 id="area-zones" tabIndex={-1}>
        Zones
      </h2>
      <p className="muted">
        DNS points a zone hostname at its lookup hosts. Each lookup answers with a 307 redirect to a ready edge of the site that holds the
        file; it never proxies content. Two or more lookup hosts avoid a single point of failure.
      </p>
      {edit ? (
        <section className="panel stack" aria-labelledby="zone-form-h">
          <h3 id="zone-form-h">Route a service through a zone</h3>
          <ZoneForm labels={labels} data={data} />
        </section>
      ) : null}
      <section className="panel stack wide" aria-labelledby="zones-list-h">
        <h3 id="zones-list-h">
          Zone routes{" "}
          <span className="muted small">
            ({serviceId ? `${shown.length} of ${data.zones.length}` : data.zones.length})
          </span>
        </h3>
        {data.services.length > 1 ? (
          <div className="filters">
            <Field label="Service">
              {(p) => (
                <Combobox
                  id={p.id}
                  value={serviceId}
                  options={serviceOptions}
                  placeholder="Find service"
                  onChange={(v) => navigate(v ? serviceHref(v, "zones") : "/delivery#zones", { replace: true })}
                />
              )}
            </Field>
          </div>
        ) : null}
        {!data.loaded ? <Loading label="Loading zones" /> : null}
        {data.loaded && data.zones.length === 0 ? <Empty title="No zones yet">Route a published service through lookup hosts above.</Empty> : null}
        {data.loaded && data.zones.length > 0 && shown.length === 0 ? (
          <Empty title={`No zones route ${data.serviceName(serviceId)}`}>Route it through lookup hosts above.</Empty>
        ) : null}
        {shown.length ? (
          <ul className="service-list">
            {shown.map((z) => (
              <ZoneRow key={z.id} z={z} labels={labels} data={data} edit={edit} />
            ))}
          </ul>
        ) : null}
      </section>
    </div>
  );
}

function ZoneRow({ z, labels, data, edit }: { z: ZoneRoute; labels: Labels; data: DeliveryData; edit: boolean }) {
  const [editing, setEditing] = useState(false);
  const [checking, setChecking] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const testHref = `/delivery?zone=${encodeURIComponent(z.id)}#test`;
  const del = async () => {
    setBusy(true);
    setError(null);
    try {
      await delivery.deleteZone(z.id, z.revision);
      data.reload();
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <li className="service-row">
      <div className="service-main">
        <div>
          <strong className="mono">{z.hostname}</strong>
          <div className="muted small">
            {data.serviceName(z.service_id)} · site {labels.siteName(z.site_id)}
            {z.fallback_site_id ? ` · fallback ${labels.siteName(z.fallback_site_id)}` : " · no fallback"} ·{" "}
            {STRATEGIES.find((s) => s.value === z.strategy)?.label ?? z.strategy} · edges *.{z.edge_domain}
          </div>
          <div className="small">
            {z.lookup_node_ids.length} lookup host{z.lookup_node_ids.length === 1 ? "" : "s"}
            {z.lookup_node_ids.length < 2 ? <span className="badge badge-warn"> single point of failure</span> : null}
          </div>
        </div>
        <div className="actions">
          <a className="button primary" href={testHref} onClick={linkHandler(testHref)} aria-label={`Test a URL on ${z.hostname}`}>
            Test a URL
          </a>
          <button type="button" aria-expanded={checking} onClick={() => setChecking(!checking)} aria-label={`Lookup redundancy of ${z.hostname}`}>
            Redundancy
          </button>
          {edit ? (
            <>
              <button type="button" aria-expanded={editing} onClick={() => setEditing(!editing)} aria-label={`Edit zone ${z.hostname}`}>
                Edit
              </button>
              <ConfirmButton label="Delete" name={`Delete zone ${z.hostname}`} message={`Stop answering ${z.hostname}?`} disabled={busy} onConfirm={del} />
            </>
          ) : null}
        </div>
      </div>
      <InlineError error={error} />
      {editing ? (
        <ZoneForm
          labels={labels}
          data={data}
          existing={z}
          onSaved={() => {
            setEditing(false);
            data.reload();
          }}
        />
      ) : null}
      {checking ? <Redundancy z={z} data={data} /> : null}
    </li>
  );
}

/** Asks every lookup host of z for the service's path prefix, one by one. */
function Redundancy({ z, data }: { z: ZoneRoute; data: DeliveryData }) {
  const lookups = useLookups(z.site_id);
  const svc = data.services.find((s) => s.id === z.service_id);
  const [path, setPath] = useState(svc?.path_prefix ?? "/");
  const [results, setResults] = useState<Record<string, RouteTest | ApiError | "running">>({});
  const node = (id: string) => lookups.nodes.find((f) => f.node.id === id);
  const run = async () => {
    for (const id of z.lookup_node_ids) {
      setResults((r) => ({ ...r, [id]: "running" }));
      try {
        const res = await delivery.testRoute(z.id, path.startsWith("/") ? path : `/${path}`, { lookupNodeId: id, traceOnly: true });
        setResults((r) => ({ ...r, [id]: res }));
      } catch (e) {
        setResults((r) => ({ ...r, [id]: toApiError(e) }));
      }
    }
  };
  const answering = Object.values(results).filter((r) => typeof r === "object" && "outcome" in r && r.outcome !== "lookup_unreachable").length;
  return (
    <div className="stack" aria-live="polite">
      <form
        className="form-grid"
        onSubmit={(e: FormEvent) => {
          e.preventDefault();
          void run();
        }}
        aria-label={`Check every lookup of ${z.hostname}`}
      >
        <Field label="Path to ask" hint="A file every lookup should route; only the lookups are asked.">
          {(p) => <input {...p} value={path} spellCheck={false} onChange={(e) => setPath(e.target.value)} />}
        </Field>
        <div className="form-actions">
          <button type="submit" className="primary">
            Check every lookup
          </button>
          {Object.keys(results).length ? (
            <span className={`badge badge-${answering >= 2 ? "good" : answering === 1 ? "warn" : "bad"}`}>
              {answering} of {z.lookup_node_ids.length} answering
            </span>
          ) : null}
        </div>
      </form>
      {lookups.loading ? <Loading label="Loading lookup hosts" /> : null}
      <InlineError error={lookups.error} />
      <div className="table-wrap">
        <table className="table cand-table">
          <caption className="muted small">Lookup hosts of {z.hostname}</caption>
          <thead>
            <tr>
              <th scope="col">Lookup</th>
              <th scope="col">Connectivity</th>
              <th scope="col">Listener</th>
              <th scope="col">Answer</th>
            </tr>
          </thead>
          <tbody>
            {z.lookup_node_ids.map((id) => {
              const n = node(id);
              const r = results[id];
              const addr = n?.node.listeners?.find((l) => l.kind === "lookup_http")?.address;
              return (
                <tr key={id}>
                  <td data-label="Lookup">
                    <a href={nodePath(id)} onClick={linkHandler(nodePath(id))}>
                      {n?.node.name ?? id}
                    </a>
                  </td>
                  <td data-label="Connectivity">{n ? <ConnLabel c={n.health.connectivity} at={n.health.last_heartbeat_at} /> : <span className="muted">not in this site</span>}</td>
                  <td data-label="Listener" className="mono small">
                    {addr ?? "not reported"}
                  </td>
                  <td data-label="Answer">
                    {r === undefined ? (
                      <span className="muted">—</span>
                    ) : r === "running" ? (
                      "Asking…"
                    ) : "outcome" in r ? (
                      r.outcome === "lookup_unreachable" ? (
                        <span className="badge badge-bad">{r.lookup.error ?? "unreachable"}</span>
                      ) : (
                        <span>
                          <span className={`badge badge-${r.lookup.status === 307 ? "good" : "warn"}`}>HTTP {r.lookup.status}</span>{" "}
                          {r.trace?.selected_node_id ? `→ ${r.trace.candidates.find((c) => c.selected)?.host ?? r.trace.selected_node_id}` : (r.trace?.message ?? "")} ·{" "}
                          {r.lookup.elapsed_ms} ms
                        </span>
                      )
                    ) : (
                      <span className="badge badge-bad">{r.message}</span>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
    </div>
  );
}

function ZoneForm({ labels, data, existing, onSaved }: { labels: Labels; data: DeliveryData; existing?: ZoneRoute; onSaved?: () => void }) {
  const [service, setService] = useState(existing?.service_id ?? "");
  const [site, setSite] = useState(existing?.site_id ?? "");
  const [hostname, setHostname] = useState(existing?.hostname ?? "");
  const [edgeDomain, setEdgeDomain] = useState(existing?.edge_domain ?? "");
  const [ids, setIds] = useState<string[]>(existing?.lookup_node_ids ?? []);
  const [strategy, setStrategy] = useState<RoutingStrategy>(existing?.strategy ?? "least_utilization");
  const [fallback, setFallback] = useState(existing?.fallback_site_id ?? "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [done, setDone] = useState<ZoneRoute | null>(null);
  const lookups = useLookups(site);
  const [siteSeen, setSiteSeen] = useState(site);
  if (site !== siteSeen) {
    // Lookup hosts belong to the site: changing it clears them.
    setSiteSeen(site);
    setIds([]);
  }

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    setDone(null);
    try {
      const req: ZoneRequest = {
        service_id: service,
        site_id: site,
        hostname: hostname.trim(),
        edge_domain: edgeDomain.trim(),
        lookup_node_ids: ids,
        strategy,
        ...(fallback ? { fallback_site_id: fallback } : {}),
      };
      if (existing) {
        await delivery.updateZone(existing.id, existing.revision, req);
        onSaved?.();
      } else {
        setDone(await delivery.createZone(req));
        setHostname("");
        data.reload();
      }
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const fe = (f: string) => fieldError(error, f);
  const siteOpts = labels.sites.map((s) => ({ value: s.id, label: s.name, hint: s.id }));
  const opts = lookupOptions(lookups.nodes);
  // Keep assigned IDs nameable even if they left the site.
  for (const id of ids) if (!opts.some((o) => o.value === id)) opts.push({ value: id, label: id, hint: "not a lookup of this site" });
  const ready = service && site && hostname.trim() && edgeDomain.trim() && ids.length;
  const testHref = done ? `/delivery?zone=${encodeURIComponent(done.id)}#test` : "";
  const label = existing ? `Edit zone ${existing.hostname}` : "Create zone";
  return (
    <>
      <form className="form-grid" onSubmit={submit} aria-label={label}>
        <Field label="Service" error={fe("service_id")}>
          {(p) => (
            <Combobox
              id={p.id}
              value={service}
              onChange={(v) => {
                setService(v);
                const sv = data.services.find((s) => s.id === v);
                if (sv && !edgeDomain && sv.domains[0]) setEdgeDomain(sv.domains[0]);
              }}
              placeholder="Search services…"
              options={data.services.map((s) => ({ value: s.id, label: s.name, hint: s.domains.join(", ") }))}
            />
          )}
        </Field>
        <Field label="Site" hint="Lookups and edges of this site answer the zone." error={fe("site_id")}>
          {(p) => <Combobox id={p.id} value={site} onChange={setSite} placeholder="Search sites…" options={siteOpts} />}
        </Field>
        <Field label="Zone hostname" hint="DNS name pointed at the lookup hosts, e.g. sfo.cdn.example.com." error={fe("hostname")}>
          {(p) => <input {...p} value={hostname} required spellCheck={false} onChange={(e) => setHostname(e.target.value)} />}
        </Field>
        <Field label="Edge domain" hint="Clients are redirected to <edge name>.<edge domain>." error={fe("edge_domain")}>
          {(p) => <input {...p} value={edgeDomain} required spellCheck={false} onChange={(e) => setEdgeDomain(e.target.value)} />}
        </Field>
        <Field
          label="Lookup hosts"
          hint={
            site
              ? lookups.loading
                ? "Loading lookup servers…"
                : `${lookups.nodes.length} lookup server(s) in this site. ${ids.length < 2 ? "Assign two or more for redundancy." : `${ids.length} assigned.`}`
              : "Choose a site first."
          }
          error={fe("lookup_node_ids") ?? (lookups.error?.message || undefined)}
        >
          {(p) => (
            <MultiPick
              id={p.id}
              label="lookup hosts"
              values={ids}
              onChange={setIds}
              options={opts}
              max={MAX_LOOKUPS}
              {...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {})}
            />
          )}
        </Field>
        <Field label="Strategy" hint="How a lookup chooses among ready edges holding the file." error={fe("strategy")}>
          {(p) => (
            <select {...p} value={strategy} onChange={(e) => setStrategy(e.target.value as RoutingStrategy)}>
              {STRATEGIES.map((s) => (
                <option key={s.value} value={s.value}>
                  {s.label}
                </option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Fallback site" hint="Used only when no local edge can serve; never chains further." error={fe("fallback_site_id")}>
          {(p) => (
            <Combobox
              id={p.id}
              value={fallback}
              onChange={setFallback}
              placeholder="None (local only)"
              options={[{ value: "", label: "None (local only)" }, ...siteOpts.filter((o) => o.value !== site)]}
            />
          )}
        </Field>
        <div className="form-actions">
          <button type="submit" className="primary" disabled={busy || !ready}>
            {busy ? "Saving…" : existing ? "Save zone" : "Create zone"}
          </button>
        </div>
      </form>
      <InlineError error={error} />
      {done ? (
        <p className="form-ok" role="status">
          Zone {done.hostname} created.{" "}
          <a href={testHref} onClick={linkHandler(testHref)}>
            Test a URL
          </a>
        </p>
      ) : null}
    </>
  );
}
