// Console-entered cloud credentials (v25; v49 every provider of the
// registry): the form → stored-credential data mapping (kind
// cloud.<provider>). The secret is sent once (test, save, rotate) and never
// comes back from the API; the console drops it from memory after a save.
// Which form a provider uses comes from the registry (providers.ts).

import type { CloudSecretData } from "./api";
import { OVH_SUBSIDIARIES, ovhAuthURL, providerMeta, SECRET_PROVIDERS, type SecretShape } from "./providers";

/** A provider ID with a console credential form (see providers.ts). */
export type SecretProvider = string;

export { SECRET_PROVIDERS };

export function isSecretProvider(p: string): p is SecretProvider {
  return SECRET_PROVIDERS.includes(p);
}

/** The credential form a provider uses (undefined: none, e.g. the fixtures' fake). */
export const secretShape = (p: string): SecretShape | undefined => providerMeta(p).secret;

// Setup guides live in ./guides, one module per provider (v28).
export { GUIDES, guideFor, type CopyBlock, type ProviderGuide } from "./guides";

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
  /** v49 token providers: the API token. */
  apiToken: string;
  /** v49 OVHcloud OpenStack user. */
  ovhUser: string;
  ovhPassword: string;
  ovhProject: string;
  /** OVHcloud subsidiary (account country; api/v1 OVHSubsidiaries): sent as data.subsidiary (price catalog) and picks the Keystone endpoint. */
  ovhSubsidiary: string;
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
  apiToken: "",
  ovhUser: "",
  ovhPassword: "",
  ovhProject: "",
  ovhSubsidiary: "FR",
});

const SHAPE_SECRETS: Record<SecretShape, (keyof SecretForm)[]> = {
  aws: ["awsSecret", "awsSession"],
  azure: ["azureSecret"],
  gcp: ["gcpKey"],
  token: ["apiToken"],
  ovh: ["ovhPassword"],
};

/** Secret inputs of a provider: cleared after a save attempt, re-entered by the user. */
export const secretFields = (p: string): (keyof SecretForm)[] => SHAPE_SECRETS[secretShape(p) ?? "token"];

/** Secret inputs per provider (kept for callers of the 1.3.0 map). */
export const SECRET_FIELDS: Record<string, (keyof SecretForm)[]> = Object.fromEntries(SECRET_PROVIDERS.map((p) => [p, secretFields(p)]));

/** The form with every secret wiped and the non-secret fields kept. */
export function withoutSecrets(f: SecretForm): SecretForm {
  return { ...f, awsSecret: "", awsSession: "", azureSecret: "", gcpKey: "", apiToken: "", ovhPassword: "" };
}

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
/** Tenant domain after lowercasing (api/v1 azureTenantRe). */
const TENANT_DOMAIN = /^[a-z0-9][a-z0-9.-]{1,250}\.[a-z]{2,}$/;
/** One OpenSSH public key line (api/v1 sshKeyTypeRe). */
const SSH_KEY = /^(ssh-(rsa|ed25519|dss)|ecdsa-sha2-nistp(256|384|521)|sk-(ssh-ed25519|ecdsa-sha2-nistp256)@openssh\.com) [A-Za-z0-9+/]+=*( .*)?$/;
/** Placeholder/hint for the AWS access key ID: IAM user keys start AKIA, temporary keys ASIA. */
export const AWS_KEY_HINT = "AKIA… (IAM user) or ASIA… (temporary)";

export type SecretErrors = Partial<Record<keyof SecretForm, string>>;

/**
 * Builds the stored-credential data for kind cloud.<provider> from the form,
 * mirroring the server's shape checks so mistakes show before anything is
 * sent. Messages never echo values. No region, location or zone list is
 * sent: an account offers every one its provider has, limited only by the
 * account's Allowed regions setting.
 */
export function buildSecret(provider: SecretProvider, f: SecretForm): { data?: CloudSecretData; errors: SecretErrors } {
  const errors: SecretErrors = {};
  const shape = secretShape(provider);
  if (shape === "token") {
    const token = f.apiToken.trim();
    const fmt = providerMeta(provider).token;
    if (!token || token.length > 512 || /\s/.test(token)) errors.apiToken = "Paste the token (one value without spaces).";
    else if (fmt && !fmt.re.test(token)) errors.apiToken = fmt.problem;
    if (Object.keys(errors).length) return { errors };
    return { errors, data: { api_token: token } };
  }
  if (shape === "ovh") {
    const user = f.ovhUser.trim();
    const project = f.ovhProject.trim().toLowerCase();
    if (!/^user-[A-Za-z0-9]{6,64}$/.test(user)) errors.ovhUser = "The OpenStack user name (user-…) from Public Cloud > Users & Roles.";
    if (f.ovhPassword.length < 8 || f.ovhPassword.length > 256 || /[\r\n]/.test(f.ovhPassword)) errors.ovhPassword = "The OpenStack user's password: 8–256 characters on one line.";
    if (!/^[0-9a-f]{32}$/.test(project)) errors.ovhProject = "The Public Cloud project ID: 32 hex digits (shown under the project name).";
    if (!OVH_SUBSIDIARIES.some((s) => s.value === f.ovhSubsidiary)) errors.ovhSubsidiary = "Choose the country of your OVHcloud account.";
    if (Object.keys(errors).length) return { errors };
    const auth = ovhAuthURL(f.ovhSubsidiary);
    return {
      errors,
      data: { user_name: user, password: f.ovhPassword, project_id: project, ...(auth ? { auth_url: auth } : {}), subsidiary: f.ovhSubsidiary },
    };
  }
  if (shape === "aws") {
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
      data: { access_key_id: id, secret_access_key: secret, ...(session ? { session_token: session } : {}) },
    };
  }
  if (shape === "azure") {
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
  return { errors, data: { service_account_key: key } };
}

/** Server field (data.<name>) → form field, per credential form. */
const FIELD_MAP: Record<SecretShape, Record<string, keyof SecretForm>> = {
  aws: { access_key_id: "awsKeyId", secret_access_key: "awsSecret", session_token: "awsSession" },
  azure: {
    tenant_id: "azureTenant",
    client_id: "azureClient",
    client_secret: "azureSecret",
    subscription_id: "azureSubscription",
    resource_group: "azureGroup",
    ssh_public_key: "azureSshKey",
    disk_sku: "azureDiskSku",
    public_ip: "azurePublicIp",
  },
  gcp: { service_account_key: "gcpKey" },
  token: { api_token: "apiToken" },
  ovh: { user_name: "ovhUser", password: "ovhPassword", project_id: "ovhProject", auth_url: "ovhSubsidiary", subsidiary: "ovhSubsidiary" },
};

export function formField(provider: SecretProvider, field: string | undefined): keyof SecretForm | undefined {
  if (!field?.startsWith("data.")) return undefined;
  const shape = secretShape(provider);
  return shape ? FIELD_MAP[shape][field.slice(5)] : undefined;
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
