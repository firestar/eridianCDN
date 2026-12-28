// DNS API calls (contract v48 section 8.1 plus the answers check of card D6;
// v50: automatic nameserver names, section 22).

import { api, isApiError } from "../api/client";
import { agentApi, AgentSchemas, type AgentSettings } from "../servers/agentSettings";
import { NAMESERVER_DOMAIN_KEY, nameserverRenames, needsNameserverConfirm, settingsApi, type JsonValue, type NameserverRenames } from "../settings/api";
import {
  DnsSchemas,
  type DnsAnswerCheck,
  type DnsChangePreview,
  type DnsChangeResult,
  type DnsChangeSet,
  type DnsDelegation,
  type DnsDomain,
  type DnsDomainRequest,
  type DnsDomainStatus,
  type DnsHistoryEntry,
  type DnsImportRequest,
  type DnsMoveCheck,
  type DnsNameserverList,
  type DnsRecordList,
  type Page,
  type RecordType,
} from "./types";

const enc = encodeURIComponent;
const sig = (signal?: AbortSignal) => (signal ? { signal } : {});
const base = (id: string) => `/api/v1/dns/domains/${enc(id)}`;

/** Every domain (pages of 200; the cluster holds at most 1000). */
async function domains(signal?: AbortSignal): Promise<DnsDomain[]> {
  const out: DnsDomain[] = [];
  let cursor: string | undefined;
  for (let i = 0; i < 20; i++) {
    const p = await api.get<Page<DnsDomain>>("/api/v1/dns/domains", { query: { limit: 200, cursor }, ...sig(signal) });
    out.push(...(p.items ?? []));
    if (!p.next_cursor) break;
    cursor = p.next_cursor;
  }
  return out;
}

export const dnsApi = {
  domains,
  domain: (id: string, signal?: AbortSignal) => api.get<DnsDomain>(base(id), { schema: DnsSchemas.domain, ...sig(signal) }),
  async create(req: DnsDomainRequest): Promise<DnsDomain> {
    return (await api.request<DnsDomain>("POST", "/api/v1/dns/domains", { body: { schema: DnsSchemas.domainRequest, ...req }, schema: DnsSchemas.domain })).data;
  },
  async update(d: DnsDomain, req: DnsDomainRequest): Promise<DnsDomain> {
    return (
      await api.request<DnsDomain>("PUT", base(d.id), { body: { schema: DnsSchemas.domainRequest, ...req }, ifMatch: d.revision, schema: DnsSchemas.domain })
    ).data;
  },
  async remove(d: DnsDomain): Promise<void> {
    await api.request<unknown>("DELETE", base(d.id), { ifMatch: d.revision });
  },
  records: (id: string, signal?: AbortSignal) =>
    api.get<DnsRecordList>(`${base(id)}/records`, { schema: DnsSchemas.recordList, timeoutMs: 45_000, ...sig(signal) }),
  async preview(id: string, cs: Omit<DnsChangeSet, "schema">, signal?: AbortSignal): Promise<DnsChangePreview> {
    return (
      await api.request<DnsChangePreview>("POST", `${base(id)}/changes/preview`, {
        body: { schema: DnsSchemas.changeSet, ...cs },
        schema: DnsSchemas.preview,
        timeoutMs: 60_000,
        ...sig(signal),
      })
    ).data;
  },
  async apply(id: string, cs: Omit<DnsChangeSet, "schema">): Promise<DnsChangeResult> {
    return (
      await api.request<DnsChangeResult>("POST", `${base(id)}/changes`, { body: { schema: DnsSchemas.changeSet, ...cs }, schema: DnsSchemas.result, timeoutMs: 120_000 })
    ).data;
  },
  history: (id: string, cursor?: string, signal?: AbortSignal) =>
    api.get<Page<DnsHistoryEntry>>(`${base(id)}/history`, { query: { limit: 50, cursor }, ...sig(signal) }),
  async undo(id: string, seq: number): Promise<DnsChangePreview> {
    return (await api.request<DnsChangePreview>("POST", `${base(id)}/history/${seq}/undo`, { schema: DnsSchemas.preview })).data;
  },
  async importPreview(id: string, req: DnsImportRequest): Promise<DnsChangePreview> {
    return (
      await api.request<DnsChangePreview>("POST", `${base(id)}/import`, { body: { schema: DnsSchemas.importRequest, ...req }, schema: DnsSchemas.preview, timeoutMs: 120_000 })
    ).data;
  },
  /** URL of the zone file download (session cookie; answers text/dns). */
  zoneFileUrl: (id: string) => api.url(`${base(id)}/zonefile`),
  delegation: (id: string, signal?: AbortSignal) => api.get<DnsDelegation>(`${base(id)}/delegation`, { schema: DnsSchemas.delegation, ...sig(signal) }),
  async checkDelegation(id: string): Promise<DnsDelegation> {
    return (await api.request<DnsDelegation>("POST", `${base(id)}/delegation/check`, { schema: DnsSchemas.delegation, timeoutMs: 45_000 })).data;
  },
  async moveCheck(id: string, names: string[] = []): Promise<DnsMoveCheck> {
    const q = names.length ? "?" + names.map((n) => `name=${enc(n)}`).join("&") : "";
    return (await api.request<DnsMoveCheck>("POST", `${base(id)}/move-check${q}`, { schema: DnsSchemas.moveCheck, timeoutMs: 75_000 })).data;
  },
  status: (id: string, signal?: AbortSignal) => api.get<DnsDomainStatus>(`${base(id)}/status`, { schema: DnsSchemas.status, ...sig(signal) }),
  answers: (id: string, name: string, type: RecordType, signal?: AbortSignal) =>
    api.get<DnsAnswerCheck>(`${base(id)}/answers`, { query: { name, type }, schema: DnsSchemas.answers, timeoutMs: 30_000, ...sig(signal) }),
  nameservers: (signal?: AbortSignal) => api.get<DnsNameserverList>("/api/v1/dns/nameservers", { schema: DnsSchemas.nameservers, ...sig(signal) }),
  /** Replaces the records found at a server's nameserver name with its addresses (v50); answers the list. */
  async takeOver(nodeId: string): Promise<DnsNameserverList> {
    return (await api.request<DnsNameserverList>("POST", `/api/v1/dns/nameservers/${enc(nodeId)}/take-over`, { schema: DnsSchemas.nameservers, timeoutMs: 60_000 })).data;
  },
};

