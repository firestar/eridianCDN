// Nameservers: which servers answer for a domain (Nameservers tab), and the
// per-server switch, public name and listen address (DNS page "Nameserver
// servers" and the server page).

import { useEffect, useMemo, useState } from "react";
import { isApiError } from "../api/client";
import { ErrorState, Loading } from "../components/States";
import { MultiPick } from "../delivery/MultiPick";
import { useApi } from "../hooks";
import { linkHandler } from "../router";
import { nodePath, usePoll } from "../servers/common";
import { StatusBadge } from "../ui";
import { dnsApi, setServerNameserver } from "./api";
import { DNS, domainPath, type DnsContext } from "./DnsPage";
import { HOST_FIREWALL_ERIDIAN, nameserverWarnings, portAdvice, unsupportedReason } from "./model";
import { Note } from "./parts";
import type { DnsDomain, DnsDomainStatus, DnsNameserver, NameserverDomainState } from "./types";
import "./dns.css";

const stateText: Record<NameserverDomainState, { tone: "good" | "warn" | "bad" | "muted"; text: string }> = {
  serving: { tone: "good", text: "Answering" },
  loading: { tone: "warn", text: "Loading the new version" },
  stale: { tone: "warn", text: "Answering an old version" },
  expired: { tone: "bad", text: "Copy expired, answers fail" },
  error: { tone: "bad", text: "Cannot load the records" },
  not_serving: { tone: "warn", text: "Nameserver off or not listening" },
  offline: { tone: "bad", text: "Offline" },
  unsupported: { tone: "bad", text: "Version without nameserver" },
};

