// One domain: header, tabs (Records / Nameservers / Registrar / History)
// and the floating "unsaved changes" bar.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { linkHandler, navigate } from "../router";
import { ErrorState, Loading } from "../components/States";
import { useSticky } from "./useSticky";
import { StatusBadge } from "../ui";
import { dnsApi } from "./api";
import { DNS, domainPath, type DnsContext } from "./DnsPage";
import { HistoryTab } from "./History";
import { ImportDialog } from "./ImportExport";
import { DomainNameservers } from "./Nameservers";
import { RecordList } from "./RecordList";
import { RecordPanel } from "./RecordPanel";
import { RegistrarTab } from "./Registrar";
import { ReviewDialog } from "./Review";
import { DomainSettingsDialog } from "./NewDomain";
import { domainState, setKey, withStaged } from "./model";
import { toTone } from "./parts";
import { useWorkspace } from "./state";
import type { DnsDomain, DnsRecordSet } from "./types";

const TABS = [
  { id: "records", label: "Records" },
  { id: "nameservers", label: "Nameservers" },
  { id: "registrar", label: "Registrar" },
  { id: "history", label: "History" },
] as const;

export function DomainView({ ctx, domain, tab, selectedKey }: { ctx: DnsContext; domain: DnsDomain; tab: string; selectedKey: string }) {
  const hosted = domain.backend === "eridian";
  const tabs = hosted ? TABS : TABS.filter((t) => t.id === "records");
  const current = tabs.some((t) => t.id === tab) ? tab : "records";
  const records = useSticky((s) => dnsApi.records(domain.id, s), [domain.id]);
  const reload = records.reload;
  const [ws, setWs] = useWorkspace(domain.id);
  const [review, setReview] = useState(false);
  const [importing, setImporting] = useState(false);
  const [settings, setSettings] = useState(false);
  const st = domainState(domain);
  const provider = useProviderName(domain);

  const sets = useMemo(() => records.data?.items ?? [], [records.data]);
  const byKey = useMemo(() => new Map(sets.map((s) => [setKey(s), s])), [sets]);
  const shown = useMemo(() => withStaged([...sets], ws.staged), [sets, ws.staged]);
  const staged = Object.keys(ws.staged).length;
  const typing = Object.keys(ws.forms).length;
  const revision = records.data?.revision ?? domain.revision;
  const proxiable = sets.some((s) => s.proxied !== undefined);

  const select = useCallback((key: string) => navigate(domainPath(domain.id, "records", key), { replace: !ctx.phone }), [domain.id, ctx.phone]);
  const afterApply = useCallback(() => {
    reload();
    ctx.reloadDomains();
  }, [reload, ctx]);

  return (
    <div className="dns-domain">
      <header className="dns-domain-head">
        {ctx.phone ? (
          <a className="page-back" href={DNS} onClick={linkHandler(DNS)}>
            <span aria-hidden="true">← </span>All domains
          </a>
        ) : null}
        <div className="dns-domain-title">
          <h2>{domain.display_name || domain.name}</h2>
          {ctx.canEdit ? (
            <button type="button" className="ghost" onClick={() => setSettings(true)}>
              Domain settings
            </button>
          ) : null}
        </div>
        <p className="dns-domain-sub">
          <span className="muted">{hosted ? "Hosted on your servers" : `At ${provider}`}</span>
          <StatusBadge tone={toTone(st.tone)}>{st.text}</StatusBadge>
          {hosted && domain.serial ? <span className="muted">Version {domain.serial}</span> : null}
          {domain.display_name ? <span className="mono muted">{domain.name}</span> : null}
        </p>
      </header>
      {tabs.length > 1 ? (
        <div className="dns-tabs" role="tablist" aria-label={`${domain.name} sections`}>
          {tabs.map((t) => (
            <a
              key={t.id}
              role="tab"
              aria-selected={t.id === current}
              href={domainPath(domain.id, t.id)}
              onClick={linkHandler(domainPath(domain.id, t.id))}
              id={`area-${t.id}`}
            >
              {t.label}
            </a>
          ))}
        </div>
      ) : null}

      {current === "records" ? (
        records.loading ? (
          <Loading label="Reading records" />
        ) : records.error && !records.data ? (
          <ErrorState error={records.error} onRetry={reload} />
        ) : (
          <RecordsArea
            ctx={ctx}
            domain={domain}
            sets={shown}
            byKey={byKey}
            selectedKey={selectedKey}
            select={select}
            proxiable={proxiable}
            warnings={records.data?.warnings?.map((w) => w.message) ?? []}
            onImport={() => setImporting(true)}
          />
        )
      ) : current === "nameservers" ? (
        <DomainNameservers ctx={ctx} domain={domain} />
      ) : current === "registrar" ? (
        <RegistrarTab ctx={ctx} domain={domain} />
      ) : (
        <HistoryTab ctx={ctx} domain={domain} onApplied={afterApply} />
      )}

      {staged || typing ? (
        <div className="dns-bar" role="region" aria-label="Unsaved changes">
          <span>
            {staged ? `${staged} unsaved change${staged === 1 ? "" : "s"}` : "No change added yet"}
            {typing ? <span className="muted"> · text typed in {typing} record{typing === 1 ? "" : "s"}</span> : null}
          </span>
          <button
            type="button"
            onClick={() => {
              if (window.confirm("Discard every unsaved change and typed text of this domain?")) setWs((w) => ({ ...w, staged: {}, forms: {} }));
            }}
          >
            Discard
          </button>
          {staged ? (
            <button type="button" className="primary" onClick={() => setReview(true)} disabled={!ctx.canEdit}>
              Review and apply
            </button>
          ) : null}
        </div>
      ) : null}

      {review ? (
        <ReviewDialog
          domain={domain}
          revision={revision}
          byKey={byKey}
          onClose={() => setReview(false)}
          onReload={reload}
          onApplied={afterApply}
          onFix={(key) => {
            setReview(false);
            select(key);
          }}
        />
      ) : null}
      {importing ? <ImportDialog ctx={ctx} domain={domain} revision={revision} onClose={() => setImporting(false)} onApplied={afterApply} /> : null}
      {settings ? <DomainSettingsDialog ctx={ctx} domain={domain} onClose={() => setSettings(false)} /> : null}
    </div>
  );
}

