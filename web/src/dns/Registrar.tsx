// Registrar panel: the exact nameserver names and glue addresses to enter
// where the domain was registered, with copy buttons, and the live
// delegation check.

import { useState } from "react";
import { ErrorState, Loading } from "../components/States";
import { useApi } from "../hooks";
import { StatusBadge } from "../ui";
import { dnsApi } from "./api";
import type { DnsContext } from "./DnsPage";
import { delegationText } from "./model";
import { CopyButton, Note, toTone } from "./parts";
import type { DnsDelegation, DnsDomain } from "./types";

export function RegistrarTab({ ctx, domain }: { ctx: DnsContext; domain: DnsDomain }) {
  const [d, reload] = useApi((s) => dnsApi.delegation(domain.id, s), [domain.id, domain.revision]);
  const [checking, setChecking] = useState(false);
  const [error, setError] = useState("");
  const [fresh, setFresh] = useState<DnsDelegation | null>(null);
  if (d.state === "loading") return <Loading label="Loading registrar details" />;
  if (d.state === "error") return <ErrorState error={d.error} onRetry={reload} />;
  const data = fresh ?? d.data;
  const check = async () => {
    setChecking(true);
    setError("");
    try {
      setFresh(await dnsApi.checkDelegation(domain.id));
      ctx.reloadDomains();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setChecking(false);
    }
  };
  return <RegistrarPanel domain={domain} data={data} canCheck={ctx.canEdit} checking={checking} onCheck={check} error={error} />;
}

export function RegistrarPanel({
  domain,
  data,
  canCheck,
  checking,
  onCheck,
  error,
}: {
  domain: DnsDomain;
  data: DnsDelegation;
  canCheck: boolean;
  checking: boolean;
  onCheck: () => void;
  error: string;
}) {
  const glue = data.nameservers.filter((n) => n.glue);
  const names = data.nameservers.map((n) => n.name).filter(Boolean);
  const c = data.check;
  const st = delegationText[c?.state ?? "unchecked"] ?? { tone: "muted" as const, text: c?.state ?? "" };
  return (
    <div className="dns-stack">
      <section className="ui-card dns-pad">
        <h3>1. Enter these where you registered {domain.name}</h3>
        <p className="muted">
          The registrar is the company you pay for the domain name. In its control panel, replace the domain's nameservers with these names.
        </p>
        {names.length === 0 ? <Note tone="warn">No nameserver with a public name is assigned yet. Choose nameservers first.</Note> : null}
        <table className="dns-table">
          <caption className="visually-hidden">Nameservers</caption>
          <thead>
            <tr>
              <th scope="col">Nameserver</th>
              <th scope="col">Address{glue.length ? " (glue)" : ""}</th>
            </tr>
          </thead>
          <tbody>
            {data.nameservers.map((n) => (
              <tr key={n.node_id}>
                <td>
                  <span className="mono">{n.name || "—"}</span> {n.name ? <CopyButton text={n.name} label={`nameserver ${n.name}`} /> : null}
                  <span className="muted small"> {n.node_name}</span>
                  {n.problems?.map((p, i) => (
                    <p key={i} className="field-error small">
                      {p}
                    </p>
                  ))}
                </td>
                <td>
                  {n.glue ? (
                    (n.addresses ?? []).map((a) => (
                      <div key={a}>
                        <span className="mono">{a}</span> <CopyButton text={a} label={`address ${a}`} />
                      </div>
                    ))
                  ) : (
                    <span className="muted">Not needed</span>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        {names.length > 1 ? (
          <p>
            <CopyButton text={names.join("\n")} label="all nameserver names" /> <span className="muted small">copies all names, one per line</span>
          </p>
        ) : null}
        {glue.length ? (
          <Note>
            <b>About glue:</b> {glue.map((g) => g.name).join(" and ")} {glue.length === 1 ? "is" : "are"} inside {domain.name} itself, so the internet could not
            find {glue.length === 1 ? "it" : "them"} without help. Registrars call the fix “glue”, “host records” or “child nameservers”: register each name
            with its address there, before you change the nameservers.
          </Note>
        ) : null}
        {data.instructions.length ? (
          <ol className="dns-steps">
            {data.instructions.map((s, i) => (
              <li key={i}>{s}</li>
            ))}
          </ol>
        ) : null}
      </section>
      <section className="ui-card dns-pad" aria-labelledby="dns-reg-check">
        <div className="dns-answers-head">
          <h3 id="dns-reg-check">2. Check</h3>
          {canCheck ? (
            <button type="button" onClick={checking ? undefined : onCheck} aria-disabled={checking || undefined} aria-busy={checking || undefined}>
              {checking ? <span className="spinner" aria-hidden="true" /> : null}
              Check now
            </button>
          ) : null}
        </div>
        <p aria-live="polite">
          <StatusBadge tone={toTone(st.tone)}>{st.text}</StatusBadge>{" "}
          {c ? <span className="muted small">checked {new Date(c.checked_at).toLocaleString()}</span> : <span className="muted small">not checked yet</span>}
        </p>
        {c?.message ? <p className="muted">{c.message}</p> : null}
        {c?.state === "not_delegated" || c?.state === "mismatch" ? (
          <p className="muted">Registrars can take from minutes up to two days to publish a change. Eridian also checks every 6 hours.</p>
        ) : null}
        {c?.ds_at_parent ? (
          <Note tone="bad">The registrar has DNSSEC (DS records) on for this domain. Eridian does not sign, so turn DNSSEC off there first.</Note>
        ) : null}
        {c && !c.glue_ok && glue.length ? <Note tone="warn">The registrar's glue addresses do not match the nameservers' addresses.</Note> : null}
        {c ? (
          <dl className="dns-facts">
            <dt>The registrar lists</dt>
            <dd className="mono">{c.parent_ns.join(", ") || "nothing yet"}</dd>
            {c.missing?.length ? (
              <>
                <dt>Missing there</dt>
                <dd className="mono">{c.missing.join(", ")}</dd>
              </>
            ) : null}
            {c.extra?.length ? (
              <>
                <dt>Extra there</dt>
                <dd className="mono">{c.extra.join(", ")}</dd>
              </>
            ) : null}
          </dl>
        ) : null}
        {c?.servers.length ? (
          <ul className="dns-ans-list">
            {c.servers.map((s, i) => (
              <li key={i} className="dns-ans">
                <span>
                  <b className="mono">{s.name}</b> <span className="muted small mono">{s.address}</span>
                </span>
                <StatusBadge tone={s.error ? "bad" : s.authoritative ? "good" : "warn"}>
                  {s.error ? `Unreachable: ${s.error}` : s.authoritative ? `Answers, version ${s.serial ?? "?"}` : "Answers, but not for this domain"}
                </StatusBadge>
              </li>
            ))}
          </ul>
        ) : null}
        <p className="field-hint">The check runs from the controller, inside your network; the internet may see it differently for a while.</p>
        {error ? (
          <p className="form-error" role="alert">
            {error}
          </p>
        ) : null}
      </section>
    </div>
  );
}
