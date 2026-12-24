// One provider registry for the console (contract v49, card B6). The
// controller's registry (api/v1/cloud_providers.go) decides what is offered:
// GET /cloud-providers lists only built providers, with label, region word
// and capabilities. This file holds what the console needs to talk about a
// provider before that answer arrives (short labels, terms, which secret
// form it uses) and merges the controller's answer in (learnProviders).
// Nothing outside this file compares provider IDs.

import type { CloudProviderCaps, CloudProviderInfo } from "./api";

/** Which credential form a provider uses. */
export type SecretShape = "aws" | "azure" | "gcp" | "token" | "ovh";

export interface ProviderTerms {
  account: string;
  region: string;
  network: string;
  image: string;
  size: string;
}

/** Token providers: what the token is called and its documented shape (api/v1 cloudTokenFormats). */
export interface TokenShape {
  label: string;
  placeholder: string;
  re: RegExp;
  /** Error when the shape does not match (never the value). */
  problem: string;
  hint: string;
}

export interface ProviderMeta {
  id: string;
  /** Short label used across the console ("AWS", "Hetzner Cloud"). */
  label: string;
  /** Controller label, e.g. "Amazon Web Services" (falls back to label). */
  name: string;
  /** What to create at the provider (provider picker, guide fallback). */
  identity: string;
  secret?: SecretShape;
  region: string;
  regions: string;
  terms: ProviderTerms;
  /** Usual billing currency (capabilities.currency). */
  currency: string;
  /** Provisions Linux servers only (capabilities.windows false). */
  linuxOnly: boolean;
  /** Server options stored with the credential (capabilities.credential_options; Azure). */
  credentialOptions: boolean;
  token?: TokenShape;
  /** Extra hint under the image picker. */
  imageHint?: string;
  /** Hint under the network picker; detail is the chosen network's detail. */
  networkHint?: (detail?: string) => string | undefined;
  /** Test-only provider (fixtures), never offered for new accounts. */
  test?: boolean;
}

const t = (account: string, region: string, network: string, image: string, size: string): ProviderTerms => ({ account, region, network, image, size });

