import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { CloudOption, CloudRegionInfo, CloudSettings, CloudSize } from "./api";
import {
  activeFilters,
  addEntries,
  allowedBy,
  badPatterns,
  defaultSize,
  firstAvailable,
  fits,
  highCostText,
  imageOption,
  imageQuery,
  NO_IMAGE_FILTERS,
  NO_SIZE_FILTERS,
  parsePatterns,
  priceLabel,
  queryKey,
  regionCaveat,
  regionOptions,
  settingsForm,
  settingsFromForm,
  settingsProblems,
  sizeAllowEntry,
  sizeAllowOptions,
  sizeOption,
  sizeQuery,
} from "./catalogModel";
import { CloudSettingsCard } from "./CloudSettings";
import { diskProblem, formProblems } from "./model";

const regions: CloudRegionInfo[] = [
  { id: "ap-south-2", name: "Asia Pacific (Hyderabad)", available: false, reason: "opt_in_required" },
  { id: "us-west-1", name: "US West (SFO)", geography: "North America", available: true },
  { id: "eu-central-1", name: "EU Central (FRA)", available: true },
  { id: "us-east-1", name: "US East", available: false, reason: "not_allowed" },
];

describe("regions", () => {
  it("lists available regions first and keeps unavailable ones with the reason", () => {
    const o = regionOptions(regions);
    expect(o.map((x) => x.value)).toEqual(["eu-central-1", "us-west-1", "ap-south-2", "us-east-1"]);
    expect(o[1]?.hint).toBe("us-west-1 · North America");
    expect(o[2]).toMatchObject({ disabled: true, reason: "opt-in region not enabled in the provider account" });
    expect(o[3]?.reason).toBe("outside this account's allowed regions");
    expect(firstAvailable(regions)).toBe("eu-central-1");
    expect(firstAvailable(regions.filter((r) => !r.available))).toBe("");
  });

  it("prefers a region with a subnet; no_network stays selectable with its hint (CS3)", () => {
    const az: CloudRegionInfo[] = [
      { id: "australiaeast", name: "Australia East", available: true, reason: "no_network", detail: "no usable subnet here yet. Create one: az network vnet create …" },
      { id: "westeurope", name: "West Europe", available: true },
      { id: "brazilsouth", name: "Brazil South", available: false, reason: "not_allowed" },
    ];
    const o = regionOptions(az);
    expect(o.map((x) => x.value)).toEqual(["westeurope", "australiaeast", "brazilsouth"]);
    expect(o[1]).not.toHaveProperty("disabled");
    expect(o[1]?.hint).toContain("no subnet yet");
    expect(firstAvailable(az)).toBe("westeurope");
    expect(firstAvailable(az.filter((r) => r.id !== "westeurope"))).toBe("australiaeast");
    expect(regionCaveat(az, "australiaeast")).toContain("az network vnet create");
    expect(regionCaveat(az, "westeurope")).toBe("");
  });
});

describe("sizes", () => {
  const gpu: CloudSize = {
    id: "g5.xlarge@x/linux",
    type: "g5.xlarge",
    name: "g5.xlarge",
    vcpu: 4,
    memory_mib: 16384,
    arch: "amd64",
    gpus: 1,
    gpu_model: "A10G",
    accelerated: true,
    family: "g5",
    monthly_usd_micros: 734_400_000,
    price_state: "known",
  };
  it("labels price states", () => {
    expect(priceLabel(gpu)).toBe("$734.40/mo");
    expect(priceLabel({ ...gpu, price_state: "loading" })).toBe("price loading");
    expect(priceLabel({ ...gpu, price_state: "unavailable" })).toBe("no list price");
    expect(priceLabel({ ...gpu, price_state: undefined })).toBe("$734.40/mo");
  });
  it("shows type, specs, GPU and the price badge", () => {
    const o = sizeOption(gpu);
    expect(o.label).toBe("g5.xlarge");
    expect(o.hint).toBe("4 vCPU · 16 GiB · amd64 · 1× A10G · family g5");
    expect(o.badge).toBe("$734.40/mo");
    expect(sizeOption({ ...gpu, disabled: true, detail: "no capacity" })).toMatchObject({ disabled: true, reason: "no capacity" });
  });
  it("locks size arch/os to the chosen image and maps chips to the server query", () => {
    const img: CloudOption = { id: "ami-1", name: "Ubuntu", os: "linux", arch: "arm64" };
    const q = sizeQuery({ ...NO_SIZE_FILTERS, arch: "amd64", gpu: "yes", vcpuMin: 8, memoryMinGiB: 32, priceMaxUSD: 500, family: "g5" }, "xl", img);
    expect(q).toEqual({ list: "sizes", q: "xl", arch: "arm64", os: "linux", gpu: true, family: "g5", vcpu_min: 8, memory_min_gib: 32, price_max_usd: 500 });
    expect(sizeQuery(NO_SIZE_FILTERS, "", null)).toEqual({ list: "sizes" });
    expect(queryKey({ list: "sizes", arch: "arm64", q: "" })).toBe("arch=arm64&list=sizes");
    expect(activeFilters({ ...NO_SIZE_FILTERS, gpu: "yes", vcpuMin: 4 })).toBe(2);
  });
  it("checks image/size compatibility", () => {
    expect(fits(gpu, { id: "a", name: "a", arch: "arm64" })).toBe(false);
    expect(fits({ ...gpu, os: "windows" }, { id: "a", name: "a", os: "linux", arch: "amd64" })).toBe(false);
    expect(fits(gpu, { id: "a", name: "a", os: "linux", arch: "amd64" })).toBe(true);
    expect(fits(null, null)).toBe(true);
  });
});

