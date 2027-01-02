// Zones (card 13 API, cards 17 and 29 console; global zones v44): a zone
// hostname answered by lookup hosts. A site zone redirects to its site's
// edges (explicit fallback site only); a global zone has no site and sends
// each client to the nearest site with a ready edge. One table row per
// zone: scope or site, hostname, lookup hosts with their health, strategy,
// fallback and ready replicas. Routes are edited in a dialog with a review
// step; the redundancy check asks each lookup host separately, so a dead or
// lagging lookup shows before clients notice.

import { useEffect, useMemo, useState, type FormEvent } from "react";
import type { ApiError } from "../api/client";
import type { FleetNode, Session, Site } from "../api/types";
import { Combobox, type ComboOption } from "../components/Combobox";
import { Empty, Loading } from "../components/States";
import { linkHandler, navigate } from "../router";
import { canEdit, ConfirmButton, ConnLabel, nodePath, type Labels } from "../servers/common";
import { sharePath } from "../shares/model";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { Card, DataTable, Dialog, ReviewDialog, StatusBadge, useToast, type Column, type ReviewChange } from "../ui";
import { delivery, STRATEGIES, type DeliveryService, type RouteTest, type RoutingStrategy, type ZoneRoute, type ZoneScope } from "./api";
import type { DeliveryData } from "./DeliveryPage";
import { GeoStatusCard } from "./GeoStatus";
import { MultiPick } from "./MultiPick";
import { useEdges } from "./ServiceForm";
import { useResolutions } from "./Services";
import { lookupState, serviceHref, ZONES, zoneDnsHref, zoneTestHref } from "./serviceModel";
import { plainSiteError } from "./site/errors";
import { isSite } from "./site/model";
import { dnsFormOf, dnsOfForm, useDnsProviders, useZoneDnsStatuses, ZoneDnsCell, ZoneDnsSection, ZoneDnsView, type DnsForm } from "./ZoneDns";
import { dnsRollup, dnsSettingText } from "./zoneDns";
import { isGlobal, lookupSiteOf, SCOPES, zoneFormOf, zoneFormReady, zoneOwnsSite, zoneRequestOf, zoneRoutingText, zoneScopeLabel, zoneSitesText, type ZoneForm } from "./zoneModel";

const MAX_LOOKUPS = 16;

/** Lookup-role servers of site ("*": every site), for pickers and health. */
export function useLookups(site: string): { nodes: FleetNode[]; error: ApiError | null; loading: boolean; loaded: boolean; reload: () => void } {
  const [state, setState] = useState<{ nodes: FleetNode[]; error: ApiError | null; loading: boolean; loaded: boolean }>({ nodes: [], error: null, loading: false, loaded: false });
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    if (!site) {
      setState({ nodes: [], error: null, loading: false, loaded: false });
      return;
    }
    const ctl = new AbortController();
    setState((s) => ({ ...s, loading: true }));
    delivery.nodesWithRole("lookup", site === "*" ? undefined : site, ctl.signal).then(
      (nodes) => !ctl.signal.aborted && setState({ nodes, error: null, loading: false, loaded: true }),
      (e: unknown) => !ctl.signal.aborted && setState({ nodes: [], error: toApiError(e), loading: false, loaded: false }),
    );
    return () => ctl.abort();
  }, [site, nonce]);
  return { ...state, reload: () => setNonce((n) => n + 1) };
}

function lookupOptions(nodes: FleetNode[], siteName?: (id?: string) => string): ComboOption[] {
  return nodes
    .filter((f) => f.node.membership === "approved" || f.node.membership === "pending")
    .map((f) => ({ value: f.node.id, label: f.node.name, hint: `${f.node.hostname}${siteName && f.node.site_id ? ` · ${siteName(f.node.site_id)}` : ""} · ${f.health.connectivity}` }));
}

const strategyLabel = (s: string) => STRATEGIES.find((x) => x.value === s)?.label ?? s;
const serviceUrl = (s: DeliveryService) => `${s.domains[0] ?? ""}${s.path_prefix}`;
/** City of a site, when the controller knows it. */
const cityOf = (s: Site | undefined) => (s as { city?: string } | undefined)?.city ?? "";

