// "Nameserver domain" on DNS > Nameservers (contract v50, section 22): the
// cluster setting dns.nameserver_domain. With a domain chosen Eridian names
// every nameserver ns1, ns2, … in it and keeps the address records; with
// none, each server's name is typed by hand. A change goes through the
// cluster settings: check on the controller, ask when it renames or
// un-names nameservers, then save against the revision that was checked.

import { useEffect, useRef, useState } from "react";
import { checkNameserverDomain, saveNameserverDomain, type NameserverDomainCheck } from "./api";
import { DomainPick, type DomainList } from "./DomainPick";
import { nameChanges, NAMES_BY_HAND } from "./model";
import { Note } from "./parts";
import type { DnsNameserver } from "./types";

export interface NameserverDomainRef {
  id: string;
  name: string;
}

export function NameserverDomainCard({
  canEdit,
  list,
  current,
  servers,
  onSaved,
}: {
  /** cluster.edit: the choice is a cluster setting. */
  canEdit: boolean;
  list: DomainList;
  /** The domain chosen now (null = none). */
  current: NameserverDomainRef | null;
  servers: readonly DnsNameserver[];
  onSaved: () => void;
}) {
  const saved = current?.id ?? "";
  const [pick, setPick] = useState(saved);
  const [busy, setBusy] = useState(false);
  const [errors, setErrors] = useState<string[]>([]);
  const [done, setDone] = useState("");
  const [note, setNote] = useState("");
  // The checked change waiting for the user's word, with the controller's own refusal text if it gave one.
  const [ask, setAsk] = useState<{ check: NameserverDomainCheck; message?: string } | null>(null);
  const keep = useRef<HTMLButtonElement>(null);
  const timers = useRef<number[]>([]);
  useEffect(() => setPick(saved), [saved]);
  useEffect(() => () => timers.current.forEach((t) => window.clearTimeout(t)), []);
  useEffect(() => {
    if (ask) keep.current?.focus();
  }, [ask]);

  const nameOf = (id: string) => list.domains.find((d) => d.id === id)?.name ?? (id === saved ? (current?.name ?? "") : "");
  const changed = pick !== saved;
  const autoNamed = servers.filter((s) => s.public_name_source === "auto" && s.public_name).length;

  const finish = (text: string) => {
    setAsk(null);
    setDone(text);
    onSaved();
    // Numbers and address records follow within seconds: show them without a manual reload.
    timers.current.push(window.setTimeout(onSaved, 2500), window.setTimeout(onSaved, 8000));
  };

  const run = async (confirmed: boolean, prior?: NameserverDomainCheck) => {
    setBusy(true);
    setErrors([]);
    setDone("");
    setNote("");
    try {
      let check = prior ?? (await checkNameserverDomain(pick));
      for (let attempt = 0; ; attempt++) {
        if (check.errors.length) {
          setAsk(null);
          setErrors(check.errors);
          return;
        }
        if (!check.changed) {
          finish("Already saved.");
          return;
        }
        if (check.warnings.length && !confirmed) {
          setAsk({ check });
          return;
        }
        const r = await saveNameserverDomain(check, confirmed);
        if (r.state === "saved") {
          // Only a confirmed change renamed or un-named anything.
          const registrar = confirmed ? " Update the registrar of every domain that uses these nameservers: their names changed." : "";
          finish(
            (check.domainId
              ? `Saved. Eridian names the nameservers in ${nameOf(check.domainId) || "the chosen domain"} and writes their address records within a minute.`
              : "Saved. Nameservers now have only the names typed on them.") + registrar,
          );
          return;
        }
        if (r.state === "confirm") {
          setAsk({ check, message: r.message });
          return;
        }
        if (attempt >= 1) {
          setErrors(["The cluster settings keep changing. Try again in a moment."]);
          return;
        }
        // Someone saved other settings in between: check against the new revision, and ask again if needed.
        check = await checkNameserverDomain(pick);
        confirmed = false;
        setNote("Someone changed the cluster settings meanwhile, so this was checked again.");
      }
    } catch (e) {
      setErrors([e instanceof Error ? e.message : String(e)]);
    } finally {
      setBusy(false);
    }
  };

  const renames = ask ? nameChanges(servers, nameOf(ask.check.domainId)) : [];
  const askTo = ask ? nameOf(ask.check.domainId) : "";
  return (
    <section className="ui-card dns-pad dns-nsdomain" aria-labelledby="dns-nsdomain-h">
      <h3 id="dns-nsdomain-h">Nameserver domain</h3>
      <p className="muted" id="dns-nsdomain-help">
        Eridian names every nameserver ns1, ns2, … in this domain and keeps their address records up to date. With none chosen, you type each server's name
        yourself.
      </p>
      {canEdit ? (
        <>
          <div className="field dns-nsdomain-field">
            <label htmlFor="dns-nsdomain">Nameserver domain</label>
            <DomainPick id="dns-nsdomain" value={pick} onChange={setPick} list={list} none={NAMES_BY_HAND} disabled={busy || !!ask} describedBy="dns-nsdomain-help" />
          </div>
          {!changed && current ? (
            <p className="field-hint">
              {autoNamed === 0 ? "No nameserver has an automatic name yet." : `${autoNamed} ${autoNamed === 1 ? "nameserver has" : "nameservers have"} an automatic name in ${current.name}.`}
            </p>
          ) : null}
          {ask ? (
            <div className="dns-confirm" role="alert">
              <Note tone="bad">
                <strong>{askTo ? `Move the nameserver names${current ? ` from ${current.name}` : ""} to ${askTo}?` : `Stop naming nameservers${current ? ` in ${current.name}` : ""}?`}</strong>
                {renames.length ? (
                  <ul className="dns-renames">
                    {renames.map((c) => (
                      <li key={c.from}>
                        <span className="mono">{c.from}</span> {c.to ? "becomes" : "loses its name"} {c.to ? <span className="mono">{c.to}</span> : null}{" "}
                        <span className="dns-renames-server">({c.server})</span>
                        {c.takenBy ? (
                          <strong className="dns-renames-taken">
                            {" "}
                            {c.takenBy} already has this name, typed by hand. Two servers cannot share a name: give {c.takenBy} another name first, or one of the two stops
                            being found.
                          </strong>
                        ) : null}
                      </li>
                    ))}
                  </ul>
                ) : null}
                {ask.check.warnings.map((w, i) => (
                  <p key={i}>{w}</p>
                ))}
                {ask.message && !ask.check.warnings.includes(ask.message) ? <p>{ask.message}</p> : null}
              </Note>
              {note ? (
                <p className="field-hint" role="status">
                  {note}
                </p>
              ) : null}
              <div className="actions">
                <button
                  type="button"
                  ref={keep}
                  onClick={() => {
                    setAsk(null);
                    setNote("");
                    setPick(saved);
                  }}
                >
                  {current ? `Keep ${current.name}` : "Keep it as it is"}
                </button>
                <button type="button" className="danger" aria-disabled={busy || undefined} onClick={busy ? undefined : () => void run(true, ask.check)}>
                  {askTo ? "Rename nameservers" : "Stop naming nameservers"}
                </button>
              </div>
            </div>
          ) : (
            <div className="actions dns-foot">
              {changed ? (
                <button type="button" onClick={() => setPick(saved)}>
                  Undo
                </button>
              ) : null}
              <button type="button" className="primary" aria-disabled={!changed || busy || undefined} onClick={changed && !busy ? () => void run(false) : undefined}>
                {busy ? "Checking…" : "Save nameserver domain"}
              </button>
            </div>
          )}
        </>
      ) : (
        <p>{current ? current.name : "None: every nameserver's name is typed by hand."}</p>
      )}
      {errors.map((e, i) => (
        <p key={i} className="form-error" role="alert">
          {e}
        </p>
      ))}
      {done && !changed ? (
        <p className="field-hint" role="status">
          {done}
        </p>
      ) : null}
      {!ask && note ? (
        <p className="field-hint" role="status">
          {note}
        </p>
      ) : null}
    </section>
  );
}
