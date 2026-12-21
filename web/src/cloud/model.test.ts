import { describe, expect, it } from "vitest";
import type { CloudAccount, CloudCatalog, CloudProvision, CloudServer } from "./api";
import {
  canCancel,
  canRemoveServer,
  deleteBlocker,
  diskProblem,
  diskTier,
  disconnectImpact,
  estimateKey,
  formProblems,
  imagesFor,
  keep,
  legacyListsNote,
  money,
  needsApproval,
  networksFor,
  newIdempotencyKey,
  retryBlocker,
  serverProgress,
  sizesFor,
  toRequest,
  type ProvisionForm,
} from "./model";

const catalog: CloudCatalog = {
  schema: "eridian.cloud_catalog/v1",
  account_id: "cacct_1",
  provider: "aws",
  currency: "USD",
  regions: [
    { id: "us-west-1", name: "US West" },
    { id: "eu-central-1", name: "Frankfurt" },
  ],
  images: [
    { id: "ubuntu", name: "Ubuntu amd64", os: "linux", arch: "amd64" },
    { id: "ubuntu-arm", name: "Ubuntu arm64", os: "linux", arch: "arm64", regions: ["us-west-1"] },
    { id: "win", name: "Windows", os: "windows", arch: "amd64" },
    { id: "bsd", name: "FreeBSD", os: "freebsd", arch: "amd64" },
  ],
  sizes: [
    { id: "small", name: "small", arch: "amd64", os: "linux", monthly_usd_micros: 30_370_000 },
    { id: "arm", name: "arm", arch: "arm64", monthly_usd_micros: 26_000_000, regions: ["us-west-1"] },
    { id: "win-small", name: "win", arch: "amd64", os: "windows", monthly_usd_micros: 60_000_000 },
  ],
  networks: [
    { id: "net-a", name: "a", regions: ["us-west-1"] },
    { id: "net-any", name: "any" },
  ],
  disk: { type: "gp3", min_gib: 8, max_gib: 16384, monthly_usd_micros_per_gib: 80_000 },
};

describe("provider-specific selectors", () => {
  it("filters images, sizes and networks by region, arch and OS", () => {
    expect(imagesFor(catalog, "eu-central-1").map((i) => i.id)).toEqual(["ubuntu", "win"]);
    expect(imagesFor(catalog, "us-west-1").map((i) => i.id)).toEqual(["ubuntu", "ubuntu-arm", "win"]);
    expect(sizesFor(catalog, "us-west-1", "ubuntu").map((s) => s.id)).toEqual(["small"]);
    expect(sizesFor(catalog, "us-west-1", "ubuntu-arm").map((s) => s.id)).toEqual(["arm"]);
    expect(sizesFor(catalog, "us-west-1", "win").map((s) => s.id)).toEqual(["win-small"]);
    expect(sizesFor(catalog, "eu-central-1", "ubuntu-arm")).toEqual([]);
    expect(networksFor(catalog, "eu-central-1").map((n) => n.id)).toEqual(["net-any"]);
    expect(keep("arm", sizesFor(catalog, "us-west-1", "ubuntu"))).toBe("small");
    expect(keep("small", sizesFor(catalog, "us-west-1", "ubuntu"))).toBe("small");
    expect(keep("x", [])).toBe("");
  });

  it("checks disks against range and tiers", () => {
    expect(diskProblem(catalog, 4)).toMatch(/8–16384/);
    expect(diskProblem(catalog, 64)).toBe("");
    expect(diskProblem(catalog, 1.5)).toMatch(/whole/);
    const tiered: CloudCatalog = {
      ...catalog,
      disk: { type: "Premium SSD", min_gib: 32, max_gib: 1024, monthly_usd_micros_per_gib: 0, tiers: [{ name: "P6", max_gib: 64, monthly_usd_micros: 10_210_000 }] },
    };
    expect(diskTier(tiered, 40)).toBe("P6 (up to 64 GiB)");
    expect(diskProblem(tiered, 128)).toMatch(/No Premium SSD tier/);
    expect(diskTier(catalog, 40)).toBe("");
  });

  it("formats micro-USD", () => {
    expect(money(84_480_000)).toBe("$84.48");
    expect(money(1_234_567_890)).toBe("$1,234.57");
  });
});

const form = (over: Partial<ProvisionForm> = {}): ProvisionForm => ({
  accountId: "cacct_1",
  region: "us-west-1",
  image: "ubuntu",
  size: "small",
  network: "net-a",
  diskGiB: 64,
  quantity: 2,
  namePrefix: "sfo-edge",
  roles: ["agent", "edge"],
  maxAttempts: 3,
  siteId: "",
  groupIds: [],
  shares: [],
  approval: "manual",
  openWeb: false,
  ...over,
});

