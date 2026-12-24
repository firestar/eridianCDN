// Managed zone DNS records in the console (contract v41): the DNS column of
// the Zones list, the "DNS records" section of the zone editor and the
// records view of one zone (sync now, take over a conflicting record).
// Wire types and the pure helpers live in zoneDns.ts.

import { useCallback, useEffect, useMemo, useState } from "react";
import type { ApiError } from "../api/client";
import type { FleetNode } from "../api/types";
import { Loading } from "../components/States";
import { ago, ConfirmButton, usePoll, when } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { Card, DataTable, StatusBadge, useToast, utcClock, type Column } from "../ui";
import { acmeDns, type DnsProvider } from "./acmeDns";
import { delivery, type ZoneRoute } from "./api";
import {
  changeInfo,
  countsText,
  dnsBadge,
  dnsDetail,
  FAMILIES,
  familiesOf,
  foundParts,
  keptAtPrevious,
  previewChange,
  previewRecords,
  notInSyncRecords,
  previousProviderName,
  previousRecords,
  providerChoices,
  providerLabel,
  recordWhy,
  roleText,
  settling,
  stateInfo,
  ttlOf,
  ttlOptions,
  until,
  zoneDns,
  type PortAddress,
  type PreviewChange,
  type PreviewNode,
  type ZoneDns,
  type ZoneDnsFamilies,
  type ZoneDnsRecord,
  type ZoneDnsStatus,
} from "./zoneDns";

// ---- statuses of the managed zones (Zones list) ----

export interface ZoneDnsStatuses {
  byZone: Record<string, ZoneDnsStatus | undefined>;
  errors: Record<string, ApiError | undefined>;
  /** Replaces one zone's status (after a sync or take-over in the records view). */
  put: (st: ZoneDnsStatus) => void;
  reload: () => void;
}

/** Loads the DNS status of every zone that manages DNS (others are never asked) and keeps it fresh. */
export function useZoneDnsStatuses(zones: readonly ZoneRoute[]): ZoneDnsStatuses {
  // Zone revisions are part of the key: a saved DNS setting reloads its status.
  const key = useMemo(
    () =>
      zones
        .filter((z) => z.dns)
        .map((z) => `${z.id}@${z.revision}`)
        .sort()
        .join(","),
    [zones],
  );
  const [state, setState] = useState<{ byZone: Record<string, ZoneDnsStatus | undefined>; errors: Record<string, ApiError | undefined> }>({ byZone: {}, errors: {} });
  const load = useCallback(
    async (signal?: AbortSignal) => {
      const ids = key ? key.split(",").map((k) => k.slice(0, k.indexOf("@"))) : [];
      const byZone: Record<string, ZoneDnsStatus | undefined> = {};
      const errors: Record<string, ApiError | undefined> = {};
      // A few at a time: a cluster may route hundreds of zones.
      for (let i = 0; i < ids.length; i += 8) {
        await Promise.all(
          ids.slice(i, i + 8).map((id) =>
            zoneDns.status(id, signal).then(
              (st) => void (byZone[id] = st),
              (e: unknown) => void (errors[id] = toApiError(e)),
            ),
          ),
        );
        if (signal?.aborted) return;
      }
      // A failed refresh keeps the last status it had.
      setState((prev) => {
        for (const id of ids) if (!byZone[id] && prev.byZone[id]) byZone[id] = prev.byZone[id];
        return { byZone, errors };
      });
    },
    [key],
  );
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  const busy = Object.values(state.byZone).some((st) => settling(st));
  usePoll(() => void load(), busy ? 4_000 : 30_000, key !== "");
  const put = useCallback((st: ZoneDnsStatus) => setState((prev) => ({ byZone: { ...prev.byZone, [st.zone_id]: st }, errors: { ...prev.errors, [st.zone_id]: undefined } })), []);
  const reload = useCallback(() => void load(), [load]);
  return { ...state, put, reload };
}

/** DNS column of the Zones list: one badge and a line saying what is behind it. */
export function ZoneDnsCell({ zone, status, error }: { zone: ZoneRoute; status: ZoneDnsStatus | undefined; error: ApiError | undefined }) {
  if (zone.dns && !status && error)
    return (
      <div className="zd-cell">
        <span>
          <StatusBadge tone="bad">Unknown</StatusBadge>
        </span>
        <small>{error.message}</small>
      </div>
    );
  const b = dnsBadge(zone.dns, status);
  const detail = dnsDetail(zone.dns, status, ago);
  return (
    <div className="zd-cell">
      <span>
        <StatusBadge tone={b.tone}>{b.text}</StatusBadge>
      </span>
      {detail ? <small>{detail}</small> : null}
    </div>
  );
}

