// DNS providers for ACME DNS-01 (card PD5). Each names a kind, the zones
// it may change and a stored credential (kind dns.<kind>) holding the API
// secret; the console stores that credential first (your password is
// asked: secret material) and never shows it again. Testing signs in and
// finds every zone. Only outbound calls: the controller stays private.
// Kind eridian (contract v48 section 11) has no credential: its zones are
// hosted domains, picked from a searchable list.

import { useEffect, useId, useState, type FormEvent } from "react";
import type { ApiError } from "../api/client";
import { credentials, type Reauth } from "../cloud/credentialsApi";
import { Combobox } from "../components/Combobox";
import { Empty } from "../components/States";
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
  type DnsProviderSettings,
} from "./acmeDns";
import { splitList } from "./api";
import { MultiPick } from "./MultiPick";
import { usedByText } from "./zoneDns";

export function DnsProvidersPanel({ providers, kinds, edit, onChanged }: { providers: DnsProvider[]; kinds: DnsKindList | null; edit: boolean; onChanged: () => void }) {
  const head = useId();
  const title = (k: DnsProviderKind) => kinds?.kinds.find((x) => x.kind === k)?.title ?? k;
  return (
    <section className="panel stack wide" aria-labelledby={head}>
      <h3 id={head}>
        DNS providers <span className="muted small">({providers.length})</span>
      </h3>
      <p className="muted small">
        DNS-01 proves a domain by publishing a TXT record at <span className="mono">_acme-challenge.&lt;domain&gt;</span> through the provider's API. Nothing has to reach this
        controller or the edges, and wildcards work. Zones can also keep their address records correct through a provider (Zones › Zone routing › DNS). The API secret is a stored
        credential, never shown again.
      </p>
      {providers.length === 0 ? <Empty title="No DNS providers">Add one to validate domains over DNS-01.</Empty> : null}
      {providers.length ? (
        <ul className="service-list">
          {providers.map((p) => (
            <ProviderRow key={p.id} p={p} kindTitle={title(p.kind)} edit={edit} onChanged={onChanged} />
          ))}
        </ul>
      ) : null}
      {edit && kinds ? <ProviderForm kinds={kinds} onDone={onChanged} /> : null}
    </section>
  );
}

function ProviderRow({ p, kindTitle, edit, onChanged }: { p: DnsProvider; kindTitle: string; edit: boolean; onChanged: () => void }) {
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

type CredMode = "new" | "stored";

function ProviderForm({ kinds, onDone }: { kinds: DnsKindList; onDone: () => void }) {
  const [open, setOpen] = useState(false);
  const [kind, setKind] = useState<DnsProviderKind>("cloudflare");
  const info: DnsKindInfo | undefined = kinds.kinds.find((k) => k.kind === kind);
  const [name, setName] = useState("");
  const [zones, setZones] = useState("");
  const [hostedZones, setHostedZones] = useState<string[]>([]);
  const [hostedOpts, setHostedOpts] = useState<{ value: string; label: string; hint: string }[] | null>(null);
  const [hostedError, setHostedError] = useState<ApiError | null>(null);
  const [settings, setSettings] = useState<DnsProviderSettings>({});
  const [mode, setMode] = useState<CredMode>("new");
  const [stored, setStored] = useState("");
  const [storedOpts, setStoredOpts] = useState<{ value: string; label: string; hint: string }[]>([]);
  const [secret, setSecret] = useState<Record<string, string>>({});
  const [reauth, setReauth] = useState<Reauth>({ password: "" });
  const [nameservers, setNameservers] = useState("");
  const [propagation, setPropagation] = useState("");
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
      let ref = cred ? stored : "";
      if (cred && mode === "new") {
        const data: Record<string, string> = {};
        for (const f of info.credential_fields) if (secret[f]?.trim()) data[f] = f === "service_account_json" ? secret[f]! : secret[f]!.trim();
        ref = (await credentials.create(info.credential_kind, `${name.trim()} DNS`, data, reauth)).id;
      }
      const clean: DnsProviderSettings = {};
      for (const s of info.settings) if (settings[s]?.trim()) clean[s] = settings[s]!.trim();
      const p = await acmeDns.create({
        name: name.trim(),
        kind,
        auth_ref: ref,
        zones: zoneList,
        settings: clean,
        ...(!hosted && splitList(nameservers).length ? { nameservers: splitList(nameservers) } : {}),
        ...(propagation ? { propagation_seconds: Number(propagation) } : {}),
      });
      const tested = await acmeDns.test(p).catch(() => p);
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
    <form className="stack" onSubmit={submit} aria-label="Add a DNS provider">
      <div className="form-grid">
        <Field label="Provider" hint={info?.help} error={fieldError(error, "kind")}>
          {(p) => (
            <select {...p} value={kind} onChange={(e) => switchKind(e.target.value as DnsProviderKind)}>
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
            <label>
              <input type="radio" name="dns-cred" checked={mode === "new"} onChange={() => setMode("new")} /> Enter a new one
            </label>
            <label>
              <input type="radio" name="dns-cred" checked={mode === "stored"} onChange={() => setMode("stored")} /> Use a stored credential
            </label>
          </div>
          {mode === "stored" ? (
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
          {busy ? "Saving…" : "Add and test"}
        </button>
        <button type="button" disabled={busy} onClick={() => setOpen(false)}>
          Cancel
        </button>
      </div>
    </form>
  );
}
