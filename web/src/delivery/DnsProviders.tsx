// Accounts → DNS providers (card PD5; moved here from Delivery → Domains).
// Each names a kind, the zones it may change and a stored credential (kind
// dns.<kind>) holding the API secret; the console stores that credential
// first (your password is asked: secret material) and never shows it again.
// Testing signs in and finds every zone. Only outbound calls: the
// controller stays private. Kind eridian (contract v48 section 11) has no
// credential: its zones are hosted domains, picked from a searchable list.

import { useCallback, useEffect, useState, type FormEvent } from "react";
import { can } from "../access";
import type { ApiError } from "../api/client";
import type { Session } from "../api/types";
import { credentials, type Reauth } from "../cloud/credentialsApi";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { linkHandler } from "../router";
import { ConfirmButton, when } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import {
  acmeDns,
  credentialFieldInfo,
  hostedZoneOptions,
  needsCredential,
  providerFormReady,
  settingLabel,
  type DnsKindInfo,
  type DnsKindList,
  type DnsProvider,
  type DnsProviderKind,
  type DnsProviderRequest,
  type DnsProviderSettings,
} from "./acmeDns";
import { splitList } from "./api";
import { MultiPick } from "./MultiPick";
import { usedByText } from "./zoneDns";

/** Where DNS provider accounts are added and tested. */
export const DNS_ACCOUNTS = "/accounts#dns";

/** In-text link to the DNS provider accounts. */
export function DnsAccountsLink({ children = "Accounts › DNS providers" }: { children?: string }) {
  return (
    <a href={DNS_ACCOUNTS} onClick={linkHandler(DNS_ACCOUNTS)}>
      {children}
    </a>
  );
}

export function DnsAccounts({ session }: { session: Session }) {
  const edit = can(session, "cluster.edit");
  const [providers, setProviders] = useState<DnsProvider[] | null>(null);
  const [kinds, setKinds] = useState<DnsKindList | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [tick, setTick] = useState(0);
  const reload = useCallback(() => setTick((t) => t + 1), []);
  useEffect(() => {
    const ctl = new AbortController();
    Promise.all([acmeDns.providers(ctl.signal), acmeDns.kinds(ctl.signal)]).then(
      ([p, k]) => {
        if (ctl.signal.aborted) return;
        setProviders(p);
        setKinds(k);
        setError(null);
      },
      (e: unknown) => {
        if (!ctl.signal.aborted) setError(toApiError(e));
      },
    );
    return () => ctl.abort();
  }, [tick]);
  const title = (k: DnsProviderKind) => kinds?.kinds.find((x) => x.kind === k)?.title ?? k;
  return (
    <div className="stack wide">
      <h2 id="area-dns" tabIndex={-1}>
        DNS providers
      </h2>
      <p className="muted">
        Accounts at Cloudflare, Route 53, Azure DNS, Google Cloud DNS or your own DNS server. Eridian uses them to edit a domain's records, keep zone
        addresses correct and prove domains for certificates (DNS-01, wildcards included). The API secret is stored only on the controller and never
        shown again.
      </p>
      {error ? <ErrorState error={error} onRetry={reload} /> : null}
      {!providers && !error ? <Loading label="Loading DNS providers" /> : null}
      {edit && kinds ? <ProviderForm kinds={kinds} onDone={reload} /> : null}
      {providers && !edit ? <p className="muted small">Ask an administrator to add or change DNS providers.</p> : null}
      {providers?.length === 0 ? <Empty title="No DNS providers">Add one to manage records at your DNS provider or validate domains over DNS-01.</Empty> : null}
      {providers?.length ? (
        <section className="panel" aria-label="DNS providers">
          <ul className="service-list">
            {providers.map((p) => (
              <ProviderRow key={p.id} p={p} kinds={kinds} kindTitle={title(p.kind)} edit={edit} onChanged={reload} />
            ))}
          </ul>
        </section>
      ) : null}
    </div>
  );
}