describe("request form", () => {
  it("builds the wire request with placement and shares only when set", () => {
    expect(toRequest(form())).not.toHaveProperty("placement");
    expect(toRequest(form())).not.toHaveProperty("shares");
    const r = toRequest(form({ siteId: "site_1", groupIds: ["grp_1"], shares: [{ share_id: "share_1", role: "receive_only", path: "/srv/web" }] }));
    expect(r.placement).toEqual({ site_id: "site_1", group_ids: ["grp_1"] });
    expect(r.shares).toEqual([{ share_id: "share_1", role: "receive_only", path: "/srv/web" }]);
    expect(estimateKey(r)).toBe(estimateKey(toRequest(form())));
    expect(estimateKey(toRequest(form({ quantity: 3 })))).not.toBe(estimateKey(r));
  });

  it("reports problems per field", () => {
    expect(formProblems(form(), catalog)).toEqual({});
    const p = formProblems(
      form({
        namePrefix: "Bad_Prefix",
        roles: [],
        quantity: 0,
        diskGiB: 2,
        shares: [
          { share_id: "share_1", role: "read_write", path: "srv" },
          { share_id: "share_1", role: "read_write", path: "/srv/x" },
          { share_id: "", role: "read_write", path: "/srv/y" },
        ],
      }),
      catalog,
    );
    expect(Object.keys(p).sort()).toEqual(["disk", "path0", "prefix", "quantity", "roles", "share1", "share2"]);
    expect(formProblems(form({ image: "win", shares: [{ share_id: "s", role: "read_write", path: "D:\\web" }] }), catalog)).toEqual({});
    expect(formProblems(form({ image: "win", shares: [{ share_id: "s", role: "read_write", path: "/srv" }] }), catalog)).toHaveProperty("path0");
  });

  it("makes valid idempotency keys", () => {
    const k = newIdempotencyKey();
    expect(k).toMatch(/^[A-Za-z0-9._:-]{1,64}$/);
    expect(newIdempotencyKey()).not.toBe(k);
  });
});

const server = (over: Partial<CloudServer>): CloudServer => ({ index: 1, name: "sfo-edge-01", state: "pending", ...over });
const provision = (over: Partial<CloudProvision>): CloudProvision => ({
  schema: "eridian.cloud_provision/v1",
  id: "cprv_1",
  revision: 3,
  account_id: "cacct_1",
  provider: "aws",
  region: "us-west-1",
  image: "ubuntu",
  size: "small",
  network: "net-a",
  disk_gib: 64,
  quantity: 1,
  name_prefix: "sfo-edge",
  roles: ["agent"],
  estimate: {
    schema: "eridian.cloud_estimate/v1",
    account_id: "cacct_1",
    provider: "aws",
    currency: "USD",
    quantity: 1,
    compute_usd_micros: 1,
    disk_usd_micros: 1,
    per_server_usd_micros: 2,
    monthly_usd_micros: 2,
  },
  state: "running",
  attempts: 1,
  max_attempts: 3,
  servers: [server({})],
  created_by: "usr_1",
  created_at: "",
  updated_at: "",
  ...over,
});

describe("job controls", () => {
  it("cancels only live provisions", () => {
    expect(canCancel(provision({ state: "queued" }))).toBe(true);
    expect(canCancel(provision({ state: "awaiting_approval" }))).toBe(true);
    expect(canCancel(provision({ state: "failed" }))).toBe(false);
    expect(canCancel(provision({ state: "completed" }))).toBe(false);
  });

  it("explains why retry is blocked", () => {
    expect(retryBlocker(provision({ state: "running" }))).toMatch(/Only failed/);
    expect(retryBlocker(provision({ state: "failed", cleanup: "pending", servers: [server({ state: "deleting" })] }))).toMatch(/Cleanup/);
    expect(retryBlocker(provision({ state: "failed", servers: [server({ state: "failed" })] }))).toMatch(/remove it first/);
    expect(retryBlocker(provision({ state: "failed", servers: [server({ state: "enrolled" })] }))).toMatch(/nothing to retry/);
    expect(retryBlocker(provision({ state: "canceled", cleanup: "done", servers: [server({ state: "deleted" })] }))).toBe("");
  });

  it("removes servers whose node is not in use once the run ended", () => {
    const p = provision({ state: "awaiting_approval" });
    expect(canRemoveServer(p, server({ state: "enrolled", membership: "pending" }))).toBe(true);
    expect(canRemoveServer(p, server({ state: "approved", membership: "approved" }))).toBe(false);
    expect(canRemoveServer(provision({ state: "running" }), server({ state: "booting" }))).toBe(false);
    expect(canRemoveServer(p, server({ state: "deleted" }))).toBe(false);
  });

  it("tracks per-server progress: the controller connects, installs and enrolls, then approval and delivery hold (PD2)", () => {
    expect(serverProgress(server({ state: "booting" })).done).toBe(1);
    expect(serverProgress(server({ state: "connecting" })).done).toBe(1);
    expect(serverProgress(server({ state: "installing" })).done).toBe(2);
    expect(serverProgress(server({ state: "enrolling" })).done).toBe(2);
    expect(serverProgress(server({ state: "enrolled" })).done).toBe(3);
    expect(serverProgress(server({ state: "approved", delivery: "held" }))).toEqual({ done: 4, failed: false, ended: false });
    expect(serverProgress(server({ state: "approved", delivery: "active" })).done).toBe(5);
    expect(serverProgress(server({ state: "failed", instance_id: "i-1" }))).toEqual({ done: 1, failed: true, ended: true });
    expect(serverProgress(server({ state: "failed", instance_id: "i-1", host_key: "SHA256:x" }))).toEqual({ done: 2, failed: true, ended: true });
    expect(needsApproval(server({ state: "enrolled", membership: "pending", node_id: "node_1", fingerprint: "sha256:ab" }))).toBe(true);
    expect(needsApproval(server({ state: "approved", membership: "approved", node_id: "node_1", fingerprint: "x" }))).toBe(false);
  });
});

