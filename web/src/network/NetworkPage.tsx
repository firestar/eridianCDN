// Network section (card 36, v25 design): directional link health between
// sites and nodes. A -> B and B -> A are separate links (each measured by
// its receiver), so every view shows a direction and offers the reverse.
// Routes, Transfers and Health draw the focused site's outbound links on a
// world map; Matrix and Links are the tabular views. Filters live in the
// URL, so links from Overview and search land here. Card 42c adds link
// policies (editor, per-link panel, "Link policies" view) and the ?share=
// filter (links between two members of a share).

import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode, type Ref } from "react";
import { api, type ApiError } from "../api/client";
import type { FleetNode, Session, Site } from "../api/types";
import { Combobox, type ComboOption } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import type { Section } from "../nav";
import { PageHeading } from "../pages";
import { linkHandler, navigate, useLocation } from "../router";
import { ago, nodePath, usePoll, useLabels, type Labels } from "../servers/common";
import { can } from "../access";
import { newLinkRuleHref, nodeAlertsHref } from "../ops/model";
import { toApiError } from "../setup";
import { shares as sharesApi } from "../api/shares";
import { LinkPolicyDialog, LinkPolicyPanel, PoliciesView, PolicyBadge, useLinkPolicies, type LinkPolicies } from "./LinkPolicies";
import { pairKey } from "./linkModel";
import { StateBadge, TimeChart } from "./Chart";
import {
  affected,
  fmtBytes,
  isStale,
  LINK_STATES,
  linkLabel,
  linkTone,
  net,
  pct,
  RANGES,
  SITE_NONE,
  type LinkHealth,
  type LinkHealthPage,
  type LinkQuery,
  type LinkState,
  type LinkTelemetry,
  type SiteGeo,
  type TelemetryRange,
} from "./api";
import { Card, DataTable, StatusDot, WorldMap, type Column, type MapRoute, type MapSite } from "../ui";
import "./network.css";

export const NETWORK = "/network";
const LIVE_MS = 30_000;

// "sites" is the Routes map: the hash predates the map and other pages link to it.
const tabs = [
  { id: "sites", title: "Routes" },
  { id: "transfers", title: "Transfers" },
  { id: "health", title: "Health" },
  { id: "matrix", title: "Matrix" },
  { id: "links", title: "Links" },
  { id: "policies", title: "Link policies" },
] as const;
type SiteViewId = "sites" | "transfers" | "health" | "matrix";

// ---- shared helpers ----

export interface NodeNames {
  name: (id?: string) => string;
  options: ComboOption[];
  error: ApiError | null;
}