/** Display order (api/v1 CloudProviderSpecs). */
const KNOWN: ProviderMeta[] = [
  {
    id: "aws",
    label: "AWS",
    name: "Amazon Web Services",
    identity: "an IAM user with an access key",
    secret: "aws",
    region: "region",
    regions: "regions",
    terms: t("AWS account", "Region", "Subnet", "AMI", "Instance type"),
    currency: "USD",
    linuxOnly: false,
    credentialOptions: false,
    networkHint: (detail) =>
      detail ?? "Public subnets give servers a public IPv4 address the controller dials; private subnets are reachable only from inside the VPC or a connected network",
  },
  {
    id: "azure",
    label: "Azure",
    name: "Microsoft Azure",
    identity: "an app registration (service principal) with a client secret",
    secret: "azure",
    region: "location",
    regions: "locations",
    terms: t("Subscription", "Location", "Virtual network / subnet", "Image", "VM size"),
    currency: "USD",
    linuxOnly: false,
    credentialOptions: true,
    imageHint:
      "marketplace plan images (Rocky, some AlmaLinux) stay unavailable until the subscription accepts their terms once: az vm image terms accept --publisher <publisher> --offer <offer> --plan <plan> (each one names its command)",
  },
  {
    id: "gcp",
    label: "Google Cloud",
    name: "Google Cloud",
    identity: "a service account with a JSON key",
    secret: "gcp",
    region: "zone",
    regions: "zones",
    terms: t("Project", "Zone", "Subnetwork", "Image", "Machine type"),
    currency: "USD",
    linuxOnly: false,
    credentialOptions: false,
    networkHint: () => "Servers without an external IP (no_external_ip) are reachable only by a controller inside the VPC or a connected network",
  },
  {
    id: "hetzner",
    label: "Hetzner Cloud",
    name: "Hetzner Cloud",
    identity: "a project API token (Read & Write)",
    secret: "token",
    region: "location",
    regions: "locations",
    terms: t("Project", "Location", "Network", "Image", "Server type"),
    currency: "EUR",
    linuxOnly: true,
    credentialOptions: false,
    token: {
      label: "API token",
      placeholder: "64 letters and digits",
      re: /^[A-Za-z0-9]{64}$/,
      problem: "A Hetzner Cloud API token is 64 letters and digits (project > Security > API tokens, Read & Write).",
      hint: "Project > Security > API tokens > Generate API token, Read & Write. One token reaches one project.",
    },
  },
  {
    id: "digitalocean",
    label: "DigitalOcean",
    name: "DigitalOcean",
    identity: "a personal access token",
    secret: "token",
    region: "region",
    regions: "regions",
    terms: t("Team", "Region", "VPC", "Image", "Droplet size"),
    currency: "USD",
    linuxOnly: true,
    credentialOptions: false,
    token: {
      label: "Personal access token",
      placeholder: "dop_v1_…",
      re: /^(dop_v1_[a-f0-9]{64}|[a-f0-9]{64})$/,
      problem: "A DigitalOcean personal access token is dop_v1_ followed by 64 hex digits.",
      hint: "Control panel > API > Tokens > Generate new token (custom scopes from the guide).",
    },
  },
  {
    id: "vultr",
    label: "Vultr",
    name: "Vultr",
    identity: "an API key with the controller's address allowed",
    secret: "token",
    region: "region",
    regions: "regions",
    terms: t("Account", "Region", "VPC", "Image", "Plan"),
    currency: "USD",
    linuxOnly: true,
    credentialOptions: false,
    token: {
      label: "API key",
      placeholder: "36 uppercase letters and digits",
      re: /^[A-Z0-9]{36}$/,
      problem: "A Vultr API key is 36 uppercase letters and digits (Account > API).",
      hint: "Account > API > Enable API. Add the controller's egress address under Access Control, or every call is refused.",
    },
  },
  {
    id: "linode",
    label: "Akamai Linode",
    name: "Akamai Linode",
    identity: "a personal access token",
    secret: "token",
    region: "region",
    regions: "regions",
    terms: t("Account", "Region", "VPC", "Image", "Linode plan"),
    currency: "USD",
    linuxOnly: true,
    credentialOptions: false,
    token: {
      label: "Personal access token",
      placeholder: "64 hex digits",
      re: /^[a-f0-9]{64}$/,
      problem: "An Akamai Linode personal access token is 64 hex digits.",
      hint: "Cloud Manager > profile > API Tokens > Create a Personal Access Token (scopes from the guide).",
    },
  },
  {
    id: "ovh",
    label: "OVHcloud",
    name: "OVHcloud",
    identity: "a Public Cloud OpenStack user",
    secret: "ovh",
    region: "region",
    regions: "regions",
    terms: t("Project", "Region", "Network", "Image", "Flavor"),
    currency: "EUR",
    linuxOnly: true,
    credentialOptions: false,
  },
  {
    id: "fake",
    label: "Test provider",
    name: "Fake cloud (tests)",
    identity: "a fixture credential",
    region: "region",
    regions: "regions",
    terms: t("Provider account", "Region", "Network", "Image", "Size"),
    currency: "USD",
    linuxOnly: false,
    credentialOptions: false,
    test: true,
  },
];

const byId = new Map(KNOWN.map((m) => [m.id, m]));
/** What the controller said about each provider (label, region word, capabilities). */
const learned = new Map<string, CloudProviderInfo>();

const cap = (s: string) => (s ? s[0]!.toUpperCase() + s.slice(1) : s);
const plural = (w: string) => (w.endsWith("s") ? w : `${w}s`);

/** Remembers the controller's provider list; later lookups use its words and capabilities. */
export function learnProviders(items: CloudProviderInfo[] | undefined) {
  for (const p of items ?? []) learned.set(p.provider, p);
}

