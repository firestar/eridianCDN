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
  regionList: "eridian.cloud_region_list/v1",
  regionCatalog: "eridian.cloud_region_catalog/v1",
  image: "eridian.cloud_image/v1",
  settings: "eridian.cloud_settings/v1",
  accountSettings: "eridian.cloud_account_settings/v1",
} as const;

export interface CloudProviderInfo {
  schema: string;
  provider: string;
  available: boolean;
  credential_refs: string[];
  /** v49: label, the provider's word for a region and what its adapter can do (absent from older controllers). */
  label?: string;
  region_word?: string;
  capabilities?: CloudProviderCaps;
}

/** api/v1 CloudProviderCaps (v49). */
export interface CloudProviderCaps {
  windows: boolean;
  host_key: "console_output" | "generated" | "first_use" | string;
  included_disk?: boolean;
  included_traffic?: boolean;
  currency: string;
  firewall_kind?: string;
  firewall_lifetime?: string;
  credential_options?: boolean;
}

export type ReadinessStatus = "ok" | "warning" | "blocking";

export interface ReadinessCheck {
  id: string;
  status: ReadinessStatus;
  title: string;
  detail?: string;
  fix?: string;
  config_key?: string;
  setting_key?: string;
  doc?: string;
}

/** Where the controller's outbound connections come from (v37, card PD2). */
export interface CloudEgress {
  addresses: string[];
  source: "setting" | "detected" | "none";
  detected?: string;
  detected_at?: string;
  probe_url?: string;
  error?: string;
}

/**
 * Controller readiness for provisioning (eridian.cloud_readiness/v1; reworked v37, card PD2).
 * The controller dials new servers (SSH/WinRM + control listener); nothing connects to it.
 */
export interface CloudReadiness {
  schema: string;
  ready: boolean;
  egress: CloudEgress;
  control_port: number;
  packages: { os: string; arch: string; format: string; available: boolean; state?: string; source?: string; url?: string; sha256?: string; detail?: string }[];
  checks: ReadinessCheck[];
}

export interface CloudProviderPage {
  items: CloudProviderInfo[];
  readiness?: CloudReadiness;
}

/** Per-item help for a missing permission (v28). */
export interface AccessHelp {
  item: string;
  text: string;
  url?: string;
}

export type CredentialSource = "config" | "console";

/** Provider secret data for stored-credential kinds cloud.<provider> (write-only; never returned). */
export interface AwsSecretData {
  access_key_id: string;
  secret_access_key: string;
  session_token?: string;
}
export interface AzureSecretData {
  tenant_id: string;
  client_id: string;
  client_secret: string;
  subscription_id?: string;
  resource_group: string;
  /** Optional OpenSSH public key for the Linux administrator (card CS3). */
  ssh_public_key?: string;
  /** Legacy VM size list of older credentials; ignored and refused on save (use account settings allowed_sizes). */
  vm_sizes?: string[];
  /** OS disk type; omitted: Premium_LRS. */
  disk_sku?: "Premium_LRS" | "StandardSSD_LRS" | "Standard_LRS";
  /** false: servers get no public IPv4 (omitted: true). */
  public_ip?: boolean;
}
export interface GcpSecretData {
  service_account_key: string;
}
/** v49 token providers (Hetzner, DigitalOcean, Vultr, Linode). */
export interface TokenSecretData {
  api_token: string;
}
/** v49 OVHcloud OpenStack user; auth_url omitted = https://auth.cloud.ovh.net/v3. */
export interface OvhSecretData {
  user_name: string;
  password: string;
  project_id: string;
  auth_url?: string;
  /** B5: OVHcloud subsidiary ID (api/v1 OVHSubsidiaries); picks the public price catalog. US only with the US auth URL. */
  subsidiary?: string;
}
export type CloudSecretData = AwsSecretData | AzureSecretData | GcpSecretData | TokenSecretData | OvhSecretData;

/** Stored-credential kind of a provider (api/v1 CloudCredentialKind). */
export const credentialKind = (provider: string) => `cloud.${provider}`;

export type AccountStatus = "connected" | "error" | "disconnected";

