// DNS status of a site service's domains (contract v51 section 5.2): one
// entry per domain with its address records, what Eridian wants, what the
// provider holds and why they differ. A conflicting record can be adopted.
// Used in the service editor (below the DNS settings) and on the service page.

import { useCallback, useEffect, useState } from "react";
import type { ApiError } from "../../api/client";
import { Loading } from "../../components/States";
import { ago, ConfirmButton, usePoll, when } from "../../servers/common";
import { InlineError, toApiError } from "../../setup";
import { Card, StatusBadge, useToast } from "../../ui";
import type { DeliveryService } from "../api";
import { siteDns } from "./api";
import { byDomain, DEFAULT_SITE_TTL, siteDnsBadge, siteDnsSettling, siteRecordWhy, siteState, type ServiceDnsStatus, type SiteDnsRecord } from "./model";
import "./site.css";

type Svc = Pick<DeliveryService, "id" | "name" | "domains" | "delivery" | "revision">;

interface Loaded {
  st: ServiceDnsStatus | null;
  error: ApiError | null;
  /** The controller has no DNS status for services (an older one, or the routes are not built yet). */
  absent: boolean;
  opError: ApiError | null;
  busy: string;
  adopt: (r: SiteDnsRecord) => void;
}

/** Loads the status and keeps it fresh (faster while a record is being written). */
function useSiteDns(s: Svc, on: boolean): Loaded {
  const toast = useToast();
  const [st, setSt] = useState<ServiceDnsStatus | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [absent, setAbsent] = useState(false);
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState("");
  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const next = await siteDns.status(s.id, signal);
        if (signal?.aborted) return;
        setSt(next);
        setError(null);
        setAbsent(false);
      } catch (e) {
        if (signal?.aborted) return;
        const err = toApiError(e);
        if (err.status === 404 || err.status === 501) setAbsent(true);
        else setError(err);
      }
    },
    [s.id],
  );
  useEffect(() => {
    if (!on) return;
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
    // The revision: a saved DNS setting reloads the records.
  }, [load, on, s.revision]);
  usePoll(() => void load(), siteDnsSettling(st) ? 3_000 : 30_000, on && !busy && !absent);

  const adopt = (r: SiteDnsRecord) => {
    const what = `${r.name} ${r.type}`;
    setBusy(what);
    setOpError(null);
    siteDns.adopt(s.id, r.name, r.type).then(
      (next) => {
        setSt(next);
        setBusy("");
        toast({ tone: "good", title: `Adopted ${r.name} ${r.type}`, detail: "Eridian keeps the record from now on." });
      },
      (e: unknown) => {
        setOpError(toApiError(e));
        setBusy("");
      },
    );
  };
  return { st, error, absent, opError, busy, adopt };
}

function Values({ values, wanted, empty }: { values: readonly string[]; wanted?: readonly string[]; empty: string }) {
  if (values.length === 0) return <span className="muted small">{empty}</span>;
  return (
    <span className="st-values mono">
      {values.map((v) =>
        wanted && !wanted.includes(v) ? (
          <del key={v} className="st-old">
            {v}
          </del>
        ) : (
          <span key={v}>{v}</span>
        ),
      )}
    </span>
  );
}

