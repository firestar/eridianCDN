// DNS page (contract v48 section 13, card D6, design C "Workspace"):
// domains on the left, records in the middle, the record panel on the
// right with what each nameserver answers right now. Below 900px one pane
// shows at a time (domains -> records -> record, each with Back); edits,
// selection and scroll position are kept per domain (state.ts).
//
// Paths: /dns, /dns/d/<id>[?r=<name/TYPE>][#records|#nameservers|#registrar|#history],
// /dns/new, /dns/servers, /dns/move[?domain=<name>].

import { useCallback, useEffect, useMemo, useRef, useState, type Ref } from "react";
import { can } from "../access";
import { api } from "../api/client";
import type { Session } from "../api/types";
import { ErrorState, Loading } from "../components/States";
import { useMedia } from "../hooks";
import type { Section } from "../nav";
import { linkHandler, navigate, setLeaveGuard, useLocation } from "../router";
import { EmptyState, PageHeader, StatusBadge } from "../ui";
import { dnsApi } from "./api";
import { DomainView } from "./DomainView";
import { MoveWizard } from "./MoveWizard";
import { NewDomainDialog } from "./NewDomain";
import { NameserverServers } from "./Nameservers";
import { domainState, matchesDomain } from "./model";
import { toTone } from "./parts";
import { useDirtyDomains } from "./state";
import type { DnsDomain, DnsNameserver } from "./types";
import { usePoll } from "../servers/common";
import { useSticky } from "./useSticky";
import { Combobox } from "../components/Combobox";
import "./dns.css";

export const DNS = "/dns";
export const domainPath = (id: string, tab?: string, rec?: string) =>
  `${DNS}/d/${encodeURIComponent(id)}${rec ? `?r=${encodeURIComponent(rec)}` : ""}${tab && tab !== "records" ? `#${tab}` : ""}`;

const PHONE = "(max-width: 900px)";

export interface DnsContext {
  session: Session;
  canEdit: boolean;
  domains: DnsDomain[];
  /** false until the domain list answered once (a chosen ID is not "gone" while it loads). */
  domainsLoaded: boolean;
  reloadDomains: () => void;
  nameservers: DnsNameserver[];
  /** The domain automatic nameserver names are in (v50); null while they are off. */
  nameserverDomain: { id: string; name: string } | null;
  reloadNameservers: () => void;
  /** Site id of a server ("" when unknown). */
  siteOf: (nodeId: string) => string;
  siteName: (siteId: string) => string;
  phone: boolean;
}

/** Sites of approved servers (for the "one site only" warning). */
async function nodeSites(signal: AbortSignal): Promise<Record<string, string>> {
  const out: Record<string, string> = {};
  let after: string | undefined;
  for (let i = 0; i < 6; i++) {
    const p = await api.fleet({}, after, 500, signal);
    for (const it of p.items) out[it.node.id] = it.node.site_id ?? "";
    if (!p.next_cursor) break;
    after = p.next_cursor;
  }
  return out;
}