// ---- records view of one zone ----

const kindTitle: Record<string, string> = {
  cloudflare: "Cloudflare",
  route53: "Route 53",
  azure_dns: "Azure DNS",
  google_dns: "Google Cloud DNS",
  rfc2136: "RFC 2136",
  eridian: "Eridian nameservers",
};

function Values({ values, empty }: { values: readonly string[]; empty: string }) {
  if (values.length === 0) return <span className="muted small">{empty}</span>;
  return (
    <span className="zd-values mono">
      {values.map((v) => (
        <span key={v}>{v}</span>
      ))}
    </span>
  );
}

/** The DNS records of one zone: what Eridian wants, what the provider holds, and why they differ. */
export function ZoneDnsView({
  zone,
  siteName,
  edit,
  onEdit,
  onStatus,
}: {
  zone: ZoneRoute;
  siteName: string;
  edit: boolean;
  onEdit: () => void;
  /** Every status this view loads, so the list behind it stays current. */
  onStatus?: (st: ZoneDnsStatus) => void;
}) {
  const toast = useToast();
  const [st, setSt] = useState<ZoneDnsStatus | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState("");
  const got = useCallback(
    (next: ZoneDnsStatus) => {
      setSt(next);
      setError(null);
      onStatus?.(next);
    },
    [onStatus],
  );
  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const next = await zoneDns.status(zone.id, signal);
        if (!signal?.aborted) got(next);
      } catch (e) {
        if (!signal?.aborted) setError(toApiError(e));
      }
    },
    [zone.id, got],
  );
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
    // The zone's revision: a saved DNS setting reloads the records.
  }, [load, zone.revision]);
  usePoll(() => void load(), settling(st) ? 3_000 : 30_000, !busy);

  const act = async (what: string, done: (next: ZoneDnsStatus) => string, fn: () => Promise<ZoneDnsStatus>) => {
    setBusy(what);
    setOpError(null);
    try {
      const next = await fn();
      got(next);
      toast({ tone: "good", title: done(next) });
    } catch (e) {
      setOpError(toApiError(e));
    } finally {
      setBusy("");
    }
  };
  const sync = () => act("sync", (next) => `Checked ${next.records.length} DNS record${next.records.length === 1 ? "" : "s"} of ${zone.hostname}`, () => zoneDns.sync(zone.id));
  const adopt = (r: ZoneDnsRecord) => act(`${r.name} ${r.type}`, () => `Took over ${r.name}`, () => zoneDns.adopt(zone.id, r.name, r.type));
  const removePrevious = () =>
    act(
      "previous",
      (next) => {
        const left = previousRecords(next).length;
        return left ? `${left} record${left === 1 ? "" : "s"} could not be removed at the previous provider` : "Removed the records at the previous provider";
      },
      () => zoneDns.removePrevious(zone.id),
    );

  const dns = zone.dns ?? null;
  const kept = previousRecords(st);
  const keptAt = kept.map(previousProviderName).find(Boolean) ?? "";
  const refused = notInSyncRecords(opError);
  const badge = dnsBadge(dns, st);
  const columns: Column<ZoneDnsRecord>[] = [
    { id: "name", header: "Record", rowHeader: true, cell: (r) => <span className="mono zd-name">{r.name}</span> },
    { id: "type", header: "Type", cell: (r) => r.type },
    { id: "wanted", header: "Wanted", cell: (r) => <Values values={r.wanted} empty={r.role === "stale" ? "— (no longer wanted)" : "— (no address yet)"} /> },
    {
      id: "found",
      header: "In DNS",
      cell: (r) =>
        r.found.length === 0 ? (
          <span className="muted small">{r.checked_at ? "— (no record)" : "not checked yet"}</span>
        ) : (
          <span className="zd-values mono">
            {foundParts(r).map((p) =>
              p.differs ? (
                <del key={p.value} className="zd-old">
                  {p.value}
                </del>
              ) : (
                <span key={p.value}>{p.value}</span>
              ),
            )}
          </span>
        ),
    },
    {
      id: "state",
      header: "Status",
      cell: (r) => {
        // Kept at the previous provider: waits for the operator, not a pass.
        const s = keptAtPrevious(r) && r.state === "removing" ? { label: "Kept", tone: "warn" as const } : stateInfo[r.state];
        return <StatusBadge tone={s.tone}>{s.label}</StatusBadge>;
      },
    },
    {
      id: "why",
      header: "Why",
      cell: (r) => (
        <span className="zd-why">
          {recordWhy(r)}
          {r.state === "in_sync" && r.changed_at ? (
            <span title={when(r.changed_at)}>
              {" "}
              · written {ago(r.changed_at)}
            </span>
          ) : null}
        </span>
      ),
    },
    {
      id: "actions",
      header: <span className="dl-sr">Actions</span>,
      cell: (r) =>
        edit && dns && r.state === "conflict" ? (
          <div className="actions dl-row-actions zd-take">
            <ConfirmButton
              label="Take over"
              name={`Take over ${r.name} ${r.type}`}
              confirmLabel="Replace it"
              className="primary small-btn"
              message={`Replace ${r.found.join(", ")} with ${r.wanted.join(", ")}? Eridian manages the record from then on.`}
              disabled={!!busy}
              onConfirm={() => void adopt(r)}
            />
          </div>
        ) : null,
    },
  ];

  return (
    <Card
      title={`DNS records · ${siteName}`}
      titleId="area-zone-dns"
      level={3}
      meta={<StatusBadge tone={badge.tone}>{badge.text}</StatusBadge>}
      flush
      actions={
        edit ? (
          <>
            {dns ? (
              <button type="button" disabled={!!busy} onClick={() => void sync()}>
                {busy === "sync" ? "Syncing…" : "Sync now"}
              </button>
            ) : null}
            {kept.length ? (
              <ConfirmButton
                label={busy === "previous" ? "Removing…" : "Remove records at previous provider"}
                name="Remove records at previous provider"
                confirmLabel="Remove them"
                message={`Remove the ${kept.length} record${kept.length === 1 ? "" : "s"} Eridian kept at ${keptAt || "the previous DNS provider"} (${kept.map((r) => `${r.name} ${r.type}`).join(", ")})? Do this once the domain's delegation points at the new provider: resolvers still asking the previous one get no answer for these names. The controller refuses while a new record is not in sync.`}
                disabled={!!busy}
                onConfirm={() => void removePrevious()}
              />
            ) : null}
            <button type="button" onClick={onEdit}>
              Edit DNS settings
            </button>
          </>
        ) : undefined
      }
    >
      <div className="ui-card-body zd-summary">
        <dl className="kv">
          <div>
            <dt>Zone</dt>
            <dd className="mono">{zone.hostname}</dd>
          </div>
          <div>
            <dt>Provider</dt>
            <dd>
              {dns ? (
                <>
                  {st?.provider_name || dns.provider_id}{" "}
                  <span className="muted small">
                    ({st?.provider_kind ? `${kindTitle[st.provider_kind] ?? st.provider_kind}, ` : ""}
                    <span className="mono">{dns.provider_id}</span>)
                  </span>{" "}
                  · TTL {ttlOf(dns)} s · take over {dns.adopt ? "on" : "off"} · {familiesOf(dns) === "ipv4" ? "IPv4 only" : "IPv4 and IPv6"}
                </>
              ) : (
                "Not managed · you keep this zone's DNS records yourself"
              )}
            </dd>
          </div>
          {dns || st?.records.length ? (
            <div>
              <dt>Last sync</dt>
              <dd>
                {st ? (
                  <>
                    {st.last_sync ? <span title={when(st.last_sync)}>{utcClock(new Date(st.last_sync))} UTC</span> : "Not synced yet"} · {countsText(st)}
                    {st.next_sync ? ` · next pass ${until(st.next_sync)} or on the next change` : ""}
                  </>
                ) : (
                  "—"
                )}
              </dd>
            </div>
          ) : null}
        </dl>
        {st?.last_error ? (
          <p className="form-error" role="alert">
            DNS provider: {st.last_error}
          </p>
        ) : null}
        {error ? (
          <p className="form-error" role="alert">
            {error.message}
          </p>
        ) : null}
        {refused ? (
          <div className="form-error" role="alert">
            <p>
              Not removed: the zone's records at its new DNS provider are not in sync yet, and removing the previous ones now could leave resolvers without an answer.
              Sync now, or take over a conflicting record, and try again once these are in sync:
            </p>
            <ul className="mono small">
              {refused.map((r) => (
                <li key={r}>{r}</li>
              ))}
            </ul>
          </div>
        ) : (
          <InlineError error={opError} />
        )}
        {!dns && st && st.records.length === 0 ? (
          <p className="muted zd-note">
            Point <span className="mono">{zone.hostname}</span> at the lookup servers and each edge name under <span className="mono">{zone.edge_domain}</span> at its
            server yourself, or choose a DNS provider in the zone's DNS settings and Eridian keeps them correct.
          </p>
        ) : null}
      </div>
      {!st && !error ? (
        <div className="ui-card-body">
          <Loading label="Loading DNS records" />
        </div>
      ) : null}
      {st && (dns || st.records.length) ? (
        <DataTable
          caption={`DNS records of ${zone.hostname}`}
          rows={st.records}
          rowKey={(r) => `${r.name} ${r.type}${r.role === "stale" ? " stale" : ""}`}
          columns={columns}
          empty={
            <div className="ui-card-body">
              <p className="muted zd-note">No records yet: the zone has no approved lookup server or edge with a name.</p>
            </div>
          }
        />
      ) : null}
      {dns ? (
        <div className="ui-card-body zd-legend">
          <span className="muted small">States:</span> <StatusBadge tone="good">In sync</StatusBadge> <StatusBadge tone="accent">Creating / Updating / Removing</StatusBadge>{" "}
          <StatusBadge tone="warn">Conflict</StatusBadge> <StatusBadge tone="bad">Error</StatusBadge>{" "}
          <span className="muted small">(the provider's error text is shown; retried with backoff). Nothing outside these names is touched.</span>
        </div>
      ) : null}
    </Card>
  );
}