interface Row {
  key: string;
  siteId: string;
  service: DeliveryService | undefined;
  /** Absent: the service targets the site but no route answers for it yet. */
  zone?: ZoneRoute;
}

type Editing = { zone: ZoneRoute; dns?: boolean } | { serviceId: string; siteId: string };

export function ZonesView({
  session,
  labels,
  data,
  serviceId = "",
  dnsZoneId = "",
}: {
  session: Session;
  labels: Labels;
  data: DeliveryData;
  serviceId?: string;
  /** ?dns=<zone>: show that zone's DNS records instead of the list. */
  dnsZoneId?: string;
}) {
  const edit = canEdit(session);
  const [editing, setEditing] = useState<Editing | null>(null);
  const [checking, setChecking] = useState<ZoneRoute | null>(null);
  const lookups = useLookups("*");
  const edges = useEdges();
  const dns = useZoneDnsStatuses(data.zones);
  const svc = data.services.find((s) => s.id === serviceId);
  // ?service=… narrows the table to one service's zones.
  const shown = serviceId ? data.zones.filter((z) => z.service_id === serviceId) : data.zones;
  const res = useResolutions(useMemo(() => [...new Set((serviceId ? [serviceId] : data.zones.map((z) => z.service_id)).filter((id) => data.services.some((s) => s.id === id)))], [serviceId, data.zones, data.services]));
  const siteOfEdge = useMemo(() => new Map(edges.nodes.map((n) => [n.node.id, n.node.site_id ?? ""])), [edges.nodes]);
  const lookupById = useMemo(() => new Map(lookups.nodes.map((n) => [n.node.id, n])), [lookups.nodes]);

  /** Edges that serve the service now in the sites covers accepts; null while unknown. */
  const ready = (sid: string, covers: (siteId: string) => boolean): number | null => {
    const r = res[sid];
    if (!r || edges.error || siteOfEdge.size === 0) return null;
    return r.targets.filter((t) => t.state === "serving" && covers(siteOfEdge.get(t.node_id) ?? "")).length;
  };
  const healthy = (z: ZoneRoute): number | null =>
    lookups.loaded ? z.lookup_node_ids.filter((id) => lookupById.get(id)?.node.membership === "approved" && lookupById.get(id)?.health.connectivity === "online").length : null;

  const rows: Row[] = shown.map((z) => ({ key: z.id, siteId: z.site_id ?? "", service: data.services.find((s) => s.id === z.service_id), zone: z }));
  if (svc) {
    // Sites the service is placed on (chosen sites, and sites of its resolved targets) without a route.
    const sites = new Set<string>(svc.targets.site_ids ?? []);
    for (const t of res[svc.id]?.targets ?? []) {
      const s = siteOfEdge.get(t.node_id);
      if (s && t.state !== "excluded") sites.add(s);
    }
    for (const siteId of sites) if (!shown.some((z) => zoneOwnsSite(z, siteId))) rows.push({ key: `new-${siteId}`, siteId, service: svc });
  }
  // A global zone has no site: it is named "Global", never an empty site.
  const rowName = (r: Row) => (r.zone ? zoneScopeLabel(r.zone, labels.siteName) : labels.siteName(r.siteId));
  rows.sort((a, b) => rowName(a).localeCompare(rowName(b)) || (a.zone?.hostname ?? "").localeCompare(b.zone?.hostname ?? ""));
  const weak = shown.filter((z) => lookupState(z.lookup_node_ids.length, healthy(z)).weak).length;

  const serviceOptions: ComboOption[] = [
    { value: "", label: "All services" },
    ...data.services.map((s) => ({ value: s.id, label: serviceUrl(s), hint: s.name })),
  ];

  const columns: Column<Row>[] = [
    {
      id: "zone",
      header: "Zone",
      rowHeader: true,
      cell: (r) => {
        const sub = r.zone && isGlobal(r.zone) ? zoneSitesText(r.zone, labels.siteName) : cityOf(labels.sites.find((s) => s.id === r.siteId));
        return (
          <div className="dl-zone">
            <b>{rowName(r)}</b>
            {sub ? <small className={r.zone && isGlobal(r.zone) ? "dl-zone-sites" : undefined}>{sub}</small> : null}
          </div>
        );
      },
    },
    ...(serviceId
      ? []
      : ([
          {
            id: "service",
            header: "Service",
            optional: true,
            cell: (r) => (r.service ? serviceUrl(r.service) : <span className="muted">Unknown service</span>),
          },
        ] satisfies Column<Row>[])),
    { id: "hostname", header: "Hostname", cell: (r) => (r.zone ? <span className="mono dl-nowrap">{r.zone.hostname}</span> : <StatusBadge tone="warn">Not routed</StatusBadge>) },
    {
      id: "lookups",
      header: "Lookup servers",
      cell: (r) => {
        if (!r.zone) return <span className="muted">—</span>;
        const ids = r.zone.lookup_node_ids;
        const st = lookupState(ids.length, healthy(r.zone));
        // Strategy and fallback sit under the lookups that apply them: the DNS column needs the room.
        return (
          <div className="dl-zone dl-lookup-cell">
            <span className="dl-lookups">
              <span>
                {ids.length
                  ? ids.map((id, i) => (
                      <span key={id} className="dl-nowrap">
                        {lookupById.get(id)?.node.name ?? id}
                        {i < ids.length - 1 ? ", " : ""}
                      </span>
                    ))
                  : "—"}
              </span>
              {st.text ? <StatusBadge tone={st.tone}>{st.text}</StatusBadge> : null}
            </span>
            <small>
              {strategyLabel(r.zone.strategy)} · {zoneRoutingText(r.zone, labels.siteName)}
            </small>
          </div>
        );
      },
    },
    {
      id: "ready",
      header: "Ready",
      cell: (r) => {
        const z = r.zone;
        const n = r.service ? ready(r.service.id, z ? (s) => zoneOwnsSite(z, s) : (s) => s === r.siteId) : null;
        if (n === null) return <span className="muted">—</span>;
        return n ? n : <StatusBadge tone="warn">0</StatusBadge>;
      },
    },
    {
      id: "dns",
      header: "DNS",
      cell: (r) => (r.zone ? <ZoneDnsCell zone={r.zone} status={dns.byZone[r.zone.id]} error={dns.errors[r.zone.id]} /> : <span className="muted">—</span>),
    },
    {
      id: "actions",
      header: <span className="dl-sr">Actions</span>,
      cell: (r) => {
        const z = r.zone;
        const name = z?.hostname ?? labels.siteName(r.siteId);
        if (!z)
          return edit && r.service ? (
            <div className="actions dl-row-actions">
              <button type="button" className="small-btn" onClick={() => setEditing({ serviceId: r.service!.id, siteId: r.siteId })} aria-label={`Add a route for ${name}`}>
                Add route
              </button>
            </div>
          ) : null;
        const test = zoneTestHref(z.id);
        return (
          <div className="actions dl-row-actions">
            <a className="button small-btn" href={test} onClick={linkHandler(test)} aria-label={`Test a URL on ${name}`}>
              Test
            </a>
            <button type="button" className="small-btn" onClick={() => setChecking(z)} aria-label={`Check the lookups of ${name}`}>
              Check
            </button>
            <a className="button small-btn" href={zoneDnsHref(z.id, serviceId)} onClick={linkHandler(zoneDnsHref(z.id, serviceId))} aria-label={`DNS records of ${name}`}>
              DNS
            </a>
            {edit ? (
              <button type="button" className="small-btn" onClick={() => setEditing({ zone: z })} aria-label={`Edit zone ${name}`}>
                Edit
              </button>
            ) : null}
          </div>
        );
      },
    },
  ];

  const suspended = svc ? res[svc.id]?.suspended : undefined;
  const shareTo = svc && svc.origin.kind !== "proxy" && svc.origin.share_id ? sharePath(svc.origin.share_id, "placement") : "";
  const serviceTo = svc ? serviceHref(svc.id) : "";
  const dialog = editing ? (
    <ZoneDialog
      key={"zone" in editing ? editing.zone.id : `new-${editing.serviceId}-${editing.siteId}`}
      labels={labels}
      data={data}
      {...("zone" in editing ? { existing: editing.zone, focusDns: !!editing.dns } : { preset: editing })}
      onClose={() => setEditing(null)}
    />
  ) : null;
  if (dnsZoneId) {
    // ?dns=<zone> shows one zone's DNS records instead of the list (alerts link here).
    const z = data.zones.find((x) => x.id === dnsZoneId);
    const listHref = serviceId ? serviceHref(serviceId, "zones") : `${ZONES}#zones`;
    return (
      <div className="stack wide">
        <a className="page-back" href={listHref} onClick={linkHandler(listHref)}>
          <span aria-hidden="true">← </span>
          Zone routing
        </a>
        {z ? (
          <ZoneDnsView key={z.id} zone={z} siteName={zoneScopeLabel(z, labels.siteName)} edit={edit} onEdit={() => setEditing({ zone: z, dns: true })} onStatus={dns.put} />
        ) : data.loaded ? (
          <Card title="DNS records" level={3}>
            <Empty title="Zone not found">The zone route was deleted, or the link is out of date.</Empty>
          </Card>
        ) : (
          <Loading label="Loading zone" />
        )}
        {dialog}
      </div>
    );
  }
  const rollup = dnsRollup(shown, dns.byZone);
  return (
    <div className="stack wide">
      {data.services.length ? (
        <div className="dl-bar">
          <Field label="Service">
            {(p) => (
              <Combobox
                id={p.id}
                value={serviceId}
                options={serviceOptions}
                placeholder="Find service"
                onChange={(v) => navigate(v ? serviceHref(v, "zones") : `${ZONES}#zones`, { replace: true })}
              />
            )}
          </Field>
          {shareTo ? (
            <a href={shareTo} onClick={linkHandler(shareTo)}>
              View share
            </a>
          ) : null}
          {serviceTo ? (
            <a href={serviceTo} onClick={linkHandler(serviceTo)}>
              View service
            </a>
          ) : null}
        </div>
      ) : null}
      <Card
        title={`Zone routing · ${svc ? serviceUrl(svc) : "All services"}`}
        titleId="area-zones"
        actions={suspended ? <StatusBadge tone="bad">Customer suspended</StatusBadge> : <StatusBadge tone="good">HTTP 307 · Path preserved</StatusBadge>}
      >
        <p>
          DNS points each zone hostname at its lookup servers. A lookup picks an eligible replica in the same zone, rechecks it, then redirects; it never
          proxies content. Other zones are used only through an explicit fallback. A global zone has no site: its lookups send each client to the nearest site
          with an eligible replica.
        </p>
        {weak ? (
          <p className="tone-warn dl-warn">
            {weak} zone{weak === 1 ? "" : "s"} with fewer than two healthy lookup servers · Single point of failure
          </p>
        ) : null}
        <InlineError error={lookups.error ?? edges.error} />
      </Card>
      <Card
        title="Zones"
        level={3}
        meta={data.loaded ? (serviceId ? `${shown.length} of ${data.zones.length} routed` : `${data.zones.length} routed`) : undefined}
        flush
        actions={
          <>
            {rollup ? <span className="muted small zd-rollup">{rollup}</span> : null}
            {edit && data.services.length ? (
              <button type="button" className="primary" onClick={() => setEditing({ serviceId, siteId: "" })}>
                + Add zone route
              </button>
            ) : null}
          </>
        }
      >
        {!data.loaded ? (
          <div className="ui-card-body">
            <Loading label="Loading zones" />
          </div>
        ) : (
          <DataTable
            caption="Zone routes by site"
            rows={rows}
            rowKey={(r) => r.key}
            columns={columns}
            empty={
              <div className="ui-card-body">
                {data.services.length === 0 ? (
                  <Empty
                    title="No services to route"
                    action={
                      <a className="button" href="/delivery#services" onClick={linkHandler("/delivery#services")}>
                        Open Delivery
                      </a>
                    }
                  >
                    Publish a service in Delivery before configuring zone routing.
                  </Empty>
                ) : svc ? (
                  <Empty title={`No zone is targeted by ${svc.name}`}>Add a zone route, or update the service placement first.</Empty>
                ) : (
                  <Empty title="No zones yet">Add a zone route to send a zone hostname through lookup servers to a published service.</Empty>
                )}
              </div>
            }
          />
        )}
      </Card>
      {data.zones.some(isGlobal) ? <GeoStatusCard edit={edit} /> : null}
      {dialog}
      <Dialog
        open={!!checking}
        title={checking ? `Lookup redundancy · ${checking.hostname}` : "Lookup redundancy"}
        onClose={() => setChecking(null)}
        size="lg"
        footer={
          <button type="button" onClick={() => setChecking(null)}>
            Close
          </button>
        }
      >
        {checking ? <Redundancy key={checking.id} z={checking} data={data} /> : null}
      </Dialog>
    </div>
  );
}