/** Names of approved nodes, for labels and the node filter (paged, up to 5000). */
export function useNodeNames(): NodeNames {
  const [nodes, setNodes] = useState<FleetNode[]>([]);
  const [error, setError] = useState<ApiError | null>(null);
  useEffect(() => {
    const ctl = new AbortController();
    (async () => {
      const out: FleetNode[] = [];
      let after: string | undefined;
      do {
        // Every node except decommissioned ones: links may name pending or revoked peers.
        const p = await api.fleet({}, after, 1000, ctl.signal);
        out.push(...p.items);
        after = p.next_cursor || undefined;
      } while (after && out.length < 5000);
      return out;
    })().then(
      (list) => !ctl.signal.aborted && setNodes(list),
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, []);
  return useMemo(() => {
    const byId = new Map(nodes.map((n) => [n.node.id, n]));
    return {
      name: (id?: string) => (id ? (byId.get(id)?.node.name ?? id) : "—"),
      options: nodes.map((n) => ({ value: n.node.id, label: n.node.name, hint: `${n.node.hostname} · ${n.node.id}` })),
      error,
    };
  }, [nodes, error]);
}

const siteKey = (id?: string) => id || SITE_NONE;

function siteLabel(labels: Labels, id?: string): string {
  return !id || id === SITE_NONE ? "No site" : labels.siteName(id);
}

function siteOptions(labels: Labels, withNone: boolean): ComboOption[] {
  const opts = labels.sites.map((s) => ({ value: s.id, label: s.name, hint: s.id }));
  return withNone ? [...opts, { value: SITE_NONE, label: "No site", hint: "nodes without a site" }] : opts;
}

/** Severity for comparing the two directions. */
const severity: Record<LinkState, number> = { failing: 3, degraded: 2, unknown: 1, idle: 0, healthy: 0 };

/** Mean time to headers; "—" when nothing answered. */
function latency(h: LinkHealth): string {
  return h.requests > h.failures ? `${h.latency_ms.toFixed(1)} ms` : "—";
}

function Freshness({ h }: { h: LinkHealth }) {
  // The receiver reports at least every heartbeat; past the health window
  // the link is unknown. Older samples are labeled, never hidden.
  const stale = isStale(h.last_sample_at, h.window_seconds);
  return (
    <>
      {h.last_sample_at ? ago(h.last_sample_at) : "never"}
      {stale ? <span className="badge badge-warn"> stale</span> : null}
    </>
  );
}

function HealthBadge({ h }: { h?: LinkHealth | null }) {
  if (!h) return <span className="badge badge-muted">Not observed</span>;
  return <StateBadge tone={linkTone[h.state]}>{linkLabel[h.state]}</StateBadge>;
}

function queryOf(search: string) {
  const p = new URLSearchParams(search);
  const state = p.get("state") ?? "";
  return {
    site: p.get("site") ?? "",
    from_site: p.get("from_site") ?? "",
    to_site: p.get("to_site") ?? "",
    node: p.get("node") ?? "",
    state: (LINK_STATES.some((s) => s.value === state) ? state : "") as LinkState | "",
    link: p.get("link") ?? "", // "from|to" node link, or "site:from|to"
    share: p.get("share") ?? "", // only links between two members (card 42c)
  };
}
type Q = ReturnType<typeof queryOf>;

function hrefOf(q: Partial<Q>, hash: string): string {
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(q)) if (v) p.set(k, v);
  const s = p.toString();
  return `${NETWORK}${s ? `?${s}` : ""}#${hash}`;
}

// ---- page ----

export function NetworkPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const labels = useLabels();
  const names = useNodeNames();
  const policies = useLinkPolicies();
  const shareOpts = useShareOptions();
  const canEdit = can(session, "cluster.edit");
  const [adding, setAdding] = useState(false);
  const tab =
    tabs.find((t) => t.id === loc.hash)?.id ?? (loc.hash === "" && (queryOf(loc.search).node || queryOf(loc.search).share) ? "links" : "sites");
  const q = queryOf(loc.search);
  const set = useCallback(
    (patch: Partial<Q>, hash: string = tab) => navigate(hrefOf({ ...queryOf(window.location.search), ...patch }, hash), { replace: true }),
    [tab],
  );
  const siteView = tab !== "links" && tab !== "policies";
  return (
    <>
      <PageHeading
        ref={headingRef}
        title={section.title}
        back={{ to: "/overview", label: "Overview" }}
        actions={
          <>
            <a className="button" href="/protocols" onClick={linkHandler("/protocols")}>
              Protocols
            </a>
            {canEdit ? (
              <button type="button" className="primary" onClick={() => setAdding(true)} disabled={!policies.loaded}>
                Add link policy
              </button>
            ) : null}
          </>
        }
      />
      <nav className="net-views" aria-label="Network views">
        {tabs.map((t) => {
          const href = hrefOf({ ...q, link: "" }, t.id);
          return (
            <a key={t.id} className="button" href={href} aria-current={tab === t.id ? "page" : undefined} onClick={linkHandler(href)}>
              {t.title}
            </a>
          );
        })}
      </nav>
      {labels.error ? <ErrorState error={labels.error} onRetry={labels.reload} /> : null}
      {siteView && q.share ? (
        <p className="notice" role="status">
          The share filter applies to the Links view; site views include every share.{" "}
          <a href={hrefOf({ ...q, link: "" }, "links")} onClick={linkHandler(hrefOf({ ...q, link: "" }, "links"))}>
            Show links for this share
          </a>
        </p>
      ) : null}
      {siteView ? <SitesView labels={labels} q={q} set={set} view={tab} /> : null}
      {tab === "links" ? (
        <LinksView labels={labels} names={names} q={q} set={set} automate={canEdit} policies={policies} shares={shareOpts} />
      ) : null}
      {tab === "policies" ? (
        <PoliciesView
          names={names}
          policies={policies}
          canEdit={canEdit}
          node={q.node}
          onNode={(v) => set({ node: v })}
          linkHref={(from, to) => hrefOf({ link: `${from}|${to}` }, "links")}
        />
      ) : null}
      {adding ? (
        <LinkPolicyDialog
          names={names}
          from={q.node}
          onClose={() => setAdding(false)}
          onSaved={(p) => {
            setAdding(false);
            policies.reload();
            if (p) set({ link: `${p.from_node_id}|${p.to_node_id}` }, "links");
          }}
        />
      ) : null}
    </>
  );
}

