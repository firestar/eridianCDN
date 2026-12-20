// Azure server options of a stored credential (v32): OS disk type, public
// IPv4, locations and SSH public key, read and merged through
// /api/v1/credentials/{id}/options without the client secret. VM size
// allow-lists are account settings (allowed_sizes, ST2 gap); a legacy
// vm_sizes list still stored in an older credential is ignored by the
// controller and removed on the next save.
// Pure helpers for the Edit options form (AzureOptionsSection).

import type { AzureOptions, AzureOptionsPatch } from "./credentialsApi";
import { AZURE_DISK_SKUS, type AzureDiskSku } from "./credentials";

export interface AzureOptionsForm {
  diskSku: AzureDiskSku;
  publicIp: boolean;
  locations: string[];
  sshKey: string;
}

export type AzureOptionsErrors = Partial<Record<keyof AzureOptionsForm, string>>;

/** Azure location names (api/v1 azureLocationRe): lowercase, no hyphens. */
const AZURE_LOCATION = /^[a-z][a-z0-9]{2,39}$/;
const SSH_KEY = /^(ssh-(rsa|ed25519|dss)|ecdsa-sha2-nistp(256|384|521)|sk-(ssh-ed25519|ecdsa-sha2-nistp256)@openssh\.com) [A-Za-z0-9+/]+=*( .*)?$/;

export function formFromOptions(o: AzureOptions): AzureOptionsForm {
  return {
    diskSku: o.disk_sku || "Premium_LRS",
    publicIp: o.public_ip,
    locations: [...(o.locations ?? [])],
    sshKey: o.ssh_public_key ?? "",
  };
}

const sameList = (a: string[], b: string[]) => a.length === b.length && a.every((x, i) => x === b[i]);

/** Legacy VM size list still stored in the credential (ignored; moved to account settings). */
export const legacySizes = (o: AzureOptions): string[] => o.vm_sizes ?? [];

/**
 * Only the fields that differ from the stored options (empty object: nothing
 * to save). A legacy vm_sizes list is cleared along with any other change.
 */
export function optionsPatch(cur: AzureOptions, f: AzureOptionsForm): AzureOptionsPatch {
  const p: AzureOptionsPatch = {};
  if ((cur.disk_sku || "Premium_LRS") !== f.diskSku) p.disk_sku = f.diskSku;
  if (cur.public_ip !== f.publicIp) p.public_ip = f.publicIp;
  if (!sameList(cur.locations ?? [], f.locations)) p.locations = f.locations;
  const key = f.sshKey.trim();
  if ((cur.ssh_public_key ?? "") !== key) p.ssh_public_key = key;
  if (legacySizes(cur).length) p.vm_sizes = [];
  return p;
}

/** Adds v (trimmed) unless empty or present (case-insensitive). */
export function addUnique(list: string[], v: string): string[] {
  const t = v.trim();
  if (!t || list.some((x) => x.toLowerCase() === t.toLowerCase())) return list;
  return [...list, t];
}

export function validateOptions(f: AzureOptionsForm): AzureOptionsErrors {
  const e: AzureOptionsErrors = {};
  if (!AZURE_DISK_SKUS.some((d) => d.value === f.diskSku)) e.diskSku = "Choose an OS disk type.";
  const badLoc = f.locations.find((l) => !AZURE_LOCATION.test(l));
  if (f.locations.length > 64) e.locations = "At most 64 locations.";
  else if (badLoc) e.locations = `${badLoc} is not an Azure location name (for example westeurope).`;
  const key = f.sshKey.trim();
  if (key && (/[\r\n]/.test(key) || !SSH_KEY.test(key))) e.sshKey = "One OpenSSH public key line (ssh-ed25519 AAAA… or ssh-rsa AAAA…).";
  return e;
}

/** Maps a controller error field ("options.disk_sku") to the form field. */
export function optionsFormField(field?: string): keyof AzureOptionsForm | undefined {
  switch (field) {
    case "options.disk_sku":
      return "diskSku";
    case "options.public_ip":
      return "publicIp";
    case "options.locations":
      return "locations";
    case "options.ssh_public_key":
      return "sshKey";
  }
  return undefined;
}

export const diskLabel = (d: string) => AZURE_DISK_SKUS.find((x) => x.value === d)?.label.replace(" (default)", "") ?? d;

const shortList = (l: string[]) => (l.length <= 4 ? l.join(", ") : `${l.slice(0, 4).join(", ")} and ${l.length - 4} more`);

/** Read-only lines of the account card. */
export function optionsSummary(o: AzureOptions): { sizes: string; disk: string; publicIp: string; locations: string; ssh: string } {
  const legacy = legacySizes(o);
  return {
    sizes: legacy.length
      ? `account Settings (allowed sizes); legacy list in the credential ignored: ${shortList(legacy)}`
      : "account Settings (allowed sizes)",
    disk: diskLabel(o.disk_sku || "Premium_LRS"),
    publicIp: o.public_ip ? "static public IPv4 per server" : "none (subnet needs outbound access)",
    locations: o.locations?.length ? o.locations.join(", ") : "every location",
    ssh: o.ssh_public_key ? `${o.ssh_public_key.split(" ")[0]} key set` : "none",
  };
}

export const changedText = (fields: string[]) =>
  fields
    .map(
      (f) =>
        ({ vm_sizes: "legacy VM size list removed", disk_sku: "OS disk type", public_ip: "public IPv4", locations: "locations", ssh_public_key: "SSH key" })[f] ?? f,
    )
    .join(", ");
