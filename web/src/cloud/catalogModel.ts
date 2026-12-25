// Catalog v2 helpers (card CS6): option labels for regions, sizes and
// images, filter chips to server-side queries, settings forms. Pure: the
// controller filters, pages and enforces; these only shape requests and
// labels.

import type { ComboOption } from "../components/Combobox";
import type { VirtualOption } from "../components/VirtualCombobox";
import type { CatalogQuery, CloudOption, CloudRegionInfo, CloudSettings, CloudSize, ImageSource } from "./api";
import { money } from "./model";

// ---- regions ----

const regionReasons: Record<string, string> = {
  opt_in_required: "opt-in region not enabled in the provider account",
  not_allowed: "outside this account's allowed regions",
  restricted: "the provider does not allow new servers here for this account",
  no_network: "no usable subnet here yet; create a virtual network first",
};

export const regionReasonText = (r: CloudRegionInfo) => r.detail || regionReasons[r.reason ?? ""] || r.reason || "unavailable";

/** Available and ready: no caveat such as no_network (CS3). */
const ready = (r: CloudRegionInfo) => r.available && !r.reason;

/**
 * Region combobox options: ready regions first, then available ones with a
 * caveat (no_network: still selectable, hint says why), then unavailable
 * ones listed with the reason.
 */
export function regionOptions(list: CloudRegionInfo[]): ComboOption[] {
  const rank = (r: CloudRegionInfo) => (ready(r) ? 0 : r.available ? 1 : 2);
  return [...list]
    .sort((a, b) => rank(a) - rank(b) || a.name.localeCompare(b.name))
    .map((r) => ({
      value: r.id,
      label: r.name || r.id,
      hint: [r.id, r.geography, r.available && r.reason === "no_network" ? "no subnet yet" : ""].filter(Boolean).join(" · "),
      ...(r.available ? {} : { disabled: true, reason: regionReasonText(r) }),
    }));
}

/** First region to preselect: a ready one, else any available ("" when none). */
export const firstAvailable = (list: CloudRegionInfo[]) => {
  const opts = regionOptions(list);
  const readyIds = new Set(list.filter(ready).map((r) => r.id));
  return (opts.find((o) => readyIds.has(o.value)) ?? opts.find((o) => !o.disabled))?.value ?? "";
};

/** The caveat of an available region (no_network hint), "" when none. */
export const regionCaveat = (list: CloudRegionInfo[], id: string) => {
  const r = list.find((x) => x.id === id);
  return r && r.available && r.reason ? regionReasonText(r) : "";
};

// ---- sizes ----

export function gib(mib?: number): string {
  if (!mib) return "";
  const g = mib / 1024;
  return `${Number.isInteger(g) ? g : g.toFixed(1)} GiB`;
}
/**
 * Price label of a size: the monthly list price or why it is not known.
 * v49: a size priced in another currency shows that price first and the
 * USD equivalent next to it (or that no USD rate is set).
 */
export function priceLabel(s: CloudSize, currency = "USD"): string {
  if (s.native_currency && s.native_currency !== "USD" && s.monthly_native_micros && s.price_state !== "loading") {
    const native = `${money(s.monthly_native_micros, s.native_currency)}/mo`;
    if (s.currency_rate_missing) return `${native} \u00b7 no USD rate`;
    return s.price_state === "unavailable" ? native : `${native} \u00b7 \u2248 ${money(s.monthly_usd_micros, currency)}`;
  }
  switch (s.price_state) {
    case "loading":
      return "price loading";
    case "unavailable":
      return "no list price";
    default:
      return `${money(s.monthly_usd_micros, currency)}/mo`;
  }
}

export const priceKnown = (s: CloudSize) => !s.price_state || s.price_state === "known";

/**
 * Whether a size has a monthly price to sort and estimate by: known, or
 * (v49) priced in its own currency while no USD rate is set. Such a size
 * is estimated natively; only creating it waits for the rate.
 */
export const pricedSize = (s: CloudSize) => priceKnown(s) || (!!s.currency_rate_missing && (s.monthly_native_micros ?? 0) > 0);

