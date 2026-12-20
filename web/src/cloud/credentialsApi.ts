// Stored credentials API (v25, internal/secrets): generic typed entries
// whose secret data is write-only. Cloud accounts are the first consumer
// (kinds cloud.aws|azure|gcp); SMTP, ACME, remote enroll, bucket origins and
// MCP can use the same client later. Create and rotate need the user's
// current password (and an MFA code when enabled).

import { api } from "../api/client";
import type { Page } from "../api/types";
import type { AccessHelp } from "./api";

export const CredentialSchemas = {
  entry: "eridian.stored_credential/v1",
  request: "eridian.stored_credential_request/v1",
  rotation: "eridian.stored_credential_rotation/v1",
  test: "eridian.stored_credential_test/v1",
  check: "eridian.credential_check/v1",
  options: "eridian.credential_options/v1",
  optionsUpdate: "eridian.credential_options_update/v1",
} as const;

export interface StoredCredential {
  schema: string;
  id: string;
  revision: number;
  kind: string;
  name: string;
  created_by: string;
  created_at: string;
  rotated_at?: string;
  /** Last change of the non-secret options (v32). */
  options_updated_at?: string;
  used_by: number;
}

/**
 * Non-secret settings kept inside a stored credential (v32; GET/PATCH
 * /api/v1/credentials/{id}/options). Editing them needs neither the secret
 * nor a password: nothing secret passes.
 */
export interface CredentialOptions<T = Record<string, unknown>> {
  schema: string;
  id: string;
  kind: string;
  revision: number;
  options: T;
  options_updated_at?: string;
  changed?: string[];
}

/** cloud.azure options with defaults resolved (api/v1 CloudAzureOptions). */
export interface AzureOptions {
  tenant_id: string;
  client_id: string;
  subscription_id?: string;
  resource_group: string;
  locations: string[];
  vm_sizes: string[];
  disk_sku: "Premium_LRS" | "StandardSSD_LRS" | "Standard_LRS";
  public_ip: boolean;
  ssh_public_key?: string;
}

/** Fields an Azure options update may set (absent: unchanged). */
export type AzureOptionsPatch = Partial<Pick<AzureOptions, "locations" | "vm_sizes" | "disk_sku" | "public_ip" | "ssh_public_key">>;

export interface CredentialCheck {
  schema: string;
  checked_at: string;
  ok: boolean;
  account?: string;
  missing?: string[];
  /** Permissions the check could not confirm either way (v30); shown as unverified, never as passed. */
  unverified?: string[];
  error_code?: string;
  error?: string;
  /** Data field the failure is about, e.g. "data.regions" (v28). */
  field?: string;
  /** Per-item help for missing entries, e.g. a link that enables an API (v28). */
  help?: AccessHelp[];
}

/** Fresh re-authentication for create/rotate. */
export interface Reauth {
  password: string;
  code?: string;
}

const enc = encodeURIComponent;
const reauthBody = (r: Reauth) => ({ password: r.password, ...(r.code?.trim() ? { code: r.code.trim() } : {}) });

export const credentials = {
  async list(kind?: string): Promise<StoredCredential[]> {
    return (await api.get<Page<StoredCredential>>("/api/v1/credentials", kind ? { query: { kind } } : {})).items;
  },
  get: (id: string) => api.get<StoredCredential>(`/api/v1/credentials/${enc(id)}`, { schema: CredentialSchemas.entry }),
  /** Runs the kind's check on data; nothing is stored. */
  async test(kind: string, data: object): Promise<CredentialCheck> {
    return (
      await api.request<CredentialCheck>("POST", "/api/v1/credentials/test", {
        body: { schema: CredentialSchemas.test, kind, data },
        timeoutMs: 90_000,
      })
    ).data;
  },
  async create(kind: string, name: string, data: object, reauth: Reauth): Promise<StoredCredential> {
    return (
      await api.request<StoredCredential>("POST", "/api/v1/credentials", {
        body: { schema: CredentialSchemas.request, kind, name, data, ...reauthBody(reauth) },
        schema: CredentialSchemas.entry,
        timeoutMs: 90_000,
      })
    ).data;
  },
  async rotate(e: StoredCredential, data: object, reauth: Reauth): Promise<StoredCredential> {
    return (
      await api.request<StoredCredential>("POST", `/api/v1/credentials/${enc(e.id)}/rotate`, {
        body: { schema: CredentialSchemas.rotation, data, ...reauthBody(reauth) },
        ifMatch: e.revision,
        schema: CredentialSchemas.entry,
        timeoutMs: 90_000,
      })
    ).data;
  },
  async remove(e: StoredCredential): Promise<void> {
    await api.request("DELETE", `/api/v1/credentials/${enc(e.id)}`, { ifMatch: e.revision });
  },
  options: <T = Record<string, unknown>>(id: string) =>
    api.get<CredentialOptions<T>>(`/api/v1/credentials/${enc(id)}/options`, { schema: CredentialSchemas.options }),
  /** Merges non-secret options (If-Match: the entry's revision). */
  async updateOptions<T = Record<string, unknown>>(o: CredentialOptions<T>, patch: object): Promise<CredentialOptions<T>> {
    return (
      await api.request<CredentialOptions<T>>("PATCH", `/api/v1/credentials/${enc(o.id)}/options`, {
        body: { schema: CredentialSchemas.optionsUpdate, options: patch },
        ifMatch: o.revision,
        schema: CredentialSchemas.options,
      })
    ).data;
  },
};