describe("account dependencies", () => {
  const acct = (over: Partial<CloudAccount>): CloudAccount => ({
    schema: "eridian.cloud_account/v1",
    id: "cacct_1",
    revision: 1,
    provider: "aws",
    name: "Sandbox",
    credential_ref: "aws-sandbox",
    status: "connected",
    dependent_servers: 0,
    active_provisions: 0,
    created_by: "usr_1",
    created_at: "",
    updated_at: "",
    ...over,
  });
  it("describes disconnect impact and delete blockers", () => {
    expect(disconnectImpact(acct({}), 0)).toMatch(/No servers depend/);
    expect(disconnectImpact(acct({ active_provisions: 1 }), 2)).toMatch(/2 servers created through it stay managed.*1 running provision stop/);
    expect(deleteBlocker(acct({ dependent_servers: 1 }))).toMatch(/1 server still depend/);
    expect(deleteBlocker(acct({ active_provisions: 2 }))).toMatch(/running/);
    expect(deleteBlocker(acct({}))).toBe("");
  });

  it("explains credential allow-lists: never read, regions copied by older controllers cleared once (1.1.2)", () => {
    const at = "2026-05-01T00:00:00Z";
    const rel = "2026-12-20T00:00:00Z";
    const day = (s: string) => new Date(s).toLocaleDateString();
    expect(legacyListsNote(acct({}))).toBeNull();
    const base = { migrated_at: at, regions: ["us-east-1", "eu-central-1"], sizes: ["t3.medium"] };
    // New migration: sizes copied, regions only recorded.
    const n = legacyListsNote(acct({ legacy_allow_lists: { ...base, copied: ["allowed_sizes"] } }));
    expect(n?.found).toBe(`Found in the credential on ${day(at)}: sizes t3.medium were copied into Allowed sizes; regions us-east-1, eu-central-1 are ignored.`);
    expect(n?.rule).toMatch(/no longer read: every region the provider offers is available unless Allowed regions limits it/);
    expect(n?.rule).toMatch(/Nothing needs to change in the credential/);
    expect(n?.rule).not.toMatch(/rotate|Rotate/);
    // Older copy into allowed_regions, cleared once.
    const cleared = legacyListsNote(
      acct({ legacy_allow_lists: { ...base, copied: ["allowed_regions", "allowed_sizes"], regions_released_at: rel, regions_cleared: true } }),
    );
    expect(cleared?.found).toContain(`regions us-east-1, eu-central-1 had been copied into Allowed regions; that copy was cleared on ${day(rel)}`);
    const changed = legacyListsNote(acct({ legacy_allow_lists: { ...base, copied: ["allowed_regions"], regions_released_at: rel } }));
    expect(changed?.found).toContain("which was changed since and is kept");
    const kept = legacyListsNote(acct({ provider: "azure", legacy_allow_lists: { migrated_at: at, regions: ["westeurope"], kept: ["allowed_regions"] } }));
    expect(kept?.found).toContain("locations westeurope were not copied because Allowed regions was already set");
    expect(kept?.rule).toContain("every location the provider offers");
    expect(legacyListsNote(acct({ provider: "gcp", legacy_allow_lists: { migrated_at: at, regions: ["us-central1-a"] } }))?.rule).toContain("every zone");
  });
});
