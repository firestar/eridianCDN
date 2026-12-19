// Cloud accounts and provisioning API (cards 30, 34). Wire types mirror
// api/v1/cloud.go. An account names a credential_ref: either a file
// configured on the controller (controller.cloud.credentials) or a stored
// credential entered in the console (v25, generic /api/v1/credentials with
// kind cloud.aws|azure|gcp; see credentialsApi.ts), never returned by any API.

import { api } from "../api/client";
import type { DeliveryState, MembershipState, Page, Role, ShareRole } from "../api/types";

export const CloudSchemas = {
  provider: "eridian.cloud_provider/v1",
  account: "eridian.cloud_account/v1",
  accountRequest: "eridian.cloud_account_request/v1",
  catalog: "eridian.cloud_catalog/v1",
  provisionRequest: "eridian.cloud_provision_request/v1",
  estimate: "eridian.cloud_estimate/v1",
  provision: "eridian.cloud_provision/v1",
  server: "eridian.cloud_server/v1",
} as const;

export interface CloudProviderInfo {
  schema: string;
  provider: string;
  available: boolean;
  credential_refs: string[];
}

export type CredentialSource = "config" | "console";

/** Provider secret data for stored-credential kinds cloud.aws|azure|gcp (write-only; never returned). */
export interface AwsSecretData {
  access_key_id: string;
  secret_access_key: string;
  session_token?: string;
  regions?: string[];
}
export interface AzureSecretData {
  tenant_id: string;
  client_id: string;
  client_secret: string;
  subscription_id?: string;
  resource_group: string;
  locations?: string[];
}
export interface GcpSecretData {
  service_account_key: string;
  zones?: string[];
}
export type CloudSecretData = AwsSecretData | AzureSecretData | GcpSecretData;

/** Stored-credential kind of a provider (api/v1 CloudCredentialKind). */
export const credentialKind = (provider: string) => `cloud.${provider}`;

export type AccountStatus = "connected" | "error" | "disconnected";

export interface AccessCheck {
  checked_at: string;
  ok: boolean;
  provider_account?: string;
  missing?: string[];
  error_code?: string;
  error?: string;
}

export interface CloudAccount {
  schema: string;
  id: string;
  revision: number;
  provider: string;
  name: string;
  credential_ref: string;
  /** "config": controller.cloud.credentials; "console": entered in the console and stored on the controller. */
  credential_source?: CredentialSource;
  status: AccountStatus;
  last_check?: AccessCheck;
  dependent_servers: number;
  active_provisions: number;
  disconnected_at?: string;
  created_by: string;
  created_at: string;
  updated_at: string;
}

export interface CloudOption {
  id: string;
  name: string;
  regions?: string[];
  os?: string;
  arch?: string;
}

export interface CloudRegion {
  id: string;
  name: string;
}

export interface CloudSize {
  id: string;
  name: string;
  vcpu?: number;
  memory_mib?: number;
  arch?: string;
  os?: string;
  monthly_usd_micros: number;
  regions?: string[];
}

export interface CloudDiskTier {
  name: string;
  max_gib: number;
  monthly_usd_micros: number;
}

export interface CloudDisk {
  type: string;
  min_gib: number;
  max_gib: number;
  monthly_usd_micros_per_gib: number;
  tiers?: CloudDiskTier[];
}

export interface CloudCatalog {
  schema: string;
  account_id: string;
  provider: string;
  currency: string;
  regions: CloudRegion[];
  images: CloudOption[];
  sizes: CloudSize[];
  networks: CloudOption[];
  disk: CloudDisk;
}

export interface CloudPlacement {
  site_id?: string;
  group_ids?: string[];
}

export interface CloudShareAssignment {
  share_id: string;
  role: ShareRole;
  path: string;
}

export interface ProvisionRequest {
  account_id: string;
  region: string;
  image: string;
  size: string;
  network: string;
  disk_gib: number;
  quantity: number;
  name_prefix?: string;
  roles?: Role[];
  confirm_monthly_usd_micros?: number;
  idempotency_key?: string;
  max_attempts?: number;
  placement?: CloudPlacement;
  shares?: CloudShareAssignment[];
}

export interface CloudEstimate {
  schema: string;
  account_id: string;
  provider: string;
  currency: string;
  quantity: number;
  compute_usd_micros: number;
  disk_usd_micros: number;
  per_server_usd_micros: number;
  monthly_usd_micros: number;
  note?: string;
}

export type ProvisionState = "queued" | "running" | "awaiting_approval" | "completed" | "failed" | "canceled";
export type ServerState =
  | "pending"
  | "creating"
  | "booting"
  | "enrolled"
  | "approved"
  | "rejected"
  | "failed"
  | "deleting"
  | "deleted";

export interface CloudServer {
  schema?: string;
  provision_id?: string;
  index: number;
  name: string;
  generation?: number;
  state: ServerState;
  instance_id?: string;
  address?: string;
  invitation_id?: string;
  boot_started_at?: string;
  node_id?: string;
  fingerprint?: string;
  membership?: MembershipState;
  delivery?: DeliveryState;
  error_code?: string;
  error?: string;
  setup?: "" | "applied" | "failed";
  setup_error?: string;
}