describe("images", () => {
  it("describes source, family, format and the disabled reason", () => {
    const im: CloudOption = {
      id: "ami-9",
      name: "Windows Server 2025 Core",
      os: "windows",
      arch: "amd64",
      family: "windows-2025-core",
      source: "official",
      package_format: "msi",
      version: "2026.12",
      disabled: true,
      reason: "no_package",
    };
    const o = imageOption(im);
    expect(o.hint).toBe("Official · windows/amd64 · msi · v2026.12 · ami-9");
    expect(o.reason).toBe("no Eridian package for this OS/architecture is configured");
    expect(imageOption({ ...im, detail: "no windows amd64 msi package" }).reason).toBe("no windows amd64 msi package");
    expect(imageQuery({ ...NO_IMAGE_FILTERS, os: "windows", source: "official" }, "core")).toEqual({ list: "images", q: "core", os: "windows", source: "official" });
  });
});

describe("request form with a v2 region catalog", () => {
  it("validates the disk against the region's disk and the image OS for share paths", () => {
    const shape = { disk: { type: "gp3", min_gib: 8, max_gib: 16384, monthly_usd_micros_per_gib: 0 }, images: [{ id: "w", name: "w", os: "windows" }] };
    expect(diskProblem(shape, 4)).toBe("gp3 disks are 8–16384 GiB.");
    const p = formProblems(
      {
        accountId: "cacct_1",
        region: "eu-central-1",
        image: "w",
        size: "",
        network: "n",
        diskGiB: 64,
        quantity: 1,
        namePrefix: "",
        roles: ["agent"],
        maxAttempts: 3,
        siteId: "",
        groupIds: [],
        shares: [{ share_id: "share_1", role: "receive_only", path: "/srv/x" }],
        approval: "manual",
        openWeb: false,
      },
      shape,
    );
    expect(p.size).toBeTruthy();
    expect(p.path0).toContain("Windows");
  });
});

describe("settings", () => {
  const cur: CloudSettings = { schema: "eridian.cloud_settings/v1", revision: 2, high_cost_threshold_usd_micros: 1_000_000_000, catalog_ttl_seconds: 600, price_ttl_seconds: 86400 };
  it("round-trips the form in human units", () => {
    const f = settingsForm(cur);
    expect(f).toEqual({ thresholdUSD: "1000", catalogMinutes: "10", priceHours: "24" });
    expect(settingsProblems(f)).toEqual({});
    const next = settingsFromForm(cur, { thresholdUSD: "2500.5", catalogMinutes: "30", priceHours: "6" });
    expect(next).toMatchObject({ revision: 2, high_cost_threshold_usd_micros: 2_500_500_000, catalog_ttl_seconds: 1800, price_ttl_seconds: 21600 });
  });
  it("reports out-of-range values like the controller", () => {
    expect(Object.keys(settingsProblems({ thresholdUSD: "-1", catalogMinutes: "0", priceHours: "500" })).sort()).toEqual(["catalogMinutes", "priceHours", "thresholdUSD"]);
    expect(settingsProblems({ thresholdUSD: "", catalogMinutes: "1440", priceHours: "168" })).toEqual({ thresholdUSD: "Enter 0 to 1,000,000,000 USD per month." });
  });
  it("parses and checks allow-list patterns", () => {
    expect(parsePatterns("t3.*, m7g.large\n t3.*  Standard_D*_v5")).toEqual(["t3.*", "m7g.large", "Standard_D*_v5"]);
    expect(badPatterns(["eu-*", "a/b", "x y"])).toEqual(["a/b", "x y"]);
    expect(allowedBy(["t3.*"], "T3.Micro")).toBe(true);
    expect(allowedBy(["Standard_D*_v5"], "standard_d4s_v5")).toBe(true);
    expect(allowedBy(["t3.*"], "m5.large")).toBe(false);
    expect(allowedBy([], "anything")).toBe(true);
  });
  it("describes a high-cost estimate", () => {
    expect(highCostText(2_400_000_000, 1_000_000_000)).toBe("This request costs $2,400.00 per month, above the $1,000.00 high-cost threshold.");
  });
  it("renders the settings card while loading", () => {
    const html = renderToStaticMarkup(createElement(CloudSettingsCard, { edit: true }));
    expect(html).toContain("Cloud settings");
    expect(html).toContain("eridian_cloud_settings");
  });
});