// ---- zone editor section ----

export interface DnsForm {
  /** "" : not managed. */
  provider: string;
  ttl: number;
  families: ZoneDnsFamilies;
  adopt: boolean;
}

export function dnsFormOf(d: ZoneDns | null | undefined): DnsForm {
  return { provider: d?.provider_id ?? "", ttl: ttlOf(d), families: familiesOf(d), adopt: !!d?.adopt };
}

/** ZoneRequest.dns for the form (null: not managed). */
export function dnsOfForm(f: DnsForm): ZoneDns | null {
  if (!f.provider) return null;
  return { provider_id: f.provider, ttl: f.ttl, ...(f.adopt ? { adopt: true } : {}), ...(f.families === "ipv4" ? { families: "ipv4" as const } : {}) };
}

/** DNS providers for the editor's select; null while loading. */
export function useDnsProviders(): { providers: DnsProvider[] | null; error: ApiError | null } {
  const [state, setState] = useState<{ providers: DnsProvider[] | null; error: ApiError | null }>({ providers: null, error: null });
  useEffect(() => {
    const ctl = new AbortController();
    acmeDns.providers(ctl.signal).then(
      (providers) => !ctl.signal.aborted && setState({ providers, error: null }),
      (e: unknown) => !ctl.signal.aborted && setState({ providers: [], error: toApiError(e) }),
    );
    return () => ctl.abort();
  }, []);
  return state;
}