function useProviderName(d: DnsDomain): string {
  const [name, setName] = useState("your DNS provider");
  useEffect(() => {
    if (d.backend !== "provider" || !d.provider_id) return;
    let live = true;
    import("../delivery/acmeDns").then(({ acmeDns }) =>
      acmeDns.providers().then(
        (ps) => {
          const p = ps.find((x) => x.id === d.provider_id);
          if (live && p) setName(`${p.name} (${kindName(p.kind)})`);
        },
        () => undefined,
      ),
    );
    return () => {
      live = false;
    };
  }, [d.backend, d.provider_id]);
  return name;
}

export function kindName(k: string): string {
  return ({ cloudflare: "Cloudflare", route53: "Route 53", azure_dns: "Azure DNS", google_dns: "Google Cloud DNS", rfc2136: "DNS server", eridian: "Eridian" } as Record<string, string>)[k] ?? k;
}

/** Middle and right panes of the Records tab. */
function RecordsArea({
  ctx,
  domain,
  sets,
  byKey,
  selectedKey,
  select,
  proxiable,
  warnings,
  onImport,
}: {
  ctx: DnsContext;
  domain: DnsDomain;
  sets: DnsRecordSet[];
  byKey: Map<string, DnsRecordSet>;
  selectedKey: string;
  select: (key: string) => void;
  proxiable: boolean;
  warnings: string[];
  onImport: () => void;
}) {
  const phone = ctx.phone;
  const showList = !phone || !selectedKey;
  const showPanel = !phone || !!selectedKey;
  const backToList = useRef<() => void>(() => navigate(domainPath(domain.id)));
  backToList.current = () => navigate(domainPath(domain.id));
  return (
    <div className={`dns-records${showList && showPanel ? " dns-records-two" : ""}`}>
      {warnings.length ? (
        <div className="dns-records-warn" role="status">
          {warnings.map((w, i) => (
            <p key={i}>{w}</p>
          ))}
        </div>
      ) : null}
      {showList ? <RecordList ctx={ctx} domain={domain} sets={sets} selectedKey={selectedKey} select={select} onImport={onImport} /> : null}
      {showPanel ? (
        <RecordPanel
          ctx={ctx}
          domain={domain}
          selectedKey={selectedKey}
          byKey={byKey}
          sets={sets}
          proxiable={proxiable}
          select={select}
          onBack={phone ? () => backToList.current() : undefined}
        />
      ) : null}
    </div>
  );
}