/** Bytes as TB/TiB-style text (binary units, as the API reports bytes). */
export function bytesText(b: number): string {
  const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
  let v = b;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${Number.isInteger(v) ? v : v.toFixed(1)} ${units[i]}`;
}

/**
 * Included disk and traffic of a size (v49), "" for sizes without either
 * (disk priced separately, traffic not reported). Traffic absent on a size
 * that includes its disk is unknown, never "none included".
 */
export function includedText(s: CloudSize): string {
  const parts: string[] = [];
  if (s.included_disk_gib) parts.push(`${s.included_disk_gib} GiB disk included`);
  if (s.included_traffic_bytes !== undefined && s.included_traffic_bytes !== null) parts.push(`${bytesText(s.included_traffic_bytes)} traffic included`);
  else if (s.included_disk_gib || s.native_currency) parts.push("included traffic unknown");
  return parts.join(" \u00b7 ");
}

export function sizeSpecs(s: CloudSize): string {
  return [
    s.vcpu ? `${s.vcpu} vCPU` : "",
    gib(s.memory_mib),
    s.arch ?? "",
    s.gpus ? `${s.gpus}\u00d7 ${s.gpu_model || "GPU"}` : s.accelerated ? "accelerated" : "",
    s.os ? `${s.os} pricing` : "",
    includedText(s),
    s.family ? `family ${s.family}` : "",
  ]
    .filter(Boolean)
    .join(" \u00b7 ");
}

export function sizeOption(s: CloudSize, currency = "USD"): VirtualOption {
  return {
    value: s.id,
    label: s.type || s.id,
    hint: sizeSpecs(s),
    badge: priceLabel(s, currency),
    ...(s.disabled ? { disabled: true, reason: s.detail || s.reason || "unavailable" } : {}),
  };
}

// ---- images ----

export const sourceText: Record<ImageSource, string> = {
  official: "Official",
  account: "Your image",
  shared: "Shared with you",
  specific: "Specific image",
};

const imageReasons: Record<string, string> = {
  no_package: "no Eridian package for this OS/architecture is configured",
  unsupported: "Eridian nodes run on Linux or Windows only",
  terms_required: "accept this marketplace image's terms in the provider account first",
};

export function imageSpecs(im: CloudOption): string {
  return [
    im.source ? sourceText[im.source as ImageSource] ?? im.source : "",
    im.eridian ? "Eridian preinstalled" : "",
    [im.os, im.arch].filter(Boolean).join("/"),
    im.package_format ?? "",
    im.version ? `v${im.version}` : "",
    im.id,
  ]
    .filter(Boolean)
    .join(" · ");
}

export function imageOption(im: CloudOption): VirtualOption {
  return {
    value: im.id,
    label: im.name,
    hint: imageSpecs(im),
    ...(im.disabled ? { disabled: true, reason: im.detail || imageReasons[im.reason ?? ""] || im.reason || "unavailable" } : {}),
  };
}

/** Whether size can run image (same arch; OS-priced sizes only with that OS). */
export function fits(size: CloudSize | null | undefined, image: CloudOption | null | undefined): boolean {
  if (!size || !image) return true;
  if (image.arch && size.arch && image.arch !== size.arch) return false;
  if (size.os && image.os !== size.os) return false;
  return true;
}
/** Memory below which a size is not preselected: many images (AlmaLinux 8
 * among them) do not boot in 0.5 GiB, and the instance then loops in
 * firmware until the reach timeout deletes it. */
export const DEFAULT_SIZE_MIN_MEMORY_MIB = 1024;

/**
 * The size to preselect from a page sorted by price: the cheapest usable
 * one for image with a price (pricedSize: also a native price without a
 * USD rate) and at least DEFAULT_SIZE_MIN_MEMORY_MIB (any priced usable
 * one when none has that much). Nothing while prices load: sorting is by
 * ID then, and the first size could be an expensive one.
 */
export function defaultSize(items: CloudSize[], image: CloudOption | null | undefined): CloudSize | undefined {
  const priced = items.filter((s) => !s.disabled && fits(s, image) && pricedSize(s));
  return priced.find((s) => (s.memory_mib ?? 0) >= DEFAULT_SIZE_MIN_MEMORY_MIB) ?? priced[0];
}

// ---- filter chips ----

export interface SizeFilters {
  arch: "" | "amd64" | "arm64";
  gpu: "" | "yes" | "no";
  family: string;
  vcpuMin: number;
  memoryMinGiB: number;
  priceMaxUSD: number;
}

export interface ImageFilters {
  os: "" | "linux" | "windows";
  arch: "" | "amd64" | "arm64";
  family: string;
  source: "" | ImageSource;
}

export const NO_SIZE_FILTERS: SizeFilters = { arch: "", gpu: "", family: "", vcpuMin: 0, memoryMinGiB: 0, priceMaxUSD: 0 };
export const NO_IMAGE_FILTERS: ImageFilters = { os: "", arch: "", family: "", source: "" };

export const VCPU_PRESETS = [2, 4, 8, 16, 32, 64, 96, 128];
export const MEMORY_PRESETS = [2, 4, 8, 16, 32, 64, 128, 256, 512];
export const PRICE_PRESETS = [25, 50, 100, 250, 500, 1000, 2500, 5000];

/**
 * Server query for the size list. An image with an architecture limits
 * sizes to it (the chip shows it locked); its OS hides sizes priced for
 * another OS.
 */
export function sizeQuery(f: SizeFilters, q: string, image?: CloudOption | null): CatalogQuery {
  const out: CatalogQuery = { list: "sizes" };
  const arch = image?.arch || f.arch;
  if (q) out.q = q;
  if (arch) out.arch = arch;
  if (image?.os) out.os = image.os;
  if (f.gpu) out.gpu = f.gpu === "yes";
  if (f.family) out.family = f.family;
  if (f.vcpuMin) out.vcpu_min = f.vcpuMin;
  if (f.memoryMinGiB) out.memory_min_gib = f.memoryMinGiB;
  if (f.priceMaxUSD) out.price_max_usd = f.priceMaxUSD;
  return out;
}

export function imageQuery(f: ImageFilters, q: string): CatalogQuery {
  const out: CatalogQuery = { list: "images" };
  if (q) out.q = q;
  if (f.os) out.os = f.os;
  if (f.arch) out.arch = f.arch;
  if (f.family) out.family = f.family;
  if (f.source) out.source = f.source;
  return out;
}

/** Stable key of a query (refetch when it changes). */
export const queryKey = (q: CatalogQuery) =>
  Object.entries(q)
    .filter(([, v]) => v !== undefined && v !== "")
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => `${k}=${String(v)}`)
    .join("&");

/** How many filters are set (for the "Clear filters" chip). */
export const activeFilters = (f: SizeFilters | ImageFilters) => Object.values(f).filter((v) => v !== "" && v !== 0).length;

// ---- settings ----

export interface CloudSettingsForm {
  thresholdUSD: string;
  catalogMinutes: string;
  priceHours: string;
  /** USD rates of non-USD billing currencies (v49), one row each; undefined: none set and untouched. */
  rates?: { currency: string; rate: string }[];
}

export function settingsForm(s: CloudSettings): CloudSettingsForm {
  const f: CloudSettingsForm = {
    thresholdUSD: String(s.high_cost_threshold_usd_micros / 1_000_000),
    catalogMinutes: String(s.catalog_ttl_seconds / 60),
    priceHours: String(s.price_ttl_seconds / 3600),
  };
  const rates = Object.entries(s.currency_rates ?? {}).sort(([a], [b]) => a.localeCompare(b));
  if (rates.length > 0) f.rates = rates.map(([currency, rate]) => ({ currency, rate }));
  return f;
}

/** Field problems of the settings form (bounds of api/v1 CloudSettings.Validate). */
export function settingsProblems(f: CloudSettingsForm): Partial<Record<keyof CloudSettingsForm, string>> {
  const out: Partial<Record<keyof CloudSettingsForm, string>> = {};
  const t = Number(f.thresholdUSD);
  if (f.thresholdUSD.trim() === "" || !Number.isFinite(t) || t < 0 || t > 1e9) out.thresholdUSD = "Enter 0 to 1,000,000,000 USD per month.";
  const c = Number(f.catalogMinutes);
  if (!Number.isFinite(c) || c * 60 < 60 || c * 60 > 86400 || !Number.isInteger(Math.round(c * 60))) out.catalogMinutes = "1 minute to 24 hours (1440 minutes).";
  const p = Number(f.priceHours);
  if (!Number.isFinite(p) || p * 3600 < 600 || p * 3600 > 604800) out.priceHours = "10 minutes (0.17 h) to 7 days (168 h).";
  const seen = new Set<string>();
  for (const r of f.rates ?? []) {
    if (!/^[A-Z]{3}$/.test(r.currency) || r.currency === "USD") out.rates = "Pick a currency for every rate.";
    else if (seen.has(r.currency)) out.rates = `${r.currency} is listed twice.`;
    else if (!RATE_RE.test(r.rate.trim()) || Number(r.rate) <= 0 || Number(r.rate) > 1_000_000)
      out.rates = `${r.currency}: enter the USD value of 1 ${r.currency}, for example 1.08 (up to 6 digits after the point).`;
    seen.add(r.currency);
  }
  return out;
}

export function settingsFromForm(cur: CloudSettings, f: CloudSettingsForm): CloudSettings {
  // Rows untouched (none set): currency_rates is left out of the PUT so the
  // controller keeps the stored rates (never resends a possibly stale copy).
  const { currency_rates: _stored, ...rest } = cur;
  return {
    ...rest,
    high_cost_threshold_usd_micros: Math.round(Number(f.thresholdUSD) * 1_000_000),
    catalog_ttl_seconds: Math.round(Number(f.catalogMinutes) * 60),
    price_ttl_seconds: Math.round(Number(f.priceHours) * 3600),
    ...(f.rates ? { currency_rates: Object.fromEntries(f.rates.map((r) => [r.currency, r.rate.trim()])) } : {}),
  };
}

/** Billing currencies a rate can be set for (v49; ISO 4217, not USD). */
export const CURRENCIES = ["EUR", "GBP", "CAD", "AUD", "CHF", "SEK", "NOK", "DKK", "PLN", "CZK", "JPY", "SGD", "INR", "BRL", "ZAR"];

const RATE_RE = /^[0-9]{1,7}(\.[0-9]{1,6})?$/;

/** "EUR 1.08, GBP 1.27" or "none". */
export const ratesText = (r?: Record<string, string>) =>
  Object.keys(r ?? {}).length === 0
    ? "none"
    : Object.entries(r ?? {})
        .sort(([a], [b]) => a.localeCompare(b))
        .map(([c, v]) => `${c} ${v}`)
        .join(", ");

export const ALLOW_RE = /^[A-Za-z0-9._*:-]{1,64}$/;

/** Splits typed allow-list entries (commas, spaces, new lines), de-duplicated in order. */
export function parsePatterns(text: string): string[] {
  const out: string[] = [];
  for (const p of text.split(/[\s,]+/)) if (p && !out.includes(p)) out.push(p);
  return out;
}

export const badPatterns = (list: string[]) => list.filter((p) => !ALLOW_RE.test(p));

/** Whether name passes an allow-list (empty list: everything), like api/v1 matchAny. */
export function allowedBy(list: string[] | undefined, name: string): boolean {
  if (!list || list.length === 0) return true;
  const n = name.toLowerCase();
  return list.some((p) => new RegExp(`^${p.toLowerCase().replace(/[.+?^${}()|[\]\\]/g, "\\$&").replace(/\*/g, ".*")}$`).test(n));
}
/** Allow-list entry for a catalog size: the provider instance type the server matches (api/v1 AllowsSize: Type, else ID). */
export const sizeAllowEntry = (s: CloudSize) => s.type || s.id;

/**
 * Options of the allowed-sizes picker: catalog sizes with specs and price,
 * one per instance type (OS pricing variants share a type). Types already
 * on the list (case-insensitive) are listed but disabled so the list cannot
 * hold duplicates.
 */
export function sizeAllowOptions(items: CloudSize[], entries: string[], currency = "USD"): VirtualOption[] {
  const have = new Set(entries.map((e) => e.toLowerCase()));
  const seen = new Set<string>();
  const out: VirtualOption[] = [];
  for (const s of items) {
    const name = sizeAllowEntry(s);
    if (seen.has(name)) continue;
    seen.add(name);
    const o = { ...sizeOption(s, currency), value: name };
    out.push(have.has(name.toLowerCase()) ? { ...o, disabled: true, reason: "already on the list" } : o);
  }
  return out;
}

/** Appends entries not yet on list (case-insensitive), keeping order. */
export function addEntries(list: string[], items: string[]): string[] {
  const have = new Set(list.map((e) => e.toLowerCase()));
  const out = [...list];
  for (const i of items) if (!have.has(i.toLowerCase())) (have.add(i.toLowerCase()), out.push(i));
  return out;
}

export function highCostText(monthly: number, threshold: number, currency = "USD"): string {
  return `This request costs ${money(monthly, currency)} per month, above the ${money(threshold, currency)} high-cost threshold.`;
}
