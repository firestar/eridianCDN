// ACME DNS-01 and challenge readiness (card PD5, contract v40;
// api/v1/acme_dns.go). The controller is private: the CA never reaches it.
// HTTP-01 is answered by edges on public port 80; DNS-01 publishes a TXT
// record through a DNS provider's API (no inbound port, wildcards work).

import { api } from "../api/client";

export type ChallengeType = "http-01" | "dns-01";
/** eridian (contract v48 section 11): domains hosted on Eridian nameservers, no credential. */
export type DnsProviderKind = "cloudflare" | "route53" | "azure_dns" | "google_dns" | "rfc2136" | "eridian";
export type CheckStatus = "ok" | "warning" | "blocking";

export interface CertificateChallenge {
  domain: string;
  type: ChallengeType;
  dns_provider_id?: string;
}

export interface DnsProviderSettings {
  hosted_zone_id?: string;
  subscription_id?: string;
  resource_group?: string;
  project?: string;
  server?: string;
  tsig_key_name?: string;
  tsig_algorithm?: string;
}

export interface DnsProvider {
  schema: string;
  id: string;
  name: string;
  kind: DnsProviderKind;
  auth_ref: string;
  zones: string[];
  settings: DnsProviderSettings;
  nameservers?: string[];
  propagation_seconds?: number;
  ttl?: number;
  last_test?: { at: string; ok: boolean; message?: string; zones?: Record<string, string> };
  created_at: string;
  /** Managed certificates and zone routes (managed DNS, v41) using the provider. */
  used_by: number;
  /** The zone routes among used_by (v41). */
  used_by_zones?: number;
  revision: number;
}

export interface DnsProviderRequest {
  name: string;
  kind: DnsProviderKind;
  auth_ref: string;
  zones: string[];
  settings: DnsProviderSettings;
  nameservers?: string[];
  propagation_seconds?: number;
  ttl?: number;
}

export interface DnsKindInfo {
  kind: DnsProviderKind;
  title: string;
  credential_kind: string;
  credential_fields: string[];
  settings: (keyof DnsProviderSettings)[];
  required_settings: (keyof DnsProviderSettings)[];
  help: string;
}

export interface DnsKindList {
  schema: string;
  kinds: DnsKindInfo[];
  tsig_algorithms: string[];
}

export interface CertificateCheck {
  id: string;
  status: CheckStatus;
  title: string;
  detail?: string;
  fix?: string;
}

export interface DomainReadiness {
  domain: string;
  challenge: ChallengeType;
  dns_provider_id?: string;
  status: CheckStatus;
  checks: CertificateCheck[];
}

export interface CertificateReadiness {
  schema: string;
  certificate_id?: string;
  name?: string;
  acme_enabled: boolean;
  ready: boolean;
  domains: DomainReadiness[];
}

export const AcmeSchemas = {
  provider: "eridian.dns_provider/v1",
  providerRequest: "eridian.dns_provider_request/v1",
  kinds: "eridian.dns_provider_kinds/v1",
  readiness: "eridian.certificate_readiness/v1",
  readinessRequest: "eridian.certificate_readiness_request/v1",
  readinessList: "eridian.certificate_readiness_list/v1",
} as const;

const enc = encodeURIComponent;