export function DnsPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const phone = useMedia(PHONE);
  const domains = useSticky((s) => dnsApi.domains(s), []);
  const ns = useSticky((s) => dnsApi.nameservers(s), []);
  const reloadDomains = domains.reload;
  const reloadNs = ns.reload;
  // States, serials and record counts move on their own (checks, other people).
  usePoll(reloadDomains, 30_000);
  usePoll(reloadNs, 30_000);
  const [sites, setSites] = useState<{ nodes: Record<string, string>; names: Record<string, string> }>({ nodes: {}, names: {} });
  useEffect(() => {
    const ctl = new AbortController();
    Promise.all([nodeSites(ctl.signal), api.sites(ctl.signal)]).then(
      ([nodes, list]) => !ctl.signal.aborted && setSites({ nodes, names: Object.fromEntries(list.map((s) => [s.id, s.name])) }),
      () => undefined, // the warning is skipped without sites
    );
    return () => ctl.abort();
  }, []);
  const dirty = useDirtyDomains();

  // Leaving the DNS page with unsaved edits asks first.
  useEffect(() => {
    if (!dirty.length) return;
    setLeaveGuard((to) => to.startsWith(DNS) || window.confirm("You have DNS changes that are not applied. Leave anyway? They are kept until you close this tab."));
    const before = (e: BeforeUnloadEvent) => e.preventDefault();
    window.addEventListener("beforeunload", before);
    return () => {
      setLeaveGuard(null);
      window.removeEventListener("beforeunload", before);
    };
  }, [dirty.length]);

  const parts = loc.path.slice(DNS.length).split("/").filter(Boolean);
  const view = parts[0] ?? "";
  const list = domains.data ?? [];
  const ctx: DnsContext = {
    session,
    canEdit: can(session, "dns.edit"),
    domains: list,
    domainsLoaded: !!domains.data,
    reloadDomains,
    nameservers: ns.data?.items ?? [],
    nameserverDomain: ns.data?.nameserver_domain_id ? { id: ns.data.nameserver_domain_id, name: ns.data.nameserver_domain_name ?? "" } : null,
    reloadNameservers: reloadNs,
    siteOf: (id) => sites.nodes[id] ?? "",
    siteName: (id) => sites.names[id] ?? "",
    phone,
  };

  if (view === "servers") {
    return (
      <div className="dns-page">
        <PageHeader ref={headingRef} title="Nameserver servers" back={{ to: DNS, label: "DNS" }} summary="Turn the nameserver on per server and give it a public name." />
        {ns.error && !ns.data ? <ErrorState error={ns.error} onRetry={reloadNs} /> : ns.loading ? <Loading /> : <NameserverServers ctx={ctx} />}
      </div>
    );
  }
  if (view === "move") {
    return (
      <div className="dns-page">
        <PageHeader ref={headingRef} title="Move a domain to your servers" back={{ to: DNS, label: "DNS" }} />
        {domains.error && !domains.data ? <ErrorState error={domains.error} onRetry={reloadDomains} /> : domains.loading ? <Loading /> : <MoveWizard ctx={ctx} />}
      </div>
    );
  }

  const selectedId = view === "d" ? decodeURIComponent(parts[1] ?? "") : "";
  // Phone with a domain open: the page title only, so its records start high.
  const compact = phone && !!selectedId;
  return (
    <div className="dns-page">
      <PageHeader
        ref={headingRef}
        title={section.title}
        summary={compact ? undefined : "Domains on your servers and at your DNS providers."}
        actions={
          compact ? undefined : <>
            {can(session, "cluster.read") ? (
              <a className="button" href="/accounts#dns" onClick={linkHandler("/accounts#dns")}>
                DNS providers
              </a>
            ) : null}
            <a className="button" href={`${DNS}/servers`} onClick={linkHandler(`${DNS}/servers`)}>
              Nameserver servers
            </a>
            {ctx.canEdit ? (
              <>
                <a className="button" href={`${DNS}/move`} onClick={linkHandler(`${DNS}/move`)}>
                  Move a domain here
                </a>
                <a className="button primary" href={`${DNS}/new`} onClick={linkHandler(`${DNS}/new`)}>
                  Add domain
                </a>
              </>
            ) : null}
          </>
        }
      />
      {domains.loading ? (
        <Loading label="Loading domains" />
      ) : domains.error && !domains.data ? (
        <ErrorState error={domains.error} onRetry={reloadDomains} />
      ) : list.length === 0 ? (
        <EmptyDns canEdit={ctx.canEdit} />
      ) : (
        <Workspace ctx={ctx} selectedId={selectedId} dirty={dirty} search={loc.search} hash={loc.hash} autoPick={view === ""} />
      )}
      {view === "new" ? <NewDomainDialog ctx={ctx} onClose={() => navigate(DNS)} /> : null}
    </div>
  );
}

