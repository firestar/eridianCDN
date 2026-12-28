// Nameservers: which servers answer for a domain (Nameservers tab), and the
// per-server switch, public name and listen address (DNS page "Nameserver
// servers" and the server page). With a nameserver domain chosen (v50) the
// names are automatic: the editor shows the name with its number and the
// state of its address records, and a name typed by hand overrides it.

import { useEffect, useMemo, useState } from "react";
import { can } from "../access";
import { isApiError } from "../api/client";
import { ErrorState, Loading } from "../components/States";
import { MultiPick } from "../delivery/MultiPick";
import { useApi } from "../hooks";
import { linkHandler } from "../router";
import { nodePath, usePoll } from "../servers/common";
import { StatusBadge } from "../ui";
import { DNS_EDIT_NEEDED, nameserverRenames, needsNameserverConfirm, type NameserverRenames } from "../settings/api";
import { dnsApi, setServerNameserver } from "./api";
import { DNS, domainPath, type DnsContext } from "./DnsPage";
import {
  foundText,
  HOST_FIREWALL_ERIDIAN,
  nameserverWarnings,
  nameSourceText,
  portAdvice,
  publicNameRefusal,
  recordStateDetail,
  recordStateView,
  takeOverBlocker,
  takeOverPlan,
  takeOverRefusal,
  unsupportedReason,
} from "./model";
import { NameserverDomainCard } from "./NameserverDomain";
import { Note } from "./parts";
import { NameserverRenameList } from "./RenameList";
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
  const nsd = ctx.nameserverDomain;
  const list = useMemo(() => ({ domains: ctx.domains, loaded: ctx.domainsLoaded, error: "" }), [ctx.domains, ctx.domainsLoaded]);
  return (
    <div className="dns-stack">
      <Note>
        A server with the nameserver on answers DNS questions for the domains assigned to it, on port 53 (UDP and TCP). It needs{" "}
        {nsd ? `a fixed public address; Eridian gives it a name in ${nsd.name}` : "a public name (such as ns1.example.com) and a fixed public address"}. {on.length} of{" "}
        {ctx.nameservers.length} servers have it on.
      </Note>
      <NameserverDomainCard
        canEdit={can(ctx.session, "cluster.edit") && can(ctx.session, "dns.edit")}
        missing={can(ctx.session, "cluster.edit") && !can(ctx.session, "dns.edit") ? DNS_EDIT_NEEDED : ""}
        list={list}
        current={nsd}
        servers={ctx.nameservers}
        onSaved={() => {
          ctx.reloadNameservers();
          ctx.reloadDomains();
        }}
      />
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
  ctx: Pick<DnsContext, "canEdit" | "domains" | "nameserverDomain">;
  server: DnsNameserver;
  onSaved: () => void;
  heading?: "h2" | "h3";
  showLink?: boolean;
}) {
  const nsd = ctx.nameserverDomain;
  const auto = server.public_name_source === "auto";
  // The name typed on this server ("" while it uses the automatic one).
  const ownName = auto ? "" : (server.public_name ?? "");
  const [enabled, setEnabled] = useState(server.enabled);
  const [name, setName] = useState(ownName);
  // With a nameserver domain the name is automatic unless one is typed here.
  const [byHand, setByHand] = useState(!nsd || !!ownName);
  const [listen, setListen] = useState(server.listen && server.listen !== ":53" ? server.listen : "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  // What the controller refused until confirmed: switching off a server that is in use, or (renames) a name another server has automatically.
  const [confirm, setConfirm] = useState<{ message: string; renames?: NameserverRenames } | null>(null);
  const [saved, setSaved] = useState("");
  const [takeOver, setTakeOver] = useState(false);
  const nsdId = nsd?.id ?? "";
  useEffect(() => {
    setEnabled(server.enabled);
    setName(ownName);
    setByHand(!nsdId || !!ownName);
    setListen(server.listen && server.listen !== ":53" ? server.listen : "");
  }, [server.enabled, ownName, server.listen, nsdId]);
  useEffect(() => {
    if (server.record_state !== "clash") setTakeOver(false);
  }, [server.record_state]);
  // Another nameserver domain: what was said about the old name no longer holds.
  useEffect(() => {
    setSaved("");
    setError("");
  }, [nsdId]);
  // The confirmation is for what was sent: another choice is checked again.
  useEffect(() => setConfirm(null), [enabled, name, byHand, listen]);
  const H = heading;
  const [allDoms, setAllDoms] = useState(false);
  const doms = (server.domain_ids ?? []).map((id) => ctx.domains.find((d) => d.id === id)).filter((d): d is DnsDomain => !!d);
  const sentName = byHand ? name.trim() : "";
  const changed = enabled !== server.enabled || sentName !== ownName || listen.trim() !== (server.listen && server.listen !== ":53" ? server.listen : "");
  const save = async (confirmed = false) => {
    setBusy(true);
    setError("");
    setSaved("");
    try {
      await setServerNameserver(server.node_id, { enabled, public_name: sentName, listen }, confirmed);
      setConfirm(null);
      setSaved("Saved. The server picks it up within a minute.");
      onSaved();
    } catch (e) {
      if (isApiError(e) && !confirmed && e.details?.["reason"] === "nameserver_assigned") setConfirm({ message: e.message });
      else if (isApiError(e) && !confirmed && needsNameserverConfirm(e)) setConfirm({ message: e.message, renames: nameserverRenames(e.details) });
      else {
        setConfirm(null);
        setError(isApiError(e) ? publicNameRefusal(e) : String(e));
      }
    } finally {
      setBusy(false);
    }
  };
  const replace = async () => {
    setBusy(true);
    setError("");
    setSaved("");
    try {
      await dnsApi.takeOver(server.node_id);
      setTakeOver(false);
      setSaved(`Replaced. ${server.public_name ?? "The name"} now leads to this server.`);
      onSaved();
    } catch (e) {
      setTakeOver(false);
      setError(isApiError(e) ? takeOverRefusal(e) : String(e));
      onSaved();
    } finally {
      setBusy(false);
    }
  };
  const id = `ns-${server.node_id}`;
  const r = server.report;
  const advice = portAdvice(server);
  const rec = recordStateView(server);
  const recDetail = recordStateDetail(server);
  const source = nameSourceText(server, nsd?.name ?? "");
  const found = server.record_found ?? [];
  // Clash and error texts are also in problems: say them once, with the record state.
  const problems = (server.problems ?? []).filter((p) => !(server.record_state && p === server.record_error));
  const nextAuto = nsd && server.number ? `ns${server.number}.${nsd.name}` : "";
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
              {nsd && !byHand ? (
                <div className="field dns-autoname" role="group" aria-labelledby={`${id}-nl`}>
                  <span className="dns-autoname-label" id={`${id}-nl`}>
                    Public name
                  </span>
                  <p className="dns-autoname-value">
                    {ownName ? (
                      <>
                        <span className="mono">{nextAuto || `A name in ${nsd.name}`}</span> <StatusBadge tone="warn">Automatic after saving</StatusBadge>
                      </>
                    ) : server.public_name ? (
                      <>
                        <span className="mono">{server.public_name}</span> <StatusBadge tone="accent">Automatic{server.number ? ` · number ${server.number}` : ""}</StatusBadge>
                      </>
                    ) : (
                      <span className="muted">{enabled ? `Gets the next free name in ${nsd.name} when you save.` : `Gets a name in ${nsd.name} when the nameserver is on.`}</span>
                    )}
                  </p>
                  {ownName || server.public_name ? (
                    <p className="field-hint">
                      {ownName ? `Save to drop ${ownName} and use the automatic name.` : `Eridian names this server in ${nsd.name} and keeps the name's address records.`}
                    </p>
                  ) : null}
                  <div className="dns-autoname-actions">
                    <button type="button" className="link" onClick={() => setByHand(true)}>
                      {ownName ? `Keep ${ownName}` : "Set a name by hand"}
                    </button>
                  </div>
                </div>
              ) : (
                <div className="field">
                  <label htmlFor={`${id}-name`}>Public name</label>
                  <input id={`${id}-name`} value={name} onChange={(e) => setName(e.target.value)} placeholder={nsd ? `ns1.${nsd.name}` : "ns1.example.com"} spellCheck={false} autoComplete="off" aria-describedby={`${id}-nh`} />
                  <p className="field-hint" id={`${id}-nh`}>
                    {nsd
                      ? `A name typed here replaces this server's automatic name in ${nsd.name}. Every server needs its own.`
                      : "The name the internet uses for this nameserver. Set it on this server only; every server needs its own."}
                  </p>
                  {nsd ? (
                    <div className="dns-autoname-actions">
                      <button
                        type="button"
                        className="link"
                        onClick={() => {
                          setByHand(false);
                          setName(ownName);
                        }}
                      >
                        Use the automatic name
                      </button>
                    </div>
                  ) : null}
                </div>
              )}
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
            <>
              <p className="mono">{server.public_name || "No public name"}</p>
              {source ? <p className="field-hint">{source}</p> : null}
            </>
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
            {rec ? (
              <>
                <dt>Address records</dt>
                <dd>
                  <StatusBadge tone={rec.tone}>{rec.text}</StatusBadge>
                  {recDetail && server.record_state !== "clash" ? <span className="dns-fact-note">{recDetail}</span> : null}
                </dd>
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
      {server.record_state === "clash" ? (
        <div className="dns-clash">
          <Note tone="bad">
            <strong>{recDetail}</strong>
            <p className="dns-clash-found">Found there now:</p>
            <ul className="dns-plain-list">
              {found.map((f, i) => (
                <li key={i} className="mono">
                  {foundText(f)}
                </li>
              ))}
            </ul>
            {!server.can_take_over ? (
              <p>{takeOverBlocker(found)}</p>
            ) : !ctx.canEdit ? (
              <p>Someone who can edit DNS can replace them with this server's addresses.</p>
            ) : !takeOver ? (
              <p>
                Take over to replace them with this server's addresses, or give this server another name to leave them alone. They can be left over from a server that had
                this name before: Eridian leaves records in place that were there before it.
              </p>
            ) : null}
          </Note>
          {server.can_take_over && ctx.canEdit && !takeOver ? (
            <div className="actions">
              <button type="button" onClick={() => setTakeOver(true)}>
                Take over…
              </button>
            </div>
          ) : null}
          {takeOver ? (
            <div className="dns-confirm" role="alert">
              <Note tone="bad">
                <strong>Replace the records at {server.public_name}?</strong>
                <ul className="dns-plain-list">
                  {takeOverPlan(found, server.addresses).map((row) => (
                    <li key={row.type}>
                      {row.from.length ? (
                        <>
                          <span className="mono">
                            {row.type} {row.from.join(", ")}
                          </span>{" "}
                          {row.to.length ? "is replaced by " : "is removed: this server has no address of that kind."}
                        </>
                      ) : (
                        "Added: "
                      )}
                      {row.to.length ? (
                        <span className="mono">
                          {row.type} {row.to.join(", ")}
                        </span>
                      ) : null}
                    </li>
                  ))}
                </ul>
                <p>Anything that used the old records stops reaching them.</p>
              </Note>
              <div className="actions">
                <button type="button" onClick={() => setTakeOver(false)}>
                  Keep them
                </button>
                <button type="button" className="danger" aria-disabled={busy || undefined} onClick={busy ? undefined : () => void replace()}>
                  Replace records
                </button>
              </div>
            </div>
          ) : null}
        </div>
      ) : null}
      {[...problems, ...(r?.last_error && !problems.includes(r.last_error) ? [r.last_error] : [])].map((p, i) => (
        <Note key={i} tone="warn">
          {p}
        </Note>
      ))}
      {confirm ? (
        <div className="dns-confirm" role="alert">
          <Note tone="bad">
            {confirm.renames ? (
              <>
                <strong>Give {sentName} to this server? Another server has this name now.</strong>
                {confirm.renames.servers.length === 0 ? <p>{confirm.message}</p> : null}
                <NameserverRenameList info={confirm.renames} records={`The address records of ${sentName} then lead to this server.`} />
              </>
            ) : (
              confirm.message
            )}
          </Note>
          <div className="actions">
            <button type="button" onClick={() => setConfirm(null)}>
              {confirm.renames ? "Choose another name" : "Keep it on"}
            </button>
            <button type="button" className="danger" aria-disabled={busy || undefined} onClick={busy ? undefined : () => void save(true)}>
              {confirm.renames ? "Take the name" : "Turn off anyway"}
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
          {saved}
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
  const nameserverDomain = list.data.nameserver_domain_id ? { id: list.data.nameserver_domain_id, name: list.data.nameserver_domain_name ?? "" } : null;
  return (
    <div className="dns-node-card" id="area-nameserver">
      <ServerNameserverEditor ctx={{ canEdit, domains: domains.state === "ready" ? domains.data : [], nameserverDomain }} server={s} onSaved={reload} heading="h2" showLink={false} />
      {nameserverDomain ? (
        <p className="field-hint dns-node-card-hint">
          Nameserver names are automatic in {nameserverDomain.name}.{" "}
          <a href={`${DNS}/servers`} onClick={linkHandler(`${DNS}/servers`)}>
            Nameserver domain
          </a>
        </p>
      ) : null}
    </div>
  );
}
