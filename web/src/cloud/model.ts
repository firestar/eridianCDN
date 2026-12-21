// Pure helpers for the cloud accounts and provisioning views (card 34):
// money, provider-specific selector filtering, state wording and which
// job controls apply. The controller decides; these preview it.

import type { Role } from "../api/types";
import type {
  AccountStatus,
  CloudAccount,
  CloudCatalog,
  CloudDisk,
  CloudOption,
  CloudProvision,
  CloudServer,
  CloudSize,
  ProvisionRequest,
  ProvisionState,
  ServerState,
} from "./api";

export const PROVISIONING = "/provisioning";

const providerNames: Record<string, string> = { aws: "AWS", azure: "Azure", gcp: "Google Cloud", fake: "Test provider" };
export const providerLabel = (p: string) => providerNames[p] ?? p.toUpperCase();

/** What each provider calls an account, a region and a network. */
export const providerTerms: Record<string, { account: string; region: string; network: string; image: string; size: string }> = {
  aws: { account: "AWS account", region: "Region", network: "Subnet", image: "AMI", size: "Instance type" },
  azure: { account: "Subscription", region: "Location", network: "Virtual network / subnet", image: "Image", size: "VM size" },
  gcp: { account: "Project", region: "Zone", network: "Subnetwork", image: "Image", size: "Machine type" },
};
export const terms = (p: string) =>
  providerTerms[p] ?? { account: "Provider account", region: "Region", network: "Network", image: "Image", size: "Size" };

/** Formats integer micro-USD as dollars with cents. */
export function money(micros: number, currency = "USD"): string {
  const v = micros / 1_000_000;
  return new Intl.NumberFormat("en-US", { style: "currency", currency, minimumFractionDigits: 2, maximumFractionDigits: 2 }).format(v);
}

const inRegion = (regions: string[] | undefined, region: string) => !regions || regions.length === 0 || regions.includes(region);

/** Images offered in region. */
export function imagesFor(c: CloudCatalog, region: string): CloudOption[] {
  return c.images.filter((i) => inRegion(i.regions, region) && (!i.os || i.os === "linux" || i.os === "windows"));
}

/** Sizes offered in region that run image (same arch; OS-priced sizes only with that OS). */
export function sizesFor(c: CloudCatalog, region: string, imageId: string): CloudSize[] {
  const img = c.images.find((i) => i.id === imageId);
  return c.sizes.filter((s) => {
    if (!inRegion(s.regions, region)) return false;
    if (!img) return true;
    if (img.arch && s.arch && img.arch !== s.arch) return false;
    if (s.os && img.os !== s.os) return false;
    return true;
  });
}

export function networksFor(c: CloudCatalog, region: string): CloudOption[] {
  return c.networks.filter((n) => inRegion(n.regions, region));
}

/** Picks the current value when still offered, else the first offered. */
export function keep(value: string, options: { id: string }[]): string {
  return options.some((o) => o.id === value) ? value : (options[0]?.id ?? "");
}
/** What disk checks need: a v1 catalog or a v2 region catalog both have it. */
export interface DiskShape {
  disk: CloudDisk;
}

/** Error text for a disk size, or "" when the catalog accepts it. */
export function diskProblem(c: DiskShape, gib: number): string {
  if (!Number.isInteger(gib) || gib < 1) return "Enter a whole number of GiB.";
  if (gib < c.disk.min_gib || (c.disk.max_gib > 0 && gib > c.disk.max_gib)) return `${c.disk.type} disks are ${c.disk.min_gib}–${c.disk.max_gib} GiB.`;
  if (c.disk.tiers?.length && !c.disk.tiers.some((t) => gib <= t.max_gib)) return `No ${c.disk.type} tier holds ${gib} GiB.`;
  return "";
}

/** The billing tier a disk size falls in ("" when priced per GiB). */
export function diskTier(c: DiskShape, gib: number): string {
  const t = c.disk.tiers?.find((t) => gib <= t.max_gib);
  return t ? `${t.name} (up to ${t.max_gib} GiB)` : "";
}