export interface AccessCheck {
  checked_at: string;
  ok: boolean;
  provider_account?: string;
  missing?: string[];
  /** Permissions the provider check could not confirm either way (v30); they do not fail the check. */
  unverified?: string[];
  error_code?: string;
  error?: string;
  /** Credential data field the failure is about, e.g. "data.regions" (v28). */
  field?: string;
  help?: AccessHelp[];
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
  /** Optional allow-lists (v29; PUT /cloud-accounts/{id}/settings). */
  settings?: CloudAccountSettings;
  /** Allow-lists moved out of the credential (read-only; absent when none were found). */
  legacy_allow_lists?: CloudLegacyAllowLists;
  created_by: string;
  created_at: string;
  updated_at: string;
}

/** Image sources and disabled reasons (catalog v2). */
export type ImageSource = "official" | "account" | "shared" | "specific";
export type PriceState = "known" | "loading" | "unavailable";

export interface CloudOption {
  id: string;
  name: string;
  regions?: string[];
  os?: string;
  arch?: string;
  /** Image with Eridian preinstalled (needs no first-boot package; v28). */
  eridian?: boolean;
  /** v29 image metadata. */
  family?: string;
  source?: ImageSource;
  package_format?: "deb" | "rpm" | "msi" | string;
  publisher?: string;
  version?: string;
  /** Listed but not selectable; reason/detail say why (e.g. no_package). */
  disabled?: boolean;
  reason?: string;
  detail?: string;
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
  /** v29: provider instance type, family/series, GPUs, accelerator, price state. */
  type?: string;
  family?: string;
  gpus?: number;
  gpu_model?: string;
  accelerated?: boolean;
  price_state?: PriceState;
  disabled?: boolean;
  reason?: string;
  detail?: string;
  /** v49: boot disk that comes with the size (absent/0: priced by the region's disk). */
  included_disk_gib?: number;
  /** v49: monthly outbound traffic included (absent: unknown, never "none included"). */
  included_traffic_bytes?: number;
  /** v49: the provider's own price when it does not bill in USD; monthly_usd_micros is then converted at the controller's rate. */
  native_currency?: string;
  monthly_native_micros?: number;
  /** v49: no USD rate for native_currency: monthly_usd_micros is 0 and price_state unavailable. */
  currency_rate_missing?: boolean;
}

export interface CloudDiskTier {
  name: string;
  max_gib: number;
  monthly_usd_micros: number;
  monthly_native_micros?: number;
}

export interface CloudDisk {
  type: string;
  min_gib: number;
  max_gib: number;
  monthly_usd_micros_per_gib: number;
  tiers?: CloudDiskTier[];
  monthly_native_micros_per_gib?: number;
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
  native_currency?: string;
  currency_rate?: string;
  currency_rate_missing?: boolean;
}

// ---- catalog v2 (card CS6; api/v1/cloud_catalog.go) ----

export interface CloudRegionInfo {
  id: string;
  name: string;
  geography?: string;
  available: boolean;
  /** opt_in_required, not_allowed, restricted; no_network on an available region without a usable subnet (v30, Azure). */
  reason?: string;
  detail?: string;
}

export interface CloudRegionList {
  schema: string;
  account_id: string;
  provider: string;
  regions: CloudRegionInfo[];
  fetched_at: string;
}

export interface CatalogPage<T> {
  items: T[];
  total: number;
  next_cursor?: string;
}

export interface CatalogFacets {
  size_families: string[];
  image_families: string[];
  archs: string[];
  os: string[];
  max_vcpu: number;
  max_memory_mib: number;
  gpu: boolean;
  sizes: number;
  images: number;
  networks: number;
}

export interface CloudRegionCatalog {
  schema: string;
  account_id: string;
  provider: string;
  region: string;
  currency: string;
  disk: CloudDisk;
  /** v49: billing currency when not USD, the controller's USD rate for it, or that the rate is missing. */
  native_currency?: string;
  currency_rate?: string;
  currency_rate_missing?: boolean;
  prices: PriceState;
  prices_error?: string;
  sizes?: CatalogPage<CloudSize>;
  images?: CatalogPage<CloudOption>;
  networks?: CatalogPage<CloudOption>;
  facets: CatalogFacets;
  fetched_at: string;
}

export type CatalogList = "sizes" | "images" | "networks";

/** Server-side filters of GET …/catalog/regions/{region} (all optional). */
export interface CatalogQuery {
  list?: CatalogList;
  q?: string;
  arch?: string;
  os?: string;
  family?: string;
  source?: string;
  gpu?: boolean;
  vcpu_min?: number;
  vcpu_max?: number;
  memory_min_gib?: number;
  memory_max_gib?: number;
  price_max_usd?: number;
  cursor?: string;
  limit?: number;
}