export const acmeDns = {
  kinds: (signal?: AbortSignal) => api.get<DnsKindList>("/api/v1/dns-provider-kinds", { schema: AcmeSchemas.kinds, ...(signal ? { signal } : {}) }),
  async providers(signal?: AbortSignal): Promise<DnsProvider[]> {
    return (await api.get<{ items: DnsProvider[] }>("/api/v1/dns-providers", signal ? { signal } : {})).items ?? [];
  },
  async create(req: DnsProviderRequest): Promise<DnsProvider> {
    return (await api.request<DnsProvider>("POST", "/api/v1/dns-providers", { body: { schema: AcmeSchemas.providerRequest, ...req }, schema: AcmeSchemas.provider })).data;
  },
  async update(p: DnsProvider, req: DnsProviderRequest): Promise<DnsProvider> {
    return (
      await api.request<DnsProvider>("PUT", `/api/v1/dns-providers/${enc(p.id)}`, {
        body: { schema: AcmeSchemas.providerRequest, ...req },
        ifMatch: p.revision,
        schema: AcmeSchemas.provider,
      })
    ).data;
  },
  async remove(p: DnsProvider): Promise<void> {
    await api.request("DELETE", `/api/v1/dns-providers/${enc(p.id)}`, { ifMatch: p.revision });
  },
  async test(p: DnsProvider): Promise<DnsProvider> {
    return (await api.request<DnsProvider>("POST", `/api/v1/dns-providers/${enc(p.id)}/test`, { schema: AcmeSchemas.provider })).data;
  },
  /**
   * Hosted domains (backend eridian, contract v48 section 8.1): the zones an
   * eridian provider may list. Pages through every domain (at most 1000).
   */
  async hostedDomains(signal?: AbortSignal): Promise<HostedDomain[]> {
    const out: HostedDomain[] = [];
    let cursor: string | undefined;
    let pages = 0;
    do {
      const p = await api.get<{ items: HostedDomain[]; next_cursor?: string }>("/api/v1/dns/domains", { query: { backend: "eridian", limit: 500, cursor }, ...(signal ? { signal } : {}) });
      out.push(...(p.items ?? []));
      cursor = p.next_cursor || undefined;
    } while (cursor && ++pages < 4);
    return out;
  },
  async readinessList(signal?: AbortSignal): Promise<CertificateReadiness[]> {
    return (await api.get<{ items: CertificateReadiness[] }>("/api/v1/certificates/readiness", { schema: AcmeSchemas.readinessList, ...(signal ? { signal } : {}) })).items ?? [];
  },
  async readiness(domains: string[], challenges: CertificateChallenge[], signal?: AbortSignal): Promise<CertificateReadiness> {
    return (
      await api.request<CertificateReadiness>("POST", "/api/v1/certificates/readiness", {
        body: { schema: AcmeSchemas.readinessRequest, domains, challenges },
        schema: AcmeSchemas.readiness,
        ...(signal ? { signal } : {}),
      })
    ).data;
  },
};

// ---- pure helpers (tested in acmeDns.test.ts) ----

export const isWildcard = (d: string) => d.startsWith("*.");

/** Mirrors api/v1 ZoneFor: the longest zone containing the domain. */
export function zoneFor(zones: string[], domain: string): string {
  const d = domain.toLowerCase().replace(/^\*\./, "").replace(/\.$/, "");
  let best = "";
  for (const z of zones) if ((d === z || d.endsWith("." + z)) && z.length > best.length) best = z;
  return best;
}

/** Each domain's challenge (http-01 unless listed; wildcards default to dns-01). */
export function challengeOf(challenges: CertificateChallenge[] | undefined, domain: string): CertificateChallenge {
  return challenges?.find((c) => c.domain === domain) ?? { domain, type: isWildcard(domain) ? "dns-01" : "http-01" };
}

/**
 * The challenges to send for domains: http-01 entries are dropped (the
 * default), the rest ordered like the domains. A provider is suggested for
 * dns-01 domains without one when exactly one provider covers the zone.
 */
export function challengesFor(domains: string[], picks: Record<string, CertificateChallenge>, providers: DnsProvider[] = []): CertificateChallenge[] {
  const out: CertificateChallenge[] = [];
  for (const d of domains) {
    const c = picks[d] ?? challengeOf(undefined, d);
    if (c.type !== "dns-01") continue;
    let id = c.dns_provider_id;
    if (!id) {
      const covering = providers.filter((p) => zoneFor(p.zones, d));
      if (covering.length === 1) id = covering[0]!.id;
    }
    out.push(id ? { domain: d, type: "dns-01", dns_provider_id: id } : { domain: d, type: "dns-01" });
  }
  return out;
}

