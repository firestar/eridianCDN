// Console-entered cloud credentials (v25): per-provider setup guidance and
// the form → stored-credential data mapping (kinds cloud.aws|azure|gcp). The
// secret is sent once (test, save, rotate) and never comes back from the
// API; the console drops it from memory after a save.

import type { CloudSecretData } from "./api";

export type SecretProvider = "aws" | "azure" | "gcp";

export const SECRET_PROVIDERS: SecretProvider[] = ["aws", "azure", "gcp"];

export function isSecretProvider(p: string): p is SecretProvider {
  return (SECRET_PROVIDERS as string[]).includes(p);
}

// Setup guides live in ./guides, one module per provider (v28).
export { GUIDES, type CopyBlock, type ProviderGuide } from "./guides";

/** Form state for every provider (only the selected provider's fields are sent). */
export interface SecretForm {
  awsKeyId: string;
  awsSecret: string;
  awsSession: string;
  azureTenant: string;
  azureClient: string;
  azureSecret: string;
  azureSubscription: string;
  azureGroup: string;
  azureSshKey: string;
  /** OS disk type (disk_sku); "" = default Premium_LRS. */
  azureDiskSku: "" | AzureDiskSku;
  /** Public IPv4 per server (public_ip, default on). */
  azurePublicIp: boolean;
  gcpKey: string;
  places: string;
}

export const emptySecretForm = (): SecretForm => ({
  awsKeyId: "",
  awsSecret: "",
  awsSession: "",
  azureTenant: "",
  azureClient: "",
  azureSecret: "",
  azureSubscription: "",
  azureGroup: "",
  azureSshKey: "",
  azureDiskSku: "",
  azurePublicIp: true,
  gcpKey: "",
  places: "",
});

/** Secret inputs per provider: cleared after a save attempt, re-entered by the user. */
export const SECRET_FIELDS: Record<SecretProvider, (keyof SecretForm)[]> = {
  aws: ["awsSecret", "awsSession"],
  azure: ["azureSecret"],
  gcp: ["gcpKey"],
};

/** The form with every secret wiped and the non-secret fields kept. */
export function withoutSecrets(f: SecretForm): SecretForm {
  return { ...f, awsSecret: "", awsSession: "", azureSecret: "", gcpKey: "" };
}
/** Label of the optional region/location/zone limit per provider. */
export const placesLabel: Record<SecretProvider, string> = {
  aws: "Regions (optional)",
  azure: "Locations (optional)",
  gcp: "Zones (optional)",
};

/** Azure OS disk types (api/v1 AzureDiskSKUs); Premium_LRS is the default. */
export type AzureDiskSku = "Premium_LRS" | "StandardSSD_LRS" | "Standard_LRS";
export const AZURE_DISK_SKUS: { value: AzureDiskSku; label: string }[] = [
  { value: "Premium_LRS", label: "Premium SSD (default)" },
  { value: "StandardSSD_LRS", label: "Standard SSD" },
  { value: "Standard_LRS", label: "Standard HDD" },
];
/** Azure VM size names (api/v1 azureVMSizeRe; adapter vmSizeRe). */
export const AZURE_VM_SIZE = /^(Standard|Basic)_[A-Za-z0-9_-]{1,60}$/;

const GUID = /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$/;
const PLACE = /^[a-z][a-z0-9-]{1,39}$/;
/** Azure location names: the Azure adapter's locationRe (internal/cloud/azure; api/v1 azureLocationRe), no hyphens. */
export const AZURE_LOCATION = /^[a-z][a-z0-9]{2,39}$/;
/** Tenant domain after lowercasing (api/v1 azureTenantRe). */
const TENANT_DOMAIN = /^[a-z0-9][a-z0-9.-]{1,250}\.[a-z]{2,}$/;
/** One OpenSSH public key line (api/v1 sshKeyTypeRe). */
const SSH_KEY = /^(ssh-(rsa|ed25519|dss)|ecdsa-sha2-nistp(256|384|521)|sk-(ssh-ed25519|ecdsa-sha2-nistp256)@openssh\.com) [A-Za-z0-9+/]+=*( .*)?$/;
/** AWS region names: the AWS adapter's RegionPattern (internal/cloud/aws, TestRegionPatternMatchesConsole). */
export const AWS_REGION = /^[a-z]{2}(-[a-z]+)+-[0-9]$/;
/** Placeholder/hint for the AWS access key ID: IAM user keys start AKIA, temporary keys ASIA. */
/** Compute Engine zone names (internal/cloud/gcp zoneRe): us-central1-a; a region such as us-central1 is not a zone. */
export const GCP_ZONE = /^[a-z]+-[a-z]+[0-9]+-[a-z]$/;
export const AWS_KEY_HINT = "AKIA… (IAM user) or ASIA… (temporary)";

export function parsePlaces(s: string): string[] {
  return s
    .split(/[\s,]+/)
    .map((x) => x.trim())
    .filter(Boolean);
}

export type SecretErrors = Partial<Record<keyof SecretForm, string>>;

/**
 * Builds the stored-credential data for kind cloud.<provider> from the form,
 * mirroring the server's shape checks so mistakes show before anything is
 * sent. Messages never echo values.
 */