function Records({ s, l, edit }: { s: Svc; l: Loaded; edit: boolean }) {
  const { st } = l;
  if (l.absent) return <p className="muted small">This controller does not report the DNS status of services yet. Upgrade the controller to see the records here.</p>;
  if (!st && l.error) return <InlineError error={l.error} />;
  if (!st) return <Loading label="Loading DNS status" />;
  const domains = byDomain(s.delivery?.dns ? s.domains : [], st);
  if (domains.length === 0) return <p className="muted small">No records.</p>;
  return (
    <>
      {st.last_error ? (
        <p className="form-error" role="alert">
          DNS provider: {st.last_error}
        </p>
      ) : null}
      <InlineError error={l.opError} />
      <ul className="st-dns" aria-label={`DNS status of ${s.name}'s domains`}>
        {domains.map((d) => {
          const info = siteState(d.state);
          return (
            <li key={d.domain} className="st-domain">
              <div className="st-domain-head">
                <strong className="mono st-name">{d.domain}</strong>
                <StatusBadge tone={info.tone}>{d.records.length ? info.label : "Not checked yet"}</StatusBadge>
              </div>
              {d.records.length === 0 ? (
                <p className="muted small">Eridian writes the record with its next pass, within a few minutes.</p>
              ) : (
                <ul className="st-records">
                  {d.records.map((r) => {
                    const ri = siteState(r.state);
                    return (
                      <li key={`${r.type}${r.role === "stale" ? " stale" : ""}`} className="st-record">
                        <span className="st-type">
                          <b>{r.type}</b> <StatusBadge tone={ri.tone}>{ri.label}</StatusBadge>
                        </span>
                        <dl className="st-kv">
                          <div>
                            <dt>Wanted</dt>
                            <dd>
                              <Values values={r.wanted} empty={r.role === "stale" ? "— (no longer wanted)" : "— (no address yet)"} />
                            </dd>
                          </div>
                          <div>
                            <dt>In DNS</dt>
                            <dd>
                              <Values values={r.found} wanted={r.wanted} empty={r.checked_at ? "— (no record)" : "not checked yet"} />
                            </dd>
                          </div>
                        </dl>
                        <p className="st-why small">
                          {siteRecordWhy(r)}
                          {r.state === "in_sync" && r.changed_at ? <span title={when(r.changed_at)}> · written {ago(r.changed_at)}</span> : null}
                        </p>
                        {edit && st.dns && r.state === "conflict" ? (
                          <div className="st-act">
                            <ConfirmButton
                              label={l.busy === `${r.name} ${r.type}` ? "Adopting…" : "Adopt"}
                              name={`Adopt ${r.name} ${r.type}`}
                              confirmLabel="Replace it"
                              className="primary small-btn"
                              message={`Replace ${r.found.join(", ")} with ${r.wanted.join(", ")}? Eridian keeps the record from then on.`}
                              disabled={!!l.busy}
                              onConfirm={() => l.adopt(r)}
                            />
                          </div>
                        ) : null}
                      </li>
                    );
                  })}
                </ul>
              )}
            </li>
          );
        })}
      </ul>
    </>
  );
}

/** The status list alone, for the editor. */
export function SiteDnsList({ s, edit }: { s: Svc; edit: boolean }) {
  const l = useSiteDns(s, true);
  return (
    <div className="st-status" role="group" aria-label="DNS status per domain">
      <Records s={s} l={l} edit={edit} />
    </div>
  );
}

/** "DNS for the domains" on the page of a site service. */
export function SiteDnsCard({ s, edit, providerName }: { s: Svc; edit: boolean; providerName?: (id: string) => string }) {
  const dns = s.delivery?.dns ?? null;
  // Without the setting there is still something to show while old records are being removed.
  const l = useSiteDns(s, true);
  const badge = l.absent ? { tone: "muted" as const, text: "Unknown" } : siteDnsBadge(dns, l.st);
  const name = l.st?.provider_name || (dns ? (providerName?.(dns.provider_id) ?? dns.provider_id) : "");
  if (!dns && !l.st?.records.length)
    return (
      <Card title="DNS for the domains" level={3} meta={<StatusBadge tone="muted">Not kept by Eridian</StatusBadge>}>
        <p className="muted">
          DNS is yours: point <span className="mono">{s.domains.join(", ")}</span> at the edges that serve the site, and take an edge out of DNS before you stop it. Choose a DNS
          provider in the service's settings and Eridian keeps the records for you.
        </p>
      </Card>
    );
  return (
    <Card title="DNS for the domains" level={3} meta={<StatusBadge tone={badge.tone}>{badge.text}</StatusBadge>}>
      <p className="muted small st-lede">
        {dns ? (
          <>
            Kept at {name} · TTL {dns.ttl || DEFAULT_SITE_TTL} s · {dns.families === "ipv4" ? "IPv4 only" : "IPv4 and IPv6"} · adopt existing records {dns.adopt ? "on" : "off"}.
            Each domain lists the edges that serve the site now; an edge that is offline, held or draining leaves the record and comes back when it serves again.
            {l.st?.last_sync ? <span title={when(l.st.last_sync)}> Last checked {ago(l.st.last_sync)}.</span> : null}
          </>
        ) : (
          "Eridian no longer keeps these records and is removing the ones it created."
        )}
      </p>
      <Records s={s} l={l} edit={edit} />
    </Card>
  );
}