export interface CloudProvision {
  schema: string;
  id: string;
  revision: number;
  account_id: string;
  provider: string;
  region: string;
  image: string;
  size: string;
  network: string;
  disk_gib: number;
  quantity: number;
  name_prefix: string;
  roles: Role[];
  placement?: CloudPlacement;
  shares?: CloudShareAssignment[];
  estimate: CloudEstimate;
  state: ProvisionState;
  step?: string;
  attempts: number;
  max_attempts: number;
  job_id?: string;
  cleanup?: "" | "pending" | "done" | "failed";
  cleanup_job_id?: string;
  servers: CloudServer[];
  idempotency_key?: string;
  error_code?: string;
  error?: string;
  created_by: string;
  created_at: string;
  updated_at: string;
}

const enc = encodeURIComponent;
const sig = (signal?: AbortSignal) => (signal ? { signal } : {});

async function accountOp(id: string, op: "check" | "disconnect" | "reconnect", revision: number): Promise<CloudAccount> {
  return (await api.request<CloudAccount>("POST", `/api/v1/cloud-accounts/${enc(id)}/${op}`, { ifMatch: revision, schema: CloudSchemas.account }))
    .data;
}

async function provisionOp(path: string, revision: number): Promise<CloudProvision> {
  return (await api.request<CloudProvision>("POST", path, { ifMatch: revision, schema: CloudSchemas.provision })).data;
}

export const cloud = {
  async providers(signal?: AbortSignal): Promise<CloudProviderInfo[]> {
    return (await api.get<Page<CloudProviderInfo>>("/api/v1/cloud-providers", sig(signal))).items;
  },
  async accounts(signal?: AbortSignal): Promise<CloudAccount[]> {
    return (await api.get<Page<CloudAccount>>("/api/v1/cloud-accounts", sig(signal))).items;
  },
  async connect(provider: string, name: string, credentialRef: string): Promise<CloudAccount> {
    return (
      await api.request<CloudAccount>("POST", "/api/v1/cloud-accounts", {
        body: { schema: CloudSchemas.accountRequest, provider, name, credential_ref: credentialRef },
        schema: CloudSchemas.account,
        timeoutMs: 90_000,
      })
    ).data;
  },
  check: (a: CloudAccount) => accountOp(a.id, "check", a.revision),
  disconnect: (a: CloudAccount) => accountOp(a.id, "disconnect", a.revision),
  reconnect: (a: CloudAccount) => accountOp(a.id, "reconnect", a.revision),
  async remove(a: CloudAccount): Promise<void> {
    await api.request("DELETE", `/api/v1/cloud-accounts/${enc(a.id)}`, { ifMatch: a.revision });
  },
  catalog: (id: string, signal?: AbortSignal) =>
    api.get<CloudCatalog>(`/api/v1/cloud-accounts/${enc(id)}/catalog`, { schema: CloudSchemas.catalog, timeoutMs: 90_000, ...sig(signal) }),
  async dependents(id: string, signal?: AbortSignal): Promise<CloudServer[]> {
    return (await api.get<Page<CloudServer>>(`/api/v1/cloud-accounts/${enc(id)}/dependents`, sig(signal))).items;
  },
  async estimate(req: ProvisionRequest, signal?: AbortSignal): Promise<CloudEstimate> {
    return (
      await api.request<CloudEstimate>("POST", "/api/v1/cloud-provisions/estimate", {
        body: { schema: CloudSchemas.provisionRequest, ...req },
        schema: CloudSchemas.estimate,
        timeoutMs: 90_000,
        ...sig(signal),
      })
    ).data;
  },
  /** 201 on create, 200 when the idempotency key replays an earlier request. */
  async create(req: ProvisionRequest): Promise<{ provision: CloudProvision; created: boolean }> {
    const r = await api.request<CloudProvision>("POST", "/api/v1/cloud-provisions", {
      body: { schema: CloudSchemas.provisionRequest, ...req },
      schema: CloudSchemas.provision,
      timeoutMs: 90_000,
    });
    return { provision: r.data, created: r.status === 201 };
  },
  async provisions(signal?: AbortSignal): Promise<CloudProvision[]> {
    const out: CloudProvision[] = [];
    let after: string | undefined;
    do {
      const p = await api.get<Page<CloudProvision>>("/api/v1/cloud-provisions", { query: { limit: 1000, after }, ...sig(signal) });
      out.push(...p.items);
      after = p.next_cursor || undefined;
    } while (after && out.length < 5000);
    return out;
  },
  provision: (id: string, signal?: AbortSignal) =>
    api.get<CloudProvision>(`/api/v1/cloud-provisions/${enc(id)}`, { schema: CloudSchemas.provision, ...sig(signal) }),
  cancel: (p: CloudProvision) => provisionOp(`/api/v1/cloud-provisions/${enc(p.id)}/cancel`, p.revision),
  retry: (p: CloudProvision) => provisionOp(`/api/v1/cloud-provisions/${enc(p.id)}/retry`, p.revision),
  removeServer: (p: CloudProvision, index: number) => provisionOp(`/api/v1/cloud-provisions/${enc(p.id)}/servers/${index}/remove`, p.revision),
};