export function buildSecret(provider: SecretProvider, f: SecretForm): { data?: CloudSecretData; errors: SecretErrors } {
  const errors: SecretErrors = {};
  const places = parsePlaces(f.places);
  if (provider === "aws") {
    if (places.some((p) => !AWS_REGION.test(p))) errors.places = "Use AWS region names such as us-east-1 or eu-central-1.";
  } else if (provider === "gcp") {
    if (places.some((p) => !GCP_ZONE.test(p))) errors.places = "Use zone names such as us-central1-a (us-central1 is a region, not a zone).";
  } else if (provider === "azure") {
    if (places.some((p) => !AZURE_LOCATION.test(p)))
      errors.places = "Azure location names are lowercase letters and digits without hyphens, such as westeurope or eastus2.";
  } else if (places.some((p) => !PLACE.test(p))) errors.places = "Use provider names such as us-east-1, westeurope or us-central1-a.";
  if (provider === "aws") {
    const id = f.awsKeyId.trim();
    const secret = f.awsSecret.trim();
    if (!/^[A-Z0-9]{16,128}$/.test(id))
      errors.awsKeyId = "16–128 uppercase letters and digits (AKIA… for an IAM user, ASIA… for temporary keys with a session token).";
    if (secret.length < 16 || /\s/.test(secret)) errors.awsSecret = "Paste the secret access key (at least 16 characters, no spaces).";
    if (/\s/.test(f.awsSession.trim())) errors.awsSession = "The session token has no spaces.";
    if (Object.keys(errors).length) return { errors };
    const session = f.awsSession.trim();
    return {
      errors,
      data: { access_key_id: id, secret_access_key: secret, ...(session ? { session_token: session } : {}), ...(places.length ? { regions: places } : {}) },
    };
  }
  if (provider === "azure") {
    // Domains are case-insensitive: Contoso.onmicrosoft.com works too.
    const tenant = f.azureTenant.trim().toLowerCase();
    const client = f.azureClient.trim();
    const sub = f.azureSubscription.trim();
    const group = f.azureGroup.trim();
    const sshKey = f.azureSshKey.trim();
    if (!GUID.test(tenant) && !TENANT_DOMAIN.test(tenant)) errors.azureTenant = "Directory (tenant) ID GUID or domain.";
    if (!GUID.test(client)) errors.azureClient = "Application (client) ID GUID.";
    if (f.azureSecret.length < 8 || /[\r\n]/.test(f.azureSecret))
      errors.azureSecret = "Paste the client secret's Value (at least 8 characters), not its Secret ID.";
    else if (GUID.test(f.azureSecret.trim()))
      errors.azureSecret = "This looks like the Secret ID (a GUID). Paste the secret's Value instead; it is shown once when the secret is added.";
    if (sub && !GUID.test(sub)) errors.azureSubscription = "Subscription ID GUID, or leave empty.";
    if (!/^[A-Za-z0-9._()-]{0,89}[A-Za-z0-9_()-]$/.test(group)) errors.azureGroup = "Name of an existing resource group.";
    if (sshKey && (/[\r\n]/.test(sshKey) || !SSH_KEY.test(sshKey))) errors.azureSshKey = "One OpenSSH public key line, such as ssh-ed25519 AAAA… you@host.";
    const disk = f.azureDiskSku;
    if (disk && !AZURE_DISK_SKUS.some((d) => d.value === disk)) errors.azureDiskSku = "Choose an OS disk type.";
    if (Object.keys(errors).length) return { errors };
    return {
      errors,
      data: {
        tenant_id: tenant,
        client_id: client,
        client_secret: f.azureSecret,
        resource_group: group,
        ...(sub ? { subscription_id: sub } : {}),
        ...(places.length ? { locations: places } : {}),
        ...(sshKey ? { ssh_public_key: sshKey } : {}),
        ...(disk ? { disk_sku: disk } : {}),
        ...(f.azurePublicIp ? {} : { public_ip: false }),
      },
    };
  }
  const key = f.gcpKey.trim();
  let parsed: Record<string, unknown> | null = null;
  try {
    const v: unknown = JSON.parse(key);
    parsed = v && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : null;
  } catch {
    parsed = null;
  }
  if (!parsed) errors.gcpKey = "Paste the whole JSON key file.";
  else if (parsed.type !== "service_account") errors.gcpKey = "This is not a service account key (type must be service_account).";
  else if (typeof parsed.client_email !== "string" || typeof parsed.project_id !== "string" || typeof parsed.private_key !== "string")
    errors.gcpKey = "The key file is missing client_email, project_id or private_key.";
  else if (key.length > 16 * 1024) errors.gcpKey = "The key file is larger than 16 KiB.";
  if (Object.keys(errors).length) return { errors };
  return { errors, data: { service_account_key: key, ...(places.length ? { zones: places } : {}) } };
}

/** Server field (data.<name>) → form field, per provider. */
export function formField(provider: SecretProvider, field: string | undefined): keyof SecretForm | undefined {
  if (!field?.startsWith("data.")) return undefined;
  const name = field.slice(5);
  const map: Record<SecretProvider, Record<string, keyof SecretForm>> = {
    aws: { access_key_id: "awsKeyId", secret_access_key: "awsSecret", session_token: "awsSession", regions: "places" },
    azure: {
      tenant_id: "azureTenant",
      client_id: "azureClient",
      client_secret: "azureSecret",
      subscription_id: "azureSubscription",
      resource_group: "azureGroup",
      ssh_public_key: "azureSshKey",
      locations: "places",
      disk_sku: "azureDiskSku",
      public_ip: "azurePublicIp",
    },
    gcp: { service_account_key: "gcpKey", zones: "places" },
  };
  return map[provider][name];
}

/** Non-secret summary of a GCP key for confirmation (project and account). */
export function gcpKeySummary(key: string): string {
  try {
    const v = JSON.parse(key) as { project_id?: unknown; client_email?: unknown };
    if (typeof v.project_id === "string" && typeof v.client_email === "string") return `${v.client_email} · project ${v.project_id}`;
  } catch {
    /* not JSON yet */
  }
  return "";
}
