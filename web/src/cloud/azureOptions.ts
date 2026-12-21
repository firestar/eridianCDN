// Azure server options of a stored credential (v32): OS disk type, public
// IPv4 and SSH public key, read and merged through
// /api/v1/credentials/{id}/options without the client secret. Size and
// location allow-lists are account settings (allowed_sizes, allowed_regions);
// legacy vm_sizes or locations lists still stored in an older credential are
// ignored by the controller and removed on the next save.
// Pure helpers for the Edit options form (AzureOptionsSection).

import type { AzureOptions, AzureOptionsPatch } from "./credentialsApi";
import { AZURE_DISK_SKUS, type AzureDiskSku } from "./credentials";

export interface AzureOptionsForm {
  diskSku: AzureDiskSku;
  publicIp: boolean;
  sshKey: string;
}

export type AzureOptionsErrors = Partial<Record<keyof AzureOptionsForm, string>>;

const SSH_KEY = /^(ssh-(rsa|ed25519|dss)|ecdsa-sha2-nistp(256|384|521)|sk-(ssh-ed25519|ecdsa-sha2-nistp256)@openssh\.com) [A-Za-z0-9+/]+=*( .*)?$/;

export function formFromOptions(o: AzureOptions): AzureOptionsForm {
  return {
    diskSku: o.disk_sku || "Premium_LRS",
    publicIp: o.public_ip,
    sshKey: o.ssh_public_key ?? "",
  };
}

/** Legacy VM size list still stored in the credential (ignored; moved to account settings). */
export const legacySizes = (o: AzureOptions): string[] => o.vm_sizes ?? [];

/** Legacy location list still stored in the credential (ignored; every location is offered, limited by Allowed regions). */
export const legacyLocations = (o: AzureOptions): string[] => o.locations ?? [];

/**
 * Only the fields that differ from the stored options (empty object: nothing
 * to save). Legacy vm_sizes and locations lists are cleared along with any
 * other change.
 */
export function optionsPatch(cur: AzureOptions, f: AzureOptionsForm): AzureOptionsPatch {
  const p: AzureOptionsPatch = {};
  if ((cur.disk_sku || "Premium_LRS") !== f.diskSku) p.disk_sku = f.diskSku;
  if (cur.public_ip !== f.publicIp) p.public_ip = f.publicIp;
  const key = f.sshKey.trim();
  if ((cur.ssh_public_key ?? "") !== key) p.ssh_public_key = key;
  if (legacyLocations(cur).length) p.locations = [];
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
  const locs = legacyLocations(o);
  return {
    sizes: legacy.length
      ? `account Settings (allowed sizes); legacy list in the credential ignored: ${shortList(legacy)}`
      : "account Settings (allowed sizes)",
    disk: diskLabel(o.disk_sku || "Premium_LRS"),
    publicIp: o.public_ip ? "static public IPv4 per server" : "none (subnet needs outbound access)",
    locations: locs.length
      ? `every location, limited by account Settings (allowed regions); legacy list in the credential ignored: ${shortList(locs)}`
      : "every location, limited by account Settings (allowed regions)",
    ssh: o.ssh_public_key ? `${o.ssh_public_key.split(" ")[0]} key set` : "none",
  };
}

export const changedText = (fields: string[]) =>
  fields
    .map(
      (f) =>
        ({
          vm_sizes: "legacy VM size list removed",
          locations: "legacy location list removed",
          disk_sku: "OS disk type",
          public_ip: "public IPv4",
          ssh_public_key: "SSH key",
        })[f] ?? f,
    )
    .join(", ");