export function sizeHint(s: CloudSize): string {
  const parts = [s.vcpu ? `${s.vcpu} vCPU` : "", s.memory_mib ? `${Math.round(s.memory_mib / 1024)} GiB` : "", s.arch ?? "", money(s.monthly_usd_micros) + "/mo"];
  return parts.filter(Boolean).join(" · ");
}

// ---- states ----

export const accountStatusText: Record<AccountStatus, string> = { connected: "Connected", error: "Access error", disconnected: "Disconnected" };
export const accountTone = (s: AccountStatus) => (s === "connected" ? "good" : s === "error" ? "bad" : "muted");

export const provisionStateText: Record<ProvisionState, string> = {
  queued: "Queued",
  running: "Running",
  awaiting_approval: "Awaiting approval",
  completed: "Completed",
  failed: "Failed",
  canceled: "Canceled",
};
export const provisionTone = (s: ProvisionState) =>
  s === "completed" ? "good" : s === "failed" ? "bad" : s === "canceled" ? "muted" : "warn";

export const serverStateText: Record<ServerState, string> = {
  pending: "Not created",
  creating: "Creating",
  booting: "Booting",
  connecting: "Connecting",
  installing: "Installing",
  enrolling: "Enrolling",
  enrolled: "Awaiting approval",
  approved: "Approved",
  rejected: "Rejected",
  failed: "Failed",
  deleting: "Deleting",
  deleted: "Deleted",
};
export const serverTone = (s: ServerState) =>
  s === "approved" ? "good" : s === "failed" || s === "rejected" ? "bad" : s === "deleted" || s === "deleting" ? "muted" : "warn";

/**
 * Job progress steps of one server; done = steps completed. Card PD2: the controller dials the server
 * (SSH/WinRM from its egress address), installs it and enrolls it over its control listener.
 */
export const SERVER_STEPS = ["Create instance", "Controller connects", "Install and enroll", "Approve identity", "Release delivery"] as const;

export function serverProgress(sv: CloudServer): { done: number; failed: boolean; ended: boolean } {
  switch (sv.state) {
    case "pending":
    case "creating":
      return { done: 0, failed: false, ended: false };
    case "booting":
    case "connecting":
      return { done: 1, failed: false, ended: false };
    case "installing":
    case "enrolling":
      return { done: 2, failed: false, ended: false };
    case "enrolled":
      return { done: 3, failed: false, ended: false };
    case "approved":
      return { done: sv.delivery === "active" ? 5 : 4, failed: false, ended: sv.delivery === "active" };
    case "failed":
      return { done: sv.host_key ? 2 : sv.instance_id ? 1 : 0, failed: true, ended: true };
    case "rejected":
      return { done: 3, failed: true, ended: true };
    default:
      return { done: 0, failed: false, ended: true };
  }
}

/** How the pinned host identity was obtained (card PD2). */
export const hostKeySourceText: Record<NonNullable<CloudServer["host_key_source"]>, string> = {
  console_output: "from the server's console",
  generated: "made by the controller",
  first_use: "trusted on first use; compare it out of band",
};

/** State of the one-time bootstrap credential (card PD2). */
export const bootstrapText: Record<NonNullable<CloudServer["bootstrap"]>, string> = {
  active: "One-time access active",
  revoked: "One-time access removed",
  revoke_failed: "Removing one-time access failed",
};

// ---- job controls (the controller re-checks every one) ----

const terminal = (s: ProvisionState) => s === "awaiting_approval" || s === "completed" || s === "failed" || s === "canceled";

export function canCancel(p: CloudProvision): boolean {
  return p.state === "queued" || p.state === "running" || p.state === "awaiting_approval";
}