describe("allowed sizes picker", () => {
  const lin: CloudSize = { id: "t3.medium", name: "t3.medium", type: "t3.medium", vcpu: 2, memory_mib: 4096, monthly_usd_micros: 30_000_000 };
  const win: CloudSize = { ...lin, id: "t3.medium/windows", os: "windows", monthly_usd_micros: 43_000_000 };
  const m7g: CloudSize = { id: "m7g.large", name: "m7g.large", vcpu: 2, memory_mib: 8192, monthly_usd_micros: 60_000_000 };
  it("uses the provider type (else the ID) as the entry, like api/v1 AllowsSize", () => {
    expect(sizeAllowEntry(win)).toBe("t3.medium");
    expect(sizeAllowEntry(m7g)).toBe("m7g.large");
  });
  it("lists one option per type and disables types already on the list", () => {
    const o = sizeAllowOptions([lin, win, m7g], ["T3.MEDIUM"]);
    expect(o.map((x) => x.value)).toEqual(["t3.medium", "m7g.large"]);
    expect(o[0]).toMatchObject({ disabled: true, reason: "already on the list" });
    expect(o[1]?.disabled).toBeUndefined();
    expect(o[1]?.hint).toContain("2 vCPU");
  });
  it("adds entries once, case-insensitively, keeping order", () => {
    expect(addEntries(["t3.*"], ["m7g.large", "T3.*", "m7g.large", "c7i.large"])).toEqual(["t3.*", "m7g.large", "c7i.large"]);
  });
});

describe("default size", () => {
  const img: CloudOption = { id: "ami-1", name: "AlmaLinux 8", os: "linux", arch: "amd64" };
  const nano: CloudSize = { id: "t3a.nano", name: "t3a.nano", arch: "amd64", vcpu: 2, memory_mib: 512, monthly_usd_micros: 3_430_000 };
  const micro: CloudSize = { ...nano, id: "t3a.micro", name: "t3a.micro", memory_mib: 1024, monthly_usd_micros: 6_860_000 };
  const arm: CloudSize = { ...micro, id: "t4g.micro", arch: "arm64", monthly_usd_micros: 6_000_000 };
  it("skips sizes under 1 GiB: AlmaLinux 8 loops in firmware on a t3a.nano", () => {
    expect(defaultSize([arm, nano, micro], img)?.id).toBe("t3a.micro");
  });
  it("falls back to the cheapest usable size when none has 1 GiB", () => {
    expect(defaultSize([arm, nano], img)?.id).toBe("t3a.nano");
  });
  it("preselects nothing while prices load", () => {
    expect(defaultSize([{ ...micro, price_state: "loading" }], img)).toBeUndefined();
  });
  it("preselects a size priced in its own currency while no USD rate is set (B6 follow-up)", () => {
    const d22: CloudSize = { id: "d2-2", name: "d2-2", arch: "amd64", memory_mib: 2048, native_currency: "EUR", monthly_native_micros: 7_230_000, monthly_usd_micros: 0, price_state: "unavailable", currency_rate_missing: true };
    expect(defaultSize([d22], img)?.id).toBe("d2-2");
    expect(defaultSize([{ ...d22, currency_rate_missing: false }], img)).toBeUndefined();
  });
});