/** Shares for the share filter (searchable: there can be many). */
function useShareOptions(): { options: ComboOption[]; name: (id: string) => string; error: ApiError | null } {
  const [list, setList] = useState<{ id: string; name: string }[]>([]);
  const [error, setError] = useState<ApiError | null>(null);
  useEffect(() => {
    const ctl = new AbortController();
    sharesApi.list(ctl.signal).then(
      (l) => !ctl.signal.aborted && setList(l.map((s) => ({ id: s.id, name: s.name }))),
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, []);
  return useMemo(() => {
    const byId = new Map(list.map((s) => [s.id, s.name]));
    return {
      options: list.map((s) => ({ value: s.id, label: s.name, hint: s.id })),
      name: (id: string) => byId.get(id) ?? id,
      error,
    };
  }, [list, error]);
}
type ShareOptions = ReturnType<typeof useShareOptions>;

// ---- sites: matrix and outbound ----

function useSiteLinks() {
  const [page, setPage] = useState<LinkHealthPage | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [at, setAt] = useState(0);
  const [nonce, setNonce] = useState(0);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  useEffect(() => {
    const ctl = new AbortController();
    net.siteLinks({}, undefined, 1000, ctl.signal).then(
      (p) => {
        if (ctl.signal.aborted) return;
        setPage(p);
        setError(null);
        setAt(Date.now());
      },
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [nonce]);
  usePoll(reload, LIVE_MS);
  return { page, error, at, reload };
}

const cellText: Record<LinkState, string> = { healthy: "OK", degraded: "Slow", failing: "Fail", idle: "Idle", unknown: "?" };

/** Bytes moved over the link's health window, per second. */
function throughput(l: LinkHealth): string {
  return l.window_seconds > 0 ? `${fmtBytes(l.bytes / l.window_seconds)}/s` : "—";
}

const viewHint: Record<Exclude<SiteViewId, "matrix">, string> = {
  sites: "Thick arcs are this site's outbound links, colored by health.",
  transfers: "Arc thickness follows the bytes each destination pulled in the health window.",
  health: "The thickest arcs are this site's failing or degraded links.",
};

function SitesView({ labels, q, set, view }: { labels: Labels; q: Q; set: (p: Partial<Q>, hash?: string) => void; view: SiteViewId }) {
  const { page, error, at, reload } = useSiteLinks();
  const links = page?.items ?? [];
  const sites = labels.sites;
  const byPair = useMemo(() => new Map(links.map((l) => [`${siteKey(l.from_site_id)}|${siteKey(l.to_site_id)}`, l])), [links]);
  const ids = useMemo(() => {
    const seen = new Set<string>(labels.sites.map((s) => s.id));
    for (const l of links) {
      seen.add(siteKey(l.from_site_id));
      seen.add(siteKey(l.to_site_id));
    }
    return [...seen].sort((a, b) => siteLabel(labels, a).localeCompare(siteLabel(labels, b)));
  }, [labels, links]);
  // Default focus: the site that sends to the most others, so the map opens with arcs.
  const firstSender = useMemo(() => {
    const fanout = new Map<string, number>();
    for (const l of links) {
      const from = siteKey(l.from_site_id);
      if (from !== SITE_NONE && from !== siteKey(l.to_site_id)) fanout.set(from, (fanout.get(from) ?? 0) + 1);
    }
    return ids.reduce<string | undefined>((best, id) => ((fanout.get(id) ?? 0) > (best ? (fanout.get(best) ?? 0) : 0) ? id : best), undefined);
  }, [ids, links]);
  const focus = q.site && ids.includes(q.site) ? q.site : (firstSender ?? ids[0] ?? "");
  const [detail, setDetail] = useState<{ from: string; to: string } | null>(null);
  const out = links.filter((l) => siteKey(l.from_site_id) === focus && siteKey(l.to_site_id) !== focus);
  out.sort(
    (a, b) =>
      (view === "transfers" ? b.bytes - a.bytes : severity[b.state] - severity[a.state]) || siteLabel(labels, a.to_site_id).localeCompare(siteLabel(labels, b.to_site_id)),
  );
  const inbound = links.filter((l) => siteKey(l.to_site_id) === focus && siteKey(l.from_site_id) !== focus);
  const ca = affected(page?.counts ?? { healthy: 0, degraded: 0, failing: 0, idle: 0, unknown: 0 });
  const fetchStale = error !== null && page !== null;

  // Every site with its worst link state; sites without coordinates are left off by the map.
  const mapSites = useMemo<MapSite[]>(() => {
    const geo = new Map(sites.map((s) => [s.id, s as Site & SiteGeo]));
    const states = new Map<string, Set<LinkState>>();
    for (const l of links) {
      const a = siteKey(l.from_site_id);
      const b = siteKey(l.to_site_id);
      if (a === b) continue;
      for (const id of [a, b]) states.set(id, (states.get(id) ?? new Set<LinkState>()).add(l.state));
    }
    return ids
      .filter((id) => id !== SITE_NONE)
      .map((id) => {
        const s = states.get(id);
        const g = geo.get(id);
        return {
          id,
          label: g?.name ?? id,
          lat: g?.latitude ?? null,
          lon: g?.longitude ?? null,
          tone: !s ? ("muted" as const) : s.has("failing") ? ("bad" as const) : s.has("degraded") ? ("warn" as const) : s.has("healthy") ? ("good" as const) : ("muted" as const),
        };
      });
  }, [ids, links, sites]);
  const located = mapSites.filter((s) => typeof s.lat === "number" && typeof s.lon === "number").length;
  const maxBytes = Math.max(0, ...out.map((l) => l.bytes));
  // The focused site's outbound links carry the view's weight and flow. On a
  // small mesh the other sites' links are drawn hair-thin behind them, so the
  // map still shows the whole network; a dense mesh would only be noise.
  const others = links.filter((l) => siteKey(l.from_site_id) !== focus && siteKey(l.from_site_id) !== siteKey(l.to_site_id) && siteKey(l.from_site_id) !== SITE_NONE);
  const routes: MapRoute[] = [
    ...(others.length <= 60 ? others.map((l) => ({ from: siteKey(l.from_site_id), to: siteKey(l.to_site_id), tone: linkTone[l.state], weight: 0 })) : []),
    ...out.map((l) => ({
      from: focus,
      to: siteKey(l.to_site_id),
      tone: linkTone[l.state],
      weight: view === "transfers" ? (maxBytes ? 0.3 + (0.7 * l.bytes) / maxBytes : 0.3) : view === "health" ? (severity[l.state] >= 2 ? 1 : 0.3) : 0.6,
      animated: view !== "health" && l.bytes > 0 && l.state !== "failing",
    })),
  ];

  if (!page) {
    return error ? <ErrorState error={error} onRetry={reload} /> : <Loading label="Loading site links" />;
  }
  const status = (
    <>
      <span className="muted small net-status">
        {ca.affected} affected / {ca.observed} observed · {ca.unknown} unknown · updated {ago(new Date(at).toISOString())}
      </span>
      <button type="button" onClick={reload}>
        Refresh
      </button>
    </>
  );
  const stale = fetchStale ? (
    <p className="badge badge-warn" role="status">
      Stale · refresh failed ({error.code}); showing data from {new Date(at).toLocaleTimeString()}
    </p>
  ) : null;
  const focusName = siteLabel(labels, focus);
  const nodeLinks = (to: string) => hrefOf({ from_site: focus, to_site: to }, "links");
  const metricCols: Column<LinkHealth>[] =
    view === "transfers"
      ? [
          { id: "rate", header: "Throughput", num: true, cell: throughput },
          { id: "bytes", header: "Bytes", num: true, optional: true, cell: (l) => fmtBytes(l.bytes) },
        ]
      : view === "health"
        ? [
            { id: "failed", header: "Failed", num: true, cell: (l) => pct(l.failures, l.requests) },
            { id: "latency", header: "Latency", num: true, optional: true, cell: latency },
          ]
        : [
            { id: "requests", header: "Requests", num: true, optional: true, cell: (l) => l.requests.toLocaleString() },
            { id: "latency", header: "Latency", num: true, cell: latency },
          ];
  const columns: Column<LinkHealth>[] = [
    { id: "dest", header: "Destination", rowHeader: true, cell: (l) => siteLabel(labels, siteKey(l.to_site_id)) },
    {
      id: "fwd",
      header: "Forward",
      cell: (l) => (
        <>
          <HealthBadge h={l} />
          {l.reason ? <div className="muted small">{l.reason}</div> : null}
        </>
      ),
    },
    {
      id: "rev",
      header: "Reverse",
      optional: true,
      cell: (l) => {
        const rev = byPair.get(`${siteKey(l.to_site_id)}|${focus}`);
        return (
          <>
            <HealthBadge h={rev} />
            {rev && severity[rev.state] !== severity[l.state] ? <span className="badge badge-warn"> asymmetric</span> : null}
          </>
        );
      },
    },
    ...metricCols,
    { id: "seen", header: "Last report", optional: true, cell: (l) => <Freshness h={l} /> },
    {
      id: "act",
      header: <span className="visually-hidden">Actions</span>,
      cell: (l) => {
        const to = siteKey(l.to_site_id);
        return (
          <div className="actions net-row-actions">
            <button type="button" onClick={() => setDetail({ from: focus, to })} aria-label={`Inspect ${focusName} to ${siteLabel(labels, to)}`}>
              Inspect
            </button>
            <a className="button" href={nodeLinks(to)} onClick={linkHandler(nodeLinks(to))} aria-label={`Server links ${focusName} to ${siteLabel(labels, to)}`}>
              Server links
            </a>
          </div>
        );
      },
    },
  ];

  return (
    <div className="stack wide">
      {view === "matrix" ? (
        <Card title="Site matrix" titleId="area-sites" meta="Row sends → column receives" actions={status} flush={links.length > 0}>
          {stale}
          {links.length === 0 ? (
            <Empty title="No link reports yet">Links appear when servers replicate from peers in other sites.</Empty>
          ) : (
            <div className="table-wrap">
              <table className="table compact matrix" aria-labelledby="area-sites">
                <thead>
                  <tr>
                    <th scope="col">From \ To</th>
                    {ids.map((id) => (
                      <th key={id} scope="col">
                        {siteLabel(labels, id)}
                      </th>
                    ))}
                  </tr>
                </thead>
                <tbody>
                  {ids.map((from) => (
                    <tr key={from}>
                      <th scope="row">{siteLabel(labels, from)}</th>
                      {ids.map((to) => {
                        const l = byPair.get(`${from}|${to}`);
                        if (!l)
                          return (
                            <td key={to} className="muted">
                              —
                            </td>
                          );
                        const name = `${siteLabel(labels, from)} to ${siteLabel(labels, to)}: ${linkLabel[l.state]}${l.reason ? `, ${l.reason}` : ""}`;
                        return (
                          <td key={to}>
                            <button type="button" className={`cell badge badge-${linkTone[l.state]}`} aria-label={name} title={name} onClick={() => setDetail({ from, to })}>
                              {cellText[l.state]}
                            </button>
                          </td>
                        );
                      })}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </Card>
      ) : (
        <>
          <section className="ui-card net-map" aria-labelledby="area-sites">
            <header className="ui-card-head">
              <div className="ui-card-title net-focus">
                <h2 id="area-sites" tabIndex={-1}>
                  <label htmlFor="net-focus">Outbound from</label>
                </h2>
                <Combobox id="net-focus" value={focus} options={siteOptions(labels, ids.includes(SITE_NONE))} onChange={(v) => set({ site: v })} />
              </div>
              <div className="actions">
                {status}
                {focus && focus !== SITE_NONE ? (
                  <a className="button" href={`/servers?site=${encodeURIComponent(focus)}#inventory`} onClick={linkHandler(`/servers?site=${encodeURIComponent(focus)}#inventory`)}>
                    View servers
                  </a>
                ) : null}
              </div>
            </header>
            <div className="ui-card-body">
              {stale}
              {located > 0 ? (
                <WorldMap sites={mapSites} routes={routes} selected={focus} onSelect={(id) => set({ site: id })} label={`Outbound links from ${focusName}`} />
              ) : (
                <Empty title="No site has a location yet">
                  The map needs a city or coordinates on each site. Set them under Servers → Sites and groups; the table below lists the same links.
                </Empty>
              )}
              <div className="net-map-foot">
                <span className="muted small">
                  Select a site · {out.length} {out.length === 1 ? "destination" : "destinations"} · {inbound.length} {inbound.length === 1 ? "site sends" : "sites send"} to {focusName}.{" "}
                  {viewHint[view]}
                </span>
                <span className="net-legend">
                  <StatusDot tone="good">Healthy</StatusDot>
                  <StatusDot tone="warn">Degraded</StatusDot>
                  <StatusDot tone="bad">Failing</StatusDot>
                  <StatusDot tone="muted">Idle or unknown</StatusDot>
                </span>
              </div>
            </div>
          </section>
          <Card label={`Destinations of ${focusName}`} flush className="net-dest">
            <DataTable
              caption={`Outbound links from ${focusName}. Reverse is the other direction, measured by ${focusName} itself.`}
              columns={columns}
              rows={out}
              rowKey={(l) => siteKey(l.to_site_id)}
              compact
              empty={
                <Empty title={links.length ? "No outbound links from this site" : "No link reports yet"}>
                  {links.length ? "Pick another site, or open Links for both directions." : "Links appear when servers replicate from peers in other sites."}
                </Empty>
              }
            />
          </Card>
        </>
      )}

      {detail ? (
        <LinkDetail
          kind="site"
          from={detail.from}
          to={detail.to}
          label={(id) => siteLabel(labels, id)}
          onSwap={() => setDetail({ from: detail.to, to: detail.from })}
          onClose={() => setDetail(null)}
          nodeLinksHref={hrefOf({ from_site: detail.from, to_site: detail.to }, "links")}
        />
      ) : null}
    </div>
  );
}

// ---- links: explorer ----

const PAGE_SIZES = [25, 50, 100];

function LinksView({
  labels,
  names,
  q,
  set,
  automate,
  policies,
  shares,
}: {
  labels: Labels;
  names: NodeNames;
  q: Q;
  set: (p: Partial<Q>, hash?: string) => void;
  automate: boolean;
  policies: LinkPolicies;
  shares: ShareOptions;
}) {
  const [limit, setLimit] = useState(25);
  const [cursors, setCursors] = useState<string[]>([""]); // page starts
  const [page, setPage] = useState<LinkHealthPage | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [loading, setLoading] = useState(false);
  const [nonce, setNonce] = useState(0);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  const filter: LinkQuery = { node: q.node, site: q.site, from_site: q.from_site, to_site: q.to_site, state: q.state, share: q.share };
  const key = JSON.stringify([filter, limit]);
  useEffect(() => setCursors([""]), [key]);
  const after = cursors[cursors.length - 1] || undefined;
  useEffect(() => {
    const ctl = new AbortController();
    setLoading(true);
    net.links(filter, after, limit, ctl.signal).then(
      (p) => {
        if (ctl.signal.aborted) return;
        setPage(p);
        setError(null);
        setLoading(false);
      },
      (e: unknown) => {
        if (ctl.signal.aborted) return;
        setError(toApiError(e));
        setLoading(false);
      },
    );
    return () => ctl.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key, after, nonce]);
  usePoll(reload, LIVE_MS);

  const [lf, lt] = q.link.split("|");
  const counts = page?.counts;
  const total = counts ? Object.values(counts).reduce((a, b) => a + b, 0) : 0;
  const start = (cursors.length - 1) * limit;
  const filtered = Boolean(q.node || q.site || q.from_site || q.to_site || q.state || q.share);
  const sites = siteOptions(labels, true);

  return (
    <div className="stack wide">
      <section className="panel stack wide" aria-labelledby="area-links">
        <div className="row-between">
          <h2 id="area-links" tabIndex={-1}>
            {q.from_site ? siteLabel(labels, q.from_site) : "All sites"} → {q.to_site ? siteLabel(labels, q.to_site) : "All sites"}
            {q.share ? ` · ${shares.name(q.share)}` : ""}
          </h2>
        </div>
        <div className="filters" role="group" aria-label="Link filters">
          <div className="field">
            <label htmlFor="lf-from">From site (sends)</label>
            <Combobox id="lf-from" value={q.from_site} options={[{ value: "", label: "All sites" }, ...sites]} onChange={(v) => set({ from_site: v, link: "" })} />
          </div>
          <div className="field">
            <label htmlFor="lf-to">To site (receives)</label>
            <Combobox id="lf-to" value={q.to_site} options={[{ value: "", label: "All sites" }, ...sites]} onChange={(v) => set({ to_site: v, link: "" })} />
          </div>
          <div className="field">
            <label htmlFor="lf-node">Server (either end)</label>
            <Combobox id="lf-node" value={q.node} options={[{ value: "", label: "All servers" }, ...names.options]} onChange={(v) => set({ node: v, link: "" })} />
          </div>
          <div className="field">
            <label htmlFor="lf-share">Share (both ends members)</label>
            <Combobox id="lf-share" value={q.share} options={[{ value: "", label: "All shares" }, ...shares.options]} onChange={(v) => set({ share: v, link: "" })} />
          </div>
          <div className="field">
            <label htmlFor="lf-state">Health</label>
            <select id="lf-state" value={q.state} onChange={(e) => set({ state: e.target.value as LinkState | "", link: "" })}>
              <option value="">All links</option>
              {LINK_STATES.map((s) => (
                <option key={s.value} value={s.value}>
                  {s.label}
                </option>
              ))}
            </select>
          </div>
          <div className="actions">
            <button type="button" onClick={() => set({ from_site: q.to_site, to_site: q.from_site, link: "" })} disabled={!q.from_site && !q.to_site}>
              Reverse direction
            </button>
            {filtered ? (
              <button type="button" onClick={() => set({ node: "", site: "", from_site: "", to_site: "", state: "", share: "", link: "" })}>
                Clear filters
              </button>
            ) : null}
          </div>
        </div>
        {counts ? (
          <p className="muted small" role="status">
            {total} matching · {counts.failing} failing · {counts.degraded} degraded · {counts.unknown} unknown · {counts.idle} idle · {counts.healthy} healthy
            {page?.untracked ? ` · ${page.untracked} links over the controller's tracking bound (site views still include them)` : ""}
          </p>
        ) : null}
        {error ? <ErrorState error={error} onRetry={reload} /> : null}
        {!page && loading ? <Loading label="Loading links" /> : null}
        {page && page.items.length === 0 ? (
          <Empty title="No matching links">{filtered ? "Change or clear the filters." : "Links appear when nodes replicate from peers."}</Empty>
        ) : null}
        {page && page.items.length ? (
          <div className="table-wrap">
            <table className="table compact">
              <thead>
                <tr>
                  <th scope="col">Sender → receiver</th>
                  <th scope="col">Health</th>
                  <th scope="col" className="num">
                    Requests
                  </th>
                  <th scope="col" className="num">
                    Failed
                  </th>
                  <th scope="col" className="num">
                    Latency
                  </th>
                  <th scope="col" className="num">
                    Bytes
                  </th>
                  <th scope="col">Last report</th>
                  <th scope="col">Policy</th>
                </tr>
              </thead>
              <tbody>
                {page.items.map((l) => {
                  const k = `${l.from_node_id}|${l.to_node_id}`;
                  const sel = q.link === k;
                  return (
                    <tr key={k} aria-selected={sel || undefined} className={sel ? "selected" : undefined}>
                      <td>
                        <button type="button" className="link" onClick={() => set({ link: sel ? "" : k })} aria-expanded={sel}>
                          {names.name(l.from_node_id)} → {names.name(l.to_node_id)}
                        </button>
                        <div className="muted small">
                          {siteLabel(labels, l.from_site_id)} → {siteLabel(labels, l.to_site_id)}
                        </div>
                      </td>
                      <td>
                        <HealthBadge h={l} />
                        {l.reason ? <div className="muted small">{l.reason}</div> : null}
                        {l.last_error && l.state !== "healthy" ? <div className="muted small mono">{l.last_error}</div> : null}
                      </td>
                      <td className="num">{l.requests.toLocaleString()}</td>
                      <td className="num">{pct(l.failures, l.requests)}</td>
                      <td className="num">{latency(l)}</td>
                      <td className="num">{fmtBytes(l.bytes)}</td>
                      <td>
                        <Freshness h={l} />
                      </td>
                      <td>
                        <PolicyBadge p={policies.byPair.get(pairKey(l.from_node_id ?? "", l.to_node_id ?? ""))} {...(l.from_node_id ? { from: l.from_node_id } : {})} />
                        {l.slow_ms ? <div className="muted small">slow ≥ {l.slow_ms} ms</div> : null}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        ) : null}
        {page ? (
          <div className="pager">
            <span>
              {page.items.length ? `${start + 1}–${start + page.items.length}` : "0"} of {total}
            </span>
            <button type="button" disabled={cursors.length <= 1} onClick={() => setCursors(cursors.slice(0, -1))}>
              Previous
            </button>
            <button type="button" disabled={!page.next_cursor} onClick={() => page.next_cursor && setCursors([...cursors, page.next_cursor])}>
              Next
            </button>
            <label htmlFor="lf-size">Per page</label>
            <select id="lf-size" value={limit} onChange={(e) => setLimit(Number(e.target.value))}>
              {PAGE_SIZES.map((n) => (
                <option key={n} value={n}>
                  {n}
                </option>
              ))}
            </select>
          </div>
        ) : null}
      </section>
      {lf && lt ? (
        <LinkDetail
          kind="node"
          from={lf}
          to={lt}
          label={names.name}
          onSwap={() => set({ link: `${lt}|${lf}` })}
          onClose={() => set({ link: "" })}
          nodeHref={nodePath}
          automate={automate}
          policy={<LinkPolicyPanel from={lf} to={lt} names={names} policies={policies} canEdit={automate} />}
        />
      ) : null}
    </div>
  );
}

// ---- one link, both directions ----

function useLink(kind: "node" | "site", from: string, to: string, range: TelemetryRange) {
  const [state, setState] = useState<{ fwd: LinkTelemetry | null; rev: LinkTelemetry | null; error: ApiError | null; loading: boolean }>({
    fwd: null,
    rev: null,
    error: null,
    loading: true,
  });
  const [nonce, setNonce] = useState(0);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  useEffect(() => {
    const ctl = new AbortController();
    setState((s) => ({ ...s, loading: true }));
    const get = kind === "node" ? net.link : net.siteLink;
    const orNull = (p: Promise<LinkTelemetry>) => p.catch((e: unknown) => (toApiError(e).code === "not_found" ? null : Promise.reject(e)));
    Promise.all([orNull(get(from, to, range, ctl.signal)), orNull(get(to, from, range, ctl.signal))]).then(
      ([fwd, rev]) => !ctl.signal.aborted && setState({ fwd, rev, error: null, loading: false }),
      (e: unknown) => !ctl.signal.aborted && setState((s) => ({ ...s, error: toApiError(e), loading: false })),
    );
    return () => ctl.abort();
  }, [kind, from, to, range, nonce]);
  usePoll(reload, LIVE_MS);
  return { ...state, reload };
}

function Direction({ title, t, label }: { title: string; t: LinkTelemetry | null; label: string }) {
  if (!t) {
    return (
      <div className="stack">
        <h3>{title}</h3>
        <p>
          <span className="badge badge-muted">Not observed</span>
        </p>
        <p className="muted small">The receiving side never reported pulling from {label} — no replication in this direction, or its telemetry is missing.</p>
      </div>
    );
  }
  const h = t.health;
  return (
    <div className="stack">
      <h3>{title}</h3>
      <p>
        <HealthBadge h={h} /> {h.reason ? <span className="muted small">{h.reason}</span> : null}
      </p>
      <dl className="kv compact">
        <div>
          <dt>Window</dt>
          <dd>{Math.round(h.window_seconds / 60)} min</dd>
        </div>
        <div>
          <dt>Requests</dt>
          <dd>
            {h.requests.toLocaleString()} · {pct(h.failures, h.requests)} failed
          </dd>
        </div>
        <div>
          <dt>Latency</dt>
          <dd>{latency(h)}</dd>
        </div>
        <div>
          <dt>Bytes</dt>
          <dd>{fmtBytes(h.bytes)}</dd>
        </div>
        <div>
          <dt>Last report</dt>
          <dd>
            <Freshness h={h} />
          </dd>
        </div>
        {h.last_error ? (
          <div>
            <dt>Last error</dt>
            <dd className="mono small">{h.last_error}</dd>
          </div>
        ) : null}
      </dl>
    </div>
  );
}

function LinkDetail({
  kind,
  from,
  to,
  label,
  onSwap,
  onClose,
  nodeHref,
  nodeLinksHref,
  automate,
  policy,
}: {
  kind: "node" | "site";
  from: string;
  to: string;
  label: (id: string) => string;
  onSwap: () => void;
  onClose: () => void;
  nodeHref?: (id: string) => string;
  nodeLinksHref?: string;
  /** Offer a new automation rule prefilled with this link (cluster.edit). */
  automate?: boolean;
  /** Link policy panel (card 42c; node links only). */
  policy?: ReactNode;
}) {
  const [range, setRange] = useState<TelemetryRange>("1h");
  const { fwd, rev, error, loading, reload } = useLink(kind, from, to, range);
  const heading = useRef<HTMLHeadingElement>(null);
  // Opening (or swapping) a link moves focus to its panel.
  useEffect(() => {
    heading.current?.focus({ preventScroll: true });
    heading.current?.scrollIntoView({ block: "start", behavior: "smooth" });
  }, [from, to]);
  const b = fwd?.bucket_seconds ?? 900;
  const pts = fwd?.points ?? [];
  const sample = (f: (p: (typeof pts)[number]) => number | null) => pts.map((p) => ({ at: p.at, value: p.missing ? null : f(p) }));
  const name = (id: string) =>
    nodeHref ? (
      <a href={nodeHref(id)} onClick={linkHandler(nodeHref(id))}>
        {label(id)}
      </a>
    ) : (
      label(id)
    );
  return (
    <section className="panel stack wide" aria-labelledby="link-detail-h">
      <div className="row-between">
        <h2 id="link-detail-h" tabIndex={-1} ref={heading}>
          {label(from)} → {label(to)}
        </h2>
        <div className="toolbar">
          <div className="field inline">
            <label htmlFor="ld-range">Range</label>
            <select id="ld-range" value={range} onChange={(e) => setRange(e.target.value as TelemetryRange)}>
              {RANGES.map((r) => (
                <option key={r.value} value={r.value}>
                  {r.label}
                </option>
              ))}
            </select>
          </div>
          <button type="button" onClick={onSwap}>
            Show {label(to)} → {label(from)}
          </button>
          {nodeLinksHref ? (
            <a className="button" href={nodeLinksHref} onClick={linkHandler(nodeLinksHref)}>
              Node links
            </a>
          ) : null}
          {kind === "node" ? (
            <a className="button" href={nodeAlertsHref(from, "")} onClick={linkHandler(nodeAlertsHref(from, ""))}>
              Alerts
            </a>
          ) : null}
          {kind === "node" && automate ? (
            <a className="button" href={newLinkRuleHref(from, to)} onClick={linkHandler(newLinkRuleHref(from, to))}>
              Automate this link
            </a>
          ) : null}
          <button type="button" onClick={onClose}>
            Close
          </button>
        </div>
      </div>
      <p className="muted small">
        Data flows {label(from)} → {label(to)}; {label(to)} measures it. The reverse direction is a separate link measured by {label(from)}.
      </p>
      {error ? <ErrorState error={error} onRetry={reload} /> : null}
      {loading && !fwd && !rev ? <Loading label="Loading link" /> : null}
      <div className="grid two">
        <div>
          <p className="small">
            {name(from)} → {name(to)}
          </p>
          <Direction title="Forward" t={fwd} label={label(from)} />
        </div>
        <div>
          <p className="small">
            {name(to)} → {name(from)}
          </p>
          <Direction title="Reverse" t={rev} label={label(to)} />
        </div>
      </div>
      {fwd && rev && severity[fwd.health.state] !== severity[rev.health.state] ? (
        <p className="badge badge-warn" role="status">
          Asymmetric: {linkLabel[fwd.health.state]} forward, {linkLabel[rev.health.state]} reverse
        </p>
      ) : null}
      {policy}
      {fwd ? (
        <div className="charts">
          <TimeChart title="Requests per bucket" bucketSeconds={b} samples={sample((p) => p.requests)} format={(v) => String(Math.round(v))} />
          <TimeChart
            title="Failed requests"
            bucketSeconds={b}
            samples={sample((p) => (p.requests ? (100 * p.failures) / p.requests : null))}
            format={(v) => `${Math.round(v)}%`}
          />
          <TimeChart title="Latency (time to headers)" bucketSeconds={b} samples={sample((p) => (p.requests > p.failures ? p.latency_ms : null))} format={(v) => `${v.toFixed(0)} ms`} />
          <TimeChart title="Bytes per second" bucketSeconds={b} samples={sample((p) => p.bytes / b)} format={(v) => `${fmtBytes(v)}/s`} />
        </div>
      ) : null}
    </section>
  );
}
