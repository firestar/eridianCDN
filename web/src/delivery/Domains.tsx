// Domains (cards 27, 29): which service answers each domain on which
// listener with which certificate, and certificate management — managed
// (ACME) or imported, renew, safe rollback to the previous version.

import { useEffect, useState, type FormEvent } from "react";
import { can } from "../access";
import { api, type ApiError } from "../api/client";
import { linkHandler } from "../router";
import type { Session } from "../api/types";
import { Empty, Loading } from "../components/States";
import { ConfirmButton, when } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { certCovers, delivery, splitList, type Certificate, type CertificateSource } from "./api";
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
        Managed certificates are ordered from <span className="mono">{st.directory_url}</span> (HTTP-01 answered by the edges).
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
          <a href="/settings#acme" onClick={linkHandler("/settings#acme")}>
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


export function DomainsView({ session, data }: { session: Session; data: DeliveryData }) {
  const edit = can(session, "service.edit");
  const rows = data.services.flatMap((s) =>
    s.domains.map((d) => {
      const cert = s.tls?.certificate_id ? data.certificates.find((c) => c.id === s.tls!.certificate_id) : undefined;
      return { domain: d, s, cert, covered: cert ? certCovers(cert.current?.dns_names ?? cert.domains, d) : null };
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
                      {[r.s.tls?.redirect_http ? "HTTP→HTTPS" : "", r.s.tls?.http2 ? "HTTP/2" : "", r.s.tls?.http3 ? "HTTP/3" : ""].filter(Boolean).join(", ") || "—"}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : null}
      </section>
      {edit ? <CertificateForm onDone={data.reload} /> : null}
      <section className="panel stack wide" aria-labelledby="certs-h">
        <h3 id="certs-h">
          Certificates <span className="muted small">({data.certificates.length})</span>
        </h3>
        {!data.loaded ? <Loading label="Loading certificates" /> : null}
        {data.loaded && data.certificates.length === 0 ? <Empty title="No certificates">Request a managed certificate or import one above.</Empty> : null}
        <ul className="service-list">
          {data.certificates.map((c) => (
            <CertRow key={c.id} c={c} edit={!!edit} users={data.services.filter((s) => s.tls?.certificate_id === c.id).map((s) => s.name)} onChanged={data.reload} />
          ))}
        </ul>
      </section>
    </div>
  );
}

function CertRow({ c, edit, users, onChanged }: { c: Certificate; edit: boolean; users: string[]; onChanged: () => void }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [importing, setImporting] = useState(false);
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
  return (
    <li className="service-row">
      <div className="service-main">
        <div>
          <strong>{c.name}</strong> <span className={`badge badge-${certTone[c.state]}`}>{c.state}</span>{" "}
          <span className="muted small">{c.source === "managed" ? "managed (ACME)" : "imported"}</span>
          <div className="mono small">{c.domains.join(", ")}</div>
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
              <button type="button" disabled={busy} onClick={() => act(() => delivery.renewCertificate(c))} aria-label={`Renew ${c.name} now`}>
                Renew now
              </button>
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

function CertificateForm({ onDone }: { onDone: () => void }) {
  const [source, setSource] = useState<CertificateSource>("managed");
  const [name, setName] = useState("");
  const [domains, setDomains] = useState("");
  const [cert, setCert] = useState("");
  const [key, setKey] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [done, setDone] = useState("");
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    setDone("");
    try {
      const c = await delivery.createCertificate(
        source === "managed" ? { name: name.trim(), source, domains: splitList(domains) } : { name: name.trim(), source, certificate_pem: cert, private_key_pem: key },
      );
      setDone(source === "managed" ? `Requested ${c.name}; edges answer the HTTP-01 challenges.` : `Imported ${c.name}.`);
      setName("");
      setDomains("");
      setCert("");
      setKey("");
      onDone();
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const ready = name.trim() && (source === "managed" ? splitList(domains).length : cert.trim() && key.trim());
  return (
    <section className="panel stack" aria-labelledby="cert-form-h">
      <h3 id="cert-form-h">Add a certificate</h3>
      <form className="form-grid" onSubmit={submit} aria-labelledby="cert-form-h">
        <Field label="Source" error={fieldError(error, "source")}>
          {(p) => (
            <select {...p} value={source} onChange={(e) => setSource(e.target.value as CertificateSource)}>
              <option value="managed">Managed (ACME HTTP-01)</option>
              <option value="imported">Imported PEM</option>
            </select>
          )}
        </Field>
        <Field label="Name" error={fieldError(error, "name")}>
          {(p) => <input {...p} value={name} required onChange={(e) => setName(e.target.value)} />}
        </Field>
        {source === "managed" ? (
          <Field label="Domains" hint="Exact host names served by edges (no wildcards over HTTP-01)." error={error?.field?.startsWith("domains") ? error.message : undefined}>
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