export function DomainNameservers({ ctx, domain }: { ctx: DnsContext; domain: DnsDomain }) {
  const [ids, setIds] = useState<string[]>(domain.nameserver_node_ids ?? []);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [saved, setSaved] = useState(false);
  const [status, reloadStatus] = useApi((s) => dnsApi.status(domain.id, s), [domain.id, domain.revision]);
  usePoll(reloadStatus, 15_000);
  useEffect(() => setIds(domain.nameserver_node_ids ?? []), [domain.nameserver_node_ids]);
  const servers = ctx.nameservers;
  const usable = servers.filter((s) => !unsupportedReason(s));
  const unusable = servers.filter((s) => unsupportedReason(s));
  const options = usable.map((s) => ({
    value: s.node_id,
    label: s.node_name,
    hint: `${s.public_name} · ${(s.addresses ?? []).join(", ") || "no public address"}${ctx.siteName(ctx.siteOf(s.node_id)) ? ` · ${ctx.siteName(ctx.siteOf(s.node_id))}` : ""}${s.enabled ? "" : " · off"}`,
  }));
  const warnings = nameserverWarnings(ids, servers, ctx.siteOf);
  const changed = JSON.stringify(ids) !== JSON.stringify(domain.nameserver_node_ids ?? []);
  const save = async () => {
    setBusy(true);
    setError("");
    setSaved(false);
    try {
      await dnsApi.update(domain, {
        name: domain.name,
        backend: domain.backend,
        nameserver_node_ids: ids,
        ...(domain.default_ttl ? { default_ttl: domain.default_ttl } : {}),
        soa: domain.soa ?? {},
      });
      setSaved(true);
      ctx.reloadDomains();
      ctx.reloadNameservers();
    } catch (e) {
      setError(isApiError(e) ? `${e.message}${e.code === "revision_mismatch" ? " Reload the page and choose again." : ""}` : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="dns-stack">
      <section className="ui-card dns-pad">
        <h3>Who answers for {domain.name}</h3>
        <p className="muted">
          Nameservers are the servers the internet asks where {domain.name} is. Pick at least two, in different sites, so one outage does not take the
          domain offline.
        </p>
        {ctx.canEdit ? (
          <div className="field">
            <label htmlFor="dns-ns-pick">Nameservers (in order)</label>
            <MultiPick id="dns-ns-pick" label="nameservers" values={ids} options={options} onChange={setIds} placeholder="Search servers to add…" max={13} />
          </div>
        ) : (
          <p>{ids.map((id) => servers.find((s) => s.node_id === id)?.node_name ?? id).join(", ") || "None"}</p>
        )}
        {warnings.map((w, i) => (
          <Note key={i} tone={w.level}>
            {w.text}
          </Note>
        ))}
        {ctx.canEdit ? (
          <div className="actions dns-foot">
            {changed ? (
              <button type="button" onClick={() => setIds(domain.nameserver_node_ids ?? [])}>
                Undo
              </button>
            ) : null}
            <button type="button" className="primary" aria-disabled={!changed || busy || undefined} onClick={changed && !busy ? save : undefined}>
              Save nameservers
            </button>
          </div>
        ) : null}
        {error ? (
          <p className="form-error" role="alert">
            {error}
          </p>
        ) : null}
        {saved ? (
          <p className="field-hint" role="status">
            Saved. Remember to update the registrar if the names changed:{" "}
            <a href={domainPath(domain.id, "registrar")} onClick={linkHandler(domainPath(domain.id, "registrar"))}>
              Registrar
            </a>
            .
          </p>
        ) : null}
      </section>
      <section className="ui-card dns-pad" aria-label="Status per server">
        <h3>Status per server</h3>
        {status.state === "loading" ? (
          <Loading />
        ) : status.state === "error" ? (
          <ErrorState error={status.error} onRetry={reloadStatus} />
        ) : (
          <StatusList st={status.data} />
        )}
      </section>
      {unusable.length ? (
        <section className="ui-card dns-pad" aria-label="Servers that cannot be nameservers">
          <h3>Servers that cannot be nameservers yet</h3>
          <ul className="dns-plain-list">
            {unusable.map((s) => (
              <li key={s.node_id}>
                <a href={nodePath(s.node_id)} onClick={linkHandler(nodePath(s.node_id))}>
                  {s.node_name}
                </a>
                : <span className="muted">{unsupportedReason(s)}</span>
              </li>
            ))}
          </ul>
          <a href={`${DNS}/servers`} onClick={linkHandler(`${DNS}/servers`)}>
            Set up nameserver servers
          </a>
        </section>
      ) : null}
    </div>
  );
}

function StatusList({ st }: { st: DnsDomainStatus }) {
  if (!st.servers.length) return <p className="muted">No nameservers assigned.</p>;
  return (
    <ul className="dns-ans-list">
      {st.servers.map((s) => {
        const t = stateText[s.state] ?? { tone: "muted" as const, text: s.state };
        const old = s.state === "serving" && s.serial && s.serial !== st.serial;
        return (
          <li key={s.node_id} className="dns-ans">
            <span>
              <b>{s.node_name}</b> <span className="muted mono small">{s.name}</span>
            </span>
            <span>
              <StatusBadge tone={old ? "warn" : t.tone}>{old ? `Answering version ${s.serial}` : t.text}</StatusBadge>
              {s.error ? <span className="field-error small"> {s.error}</span> : null}
            </span>
          </li>
        );
      })}
    </ul>
  );
}

/** Every approved server with its nameserver switch (DNS page, /dns/servers). */
export function NameserverServers({ ctx }: { ctx: DnsContext }) {
  const [q, setQ] = useState("");
  const shown = useMemo(() => {
    const n = q.trim().toLowerCase();
    return ctx.nameservers
      .filter((s) => !n || s.node_name.toLowerCase().includes(n) || (s.public_name ?? "").includes(n))
      .sort((a, b) => Number(b.enabled && b.supported) - Number(a.enabled && a.supported) || a.node_name.localeCompare(b.node_name));
  }, [ctx.nameservers, q]);
  const on = ctx.nameservers.filter((s) => s.enabled && s.supported);
  return (
    <div className="dns-stack">
      <Note>
        A server with the nameserver on answers DNS questions for the domains assigned to it, on port 53 (UDP and TCP). It needs a public name (such as
        ns1.example.com) and a fixed public address. {on.length} of {ctx.nameservers.length} servers have it on.
      </Note>
      <input type="search" value={q} onChange={(e) => setQ(e.target.value)} placeholder="Search servers" aria-label="Search servers" className="dns-search" />
      <ul className="dns-server-list">
        {shown.map((s) => (
          <li key={s.node_id}>
            <ServerNameserverEditor ctx={ctx} server={s} onSaved={ctx.reloadNameservers} heading="h3" />
          </li>
        ))}
      </ul>
      {shown.length === 0 ? <p className="muted">No server matches.</p> : null}
    </div>
  );
}

/** One server's nameserver switch, public name and listen address, status and problems. */
export function ServerNameserverEditor({
  ctx,
  server,
  onSaved,
  heading = "h3",
  showLink = true,
}: {
  ctx: Pick<DnsContext, "canEdit" | "domains">;
  server: DnsNameserver;
  onSaved: () => void;
  heading?: "h2" | "h3";
  showLink?: boolean;
}) {
  const [enabled, setEnabled] = useState(server.enabled);
  const [name, setName] = useState(server.public_name ?? "");
  const [listen, setListen] = useState(server.listen && server.listen !== ":53" ? server.listen : "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [confirm, setConfirm] = useState("");
  const [saved, setSaved] = useState(false);
  useEffect(() => {
    setEnabled(server.enabled);
    setName(server.public_name ?? "");
    setListen(server.listen && server.listen !== ":53" ? server.listen : "");
  }, [server.enabled, server.public_name, server.listen]);
  const H = heading;
  const [allDoms, setAllDoms] = useState(false);
  const doms = (server.domain_ids ?? []).map((id) => ctx.domains.find((d) => d.id === id)).filter((d): d is DnsDomain => !!d);
  const changed = enabled !== server.enabled || name.trim() !== (server.public_name ?? "") || listen.trim() !== (server.listen && server.listen !== ":53" ? server.listen : "");
  const save = async (confirmed = false) => {
    setBusy(true);
    setError("");
    setSaved(false);
    try {
      await setServerNameserver(server.node_id, { enabled, public_name: name, listen }, confirmed);
      setConfirm("");
      setSaved(true);
      onSaved();
    } catch (e) {
      if (isApiError(e) && e.details?.["reason"] === "nameserver_assigned") setConfirm(e.message);
      else setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  const id = `ns-${server.node_id}`;
  const r = server.report;
  const advice = portAdvice(server);
  return (
    <section className="ui-card dns-pad dns-server" aria-labelledby={`${id}-h`}>
      <div className="dns-server-head">
        <H id={`${id}-h`}>
          {showLink ? (
            <a href={nodePath(server.node_id)} onClick={linkHandler(nodePath(server.node_id))}>
              {server.node_name}
            </a>
          ) : (
            "Nameserver"
          )}
        </H>
        {!server.supported ? (
          <StatusBadge tone="muted">Not available</StatusBadge>
        ) : !server.enabled ? (
          <StatusBadge tone="muted">Off</StatusBadge>
        ) : r?.listening ? (
          <StatusBadge tone="good">Listening on {r.listen || server.listen || ":53"}</StatusBadge>
        ) : (
          <StatusBadge tone="warn">On, not listening</StatusBadge>
        )}
      </div>
      {!server.supported ? (
        <p className="muted">{unsupportedReason(server)}</p>
      ) : (
        <>
          {ctx.canEdit ? (
            <div className="dns-server-form">
              <label className="dns-switch">
                <input type="checkbox" role="switch" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} aria-describedby={`${id}-sw`} />
                <span>Nameserver on</span>
              </label>
              <p className="field-hint" id={`${id}-sw`}>
                {advice.switchHint}
              </p>
              <div className="field">
                <label htmlFor={`${id}-name`}>Public name</label>
                <input id={`${id}-name`} value={name} onChange={(e) => setName(e.target.value)} placeholder="ns1.example.com" spellCheck={false} autoComplete="off" />
                <p className="field-hint">The name the internet uses for this nameserver. Set it on this server only; every server needs its own.</p>
              </div>
              <details className="dns-adv" open={advice.openListen || undefined}>
                <summary>Advanced: listen address</summary>
                <div className="field">
                  <label htmlFor={`${id}-listen`}>Listen address</label>
                  <input id={`${id}-listen`} value={listen} onChange={(e) => setListen(e.target.value)} placeholder=":53 (every address)" spellCheck={false} />
                  <p className="field-hint">{advice.listenHint}</p>
                </div>
              </details>
              <div className="actions">
                <button type="button" className="primary" aria-disabled={!changed || busy || undefined} onClick={changed && !busy ? () => void save() : undefined}>
                  Save
                </button>
              </div>
            </div>
          ) : (
            <p className="mono">{server.public_name || "No public name"}</p>
          )}
          {advice.notListening ? (
            <Note tone="warn">
              <span role="status">{advice.notListening}</span>
            </Note>
          ) : null}
          <dl className="dns-facts">
            {server.host_firewall === HOST_FIREWALL_ERIDIAN ? (
              <>
                <dt>Firewall</dt>
                <dd>This server's own (nftables); port 53 opens while the nameserver is on. No cloud security group.</dd>
              </>
            ) : null}
            <dt>Public addresses</dt>
            <dd className="mono">{server.addresses?.join(", ") || "None: add a reach address with role Nameserver (DNS)"}</dd>
            <dt>Domains</dt>
            <dd>
              {doms.length ? (
                <>
                  {(allDoms ? doms : doms.slice(0, 6)).map((d, i) => (
                    <span key={d.id}>
                      {i ? ", " : ""}
                      <a href={domainPath(d.id, "nameservers")} onClick={linkHandler(domainPath(d.id, "nameservers"))}>
                        {d.name}
                      </a>
                    </span>
                  ))}
                  {doms.length > 6 && !allDoms ? (
                    <>
                      {" "}
                      <button type="button" className="link" onClick={() => setAllDoms(true)}>
                        and {doms.length - 6} more
                      </button>
                    </>
                  ) : null}
                </>
              ) : (
                "None"
              )}
            </dd>
            {r?.counters ? (
              <>
                <dt>Answered since start</dt>
                <dd>
                  {(r.counters["queries"] ?? 0).toLocaleString()} questions · {(r.counters["refused"] ?? 0).toLocaleString()} refused ·{" "}
                  {(r.counters["servfail"] ?? 0).toLocaleString()} failed
                </dd>
              </>
            ) : null}
          </dl>
        </>
      )}
      {[...(server.problems ?? []), ...(r?.last_error && !(server.problems ?? []).includes(r.last_error) ? [r.last_error] : [])].map((p, i) => (
        <Note key={i} tone="warn">
          {p}
        </Note>
      ))}
      {confirm ? (
        <div className="dns-confirm" role="alert">
          <Note tone="bad">{confirm}</Note>
          <div className="actions">
            <button type="button" onClick={() => setConfirm("")}>
              Keep it on
            </button>
            <button type="button" className="danger" onClick={() => void save(true)}>
              Turn off anyway
            </button>
          </div>
        </div>
      ) : null}
      {error ? (
        <p className="form-error" role="alert">
          {error}
        </p>
      ) : null}
      {saved ? (
        <p className="field-hint" role="status">
          Saved. The server picks it up within a minute.
        </p>
      ) : null}
    </section>
  );
}

/** The nameserver card on a server page (servers/NodeDetail). */
export function ServerNameserverCard({ nodeId, canEdit }: { nodeId: string; canEdit: boolean }) {
  const [list, reload] = useApi((s) => dnsApi.nameservers(s), []);
  const [domains] = useApi((s) => dnsApi.domains(s), []);
  if (list.state === "loading") return null;
  if (list.state === "error") return list.error.code === "permission_denied" ? null : <ErrorState error={list.error} onRetry={reload} />;
  const s = list.data.items.find((x) => x.node_id === nodeId);
  if (!s) return null;
  return (
    <div className="dns-node-card" id="area-nameserver">
      <ServerNameserverEditor ctx={{ canEdit, domains: domains.state === "ready" ? domains.data : [] }} server={s} onSaved={reload} heading="h2" showLink={false} />
    </div>
  );
}
