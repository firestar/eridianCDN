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

export interface ProviderGuide {
  /** What to create at the provider. */
  identity: string;
  steps: string[];
  /** Minimum permissions the access check looks for. */
  permissions: string[];
  note?: string;
}

export const GUIDES: Record<SecretProvider, ProviderGuide> = {
  aws: {
    identity: "an IAM user with an access key",
    steps: [
      "In the AWS console open IAM → Users → Create user (no console access).",
      "Attach a policy with the permissions below (a customer-managed policy limited to these actions).",
      "Open the user → Security credentials → Create access key → \"Application running outside AWS\".",
      "Copy the access key ID and secret access key; AWS shows the secret only once.",
    ],
    permissions: [
      "sts:GetCallerIdentity",
      "ec2:DescribeRegions",
      "ec2:DescribeImages",
      "ec2:DescribeInstanceTypes",
      "ec2:DescribeInstanceTypeOfferings",
      "ec2:DescribeSubnets",
      "ec2:DescribeInstances",
      "ec2:RunInstances",
      "ec2:CreateTags",
      "ec2:TerminateInstances",
      "pricing:GetProducts",
    ],
    note: "Temporary keys with a session token stop working when they expire; prefer a dedicated IAM user. Assuming a role is not supported yet.",
  },
  azure: {
    identity: "a service principal (app registration) with a client secret",
    steps: [
      "Create (or pick) the resource group servers will live in, for example eridian-nodes.",
      "In Microsoft Entra ID open App registrations → New registration; note the Application (client) ID and Directory (tenant) ID.",
      "Under Certificates & secrets add a client secret and copy its value (shown once).",
      "On the resource group assign the app a role with the permissions below (Virtual Machine Contributor plus Network Contributor covers them), and Reader on the subscription.",
    ],
    permissions: [
      "Microsoft.Resources/deployments/* on the resource group",
      "Microsoft.Compute/virtualMachines/*, disks/*, virtualMachines/extensions/*",
      "Microsoft.Network/networkInterfaces/*, publicIPAddresses/*",
      "Microsoft.Network/virtualNetworks/subnets/join/action on the subnet's network",
      "Read: Microsoft.Compute/skus, images, Microsoft.Network/virtualNetworks",
    ],
    note: "The subscription ID may be left empty when the principal sees exactly one enabled subscription.",
  },
  gcp: {
    identity: "a service account with a JSON key",
    steps: [
      "In the Google Cloud console enable the Compute Engine, Cloud Resource Manager and Cloud Billing APIs for the project.",
      "Open IAM & Admin → Service accounts → Create service account.",
      "Grant it Compute Instance Admin (v1) and Compute Network User on the project, or a custom role with the permissions below.",
      "Open the account → Keys → Add key → Create new key → JSON, and paste the whole downloaded file here.",
    ],
    permissions: [
      "compute.projects.get, zones.list, machineTypes.list",
      "compute.images.list|get|useReadOnly",
      "compute.subnetworks.list|use|useExternalIp",
      "compute.instances.create|get|delete|setMetadata|setLabels",
      "compute.disks.create|setLabels, compute.zoneOperations.get",
    ],
    note: "Delete the downloaded key file after saving; the controller keeps its own copy.",
  },
};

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
  gcpKey: "",
  places: "",
});

/** Label of the optional region/location/zone limit per provider. */
export const placesLabel: Record<SecretProvider, string> = {
  aws: "Regions (optional)",
  azure: "Locations (optional)",
  gcp: "Zones (optional)",
};

const GUID = /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$/;
const PLACE = /^[a-z][a-z0-9-]{1,39}$/;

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
  if (places.some((p) => !PLACE.test(p))) errors.places = "Use provider names such as us-east-1, westeurope or us-central1-a.";
  if (provider === "aws") {
    const id = f.awsKeyId.trim();
    const secret = f.awsSecret.trim();
    if (!/^[A-Z0-9]{16,128}$/.test(id)) errors.awsKeyId = "16–128 uppercase letters and digits (starts with AKIA).";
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
    const tenant = f.azureTenant.trim();
    const client = f.azureClient.trim();
    const sub = f.azureSubscription.trim();
    const group = f.azureGroup.trim();
    if (!GUID.test(tenant) && !/^[a-z0-9][a-z0-9.-]{1,250}\.[a-z]{2,}$/.test(tenant)) errors.azureTenant = "Directory (tenant) ID GUID or domain.";
    if (!GUID.test(client)) errors.azureClient = "Application (client) ID GUID.";
    if (f.azureSecret.length < 8 || /[\r\n]/.test(f.azureSecret)) errors.azureSecret = "Paste the client secret value (at least 8 characters).";
    if (sub && !GUID.test(sub)) errors.azureSubscription = "Subscription ID GUID, or leave empty.";
    if (!/^[A-Za-z0-9._()-]{0,89}[A-Za-z0-9_()-]$/.test(group)) errors.azureGroup = "Name of an existing resource group.";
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
      locations: "places",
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