/** Client-side problems the controller would refuse anyway. */
export function challengeProblems(domains: string[], challenges: CertificateChallenge[]): string[] {
  const out: string[] = [];
  for (const d of domains) {
    const c = challenges.find((x) => x.domain === d);
    if (isWildcard(d) && c?.type !== "dns-01") out.push(`${d}: wildcards need DNS-01.`);
    if (c?.type === "dns-01" && !c.dns_provider_id) out.push(`${d}: pick a DNS provider for DNS-01.`);
  }
  return out;
}

export const statusTone: Record<CheckStatus, string> = { ok: "good", warning: "warn", blocking: "bad" };
export const statusText: Record<CheckStatus, string> = { ok: "Ready", warning: "Check", blocking: "Blocked" };

export const challengeLabel: Record<ChallengeType, string> = { "http-01": "HTTP-01 (edges, port 80)", "dns-01": "DNS-01 (DNS provider)" };

/** Credential field labels and input types for the provider form. */
export const credentialFieldInfo: Record<string, { label: string; secret: boolean; multiline?: boolean }> = {
  api_token: { label: "API token", secret: true },
  access_key_id: { label: "Access key ID", secret: false },
  secret_access_key: { label: "Secret access key", secret: true },
  session_token: { label: "Session token (optional)", secret: true },
  tenant_id: { label: "Tenant (directory) ID", secret: false },
  client_id: { label: "Client (application) ID", secret: false },
  client_secret: { label: "Client secret", secret: true },
  service_account_json: { label: "Service account JSON key", secret: true, multiline: true },
  tsig_secret: { label: "TSIG secret (base64)", secret: true },
};

export const settingLabel: Record<keyof DnsProviderSettings, string> = {
  hosted_zone_id: "Hosted zone ID (optional)",
  subscription_id: "Subscription ID",
  resource_group: "Resource group",
  project: "Project (optional)",
  server: "Primary nameserver (host:port)",
  tsig_key_name: "TSIG key name",
  tsig_algorithm: "TSIG algorithm",
};

/** Optional credential fields (not required to store). */
export const optionalCredentialFields = new Set(["session_token"]);

/** A hosted domain as the provider form needs it (api/v1 DNSDomain). */
export interface HostedDomain {
  id: string;
  name: string;
  display_name?: string;
  backend: string;
  record_sets?: number;
}

/**
 * Whether a kind stores its API secret as a credential. Kind eridian has
 * no credential_kind and no credential_fields: the provider is created
 * with auth_ref "" and nothing is stored first.
 */
export function needsCredential(info: Pick<DnsKindInfo, "credential_kind" | "credential_fields"> | undefined): boolean {
  return !!info && (!!info.credential_kind || (info.credential_fields ?? []).length > 0);
}

/** The provider form's inputs that decide whether it can be submitted. */
export interface ProviderFormInput {
  name: string;
  zones: readonly string[];
  settings: DnsProviderSettings;
  /** keep: an edit that leaves the provider's stored credential alone. */
  mode: "keep" | "new" | "stored";
  stored: string;
  secret: Record<string, string>;
  password: string;
}

/** The provider form can be submitted: name, zones, required settings and, for kinds with a credential, a stored one or a new secret plus your password. */
export function providerFormReady(info: DnsKindInfo | undefined, f: ProviderFormInput): boolean {
  if (!info || !f.name.trim() || f.zones.length === 0) return false;
  if ((info.required_settings ?? []).some((s) => !f.settings[s]?.trim())) return false;
  if (!needsCredential(info)) return true;
  if (f.mode === "keep") return true;
  if (f.mode === "stored") return !!f.stored;
  const missing = (info.credential_fields ?? []).some((k) => !optionalCredentialFields.has(k) && !f.secret[k]?.trim());
  return !missing && !!f.password;
}

/** Hosted domains as combobox options: the Unicode name shown, the ASCII name stored as the zone. */
export function hostedZoneOptions(domains: readonly HostedDomain[]): { value: string; label: string; hint: string }[] {
  return domains
    .filter((d) => d.backend === "eridian")
    .map((d) => ({ value: d.name, label: d.display_name || d.name, hint: d.display_name ? `${d.name} · ${d.id}` : d.id }))
    .sort((a, b) => a.label.localeCompare(b.label));
}
