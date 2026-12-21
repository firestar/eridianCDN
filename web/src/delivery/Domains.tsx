// Domains (cards 27, 29, PD5): which service answers each domain on which
// listener with which certificate, and certificate management — managed
// (ACME) or imported, renew, safe rollback to the previous version. Card
// PD5: each managed domain picks its ACME challenge — HTTP-01 (edges on
// public port 80) or DNS-01 (a DNS provider; no inbound port, wildcards)
// — with readiness that explains what is missing. The controller is
// private: the CA never reaches it.

import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import { can } from "../access";
import { api, type ApiError } from "../api/client";
import { linkHandler } from "../router";
import type { Session } from "../api/types";
import { Empty, Loading } from "../components/States";
import { ConfirmButton, when } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { acmeDns, challengeOf, challengeProblems, challengesFor, statusText, statusTone, type CertificateChallenge, type CertificateReadiness, type DnsKindList, type DnsProvider } from "./acmeDns";
import { certCovers, delivery, splitList, type Certificate, type CertificateSource } from "./api";
import { ChallengeEditor, ReadinessChecks, useReadiness } from "./Challenges";
import { DnsProvidersPanel } from "./DnsProviders";
import type { DeliveryData } from "./DeliveryPage";

const certTone: Record<Certificate["state"], string> = { active: "good", pending: "warn", failed: "bad", expired: "bad" };
interface AcmeStatus {
  enabled: boolean;
  directory_url?: string;
  reason?: string;
}

/** Explains when managed (ACME) certificates cannot be ordered (card ST2). */
function AcmeStatusNotice({ session, pendingManaged }: { session: Session; pendingManaged: number }) {
  const [st, setSt] = useState<AcmeStatus | null>(null);
  useEffect(() => {
    const ctl = new AbortController();
    api
      .get<AcmeStatus>("/api/v1/certificates/acme", { signal: ctl.signal })
      .then((v) => !ctl.signal.aborted && setSt(v))
      .catch(() => undefined);
    return () => ctl.abort();
  }, []);
  if (!st) return null;
  if (st.enabled) {
    return (
      <p className="muted small">
        Managed certificates are ordered from <span className="mono">{st.directory_url}</span>. Each domain is proven with HTTP-01 (answered by the
        edges on public port 80) or DNS-01 (a TXT record published through a DNS provider; no inbound port, wildcards allowed).
      </p>
    );
  }
  return (
    <div className="notice" role="status">
      <p>
        <strong>Managed certificates (ACME) are off.</strong> {st.reason}
        {pendingManaged ? ` ${pendingManaged} managed certificate${pendingManaged === 1 ? " is" : "s are"} waiting.` : ""}
      </p>
      {can(session, "cluster.edit") ? (
        <p>
          <a href="/settings/acme" onClick={linkHandler("/settings/acme")}>
            Set up ACME in Settings &rsaquo; Managed certificates
          </a>{" "}
          (applies at once, no restart).
        </p>
      ) : (
        <p className="muted small">Ask an administrator to set it up. Imported certificates work meanwhile.</p>
      )}
    </div>
  );
}

/** DNS providers, their kinds and every managed certificate's readiness. */
function useAcme() {
  const [providers, setProviders] = useState<DnsProvider[]>([]);
  const [kinds, setKinds] = useState<DnsKindList | null>(null);
  const [readiness, setReadiness] = useState<CertificateReadiness[]>([]);
  const [tick, setTick] = useState(0);
  useEffect(() => {
    const ctl = new AbortController();
    acmeDns.providers(ctl.signal).then((v) => !ctl.signal.aborted && setProviders(v), () => undefined);
    acmeDns.kinds(ctl.signal).then((v) => !ctl.signal.aborted && setKinds(v), () => undefined);
    acmeDns.readinessList(ctl.signal).then((v) => !ctl.signal.aborted && setReadiness(v), () => undefined);
    return () => ctl.abort();
  }, [tick]);
  const reload = useCallback(() => setTick((t) => t + 1), []);
  return { providers, kinds, readiness, reload };
}