interface Routing {
  hostname: string;
  edgeDomain: string;
  siteId: string;
  fallbackSiteId: string;
  lookupIds: string[];
  /** Global zone (contract v44): no site; edges of every site, or of siteIds. */
  global: boolean;
  siteIds: string[];
}

interface PreviewRow {
  name: string;
  type: string;
  wanted: readonly string[];
  who: string;
  found: readonly string[] | null;
  change: PreviewChange;
}

const MAX_PREVIEW = 40;
const toPreviewNode = (f: FleetNode): PreviewNode => ({ id: f.node.id, name: f.node.name, hostname: f.node.hostname, site_id: f.node.site_id, membership: f.node.membership, roles: f.node.roles });

/**
 * "DNS records" in the zone editor: provider (only those covering both
 * names can be chosen), TTL, address families, take-over, and the records
 * Eridian will manage with what saving does to each.
 */
export function ZoneDnsSection({
  value,
  onChange,
  routing,
  lookups,
  existing,
  providers,
  providersError,
  error,
  autoFocus,
}: {
  value: DnsForm;
  onChange: (next: DnsForm) => void;
  routing: Routing;
  /** Lookup servers of the chosen site. */
  lookups: readonly FleetNode[];
  existing?: ZoneRoute | undefined;
  providers: DnsProvider[] | null;
  providersError: ApiError | null;
  error: ApiError | null;
  autoFocus?: boolean | undefined;
}) {
  const on = value.provider !== "";
  const [edges, setEdges] = useState<FleetNode[] | null>(null);
  const [reach, setReach] = useState<Record<string, PortAddress[]> | null>(null);
  const [status, setStatus] = useState<ZoneDnsStatus | null>(null);
  const [loadError, setLoadError] = useState<ApiError | null>(null);
  // Servers and their addresses are only needed once a provider is chosen.
  useEffect(() => {
    if (!on || (edges && reach)) return;
    const ctl = new AbortController();
    Promise.all([delivery.nodesWithRole("edge", undefined, ctl.signal), zoneDns.addresses(ctl.signal)]).then(
      ([e, r]) => {
        if (ctl.signal.aborted) return;
        setEdges(e);
        setReach(r);
        setLoadError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setLoadError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [on, edges, reach]);
  const existingId = existing?.dns ? existing.id : "";
  useEffect(() => {
    if (!existingId) return;
    const ctl = new AbortController();
    zoneDns.status(existingId, ctl.signal).then((st) => !ctl.signal.aborted && setStatus(st), () => undefined);
    return () => ctl.abort();
  }, [existingId]);

  const choices = useMemo(() => providerChoices(providers ?? [], routing.hostname, routing.edgeDomain), [providers, routing.hostname, routing.edgeDomain]);
  const chosen = choices.find((c) => c.provider.id === value.provider);
  const set = (patch: Partial<DnsForm>) => onChange({ ...value, ...patch });

  const unchanged =
    !!existing?.dns &&
    existing.hostname === routing.hostname.trim().toLowerCase() &&
    existing.edge_domain === routing.edgeDomain.trim().toLowerCase() &&
    (existing.scope === "global") === routing.global &&
    (existing.site_id ?? "") === routing.siteId &&
    (existing.site_ids ?? []).join() === routing.siteIds.join() &&
    (existing.fallback_site_id ?? "") === routing.fallbackSiteId &&
    existing.lookup_node_ids.join() === routing.lookupIds.join() &&
    familiesOf(existing.dns) === value.families;
  const rows = useMemo((): PreviewRow[] | null => {
    if (!on) return [];
    const known = new Map((status?.records ?? []).map((r) => [`${r.name} ${r.type}`, r]));
    // Nothing about the routing changed: the controller's own list is exact.
    if (status && unchanged) {
      return status.records.map((r) => ({
        name: r.name,
        type: r.type,
        wanted: r.wanted,
        who: roleText(r),
        found: r.checked_at ? r.found : null,
        change: r.role === "stale" ? "remove" : previewChange(r.wanted, r, value.adopt),
      }));
    }
    if (!edges || !reach) return null;
    const nodes = new Map<string, PreviewNode>();
    for (const f of [...edges, ...lookups]) nodes.set(f.node.id, toPreviewNode(f));
    const out: PreviewRow[] = previewRecords({ ...routing, families: value.families }, [...nodes.values()], reach).map((p) => {
      const k = known.get(`${p.name} ${p.type}`);
      return { name: p.name, type: p.type, wanted: p.wanted, who: roleText({ role: p.role, node_names: p.nodeNames }), found: k?.checked_at ? k.found : null, change: previewChange(p.wanted, k, value.adopt) };
    });
    // Records Eridian wrote that the new routing no longer wants are removed.
    const names = new Set(out.map((r) => `${r.name} ${r.type}`));
    for (const r of status?.records ?? []) {
      if (r.managed && !names.has(`${r.name} ${r.type}`)) out.push({ name: r.name, type: r.type, wanted: [], who: "No longer wanted", found: r.found, change: "remove" });
    }
    return out;
  }, [on, status, unchanged, edges, reach, lookups, routing, value.families, value.adopt]);

  const names = [routing.hostname.trim(), routing.edgeDomain.trim()].filter(Boolean);
  return (
    <section className="zd-section" aria-labelledby="zone-dns-h">
      <h3 id="zone-dns-h">DNS records</h3>
      <p className="muted small zd-lede">
        Let Eridian keep this zone's DNS records correct through a DNS provider. It points the zone hostname at the lookup servers and each edge name at its server,
        and updates them when servers are added, replaced, change address or are removed.
      </p>
      <div className="form-grid">
        <Field
          label="DNS provider"
          hint={
            <>
              {providers === null
                ? "Loading DNS providers…"
                : providers.length === 0
                  ? "No DNS provider yet. "
                  : `Providers whose zones cover ${names.length ? names.join(" and ") : "the zone hostname and the edge domain"}. `}
              <a href="/delivery#domains" target="_blank" rel="noopener">
                Add DNS provider
              </a>
            </>
          }
          error={fieldError(error, "dns.provider_id") ?? (chosen && !chosen.covers ? `${chosen.provider.name} ${chosen.reason}.` : undefined) ?? (providersError?.message || undefined)}
        >
          {(p) => (
            <select {...p} value={value.provider} {...(autoFocus ? { "data-autofocus": "" } : {})} onChange={(e) => set({ provider: e.target.value })}>
              <option value="">Not managed (I edit DNS myself)</option>
              {choices.map((c) => (
                <option key={c.provider.id} value={c.provider.id} disabled={!c.covers && c.provider.id !== value.provider}>
                  {providerLabel(c.provider)}
                  {c.covers ? "" : ` (${c.reason})`}
                </option>
              ))}
              {on && providers !== null && !chosen ? <option value={value.provider}>{value.provider} (deleted)</option> : null}
              {on && providers === null ? <option value={value.provider}>{value.provider}</option> : null}
            </select>
          )}
        </Field>
        {on ? (
          <>
            <Field label="TTL" hint="Lower = faster switch after a server is replaced." error={fieldError(error, "dns.ttl")}>
              {(p) => (
                <select {...p} value={value.ttl} onChange={(e) => set({ ttl: Number(e.target.value) })}>
                  {ttlOptions(value.ttl).map((t) => (
                    <option key={t.value} value={t.value}>
                      {t.label}
                    </option>
                  ))}
                </select>
              )}
            </Field>
            <Field label="Addresses" error={fieldError(error, "dns.families")}>
              {(p) => (
                <select {...p} value={value.families} onChange={(e) => set({ families: e.target.value as ZoneDnsFamilies })}>
                  {FAMILIES.map((f) => (
                    <option key={f.value} value={f.value}>
                      {f.label}
                    </option>
                  ))}
                </select>
              )}
            </Field>
          </>
        ) : null}
      </div>
      {on ? (
        <>
          <label className="zd-check">
            <input type="checkbox" checked={value.adopt} onChange={(e) => set({ adopt: e.target.checked })} />
            <span>
              <b>Take over existing records</b>
              <br />
              <span className="muted small">Records already in DNS for these names are replaced by Eridian's values. Off: they are left alone and reported as a conflict.</span>
            </span>
          </label>
          <div className="zd-inset">
            {rows === null ? (
              loadError ? (
                <p className="form-error zd-pad" role="alert">
                  {loadError.message}
                </p>
              ) : (
                <div className="zd-pad">
                  <Loading label="Working out the records" />
                </div>
              )
            ) : rows.length === 0 ? (
              <p className="muted small zd-pad">
                {names.length < 2 || (!routing.siteId && !routing.global)
                  ? "Enter the zone hostname, the edge domain and the site to see the records."
                  : "No records: the zone has no approved lookup server or edge yet."}
              </p>
            ) : (
              <div className="table-wrap">
                <table className="table compact">
                  <caption className="visually-hidden">Records Eridian will manage</caption>
                  <thead>
                    <tr>
                      <th scope="col">Record</th>
                      <th scope="col">Type</th>
                      <th scope="col">Will point to</th>
                      <th scope="col">Now in DNS</th>
                      <th scope="col">Change</th>
                    </tr>
                  </thead>
                  <tbody>
                    {rows.slice(0, MAX_PREVIEW).map((r) => (
                      <tr key={`${r.name} ${r.type}`}>
                        <th scope="row" className="mono zd-name">
                          {r.name}
                        </th>
                        <td>{r.type}</td>
                        <td>
                          <div className="zd-point">
                            <Values values={r.wanted} empty="—" />
                            <span className="muted small">{r.who}</span>
                          </div>
                        </td>
                        <td>{r.found === null ? <span className="muted small dl-nowrap">not checked yet</span> : <Values values={r.found} empty="— (no record)" />}</td>
                        <td>
                          <StatusBadge tone={changeInfo[r.change].tone}>{changeInfo[r.change].label}</StatusBadge>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
            {rows && rows.length > MAX_PREVIEW ? <p className="muted small zd-pad">+{rows.length - MAX_PREVIEW} more records</p> : null}
          </div>
          <p className="muted small zd-lede">
            Nothing outside these names is touched. Records Eridian created are removed when the zone stops using DNS management or is deleted.
          </p>
        </>
      ) : (
        <p className="muted small zd-lede">
          {existing?.dns
            ? "Saving stops DNS management for this zone: the records Eridian created are removed and the names are yours to keep."
            : "Records are yours to keep: point the zone hostname at the lookup servers and each edge name at its server."}
        </p>
      )}
    </section>
  );
}
