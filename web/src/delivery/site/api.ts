// Managed DNS of a site service's domains (contract v51 sections 5.2 and 8.4).

import { api } from "../../api/client";
import type { ServiceDnsStatus } from "./model";

export const SiteSchemas = {
  status: "eridian.service_dns_status/v1",
  adopt: "eridian.zone_dns_adopt/v1",
} as const;

const enc = encodeURIComponent;

export const siteDns = {
  /** Per-record status of the service's domains (service.read). */
  status: (serviceId: string, signal?: AbortSignal) =>
    api.get<ServiceDnsStatus>(`/api/v1/services/${enc(serviceId)}/dns`, { schema: SiteSchemas.status, ...(signal ? { signal } : {}) }),
  /** Takes over one conflicting record: its values are replaced and Eridian keeps it from then on (service.edit). */
  async adopt(serviceId: string, name: string, type: string): Promise<ServiceDnsStatus> {
    return (
      await api.request<ServiceDnsStatus>("POST", `/api/v1/services/${enc(serviceId)}/dns/adopt`, {
        body: { schema: SiteSchemas.adopt, name, type },
        schema: SiteSchemas.status,
        timeoutMs: 60_000,
      })
    ).data;
  },
};