/** A nameserver domain choice, as the controller checked it. */
export interface NameserverDomainCheck {
  /** The chosen domain ID ("" = none). */
  domainId: string;
  /** The full cluster document to store and the revision it was checked against. */
  values: Record<string, JsonValue>;
  revision: number;
  /** Problems that stop the save. */
  errors: string[];
  /** false: the setting already has this value. */
  changed: boolean;
}

/**
 * Checks a nameserver domain choice (cluster setting dns.nameserver_domain)
 * against the latest cluster settings: every other value is carried over,
 * since a save replaces the whole document. The check's warning is not used:
 * it counts every numbered server, also those whose typed name stays, so it
 * says nothing about whether the save needs a confirmation.
 */
export async function checkNameserverDomain(domainId: string): Promise<NameserverDomainCheck> {
  const cur = await settingsApi.cluster();
  const values: Record<string, JsonValue> = { ...cur.current.values };
  if (domainId) values[NAMESERVER_DOMAIN_KEY] = domainId;
  else delete values[NAMESERVER_DOMAIN_KEY];
  const v = await settingsApi.validate(values, "");
  return {
    domainId,
    values,
    revision: v.base_revision,
    errors: (v.errors ?? []).map((e) => e.message),
    changed: (v.changes ?? []).some((c) => c.key === NAMESERVER_DOMAIN_KEY),
  };
}

export type NameserverDomainSave = { state: "saved" } | { state: "confirm"; message: string; renames: NameserverRenames } | { state: "conflict" };

/**
 * Stores a checked nameserver domain choice. "confirm": the controller
 * refused (422) because the change renames or un-names nameservers; renames
 * lists them: show it, then repeat with confirmed. "conflict": the settings
 * changed in between: check again.
 */
export async function saveNameserverDomain(check: NameserverDomainCheck, confirmed: boolean): Promise<NameserverDomainSave> {
  try {
    await settingsApi.apply(check.revision, check.values, "", undefined, { confirmNameserver: confirmed });
    return { state: "saved" };
  } catch (e) {
    if (isApiError(e) && !confirmed && needsNameserverConfirm(e)) return { state: "confirm", message: e.message, renames: nameserverRenames(e.details) };
    if (isApiError(e) && (e.code === "revision_mismatch" || e.code === "conflict")) return { state: "conflict" };
    throw e;
  }
}

export interface NameserverSettings {
  enabled?: boolean;
  public_name?: string;
  listen?: string;
}

/**
 * Writes a server's own nameserver settings (node settings record of the
 * server; other values are kept). Unset fields inherit. confirm passes the
 * guard that refuses switching off a server assigned to a domain.
 */
export async function setServerNameserver(nodeId: string, s: NameserverSettings, confirm = false): Promise<void> {
  const cur = await agentApi.node(nodeId);
  const rec: AgentSettings = cur.override;
  const values: Record<string, unknown> = { ...(rec.values ?? {}) };
  const put = (k: string, v: unknown) => {
    if (v === undefined || v === "") delete values[k];
    else values[k] = v;
  };
  put("nameserver.enabled", s.enabled);
  put("nameserver.public_name", s.public_name?.trim());
  put("nameserver.listen", s.listen?.trim());
  const body: Record<string, unknown> = { schema: AgentSchemas.settings };
  for (const f of ["transfer_cap_mib_per_second", "report_interval_seconds", "scan_interval_minutes", "defaults_group_id"] as const) {
    if (rec[f] !== undefined && rec[f] !== "") body[f] = rec[f];
  }
  if (Object.keys(values).length) body["values"] = values;
  await api.request<unknown>("PUT", `/api/v1/nodes/${enc(nodeId)}/agent-settings`, {
    body,
    ...(rec.revision > 0 ? { ifMatch: rec.revision } : {}),
    ...(confirm ? { query: { confirm_nameserver: "true" } } : {}),
    schema: AgentSchemas.node,
  });
}