export function retryBlocker(p: CloudProvision): string {
  if (p.state !== "failed" && p.state !== "canceled") return "Only failed or canceled provisions can be retried.";
  if (p.cleanup === "pending") return "Cleanup is still deleting instances; retry once it finishes.";
  if (p.servers.some((s) => s.state === "deleting" || s.state === "failed")) return "A server was not cleaned up; remove it first.";
  if (!p.servers.some((s) => s.state === "deleted" || s.state === "pending")) return "Every server enrolled; nothing to retry.";
  return "";
}

export function canRemoveServer(p: CloudProvision, sv: CloudServer): boolean {
  return terminal(p.state) && sv.state !== "pending" && sv.state !== "deleted" && sv.state !== "deleting" && sv.membership !== "approved";
}

export const needsApproval = (sv: CloudServer) => sv.state === "enrolled" && sv.membership === "pending" && !!sv.node_id && !!sv.fingerprint;

/** Provisions still moving (poll faster). */
export const active = (p: CloudProvision) => p.state === "queued" || p.state === "running" || p.cleanup === "pending";

/** Short "what disconnecting does" summary for an account. */
export function disconnectImpact(a: CloudAccount, dependents: number): string {
  const parts = [
    "New provisioning, estimates and retries through this account are blocked.",
    dependents
      ? `${dependents} server${dependents === 1 ? "" : "s"} created through it stay managed and keep running; cleanup of failed or removed servers still uses its credentials.`
      : "No servers depend on it.",
  ];
  if (a.active_provisions) parts.push(`${a.active_provisions} running provision${a.active_provisions === 1 ? "" : "s"} stop before creating their next server.`);
  return parts.join(" ");
}

export function deleteBlocker(a: CloudAccount): string {
  if (a.dependent_servers)
    return a.dependent_servers === 1
      ? "1 server still depends on it; remove it first."
      : `${a.dependent_servers} servers still depend on it; remove them first.`;
  if (a.active_provisions) return "Provisions are still running through it.";
  return "";
}

/**
 * Lines of the note about allow-lists found in an older credential (ST2 gap):
 * what happened to each list, then the rule now in force. null: nothing found.
 * Credential lists are never read: every region is offered unless the
 * account's Allowed regions limits it, so no key rotation is needed.
 */
export function legacyListsNote(a: CloudAccount): { found: string; rule: string } | null {
  const l = a.legacy_allow_lists;
  if (!l || (!l.regions?.length && !l.sizes?.length)) return null;
  const many = a.provider === "azure" ? "locations" : a.provider === "gcp" ? "zones" : "regions";
  const one = many.slice(0, -1);
  const day = (s: string) => new Date(s).toLocaleDateString();
  const parts: string[] = [];
  if (l.sizes?.length) {
    const list = l.sizes.join(", ");
    parts.push(
      l.copied?.includes("allowed_sizes") ? `sizes ${list} were copied into Allowed sizes` : `sizes ${list} were not copied because Allowed sizes was already set`,
    );
  }
  if (l.regions?.length) {
    const list = l.regions.join(", ");
    if (l.copied?.includes("allowed_regions")) {
      if (l.regions_cleared && l.regions_released_at)
        parts.push(`${many} ${list} had been copied into Allowed regions; that copy was cleared on ${day(l.regions_released_at)}`);
      else if (l.regions_released_at) parts.push(`${many} ${list} were copied into Allowed regions, which was changed since and is kept`);
      else parts.push(`${many} ${list} were copied into Allowed regions`);
    } else if (l.kept?.includes("allowed_regions")) parts.push(`${many} ${list} were not copied because Allowed regions was already set`);
    else parts.push(`${many} ${list} are ignored`);
  }
  return {
    found: `Found in the credential on ${day(l.migrated_at)}: ${parts.join("; ")}.`,
    rule:
      `The credential's lists are no longer read: every ${one} the provider offers is available unless Allowed regions limits it, ` +
      "and Allowed sizes is the only size limit. Nothing needs to change in the credential.",
  };
}

// ---- request form ----