/** Asks every lookup host of z for the service's path prefix, one by one. */
function Redundancy({ z, data }: { z: ZoneRoute; data: DeliveryData }) {
  const lookups = useLookups(lookupSiteOf(z));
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
    <div className="stack wide" aria-live="polite">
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
                  <td data-label="Connectivity">
                    {n ? <ConnLabel c={n.health.connectivity} at={n.health.last_heartbeat_at} /> : <span className="muted">{isGlobal(z) ? "not a lookup server" : "not in this site"}</span>}
                  </td>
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
/** Create or edit a zone route: the form, then a review of what changes before it is saved. */
function ZoneDialog({
  labels,
  data,
  existing,
  preset,
  focusDns,
  onClose,
}: {
  labels: Labels;
  data: DeliveryData;
  existing?: ZoneRoute;
  preset?: { serviceId: string; siteId: string };
  /** Opened from the DNS records view: focus starts in the DNS section. */
  focusDns?: boolean | undefined;
  onClose: () => void;
}) {
  const toast = useToast();
  // Scope and site_ids live in the form from the start, so saving a zone that was created over the API keeps them.
  const [form, setForm] = useState<ZoneForm>(() => {
    const edgeDomain = data.services.find((s) => s.id === preset?.serviceId)?.domains[0];
    return zoneFormOf(existing, { ...preset, ...(edgeDomain ? { edgeDomain } : {}) });
  });
  const set = (patch: Partial<ZoneForm>) => setForm((f) => ({ ...f, ...patch }));
  const [review, setReview] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const global = form.scope === "global";
  const lookups = useLookups(global ? "*" : form.site);
  const [dns, setDns] = useState<DnsForm>(() => dnsFormOf(existing?.dns));
  const dnsProviders = useDnsProviders();
  const dnsReq = dnsOfForm(dns);
  const providerName = (id: string) => dnsProviders.providers?.find((p) => p.id === id)?.name ?? id;
  const ids = form.lookupIds;

  // Turning DNS management off is sent explicitly; a zone that never had it sends nothing.
  const req = zoneRequestOf(form, dnsReq ? dnsReq : existing?.dns ? null : undefined);
  const done = (title: string) => {
    toast({ tone: "good", title });
    data.reload();
    onClose();
  };
  const save = async () => {
    setBusy(true);
    setError(null);
    try {
      if (existing) await delivery.updateZone(existing.id, existing.revision, req);
      else await delivery.createZone(req);
      done(`${existing ? "Saved" : "Created"} zone ${req.hostname}`);
    } catch (err) {
      // Refusals about whole-site services (contract v51 section 5.1) in plain words, next to their field.
      const e = plainSiteError(toApiError(err), { service: (id) => data.services.find((s) => s.id === id)?.name, zone: (id) => data.zones.find((z) => z.id === id)?.hostname });
      setError(e);
      // Field errors are shown next to the field.
      if (e.field) setReview(false);
    } finally {
      setBusy(false);
    }
  };
  const del = async () => {
    if (!existing) return;
    setBusy(true);
    setError(null);
    try {
      await delivery.deleteZone(existing.id, existing.revision);
      done(`Deleted zone ${existing.hostname}`);
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };

  const fe = (f: string) => fieldError(error, f);
  const siteOpts = labels.sites.map((s) => ({ value: s.id, label: s.name, hint: cityOf(s) || s.id }));
  const opts = lookupOptions(lookups.nodes, global ? labels.siteName : undefined);
  // Keep assigned IDs nameable even if they left the site.
  for (const id of ids) if (!opts.some((o) => o.value === id)) opts.push({ value: id, label: id, hint: global ? "not a lookup server" : "not a lookup of this site" });
  const lookupName = (id: string) => opts.find((o) => o.value === id)?.label ?? id;
  const ready = zoneFormReady(form);
  const title = existing ? `Zone routing · ${zoneScopeLabel(existing, labels.siteName)}` : "Add zone route";

  const names = (list: string[]) => list.map(lookupName).join(", ") || "None";
  const fb = (z: Pick<ZoneRoute, "scope" | "fallback_site_id">) => (isGlobal(z) ? "Every site, nearest first" : z.fallback_site_id ? labels.siteName(z.fallback_site_id) : "Local only");
  const scopeText = (s: ZoneScope | undefined) => SCOPES.find((x) => x.value === (s ?? "site"))?.label ?? s;
  const sitesKey = (z: Pick<ZoneRoute, "scope" | "site_id" | "site_ids">) => `${isGlobal(z) ? "global" : "site"} ${z.site_id ?? ""} ${(z.site_ids ?? []).join()}`;
  const all: (ReviewChange & { changed: boolean })[] = [
    { label: "Service", after: data.serviceName(form.service), before: existing ? data.serviceName(existing.service_id) : undefined, changed: existing?.service_id !== form.service },
    { label: "Scope", after: scopeText(form.scope), before: existing ? scopeText(existing.scope) : undefined, changed: !existing || isGlobal(existing) !== global },
    {
      label: global ? "Sites" : "Site",
      after: zoneSitesText(req, labels.siteName),
      before: existing ? zoneSitesText(existing, labels.siteName) : undefined,
      changed: !existing || sitesKey(existing) !== sitesKey(req),
    },
    { label: "Zone hostname", after: req.hostname, before: existing?.hostname, changed: existing?.hostname !== req.hostname },
    { label: "Edge domain", after: req.edge_domain, before: existing?.edge_domain, changed: existing?.edge_domain !== req.edge_domain },
    { label: "Lookup servers", after: names(ids), before: existing ? names(existing.lookup_node_ids) : undefined, changed: !existing || existing.lookup_node_ids.join() !== ids.join() },
    { label: "Strategy", after: strategyLabel(form.strategy), before: existing ? strategyLabel(existing.strategy) : undefined, changed: existing?.strategy !== form.strategy },
    { label: "Fallback", after: fb(req), before: existing ? fb(existing) : undefined, changed: existing ? fb(existing) !== fb(req) : !global && !!form.fallback },
    {
      label: "DNS records",
      after: dnsSettingText(dnsReq, providerName),
      before: existing ? dnsSettingText(existing.dns, providerName) : undefined,
      changed: existing ? dnsSettingText(existing.dns, providerName) !== dnsSettingText(dnsReq, providerName) : !!dnsReq,
    },
  ];
  const changes: ReviewChange[] = all.filter((c) => c.changed).map(({ changed: _c, ...c }) => c);

  const lookupImpact =
    ids.length > 1
      ? `Lookup servers pick up the route with their next snapshot.${dnsReq ? "" : " Point the zone hostname at them in DNS."}`
      : ids.length
        ? "Single lookup server: the zone hostname fails when it is down."
        : "No lookup server: the zone hostname will not answer.";
  // Only when the scope itself changes: saving a global zone unchanged needs no reminder.
  const globalImpact =
    global && !(existing && isGlobal(existing))
      ? "Global zone: each client is sent to the nearest site with a ready edge, located by IP address (IP geolocation by DB-IP). Lookup servers need Eridian 1.1.11 or newer."
      : !global && existing && isGlobal(existing)
        ? "The zone stops being global: only the chosen site (and its fallback) answers."
        : "";
  const dnsImpact = dnsReq
    ? `Eridian keeps this zone's DNS records correct through ${providerName(dnsReq.provider_id)}. ${
        dnsReq.adopt ? "Records that already exist for these names are replaced." : "Records that already exist with other values are left alone and reported as conflicts."
      }`
    : existing?.dns
      ? "DNS management stops: the records Eridian created for this zone are removed from DNS."
      : "";
  const impact = (
    <>
      {lookupImpact}
      {[globalImpact, dnsImpact].filter(Boolean).map((t) => (
        <span key={t}>
          <br />
          {t}
        </span>
      ))}
    </>
  );
  return (
    <>
      <Dialog
        open={!review}
        title={title}
        onClose={onClose}
        size="lg"
        dismissible={!busy}
        footer={
          <>
            {existing ? <ConfirmButton label="Delete" name={`Delete zone ${existing.hostname}`} message={`Stop answering ${existing.hostname}?`} disabled={busy} onConfirm={() => void del()} /> : null}
            <button type="button" onClick={onClose} disabled={busy}>
              Cancel
            </button>
            <button type="submit" form="zone-route-form" className="primary" disabled={busy || !ready}>
              Review routing
            </button>
          </>
        }
      >
        <p className="muted">
          {global
            ? "Lookup servers answer this hostname and redirect each client to a ready replica in the nearest site."
            : "Lookup servers answer this hostname and redirect to a ready replica of the site."}
        </p>
        <form
          id="zone-route-form"
          className="form-grid"
          aria-label={existing ? `Edit zone ${existing.hostname}` : "Create zone"}
          onSubmit={(e: FormEvent) => {
            e.preventDefault();
            setError(null);
            setReview(true);
          }}
        >
          <Field
            label="Service"
            hint={data.services.some(isSite) ? "Whole-site services are not listed: they are served on their own domains, without a lookup redirect." : undefined}
            error={fe("service_id") ?? (isSite(data.services.find((s) => s.id === form.service)) ? "This service is a whole site. It is served on its own domains and cannot have a zone route." : undefined)}
          >
            {(p) => (
              <Combobox
                id={p.id}
                value={form.service}
                onChange={(v) => {
                  const sv = data.services.find((s) => s.id === v);
                  set({ service: v, ...(sv && !form.edgeDomain && sv.domains[0] ? { edgeDomain: sv.domains[0] } : {}) });
                }}
                placeholder="Search services…"
                // A whole site gets no zone route (contract v51 section 5.1); one already chosen stays visible so the refusal has its field.
                options={data.services.filter((s) => !isSite(s) || s.id === form.service).map((s) => ({ value: s.id, label: s.name, hint: s.domains.join(", ") }))}
              />
            )}
          </Field>
          <Field label="Scope" hint={SCOPES.find((s) => s.value === form.scope)?.hint} error={fe("scope")}>
            {(p) => (
              <select
                {...p}
                value={form.scope}
                onChange={(e) => {
                  const scope = e.target.value as ZoneScope;
                  // Global lookups may be in any site, so they are kept; a site zone's lookups must be of its site.
                  set({ scope, ...(scope === "site" ? { lookupIds: [] } : {}) });
                }}
              >
                {SCOPES.map((s) => (
                  <option key={s.value} value={s.value}>
                    {s.label}
                  </option>
                ))}
              </select>
            )}
          </Field>
          {global ? (
            <Field label="Restrict to sites" hint="Optional. Empty: every site with a ready edge of the service." error={fe("site_ids") ?? fe("site_id") ?? fe("fallback_site_id")}>
              {(p) => (
                <MultiPick
                  id={p.id}
                  label="sites"
                  values={form.siteIds}
                  onChange={(siteIds) => set({ siteIds })}
                  options={siteOpts}
                  placeholder="Every site · search to restrict…"
                  {...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {})}
                />
              )}
            </Field>
          ) : (
            <Field label="Site" hint="Lookups and edges of this site answer the zone." error={fe("site_id") ?? fe("site_ids")}>
              {(p) => (
                // Lookup hosts belong to the site: changing it clears them.
                <Combobox id={p.id} value={form.site} onChange={(v) => set(v === form.site ? {} : { site: v, lookupIds: [] })} placeholder="Search sites…" options={siteOpts} />
              )}
            </Field>
          )}
          <Field
            label="Zone hostname"
            hint={`DNS name pointed at the lookup servers, e.g. ${global ? "cdn.example.com" : "sfo.cdn.example.com"}.`}
            error={fe("hostname")}
          >
            {(p) => (
              <input {...p} value={form.hostname} required maxLength={253} spellCheck={false} {...(focusDns ? {} : { "data-autofocus": "" })} onChange={(e) => set({ hostname: e.target.value })} />
            )}
          </Field>
          <Field label="Edge domain" hint="Clients are redirected to <edge name>.<edge domain>." error={fe("edge_domain")}>
            {(p) => <input {...p} value={form.edgeDomain} required spellCheck={false} onChange={(e) => set({ edgeDomain: e.target.value })} />}
          </Field>
          <Field
            label="Lookup servers"
            hint={
              global || form.site
                ? lookups.loading
                  ? "Loading lookup servers…"
                  : `${lookups.nodes.length} lookup server(s) ${global ? "in any site" : "in this site"}.`
                : "Choose a site first."
            }
            error={fe("lookup_node_ids") ?? (lookups.error?.message || undefined)}
          >
            {(p) => (
              <MultiPick
                id={p.id}
                label="lookup servers"
                values={ids}
                onChange={(lookupIds) => set({ lookupIds })}
                options={opts}
                max={MAX_LOOKUPS}
                {...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {})}
              />
            )}
          </Field>
          <Field label="Strategy" hint={global ? "How a lookup chooses among ready edges inside the nearest site." : "How a lookup chooses among ready edges holding the file."} error={fe("strategy")}>
            {(p) => (
              <select {...p} value={form.strategy} onChange={(e) => set({ strategy: e.target.value as RoutingStrategy })}>
                {STRATEGIES.map((s) => (
                  <option key={s.value} value={s.value}>
                    {s.label}
                  </option>
                ))}
              </select>
            )}
          </Field>
          {global ? null : (
            <Field label="Fallback zone" hint="Used only when no local replica is eligible; never chains to a third zone." error={fe("fallback_site_id")}>
              {(p) => (
                <Combobox
                  id={p.id}
                  value={form.fallback}
                  onChange={(fallback) => set({ fallback })}
                  placeholder="Local only"
                  options={[{ value: "", label: "Local only" }, ...siteOpts.filter((o) => o.value !== form.site)]}
                />
              )}
            </Field>
          )}
        </form>
        {(global || form.site) && ids.length < 2 ? (
          <p className="tone-warn dl-warn">{ids.length ? "Single lookup server · Add a second for redundancy" : "No lookup server assigned · The zone hostname will not answer"}</p>
        ) : null}
        <ZoneDnsSection
          value={dns}
          onChange={setDns}
          routing={{ hostname: form.hostname, edgeDomain: form.edgeDomain, siteId: global ? "" : form.site, fallbackSiteId: global ? "" : form.fallback, lookupIds: ids, global, siteIds: global ? form.siteIds : [] }}
          lookups={lookups.nodes}
          existing={existing}
          providers={dnsProviders.providers}
          providersError={dnsProviders.error}
          error={error}
          autoFocus={focusDns}
        />
        <InlineError error={error} />
      </Dialog>
      <ReviewDialog
        open={review}
        title={`Route ${zoneScopeLabel(req, labels.siteName)} · ${req.hostname}`}
        changes={changes}
        impact={impact}
        confirmLabel={existing ? "Save zone" : "Create zone"}
        busy={busy}
        error={error?.message}
        onConfirm={() => void save()}
        onClose={() => {
          if (!busy) setReview(false);
        }}
      />
    </>
  );
}