function EmptyDns({ canEdit }: { canEdit: boolean }) {
  return (
    <EmptyState
      title="No domains yet"
      action={
        canEdit ? (
          <div className="actions">
            <a className="button primary" href={`${DNS}/new`} onClick={linkHandler(`${DNS}/new`)}>
              Add domain
            </a>
            <a className="button" href={`${DNS}/move`} onClick={linkHandler(`${DNS}/move`)}>
              Move a domain here
            </a>
          </div>
        ) : undefined
      }
    >
      <p>There are two ways to start:</p>
      <ul className="dns-ways">
        <li>
          <b>On your servers.</b> Your Eridian servers answer for the domain themselves (they become its nameservers). You then tell the company where you
          registered the domain to use them.
        </li>
        <li>
          <b>At your DNS provider.</b> Keep the domain at Cloudflare, Route 53, Azure DNS, Google Cloud DNS or your own DNS server, and edit its records here
          through the provider. Add the provider under{" "}
          <a href="/accounts#dns" onClick={linkHandler("/accounts#dns")}>
            Accounts › DNS providers
          </a>{" "}
          first.
        </li>
      </ul>
    </EmptyState>
  );
}

function Workspace({
  ctx,
  selectedId,
  dirty,
  search,
  hash,
  autoPick,
}: {
  ctx: DnsContext;
  selectedId: string;
  dirty: string[];
  search: string;
  hash: string;
  /** /dns itself: desktop opens the first domain (not under /dns/new). */
  autoPick: boolean;
}) {
  const { domains, phone } = ctx;
  // Between phone and wide desktop the three columns get too narrow: the
  // domain list becomes a searchable picker above records and record.
  const narrow = useMedia(NARROW) && !phone;
  const selected = domains.find((d) => d.id === selectedId);
  const rec = new URLSearchParams(search).get("r") ?? "";
  // Desktop always shows a domain: the first one when none is chosen (a
  // search link's #tab is kept; #move opens the move wizard).
  useEffect(() => {
    if (hash === "move") navigate(`${DNS}/move`, { replace: true });
    else if (autoPick && !phone && !selectedId && domains[0]) navigate(domainPath(domains[0].id, hash), { replace: true });
  }, [phone, selectedId, domains]);
  const pane = !selected ? "domains" : rec ? "record" : "records";
  return (
    <div className={`dns-work${phone ? ` dns-phone dns-pane-${pane}` : narrow ? " dns-narrow" : ""}`}>
      {narrow ? (
        <DomainPicker domains={domains} selected={selected?.id ?? ""} dirty={dirty} />
      ) : !phone || pane === "domains" ? (
        <DomainList domains={domains} selected={selected?.id ?? ""} dirty={dirty} />
      ) : null}
      {selected && (!phone || pane !== "domains") ? (
        <DomainView key={selected.id} ctx={ctx} domain={selected} tab={hash || "records"} selectedKey={rec} />
      ) : !selected && selectedId ? (
        <p className="muted">That domain no longer exists.</p>
      ) : null}
    </div>
  );
}

const NARROW = "(max-width: 1180px)";

/** Narrow desktop and tablet: the domains as one searchable picker. */
function DomainPicker({ domains, selected, dirty }: { domains: DnsDomain[]; selected: string; dirty: string[] }) {
  const options = useMemo(
    () =>
      domains.map((d) => ({
        value: d.id,
        label: `${d.display_name || d.name}${dirty.includes(d.id) ? " •" : ""}`,
        hint: `${d.backend === "eridian" ? "Your servers" : "Provider"} · ${domainState(d).text}${d.backend === "eridian" || d.record_sets ? ` · ${d.record_sets} records` : ""}`,
      })),
    [domains, dirty],
  );
  return (
    <div className="dns-picker field inline">
      <label htmlFor="dns-domain-pick">Domain</label>
      <Combobox id="dns-domain-pick" value={selected} options={options} onChange={(id) => navigate(domainPath(id))} placeholder="Search domains…" />
      <span className="muted small">{domains.length} domains</span>
    </div>
  );
}