function ProviderRow({ p, kinds, kindTitle, edit, onChanged }: { p: DnsProvider; kinds: DnsKindList | null; kindTitle: string; edit: boolean; onChanged: () => void }) {
  const [editing, setEditing] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const act = async (fn: () => Promise<unknown>) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
      onChanged();
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const t = p.last_test;
  if (editing && kinds)
    return (
      <li className="service-row">
        <ProviderForm kinds={kinds} editing={p} onDone={onChanged} onClose={() => setEditing(false)} />
      </li>
    );
  return (
    <li className="service-row">
      <div className="service-main">
        <div>
          <strong>{p.name}</strong> <span className="muted small">{kindTitle}</span>{" "}
          {t ? <span className={`badge ${t.ok ? "badge-good" : "badge-bad"}`}>{t.ok ? "test passed" : "test failed"}</span> : <span className="badge badge-warn">not tested</span>}
          <div className="mono small">{p.zones.join(", ")}</div>
          <div className="muted small">
            {p.kind === "eridian" ? (
              "Hosted on Eridian nameservers"
            ) : (
              <>
                Credential <span className="mono">{p.auth_ref}</span>
              </>
            )}{" "}
            · <span className={p.used_by_zones ? "dnsp-used" : undefined}>{usedByText(p)}</span>
            {p.kind === "eridian" ? " · checks the domain's nameservers" : p.nameservers?.length ? ` · checks ${p.nameservers.join(", ")}` : " · checks the zone's nameservers"}
          </div>
          {t ? (
            <div className={`small ${t.ok ? "muted" : "bad-text"}`}>
              {when(t.at)}: {t.message}
            </div>
          ) : null}
        </div>
        {edit ? (
          <div className="actions">
            <button type="button" disabled={busy} onClick={() => act(() => acmeDns.test(p))} aria-label={`Test ${p.name}`}>
              {busy ? "Testing…" : "Test"}
            </button>
            <button type="button" disabled={busy || !kinds} onClick={() => setEditing(true)} aria-label={`Edit ${p.name}`}>
              Edit
            </button>
            <ConfirmButton
              label="Delete"
              name={`Delete ${p.name}`}
              message={
                p.used_by
                  ? `In use (${usedByText(p).replace("used by ", "")}); the controller refuses.`
                  : p.kind === "eridian"
                    ? `Delete ${p.name}? The hosted domains stay.`
                    : `Delete ${p.name}? Its stored credential stays.`
              }
              disabled={busy}
              onConfirm={() => act(() => acmeDns.remove(p))}
            />
          </div>
        ) : null}
      </div>
      <InlineError error={error} />
    </li>
  );
}

/** keep: an edit that leaves the stored credential alone. */
type CredMode = "keep" | "new" | "stored";