export interface CloudImageResult {
  schema: string;
  region: string;
  image: CloudOption;
}

/** Controller-wide cloud settings (eridian.cloud_settings/v1). */
export interface CloudSettings {
  schema: string;
  revision: number;
  high_cost_threshold_usd_micros: number;
  catalog_ttl_seconds: number;
  price_ttl_seconds: number;
  /** USD per unit of each non-USD billing currency, e.g. { EUR: "1.08" } (v49). Absent on PUT keeps the stored rates; {} clears. */
  currency_rates?: Record<string, string>;
  updated_at?: string;
  updated_by?: string;
}

/** Per-account allow-lists (eridian.cloud_account_settings/v1). */
export interface CloudAccountSettings {
  schema?: string;
  allowed_regions?: string[];
  allowed_sizes?: string[];
}

/**
 * Allow-lists once kept in the account's credential (AWS regions/instance_types,
 * Azure locations/vm_sizes, GCP zones/machine_types). Size lists were moved once
 * into the account settings (ST2 gap). Neither list in a credential is read any
 * more: every region is offered unless allowed_regions limits it.
 */
export interface CloudLegacyAllowLists {
  migrated_at: string;
  regions?: string[];
  sizes?: string[];
  /** Settings filled from them (older controllers also copied allowed_regions). */
  copied?: ("allowed_regions" | "allowed_sizes")[];
  /** Settings left alone because the account already had its own list. */
  kept?: ("allowed_regions" | "allowed_sizes")[];
  /** When a copied allowed_regions list was reviewed once; regions_cleared: it was still the copy and was cleared. */
  regions_released_at?: string;
  regions_cleared?: boolean;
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
  /** Explicit confirmation of an estimate above the high-cost threshold (v29). */
  confirm_high_cost?: boolean;
  /** Repeats the estimate's currency_rate for providers billing in another currency (v49). */
  confirm_currency_rate?: string;
  idempotency_key?: string;
  max_attempts?: number;
  placement?: CloudPlacement;
  shares?: CloudShareAssignment[];
  /** manual (default) or auto: the controller approves with the fingerprint it verified (v37, card PD2). */
  approval?: "manual" | "auto";
  /** Open 80/443 to everyone on edge servers (ACME http-01; v37). */
  open_web?: boolean;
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
  /** Non-blocking problems, e.g. an unknown egress address or a network without public addresses (v28; v37). */
  warnings?: { code: string; message: string; field?: string }[];
  /** Above the controller's high-cost threshold: creating needs confirm_high_cost (v29). */
  high_cost?: boolean;
  high_cost_threshold_usd_micros?: number;
  /** Inbound firewall the servers get (v34, card CS7); absent when the adapter cannot plan it. */
  firewall?: CloudFirewallPlan;
  /** v49 budget clouds: disk that comes with the size, included traffic, the provider's own currency. */
  disk_gib?: number;
  disk_included?: boolean;
  included_traffic_bytes?: number;
  native_currency?: string;
  compute_native_micros?: number;
  disk_native_micros?: number;
  per_server_native_micros?: number;
  monthly_native_micros?: number;
  currency_rate?: string;
  currency_rate_missing?: boolean;
}

/** host_firewall (card B11): the server's own nftables rules; the provider filters nothing. */
export type CloudFirewallKind = "security_group" | "nsg" | "firewall_rule" | "cloud_firewall" | "host_firewall";
export type CloudFirewallAction = "create" | "reuse" | "unknown";

/** One inbound rule provisioning creates or reuses (api/v1/cloud_firewall.go). */
export interface CloudFirewallEntry {
  name: string;
  kind: CloudFirewallKind;
  rule?: string;
  action: CloudFirewallAction;
  protocol: string;
  ports: number[];
  sources: string[];
  /** Sources include the whole internet (0.0.0.0/0, ::/0 or *). */
  public?: boolean;
  roles?: Role[];
  scope?: string;
  targets?: string[];
  /** role (open to everyone), controller (SSH/WinRM + control listener from the egress address only) or web (v37). */
  purpose?: "role" | "controller" | "web";
  note?: string;
}

export interface CloudFirewallPlan {
  entries: CloudFirewallEntry[];
  note?: string;
  lifetime?: "kept" | "deleted_with_server";
  /** Card B11: every rule is in the server's own firewall (the provider filters nothing); warning says why that is weaker. */
  host_only?: boolean;
  warning?: string;
}