/** The provider's metadata: the registry entry with the controller's answer applied; unknown IDs get neutral words. */
export function providerMeta(id: string): ProviderMeta {
  const base: ProviderMeta = byId.get(id) ?? {
    id,
    label: id.toUpperCase(),
    name: id.toUpperCase(),
    identity: "a credential",
    region: "region",
    regions: "regions",
    terms: t("Provider account", "Region", "Network", "Image", "Size"),
    currency: "USD",
    linuxOnly: false,
    credentialOptions: false,
  };
  const info = learned.get(id);
  if (!info) return base;
  const caps: Partial<CloudProviderCaps> = info.capabilities ?? {};
  const region = info.region_word || base.region;
  return {
    ...base,
    // Known providers keep their short console label; unknown ones use the controller's.
    label: byId.has(id) ? base.label : info.label || base.label,
    name: info.label || base.name,
    region,
    regions: info.region_word ? plural(region) : base.regions,
    terms: byId.has(id) ? base.terms : { ...base.terms, region: cap(region) },
    currency: caps.currency || base.currency,
    linuxOnly: caps.windows === undefined ? base.linuxOnly : !caps.windows,
    credentialOptions: caps.credential_options ?? base.credentialOptions,
  };
}

export const providerLabel = (id: string) => providerMeta(id).label;
export const terms = (id: string) => providerMeta(id).terms;

/** Every provider the console has a credential form for, in display order. */
export const SECRET_PROVIDERS: string[] = KNOWN.filter((m) => m.secret && !m.test).map((m) => m.id);

/** Display order of a provider (unknown ones last). */
export const providerOrder = (id: string) => {
  const i = KNOWN.findIndex((m) => m.id === id);
  return i < 0 ? KNOWN.length : i;
};


/** Search keywords for every console provider (IDs, labels, names), lowercase, de-duplicated. */
export const providerKeywords = () => [...new Set(KNOWN.filter((m) => !m.test).flatMap((m) => [m.id, m.label.toLowerCase(), m.name.toLowerCase()]))];
/**
 * Providers a console credential can be added for: the ones the controller
 * lists that have a credential form, in registry order. available false
 * (listed, adapter not compiled in) is returned too so the picker can say
 * so; providers the controller does not list are never offered.
 */
export function consoleProviders(items: CloudProviderInfo[]): { meta: ProviderMeta; available: boolean }[] {
  learnProviders(items);
  return items
    .filter((p) => !!byId.get(p.provider)?.secret && !byId.get(p.provider)?.test)
    .sort((a, b) => providerOrder(a.provider) - providerOrder(b.provider))
    .map((p) => ({ meta: providerMeta(p.provider), available: p.available }));
}

/** Providers to show as cards on Provisioning: offered ones plus any with accounts, in registry order. */
export function shownProviders(items: CloudProviderInfo[] | null, withAccounts: string[]): string[] {
  const offered = (items ?? []).filter((p) => p.available && !byId.get(p.provider)?.test).map((p) => p.provider);
  // Before the list loads (or from a controller without it), the 1.3.0 trio.
  const base = items ? offered : ["aws", "azure", "gcp"];
  return [...new Set([...base, ...withAccounts])].sort((a, b) => providerOrder(a) - providerOrder(b));
}

/** OVHcloud subsidiaries (the OVHcloud account's country; same IDs as api/v1 OVHSubsidiaries); US accounts authenticate at OVHcloud US. */
export const OVH_SUBSIDIARIES: { value: string; label: string }[] = [
  ["FR", "France"],
  ["DE", "Germany"],
  ["GB", "United Kingdom"],
  ["ES", "Spain"],
  ["IT", "Italy"],
  ["PL", "Poland"],
  ["PT", "Portugal"],
  ["IE", "Ireland"],
  ["NL", "Netherlands"],
  ["FI", "Finland"],
  ["LT", "Lithuania"],
  ["CZ", "Czechia"],
  ["MA", "Morocco"],
  ["EU", "Europe (other)"],
  ["SN", "Senegal"],
  ["TN", "Tunisia"],
  ["CA", "Canada (English)"],
  ["QC", "Canada (French)"],
  ["WE", "World (English)"],
  ["WS", "World (Spanish)"],
  ["ASIA", "Asia"],
  ["AU", "Australia"],
  ["SG", "Singapore"],
  ["IN", "India"],
  ["US", "United States (OVHcloud US)"],
].map(([value, label]) => ({ value: value!, label: `${label} · ${value}` }));

/** Keystone endpoint of a subsidiary (api/v1 OVHAuthURLs): "" = the default https://auth.cloud.ovh.net/v3. */
export const ovhAuthURL = (subsidiary: string) => (subsidiary === "US" ? "https://auth.cloud.ovh.us/v3" : "");