/** Adds a provider, or edits `editing` in place (its kind cannot change). */
function ProviderForm({ kinds, editing, onDone, onClose }: { kinds: DnsKindList; editing?: DnsProvider; onDone: () => void; onClose?: () => void }) {
  const [open, setOpen] = useState(!!editing);
  const [kind, setKind] = useState<DnsProviderKind>(editing?.kind ?? "cloudflare");
  const info: DnsKindInfo | undefined = kinds.kinds.find((k) => k.kind === kind);
  const [name, setName] = useState(editing?.name ?? "");
  const [zones, setZones] = useState(editing && editing.kind !== "eridian" ? editing.zones.join(", ") : "");
  const [hostedZones, setHostedZones] = useState<string[]>(editing?.kind === "eridian" ? editing.zones : []);
  const [hostedOpts, setHostedOpts] = useState<{ value: string; label: string; hint: string }[] | null>(null);
  const [hostedError, setHostedError] = useState<ApiError | null>(null);
  const [settings, setSettings] = useState<DnsProviderSettings>(editing?.settings ?? {});
  const [mode, setMode] = useState<CredMode>(editing ? "keep" : "new");
  const [stored, setStored] = useState("");
  const [storedOpts, setStoredOpts] = useState<{ value: string; label: string; hint: string }[]>([]);
  const [secret, setSecret] = useState<Record<string, string>>({});
  const [reauth, setReauth] = useState<Reauth>({ password: "" });
  const [nameservers, setNameservers] = useState(editing?.nameservers?.join(", ") ?? "");
  const [propagation, setPropagation] = useState(editing?.propagation_seconds ? String(editing.propagation_seconds) : "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [done, setDone] = useState("");
  const cred = needsCredential(info);
  const hosted = kind === "eridian";
  useEffect(() => {
    if (!open || !info || !needsCredential(info)) return;
    let live = true;
    credentials
      .list(info.credential_kind)
      .then((l) => live && setStoredOpts(l.map((c) => ({ value: c.id, label: c.name, hint: `${c.id} · used by ${c.used_by}` }))))
      .catch(() => live && setStoredOpts([]));
    return () => {
      live = false;
    };
  }, [open, info]);
  useEffect(() => {
    if (!open || !hosted) return;
    const ctl = new AbortController();
    setHostedError(null);
    acmeDns
      .hostedDomains(ctl.signal)
      .then((l) => setHostedOpts(hostedZoneOptions(l)))
      .catch((e: unknown) => {
        if (ctl.signal.aborted) return;
        setHostedOpts([]);
        setHostedError(toApiError(e));
      });
    return () => ctl.abort();
  }, [open, hosted]);
  const switchKind = (k: DnsProviderKind) => {
    setKind(k);
    setSettings(k === "rfc2136" ? { tsig_algorithm: kinds.tsig_algorithms[0] } : {});
    setSecret({});
    setStored("");
  };
  const zoneList = hosted ? hostedZones : splitList(zones);
  const ready = providerFormReady(info, { name, zones: zoneList, settings, mode, stored, secret, password: reauth.password });
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!info) return;
    setBusy(true);
    setError(null);
    setDone("");
    try {
      // Kinds without a credential (eridian) store nothing first and send auth_ref "".
      let ref = !cred ? "" : mode === "keep" && editing ? editing.auth_ref : stored;
      if (cred && mode === "new") {
        const data: Record<string, string> = {};
        for (const f of info.credential_fields) if (secret[f]?.trim()) data[f] = f === "service_account_json" ? secret[f]! : secret[f]!.trim();
        if (editing) {
          // Same stored credential, new secret: everything that uses it follows.
          await credentials.rotate(await credentials.get(editing.auth_ref), data, reauth);
          ref = editing.auth_ref;
        } else ref = (await credentials.create(info.credential_kind, `${name.trim()} DNS`, data, reauth)).id;
      }
      const clean: DnsProviderSettings = {};
      for (const s of info.settings) if (settings[s]?.trim()) clean[s] = settings[s]!.trim();
      const req: DnsProviderRequest = {
        name: name.trim(),
        kind,
        auth_ref: ref,
        zones: zoneList,
        settings: clean,
        ...(!hosted && splitList(nameservers).length ? { nameservers: splitList(nameservers) } : {}),
        ...(propagation ? { propagation_seconds: Number(propagation) } : {}),
      };
      // The form has no TTL field: an edit keeps the provider's.
      const p = editing ? await acmeDns.update(editing, { ...req, ...(editing.ttl ? { ttl: editing.ttl } : {}) }) : await acmeDns.create(req);
      const tested = await acmeDns.test(p).catch(() => p);
      if (editing) {
        // The row shows the fresh test result.
        onDone();
        onClose?.();
        return;
      }
      setDone(tested.last_test?.ok ? `Added ${p.name}; the test passed.` : `Added ${p.name}. Test: ${tested.last_test?.message ?? "not run"}`);
      setName("");
      setZones("");
      setHostedZones([]);
      setSecret({});
      setReauth({ password: "" });
      setOpen(false);
      onDone();
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  if (!open)
    return (
      <div className="actions">
        <button type="button" className="primary" onClick={() => setOpen(true)}>
          Add a DNS provider
        </button>
        {done ? (
          <p className="form-ok" role="status">
            {done}
          </p>
        ) : null}
      </div>
    );
  return (
    <form className="panel stack" onSubmit={submit} aria-label={editing ? `Edit ${editing.name}` : "Add a DNS provider"}>
      <div className="form-grid">
        <Field label="Provider" hint={editing ? "The provider cannot change; add a new DNS provider instead." : info?.help} error={fieldError(error, "kind")}>
          {(p) => (
            <select {...p} value={kind} disabled={!!editing} onChange={(e) => switchKind(e.target.value as DnsProviderKind)}>
              {kinds.kinds.map((k) => (
                <option key={k.kind} value={k.kind}>
                  {k.title}
                </option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Name" error={fieldError(error, "name")}>
          {(p) => <input {...p} value={name} required spellCheck={false} onChange={(e) => setName(e.target.value)} />}
        </Field>
        {hosted ? (
          <Field
            label="Hosted domains"
            hint={
              hostedOpts && hostedOpts.length === 0 && !hostedError
                ? "No hosted domains yet: add one under DNS › Domains with backend Eridian nameservers."
                : "Domains on Eridian nameservers the provider may change. Records go into the controller's own store; nothing to sign in to."
            }
            error={hostedError ? `Hosted domains could not be loaded: ${hostedError.message}` : error?.field?.startsWith("zones") ? error.message : undefined}
          >
            {(p) => (
              <MultiPick
                id={p.id}
                label="hosted domains"
                values={hostedZones}
                options={hostedOpts ?? []}
                onChange={setHostedZones}
                placeholder={hostedOpts === null ? "Loading hosted domains…" : "Search hosted domains…"}
                {...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {})}
                {...(p["aria-invalid"] ? { invalid: true } : {})}
              />
            )}
          </Field>
        ) : (
          <Field label="Zones" hint="DNS zones the provider may change, e.g. example.com, example.net." error={error?.field?.startsWith("zones") ? error.message : undefined}>
            {(p) => <input {...p} value={zones} spellCheck={false} onChange={(e) => setZones(e.target.value)} />}
          </Field>
        )}
        {(info?.settings ?? []).map((s) => (
          <Field key={s} label={settingLabel[s]} error={fieldError(error, `settings.${s}`)}>
            {(p) =>
              s === "tsig_algorithm" ? (
                <select {...p} value={settings[s] ?? kinds.tsig_algorithms[0]} onChange={(e) => setSettings({ ...settings, [s]: e.target.value })}>
                  {kinds.tsig_algorithms.map((a) => (
                    <option key={a} value={a}>
                      {a}
                    </option>
                  ))}
                </select>
              ) : (
                <input {...p} value={settings[s] ?? ""} spellCheck={false} onChange={(e) => setSettings({ ...settings, [s]: e.target.value })} />
              )
            }
          </Field>
        ))}
      </div>
      {cred ? (
        <fieldset className="stack">
          <legend>API credential</legend>
          <div className="actions" role="radiogroup" aria-label="API credential">
            {editing ? (
              <label>
                <input type="radio" name={`dns-cred-${editing.id}`} checked={mode === "keep"} onChange={() => setMode("keep")} /> Keep the current one
              </label>
            ) : null}
            <label>
              <input type="radio" name={`dns-cred-${editing?.id ?? "new"}`} checked={mode === "new"} onChange={() => setMode("new")} />{" "}
              {editing ? "Replace the secret" : "Enter a new one"}
            </label>
            <label>
              <input type="radio" name={`dns-cred-${editing?.id ?? "new"}`} checked={mode === "stored"} onChange={() => setMode("stored")} /> Use{" "}
              {editing ? "another" : "a"} stored credential
            </label>
          </div>
          {editing && mode === "new" ? (
            <p className="muted small">
              Replaces the secret in stored credential <span className="mono">{editing.auth_ref}</span> for everything that uses it. Enter every field again.
            </p>
          ) : null}
          {mode === "keep" ? (
            <p className="muted small">
              Stays on stored credential <span className="mono">{editing?.auth_ref}</span>.
            </p>
          ) : mode === "stored" ? (
            <Field label="Stored credential" hint={`Kind ${info?.credential_kind}.`} error={fieldError(error, "auth_ref")}>
              {(p) => <Combobox id={p.id} value={stored} options={storedOpts} onChange={setStored} placeholder="Search stored credentials…" />}
            </Field>
          ) : (
            <div className="form-grid">
              {(info?.credential_fields ?? []).map((f) => {
                const fi = credentialFieldInfo[f] ?? { label: f, secret: true };
                return (
                  <Field key={f} label={fi.label} error={fieldError(error, `data.${f}`)}>
                    {(p) =>
                      fi.multiline ? (
                        <textarea {...p} rows={4} spellCheck={false} autoComplete="off" value={secret[f] ?? ""} onChange={(e) => setSecret({ ...secret, [f]: e.target.value })} />
                      ) : (
                        <input
                          {...p}
                          type={fi.secret ? "password" : "text"}
                          autoComplete={fi.secret ? "new-password" : "off"}
                          spellCheck={false}
                          value={secret[f] ?? ""}
                          onChange={(e) => setSecret({ ...secret, [f]: e.target.value })}
                        />
                      )
                    }
                  </Field>
                );
              })}
              <Field label="Your password" hint="Confirms it is you: a secret is about to be stored." error={fieldError(error, "password")}>
                {(p) => (
                  <input {...p} type="password" autoComplete="current-password" value={reauth.password} onChange={(e) => setReauth({ ...reauth, password: e.target.value })} />
                )}
              </Field>
              <Field label="MFA code" hint="When two-factor authentication is on." error={fieldError(error, "code")}>
                {(p) => (
                  <input {...p} inputMode="numeric" autoComplete="one-time-code" value={reauth.code ?? ""} onChange={(e) => setReauth({ ...reauth, code: e.target.value })} />
                )}
              </Field>
            </div>
          )}
        </fieldset>
      ) : null}
      <details>
        <summary>Propagation check</summary>
        <div className="form-grid">
          {hosted ? null : (
            <Field
              label="Nameservers"
              hint="host:port to ask for the TXT record; empty: the zone's authoritative nameservers."
              error={error?.field?.startsWith("nameservers") ? error.message : undefined}
            >
              {(p) => <input {...p} value={nameservers} spellCheck={false} placeholder="ns1.example.com:53" onChange={(e) => setNameservers(e.target.value)} />}
            </Field>
          )}
          <Field
            label="Wait at most (seconds)"
            hint={hosted ? "10–1800; default 120. The domain's assigned nameservers are asked directly." : "10–1800; default 120."}
            error={fieldError(error, "propagation_seconds")}
          >
            {(p) => <input {...p} type="number" min={10} max={1800} value={propagation} onChange={(e) => setPropagation(e.target.value)} />}
          </Field>
        </div>
      </details>
      <InlineError error={error} />
      <div className="form-actions">
        <button type="submit" className="primary" disabled={busy || !ready}>
          {busy ? "Saving…" : editing ? "Save and test" : "Add and test"}
        </button>
        <button type="button" disabled={busy} onClick={() => (editing ? onClose?.() : setOpen(false))}>
          Cancel
        </button>
      </div>
    </form>
  );
}
