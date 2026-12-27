// Per-domain ACME challenge choice with readiness (card PD5). HTTP-01 is
// answered by the edges serving the domain on public port 80; DNS-01 goes
// through a DNS provider and needs no inbound port (wildcards need it).

import { useEffect, useState } from "react";
import { Combobox, type ComboOption } from "../components/Combobox";
import {
  acmeDns,
  challengeLabel,
  challengeOf,
  isWildcard,
  statusText,
  statusTone,
  zoneFor,
  type CertificateChallenge,
  type CertificateReadiness,
  type ChallengeType,
  type DnsProvider,
  type DomainReadiness,
} from "./acmeDns";

/** Readiness of domains with challenges, refreshed (debounced) as they change. */
export function useReadiness(domains: string[], challenges: CertificateChallenge[]): { readiness: CertificateReadiness | null; loading: boolean } {
  const [readiness, setReadiness] = useState<CertificateReadiness | null>(null);
  const [loading, setLoading] = useState(false);
  const key = JSON.stringify([domains, challenges]);
  useEffect(() => {
    if (!domains.length) {
      setReadiness(null);
      return;
    }
    const ctl = new AbortController();
    setLoading(true);
    const t = setTimeout(() => {
      acmeDns
        .readiness(domains, challenges, ctl.signal)
        .then((r) => !ctl.signal.aborted && setReadiness(r))
        .catch(() => !ctl.signal.aborted && setReadiness(null))
        .finally(() => !ctl.signal.aborted && setLoading(false));
    }, 350);
    return () => {
      clearTimeout(t);
      ctl.abort();
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key]);
  return { readiness, loading };
}

export function StatusBadge({ r }: { r?: DomainReadiness }) {
  if (!r) return <span className="muted small">—</span>;
  return <span className={`badge badge-${statusTone[r.status]}`}>{statusText[r.status]}</span>;
}

/** The checks of one domain, worst first. */
export function ReadinessChecks({ r }: { r: DomainReadiness }) {
  const order = { blocking: 0, warning: 1, ok: 2 } as const;
  const checks = [...r.checks].sort((a, b) => order[a.status] - order[b.status]);
  return (
    <ul className="readiness-checks small" aria-label={`Readiness of ${r.domain}`}>
      {checks.map((c) => (
        <li key={c.id + c.title}>
          <span className={`badge badge-${statusTone[c.status]}`}>{c.status === "ok" ? "OK" : c.status === "warning" ? "Warning" : "Blocking"}</span> <strong>{c.title}</strong>
          {c.detail ? <div className="muted">{c.detail}</div> : null}
          {c.fix ? <div>Fix: {c.fix}</div> : null}
        </li>
      ))}
    </ul>
  );
}

export function providerOptions(providers: DnsProvider[], domain: string): ComboOption[] {
  return providers
    .map((p) => {
      const z = zoneFor(p.zones, domain);
      return {
        value: p.id,
        label: p.name,
        hint: `${p.kind} · ${p.zones.join(", ")}`,
        ...(z ? {} : { disabled: true, reason: `${domain} is not in its zones` }),
        _covers: !!z,
      };
    })
    .sort((a, b) => Number(b._covers) - Number(a._covers) || a.label.localeCompare(b.label))
    .map(({ _covers, ...o }) => o);
}

/**
 * One row per domain: challenge (select), DNS provider (searchable, for
 * DNS-01) and readiness. picks holds the user's choices by domain.
 */
export function ChallengeEditor({
  domains,
  picks,
  onPick,
  providers,
  readiness,
  loading,
  label,
  effective = [],
}: {
  domains: string[];
  picks: Record<string, CertificateChallenge>;
  onPick: (domain: string, c: CertificateChallenge) => void;
  providers: DnsProvider[];
  readiness: CertificateReadiness | null;
  loading: boolean;
  label: string;
  /** The challenges that will be sent (with suggested providers). */
  effective?: CertificateChallenge[];
}) {
  if (!domains.length) return null;
  return (
    <div className="stack wide">
      {readiness && !readiness.acme_enabled ? (
        <p className="notice small" role="status">
          ACME is off: nothing is ordered until it is set up in Settings &rsaquo; Managed certificates.
        </p>
      ) : null}
      <div className="table-wrap">
        <table className="table challenge-table" aria-label={label}>
          <thead>
            <tr>
              <th scope="col">Domain</th>
              <th scope="col">Challenge</th>
              <th scope="col">DNS provider</th>
              <th scope="col">Readiness</th>
            </tr>
          </thead>
          <tbody>
            {domains.map((d) => {
              const c = picks[d] ?? challengeOf(undefined, d);
              const r = readiness?.domains.find((x) => x.domain === d);
              const selId = `ch-${label}-${d}`.replace(/[^a-zA-Z0-9_-]/g, "_");
              return (
                <tr key={d}>
                  <td className="mono" data-label="Domain">
                    {d}
                  </td>
                  <td data-label="Challenge">
                    <label className="visually-hidden" htmlFor={selId}>
                      Challenge for {d}
                    </label>
                    <select
                      id={selId}
                      value={c.type}
                      onChange={(e) => {
                        const t = e.target.value as ChallengeType;
                        onPick(d, t === "dns-01" ? { domain: d, type: t, ...(c.dns_provider_id ? { dns_provider_id: c.dns_provider_id } : {}) } : { domain: d, type: t });
                      }}
                    >
                      <option value="http-01" disabled={isWildcard(d)}>
                        {challengeLabel["http-01"]}
                        {isWildcard(d) ? " — not for wildcards" : ""}
                      </option>
                      <option value="dns-01">{challengeLabel["dns-01"]}</option>
                    </select>
                  </td>
                  <td data-label="DNS provider">
                    {c.type === "dns-01" ? (
                      providers.length ? (
                        <Combobox
                          value={c.dns_provider_id ?? effective.find((x) => x.domain === d)?.dns_provider_id ?? ""}
                          options={providerOptions(providers, d)}
                          onChange={(v) => onPick(d, { domain: d, type: "dns-01", dns_provider_id: v })}
                          placeholder={`Search DNS providers for ${d}…`}
                          invalid={!(c.dns_provider_id ?? effective.find((x) => x.domain === d)?.dns_provider_id)}
                        />
                      ) : (
                        <span className="bad-text small">
                          Add a DNS provider under{" "}
                          <a href="/accounts#dns" target="_blank" rel="noopener">
                            Accounts › DNS providers
                          </a>{" "}
                          first.
                        </span>
                      )
                    ) : (
                      <span className="muted small">Edges answer on port 80</span>
                    )}
                  </td>
                  <td data-label="Readiness">
                    {loading && !r ? <span className="muted small">Checking…</span> : null}
                    {r ? (
                      <details>
                        <summary>
                          <StatusBadge r={r} /> <span className="small">{r.checks.find((x) => x.status !== "ok")?.title ?? r.checks[0]?.title ?? ""}</span>
                        </summary>
                        <ReadinessChecks r={r} />
                      </details>
                    ) : null}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
    </div>
  );
}