export interface ShareRow {
  share_id: string;
  role: "read_write" | "receive_only" | "send_only";
  path: string;
}

export interface ProvisionForm {
  accountId: string;
  region: string;
  image: string;
  size: string;
  network: string;
  diskGiB: number;
  quantity: number;
  namePrefix: string;
  roles: Role[];
  maxAttempts: number;
  siteId: string;
  groupIds: string[];
  shares: ShareRow[];
  /** Approval policy (card PD2): manual (default) or auto with the verified fingerprint. */
  approval: "manual" | "auto";
  /** Open 80/443 to everyone on edges (ACME http-01). */
  openWeb: boolean;
}

export const PREFIX_RE = /^[a-z0-9][a-z0-9-]{0,39}$/;

/** Problems that keep the form from being estimated, by field. */
export function formProblems(f: ProvisionForm, c: (DiskShape & { images: CloudOption[] }) | null): Record<string, string> {
  const out: Record<string, string> = {};
  if (!f.accountId) out.account = "Choose a connected account.";
  if (!c) return out;
  if (!f.region) out.region = "Choose a region.";
  if (!f.image) out.image = "Choose an image.";
  if (!f.size) out.size = "No size runs this image here.";
  if (!f.network) out.network = "Choose a network.";
  const disk = diskProblem(c, f.diskGiB);
  if (disk) out.disk = disk;
  if (!Number.isInteger(f.quantity) || f.quantity < 1 || f.quantity > 50) out.quantity = "1–50 servers per request.";
  if (f.namePrefix && !PREFIX_RE.test(f.namePrefix)) out.prefix = "Lowercase letters, digits and '-' (up to 40).";
  if (f.roles.length === 0) out.roles = "Pick at least one role.";
  const img = c.images.find((i) => i.id === f.image);
  const win = img?.os === "windows";
  const seen = new Set<string>();
  f.shares.forEach((s, i) => {
    if (!s.share_id) out[`share${i}`] = "Choose a share or remove the row.";
    else if (seen.has(s.share_id)) out[`share${i}`] = "This share is already assigned.";
    seen.add(s.share_id);
    const abs = win ? /^[A-Za-z]:[\\/]/.test(s.path) : s.path.startsWith("/");
    if (!abs) out[`path${i}`] = win ? "Absolute Windows folder, e.g. D:\\eridian\\web" : "Absolute folder, e.g. /srv/eridian/web";
  });
  return out;
}

export function toRequest(f: ProvisionForm): ProvisionRequest {
  const r: ProvisionRequest = {
    account_id: f.accountId,
    region: f.region,
    image: f.image,
    size: f.size,
    network: f.network,
    disk_gib: f.diskGiB,
    quantity: f.quantity,
    roles: f.roles,
    max_attempts: f.maxAttempts,
  };
  if (f.namePrefix) r.name_prefix = f.namePrefix;
  if (f.siteId || f.groupIds.length) {
    r.placement = {};
    if (f.siteId) r.placement.site_id = f.siteId;
    if (f.groupIds.length) r.placement.group_ids = f.groupIds;
  }
  if (f.shares.length) r.shares = f.shares.map((s) => ({ share_id: s.share_id, role: s.role, path: s.path }));
  if (f.approval === "auto") r.approval = "auto";
  if (f.openWeb && f.roles.includes("edge")) r.open_web = true;
  return r;
}

/** Stable key of what an estimate prices (an estimate is stale when this changes; roles and web change the firewall plan). */
export const estimateKey = (r: ProvisionRequest) =>
  [r.account_id, r.region, r.image, r.size, r.network, r.disk_gib, r.quantity, (r.roles ?? []).join(","), r.open_web ? "web" : ""].join("|");

/** A fresh idempotency key: a retried submit returns the first provision. */
export function newIdempotencyKey(): string {
  const rnd =
    typeof crypto !== "undefined" && "randomUUID" in crypto ? crypto.randomUUID() : `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;
  return `console-${rnd}`.slice(0, 64);
}