export type ProvisionState = "queued" | "running" | "awaiting_approval" | "completed" | "failed" | "canceled";
export type ServerState =
  | "pending"
  | "creating"
  | "booting"
  | "connecting"
  | "installing"
  | "enrolling"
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
  /** What the controller does with the server now (v37). */
  step?: string;
  /** ssh (Linux) or winrm (Windows): how the controller installs (v37). */
  transport?: "ssh" | "winrm";
  /** Pinned SSH host key / WinRM certificate and where it came from (v37). */
  host_key?: string;
  host_key_source?: "console_output" | "generated" | "first_use";
  /** One-time bootstrap credential: active, revoked or revoke_failed (v37). */
  bootstrap?: "active" | "revoked" | "revoke_failed";
  control_address?: string;
  reach_enrollment_id?: string;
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
  /** What the install opened in the server's own firewall: none, ufw, firewalld, windows; absent = installed before 1.4.0 (B9). */
  host_firewall?: string;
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
  approval?: "manual" | "auto";
  open_web?: boolean;
  placement?: CloudPlacement;
  shares?: CloudShareAssignment[];
  estimate: CloudEstimate;
  /** Inbound firewall plan reviewed at creation (v34). */
  firewall?: CloudFirewallPlan;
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
    return (await cloud.providersPage(signal)).items;
  },
  /** Providers plus the controller's provisioning readiness. */
  providersPage: (signal?: AbortSignal) => api.get<CloudProviderPage>("/api/v1/cloud-providers", sig(signal)),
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
  /** Catalog v2: every region the account sees (opt-in ones unavailable with a reason). */
  regions: (id: string, signal?: AbortSignal) =>
    api.get<CloudRegionList>(`/api/v1/cloud-accounts/${enc(id)}/catalog/regions`, { schema: CloudSchemas.regionList, timeoutMs: 90_000, ...sig(signal) }),
  /** Catalog v2: one region's sizes, images and networks, filtered and paged on the controller. */
  regionCatalog: (id: string, region: string, query: CatalogQuery = {}, signal?: AbortSignal) =>
    api.get<CloudRegionCatalog>(`/api/v1/cloud-accounts/${enc(id)}/catalog/regions/${enc(region)}`, {
      schema: CloudSchemas.regionCatalog,
      query: { ...query },
      timeoutMs: 90_000,
      ...sig(signal),
    }),
  /** Validates a specific image reference (AMI ID, URN, self-link) in region. */
  resolveImage: (id: string, region: string, ref: string, signal?: AbortSignal) =>
    api.get<CloudImageResult>(`/api/v1/cloud-accounts/${enc(id)}/catalog/regions/${enc(region)}/image`, {
      schema: CloudSchemas.image,
      query: { ref },
      timeoutMs: 90_000,
      ...sig(signal),
    }),
  settings: (signal?: AbortSignal) => api.get<CloudSettings>("/api/v1/cloud-settings", { schema: CloudSchemas.settings, ...sig(signal) }),
  async saveSettings(s: CloudSettings): Promise<CloudSettings> {
    const body = {
      schema: CloudSchemas.settings,
      revision: s.revision,
      high_cost_threshold_usd_micros: s.high_cost_threshold_usd_micros,
      catalog_ttl_seconds: s.catalog_ttl_seconds,
      price_ttl_seconds: s.price_ttl_seconds,
      // v49: absent keeps the stored rates; an object replaces them ({} clears).
      ...(s.currency_rates ? { currency_rates: s.currency_rates } : {}),
    };
    return (
      await api.request<CloudSettings>("PUT", "/api/v1/cloud-settings", {
        body,
        ...(s.revision ? { ifMatch: s.revision } : {}),
        schema: CloudSchemas.settings,
      })
    ).data;
  },
  async saveAccountSettings(a: CloudAccount, s: CloudAccountSettings): Promise<CloudAccount> {
    return (
      await api.request<CloudAccount>("PUT", `/api/v1/cloud-accounts/${enc(a.id)}/settings`, {
        body: { schema: CloudSchemas.accountSettings, allowed_regions: s.allowed_regions ?? [], allowed_sizes: s.allowed_sizes ?? [] },
        ifMatch: a.revision,
        schema: CloudSchemas.account,
      })
    ).data;
  },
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