export function DomainsView({ session, data }: { session: Session; data: DeliveryData }) {
  const edit = can(session, "service.edit");
  const acme = useAcme();
  const reload = () => {
    data.reload();
    acme.reload();
  };
  const rows = data.services.flatMap((s) =>
    s.domains.map((d) => {
      const cert = s.tls?.certificate_id ? data.certificates.find((c) => c.id === s.tls!.certificate_id) : undefined;
      // The certificate name that covers d (exact or wildcard) and its challenge.
      const name = cert?.domains.find((n) => certCovers([n], d));
      const ready = cert && name ? acme.readiness.find((r) => r.certificate_id === cert.id)?.domains.find((x) => x.domain === name) : undefined;
      return { domain: d, s, cert, covered: cert ? certCovers(cert.current?.dns_names ?? cert.domains, d) : null, name, ready };
    }),
  );
  rows.sort((a, b) => a.domain.localeCompare(b.domain));
  return (
    <div className="stack wide">
      <h2 id="area-domains" tabIndex={-1}>
        Domains
      </h2>
      <p className="muted">
        Each domain is bound to one service per path prefix and listener. HTTPS services present the chosen certificate; without one, edges use
        their local certificate files.
      </p>
      <AcmeStatusNotice session={session} pendingManaged={data.certificates.filter((c) => c.source === "managed" && c.state === "pending").length} />
      <section className="panel stack wide" aria-labelledby="bindings-h">
        <h3 id="bindings-h">
          Domain bindings <span className="muted small">({rows.length})</span>
        </h3>
        {data.loaded && rows.length === 0 ? <Empty title="No domains">Publish a service to bind a domain.</Empty> : null}
        {rows.length ? (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th scope="col">Domain</th>
                  <th scope="col">Service</th>
                  <th scope="col">Listeners</th>
                  <th scope="col">Certificate</th>
                  <th scope="col">Validation</th>
                  <th scope="col">Options</th>
                </tr>
              </thead>
              <tbody>
                {rows.slice(0, 500).map((r) => (
                  <tr key={`${r.domain}|${r.s.id}`}>
                    <td className="mono">
                      {r.domain}
                      {r.s.path_prefix}
                    </td>
                    <td>{r.s.name}</td>
                    <td>{r.s.listeners.map((l) => l.toUpperCase()).join(" + ")}</td>
                    <td>
                      {!r.s.listeners.includes("https") ? (
                        <span className="muted">HTTP only</span>
                      ) : r.cert ? (
                        <>
                          {r.cert.name}{" "}
                          {r.covered ? <span className={`badge badge-${certTone[r.cert.state]}`}>{r.cert.state}</span> : <span className="badge badge-bad">does not cover</span>}
                        </>
                      ) : r.s.tls?.certificate_id ? (
                        <span className="badge badge-bad">missing {r.s.tls.certificate_id}</span>
                      ) : (
                        <span className="muted">edge-local</span>
                      )}
                    </td>
                    <td className="small">
                      {r.cert?.source === "managed" && r.name ? (
                        <>
                          {challengeOf(r.cert.challenges, r.name).type === "dns-01" ? "DNS-01" : "HTTP-01"}
                          {r.name !== r.domain ? <span className="muted"> ({r.name})</span> : null}{" "}
                          {r.ready ? (
                            <span className={`badge badge-${statusTone[r.ready.status]}`} title={r.ready.checks.find((c) => c.status !== "ok")?.title}>
                              {statusText[r.ready.status]}
                            </span>
                          ) : null}
                        </>
                      ) : (
                        "—"
                      )}
                    </td>
                    <td className="small">
                      {[r.s.tls?.redirect_http ? "HTTP→HTTPS" : "", r.s.tls?.http2 ? "HTTP/2" : "", r.s.tls?.http3 ? "HTTP/3" : ""].filter(Boolean).join(", ") || "—"}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : null}
      </section>
      {edit ? <CertificateForm providers={acme.providers} onDone={reload} /> : null}
      <section className="panel stack wide" aria-labelledby="certs-h">
        <h3 id="certs-h">
          Certificates <span className="muted small">({data.certificates.length})</span>
        </h3>
        {!data.loaded ? <Loading label="Loading certificates" /> : null}
        {data.loaded && data.certificates.length === 0 ? <Empty title="No certificates">Request a managed certificate or import one above.</Empty> : null}
        <ul className="service-list">
          {data.certificates.map((c) => (
            <CertRow
              key={c.id}
              c={c}
              edit={!!edit}
              users={data.services.filter((s) => s.tls?.certificate_id === c.id).map((s) => s.name)}
              readiness={acme.readiness.find((r) => r.certificate_id === c.id)}
              providers={acme.providers}
              onChanged={reload}
            />
          ))}
        </ul>
      </section>
      <DnsProvidersPanel providers={acme.providers} kinds={acme.kinds} edit={can(session, "cluster.edit")} onChanged={acme.reload} />
    </div>
  );
}

function CertRow({
  c,
  edit,
  users,
  readiness,
  providers,
  onChanged,
}: {
  c: Certificate;
  edit: boolean;
  users: string[];
  readiness?: CertificateReadiness;
  providers: DnsProvider[];
  onChanged: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [importing, setImporting] = useState(false);
  const [validating, setValidating] = useState(false);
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
  const cur = c.current;
  const pname = (id?: string) => providers.find((p) => p.id === id)?.name ?? id ?? "";
  return (
    <li className="service-row">
      <div className="service-main">
        <div>
          <strong>{c.name}</strong> <span className={`badge badge-${certTone[c.state]}`}>{c.state}</span>{" "}
          <span className="muted small">{c.source === "managed" ? "managed (ACME)" : "imported"}</span>
          <div className="mono small">{c.domains.join(", ")}</div>
          {c.source === "managed" ? (
            <ul className="cert-challenges small" aria-label={`Validation of ${c.name}`}>
              {c.domains.map((d) => {
                const ch = challengeOf(c.challenges, d);
                const r = readiness?.domains.find((x) => x.domain === d);
                return (
                  <li key={d}>
                    <span className="mono">{d}</span>: {ch.type === "dns-01" ? `DNS-01 via ${pname(ch.dns_provider_id)}` : "HTTP-01 (edges, port 80)"}{" "}
                    {r ? (
                      <details className="inline-details">
                        <summary>
                          <span className={`badge badge-${statusTone[r.status]}`}>{statusText[r.status]}</span>
                        </summary>
                        <ReadinessChecks r={r} />
                      </details>
                    ) : null}
                  </li>
                );
              })}
            </ul>
          ) : null}
          <div className="muted small">
            {cur ? `v${cur.version} · ${cur.issuer} · valid until ${when(cur.not_after)}${cur.renew_after ? ` · renews after ${when(cur.renew_after)}` : ""}` : "no version yet"}
            {c.previous ? ` · previous v${c.previous.version} (until ${when(c.previous.not_after)})` : ""}
          </div>
          {c.renewal?.last_error ? (
            <div className="small bad-text">
              Renewal failing ({c.renewal.failures ?? 1}×): {c.renewal.last_error}
              {c.renewal.next_attempt_at ? ` · next attempt ${when(c.renewal.next_attempt_at)}` : ""}
            </div>
          ) : null}
          <div className="muted small">Used by {users.length ? users.join(", ") : "no service"}</div>
        </div>
        {edit ? (
          <div className="actions">
            {c.source === "managed" ? (
              <>
                <button type="button" aria-expanded={validating} onClick={() => setValidating(!validating)} aria-label={`Change validation of ${c.name}`}>
                  Validation
                </button>
                <button type="button" disabled={busy} onClick={() => act(() => delivery.renewCertificate(c))} aria-label={`Renew ${c.name} now`}>
                  Renew now
                </button>
              </>
            ) : (
              <button type="button" aria-expanded={importing} onClick={() => setImporting(!importing)} aria-label={`Replace ${c.name} with new PEM`}>
                Replace PEM
              </button>
            )}
            {c.previous ? (
              <ConfirmButton
                label="Roll back"
                name={`Roll back ${c.name}`}
                message={`Make v${c.previous.version} active again on every edge?`}
                disabled={busy}
                className=""
                onConfirm={() => act(() => delivery.rollbackCertificate(c))}
              />
            ) : null}
            <ConfirmButton
              label="Delete"
              name={`Delete ${c.name}`}
              message={users.length ? "Services still use it; the controller refuses." : `Delete ${c.name}?`}
              disabled={busy}
              onConfirm={() => act(() => delivery.deleteCertificate(c))}
            />
          </div>
        ) : null}
      </div>
      <InlineError error={error} />
      {validating ? (
        <ValidationEditor
          c={c}
          providers={providers}
          busy={busy}
          onCancel={() => setValidating(false)}
          onSave={(challenges) =>
            act(async () => {
              await delivery.updateCertificate(c, { name: c.name, source: "managed", domains: c.domains, challenges, ...(c.customer_id ? { customer_id: c.customer_id } : {}) });
              setValidating(false);
            })
          }
        />
      ) : null}
      {importing ? (
        <PemForm
          label={`Replace ${c.name}`}
          onSubmit={(cert, key) =>
            act(async () => {
              await delivery.updateCertificate(c, { name: c.name, source: "imported", certificate_pem: cert, private_key_pem: key, ...(c.customer_id ? { customer_id: c.customer_id } : {}) });
              setImporting(false);
            })
          }
          busy={busy}
        />
      ) : null}
    </li>
  );
}

function picksOf(domains: string[], challenges?: CertificateChallenge[]): Record<string, CertificateChallenge> {
  return Object.fromEntries(domains.map((d) => [d, challengeOf(challenges, d)]));
}

function ValidationEditor({
  c,
  providers,
  busy,
  onCancel,
  onSave,
}: {
  c: Certificate;
  providers: DnsProvider[];
  busy: boolean;
  onCancel: () => void;
  onSave: (challenges: CertificateChallenge[]) => void;
}) {
  const [picks, setPicks] = useState(() => picksOf(c.domains, c.challenges));
  const challenges = useMemo(() => challengesFor(c.domains, picks, providers), [c.domains, picks, providers]);
  const { readiness, loading } = useReadiness(c.domains, challenges);
  const problems = challengeProblems(c.domains, challenges);
  return (
    <div className="stack wide" role="group" aria-label={`Validation of ${c.name}`}>
      <ChallengeEditor
        domains={c.domains}
        picks={picks}
        onPick={(d, ch) => setPicks({ ...picks, [d]: ch })}
        providers={providers}
        readiness={readiness}
        loading={loading}
        effective={challenges}
        label={`Challenges of ${c.name}`}
      />
      {problems.length ? (
        <ul className="small bad-text">
          {problems.map((p) => (
            <li key={p}>{p}</li>
          ))}
        </ul>
      ) : null}
      <div className="form-actions">
        <button type="button" className="primary" disabled={busy || problems.length > 0} onClick={() => onSave(challenges)}>
          Save validation
        </button>
        <button type="button" onClick={onCancel}>
          Cancel
        </button>
      </div>
    </div>
  );
}

function PemForm({ label, busy, onSubmit }: { label: string; busy: boolean; onSubmit: (cert: string, key: string) => void }) {
  const [cert, setCert] = useState("");
  const [key, setKey] = useState("");
  return (
    <div className="form-grid" role="group" aria-label={label}>
      <Field label="Certificate chain (PEM)" hint="Leaf first, then intermediates.">
        {(p) => <textarea {...p} rows={5} value={cert} spellCheck={false} onChange={(e) => setCert(e.target.value)} />}
      </Field>
      <Field label="Private key (PEM)" hint="Stored encrypted; never shown again.">
        {(p) => <textarea {...p} rows={5} value={key} spellCheck={false} autoComplete="off" onChange={(e) => setKey(e.target.value)} />}
      </Field>
      <div className="form-actions">
        <button type="button" className="primary" disabled={busy || !cert.trim() || !key.trim()} onClick={() => onSubmit(cert, key)}>
          Install new version
        </button>
      </div>
    </div>
  );
}

function CertificateForm({ providers, onDone }: { providers: DnsProvider[]; onDone: () => void }) {
  const [source, setSource] = useState<CertificateSource>("managed");
  const [name, setName] = useState("");
  const [domains, setDomains] = useState("");
  const [picks, setPicks] = useState<Record<string, CertificateChallenge>>({});
  const [cert, setCert] = useState("");
  const [key, setKey] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [done, setDone] = useState("");
  const list = useMemo(() => (source === "managed" ? splitList(domains).map((d) => d.toLowerCase()) : []), [source, domains]);
  const challenges = useMemo(() => challengesFor(list, picks, providers), [list, picks, providers]);
  const { readiness, loading } = useReadiness(list, challenges);
  const problems = challengeProblems(list, challenges);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    setDone("");
    try {
      const c = await delivery.createCertificate(
        source === "managed" ? { name: name.trim(), source, domains: list, challenges } : { name: name.trim(), source, certificate_pem: cert, private_key_pem: key },
      );
      setDone(source === "managed" ? `Requested ${c.name}; the controller orders it now.` : `Imported ${c.name}.`);
      setName("");
      setDomains("");
      setPicks({});
      setCert("");
      setKey("");
      onDone();
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const ready = name.trim() && (source === "managed" ? list.length && problems.length === 0 : cert.trim() && key.trim());
  return (
    <section className="panel stack wide" aria-labelledby="cert-form-h">
      <h3 id="cert-form-h">Add a certificate</h3>
      <form className="stack wide" onSubmit={submit} aria-labelledby="cert-form-h">
        <div className="form-grid">
          <Field label="Source" error={fieldError(error, "source")}>
            {(p) => (
              <select {...p} value={source} onChange={(e) => setSource(e.target.value as CertificateSource)}>
                <option value="managed">Managed (ACME)</option>
                <option value="imported">Imported PEM</option>
              </select>
            )}
          </Field>
          <Field label="Name" error={fieldError(error, "name")}>
            {(p) => <input {...p} value={name} required onChange={(e) => setName(e.target.value)} />}
          </Field>
          {source === "managed" ? (
            <Field
              label="Domains"
              hint="Host names separated by commas; a wildcard such as *.example.com needs DNS-01."
              error={error?.field?.startsWith("domains") ? error.message : undefined}
            >
              {(p) => <input {...p} value={domains} spellCheck={false} onChange={(e) => setDomains(e.target.value)} />}
            </Field>
          ) : (
            <>
              <Field label="Certificate chain (PEM)" hint="Leaf first, then intermediates." error={fieldError(error, "certificate_pem")}>
                {(p) => <textarea {...p} rows={5} value={cert} spellCheck={false} onChange={(e) => setCert(e.target.value)} />}
              </Field>
              <Field label="Private key (PEM)" hint="Stored encrypted; never shown again." error={fieldError(error, "private_key_pem")}>
                {(p) => <textarea {...p} rows={5} value={key} spellCheck={false} autoComplete="off" onChange={(e) => setKey(e.target.value)} />}
              </Field>
            </>
          )}
        </div>
        {source === "managed" && list.length ? (
          <fieldset className="stack wide">
            <legend>How each domain is proven</legend>
            <ChallengeEditor
              domains={list}
              picks={picks}
              onPick={(d, ch) => setPicks({ ...picks, [d]: ch })}
              providers={providers}
              readiness={readiness}
              loading={loading}
              effective={challenges}
              label="New certificate challenges"
            />
            {problems.length ? (
              <ul className="small bad-text">
                {problems.map((p) => (
                  <li key={p}>{p}</li>
                ))}
              </ul>
            ) : null}
            {readiness && !readiness.ready && !problems.length ? (
              <p className="small warn-text" role="status">
                Some domains are not ready yet (see Readiness). You can still request it: the controller retries with backoff.
              </p>
            ) : null}
          </fieldset>
        ) : null}
        <div className="form-actions">
          <button type="submit" className="primary" disabled={busy || !ready}>
            {busy ? "Saving…" : source === "managed" ? "Request certificate" : "Import"}
          </button>
        </div>
      </form>
      <InlineError error={error} />
      {done ? (
        <p className="form-ok" role="status">
          {done}
        </p>
      ) : null}
    </section>
  );
}
