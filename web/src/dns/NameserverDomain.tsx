// "Nameserver domain" on DNS > Nameservers (contract v50, section 22): the
// cluster setting dns.nameserver_domain. With a domain chosen Eridian names
// every nameserver ns1, ns2, … in it and keeps the address records; with
// none, each server's name is typed by hand. A change goes through the
// cluster settings: check on the controller, save against the revision that
// was checked, and when the controller refuses because nameservers would be
// renamed or lose their name, show its list and save again once confirmed.

import { useEffect, useRef, useState } from "react";
import { isApiError } from "../api/client";
import { DNS_EDIT_NEEDED, needsDnsEdit, registrarNote, type NameserverRenames } from "../settings/api";
import { checkNameserverDomain, saveNameserverDomain, type NameserverDomainCheck } from "./api";
import { DomainPick, type DomainList } from "./DomainPick";
import { NAMES_BY_HAND } from "./model";
import { Note } from "./parts";
import { NameserverRenameList } from "./RenameList";
import type { DnsNameserver } from "./types";

export interface NameserverDomainRef {
  id: string;
  name: string;
}

export function NameserverDomainCard({
  canEdit,
  missing = "",
  list,
  current,
  servers,
  onSaved,
}: {
  /** cluster.edit and dns.edit: the choice is a cluster setting that renames nameservers and writes DNS records. */
  canEdit: boolean;
  /** Why this user cannot change it although they may change other things here ("" = nothing to add). */
  missing?: string;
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
  // The checked change the controller refused until confirmed, with what it would rename.
  const [ask, setAsk] = useState<{ check: NameserverDomainCheck; renames: NameserverRenames; message: string } | null>(null);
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

  const run = async (confirmed?: { check: NameserverDomainCheck; renames: NameserverRenames }) => {
    setBusy(true);
    setErrors([]);
    setDone("");
    setNote("");
    try {
      let check = confirmed?.check ?? (await checkNameserverDomain(pick));
      let ok = !!confirmed;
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
        const r = await saveNameserverDomain(check, ok);
        if (r.state === "saved") {
          // Only a confirmed change renamed or un-named anything.
          const registrar = ok && confirmed ? registrarNote(confirmed.renames) : "";
          finish(
            (check.domainId
              ? `Saved. Eridian names the nameservers in ${nameOf(check.domainId) || "the chosen domain"} and writes their address records within a minute. Records that already match are kept as they are.`
              : "Saved. Nameservers now have only the names typed on them.") + (registrar ? ` ${registrar}` : ""),
          );
          return;
        }
        if (r.state === "confirm") {
          setAsk({ check, renames: r.renames, message: r.message });
          return;
        }
        if (attempt >= 1) {
          setErrors(["The cluster settings keep changing. Try again in a moment."]);
          return;
        }
        // Someone saved other settings in between: check against the new revision; what was confirmed may not hold any more.
        check = await checkNameserverDomain(pick);
        ok = false;
        setNote("Someone changed the cluster settings meanwhile, so this was checked again.");
      }
    } catch (e) {
      setAsk(null);
      setErrors([isApiError(e) && needsDnsEdit(e) ? DNS_EDIT_NEEDED : e instanceof Error ? e.message : String(e)]);
    } finally {
      setBusy(false);
    }
  };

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
                {/* Without a list the controller's own sentence says what changes. */}
                {ask.renames.servers.length === 0 ? <p>{ask.message}</p> : null}
                <NameserverRenameList info={ask.renames} servers={servers} />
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
                <button type="button" className="danger" aria-disabled={busy || undefined} onClick={busy ? undefined : () => void run({ check: ask.check, renames: ask.renames })}>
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
              <button type="button" className="primary" aria-disabled={!changed || busy || undefined} onClick={changed && !busy ? () => void run() : undefined}>
                {busy ? "Checking…" : "Save nameserver domain"}
              </button>
            </div>
          )}
        </>
      ) : (
        <>
          <p>{current ? current.name : "None: every nameserver's name is typed by hand."}</p>
          {missing ? <p className="field-hint">{missing}</p> : null}
        </>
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
