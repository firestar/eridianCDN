// Stored credentials API (v25, internal/secrets): generic typed entries
// whose secret data is write-only. Cloud accounts are the first consumer
// (kinds cloud.aws|azure|gcp); SMTP, ACME, remote enroll, bucket origins and
// MCP can use the same client later. Create and rotate need the user's
// current password (and an MFA code when enabled).

import { api } from "../api/client";
import type { Page } from "../api/types";

export const CredentialSchemas = {
  entry: "eridian.stored_credential/v1",
  request: "eridian.stored_credential_request/v1",
  rotation: "eridian.stored_credential_rotation/v1",
  test: "eridian.stored_credential_test/v1",
  check: "eridian.credential_check/v1",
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
  used_by: number;
}

export interface CredentialCheck {
  schema: string;
  checked_at: string;
  ok: boolean;
  account?: string;
  missing?: string[];
  error_code?: string;
  error?: string;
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
};