const ROW_H = 52;

/** Left pane: every domain with state and record count; search and arrow keys. */
function DomainList({ domains, selected, dirty }: { domains: DnsDomain[]; selected: string; dirty: string[] }) {
  const [q, setQ] = useState("");
  const [backend, setBackend] = useState("");
  const listRef = useRef<HTMLUListElement>(null);
  // Keep the chosen domain in view in the (scrolling) list.
  useEffect(() => {
    if (selected) listRef.current?.querySelector<HTMLElement>(`[data-id="${selected}"]`)?.scrollIntoView({ block: "nearest" });
  }, [selected]);
  const shown = useMemo(() => domains.filter((d) => matchesDomain(d, q) && (!backend || d.backend === backend)), [domains, q, backend]);
  const go = useCallback((d: DnsDomain) => navigate(domainPath(d.id)), []);
  const onKey = (e: React.KeyboardEvent<HTMLUListElement>) => {
    if (e.key !== "ArrowDown" && e.key !== "ArrowUp" && e.key !== "Home" && e.key !== "End") return;
    e.preventDefault();
    const i = shown.findIndex((d) => d.id === selected);
    const n = e.key === "Home" ? 0 : e.key === "End" ? shown.length - 1 : e.key === "ArrowDown" ? Math.min(shown.length - 1, i + 1) : Math.max(0, i - 1);
    const d = shown[n];
    if (d) {
      navigate(domainPath(d.id), { replace: true });
      requestAnimationFrame(() => listRef.current?.querySelector<HTMLElement>(`[data-id="${d.id}"]`)?.focus());
    }
  };
  return (
    <nav className="dns-domains ui-card" aria-label="Domains">
      <div className="dns-domains-tools">
        <input type="search" value={q} onChange={(e) => setQ(e.target.value)} placeholder="Search domains" aria-label="Search domains" />
        <select value={backend} onChange={(e) => setBackend(e.target.value)} aria-label="Hosted at">
          <option value="">All</option>
          <option value="eridian">Your servers</option>
          <option value="provider">Providers</option>
        </select>
      </div>
      <p className="dns-count muted" aria-live="polite">
        {shown.length === domains.length ? `${domains.length} domains` : `${shown.length} of ${domains.length} domains`}
      </p>
      <ul ref={listRef} className="dns-domain-list" onKeyDown={onKey} style={{ ["--row-h" as string]: `${ROW_H}px` }}>
        {shown.map((d) => {
          const st = domainState(d);
          const cur = d.id === selected;
          return (
            <li key={d.id}>
              <a
                data-id={d.id}
                href={domainPath(d.id)}
                onClick={(e) => {
                  if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey) return;
                  e.preventDefault();
                  go(d);
                }}
                aria-current={cur ? "page" : undefined}
                tabIndex={cur || (!selected && d === shown[0]) ? 0 : -1}
              >
                <span className="dns-domain-name">
                  {d.display_name || d.name}
                  {dirty.includes(d.id) ? (
                    <span className="dns-dot" title="Unsaved changes">
                      <span className="visually-hidden"> (unsaved changes)</span>
                    </span>
                  ) : null}
                </span>
                <span className="dns-domain-meta">
                  <span>{d.backend === "eridian" ? "Your servers" : "Provider"}</span>
                  {d.backend === "provider" && d.record_sets === 0 ? null : (
                    <span>
                      {d.record_sets} record{d.record_sets === 1 ? "" : "s"}
                    </span>
                  )}
                  <StatusBadge tone={toTone(st.tone)}>{st.text}</StatusBadge>
                </span>
              </a>
            </li>
          );
        })}
      </ul>
      {shown.length === 0 ? <p className="muted dns-pad">No domain matches.</p> : null}
    </nav>
  );
}
