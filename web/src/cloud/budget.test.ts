// Budget clouds console (contract v49, card B6): provider registry, native
// currency next to USD, included disk and traffic, currency rates page.

import { describe, expect, it } from "vitest";
import { navGroupsOf } from "../settings/layout";
import { sections } from "../nav";
import type { CloudEstimate, CloudProviderInfo, CloudSize } from "./api";
import { includedText, priceLabel, sizeOption } from "./catalogModel";
import { amount, costText, CURRENCY_RATES_PATH, nativeCurrency, trafficText } from "./currency";
import { currenciesInUse } from "./CurrencyRates";
import { legacyListsNote, providerLabel, terms } from "./model";
import { consoleProviders, learnProviders, ovhAuthURL, OVH_SUBSIDIARIES, providerMeta, providerOrder, SECRET_PROVIDERS, shownProviders } from "./providers";

const info = (provider: string, extra: Partial<CloudProviderInfo> = {}): CloudProviderInfo => ({
  schema: "eridian.cloud_provider/v1",
  provider,
  available: true,
  credential_refs: [],
  ...extra,
});

describe("provider registry", () => {
  it("lists the eight console providers in display order, never the fake", () => {
    expect(SECRET_PROVIDERS).toEqual(["aws", "azure", "gcp", "hetzner", "digitalocean", "vultr", "linode", "ovh"]);
    expect(providerOrder("aws")).toBeLessThan(providerOrder("ovh"));
    expect(providerOrder("nope")).toBeGreaterThan(providerOrder("ovh"));
  });
  it("keeps the 1.3.0 labels and terms of AWS, Azure and GCP", () => {
    expect(providerLabel("aws")).toBe("AWS");
    expect(providerLabel("azure")).toBe("Azure");
    expect(providerLabel("gcp")).toBe("Google Cloud");
    expect(providerLabel("fake")).toBe("Test provider");
    expect(terms("gcp").region).toBe("Zone");
    expect(terms("azure").size).toBe("VM size");
    expect(terms("unknown").account).toBe("Provider account");
    expect(providerLabel("unknown")).toBe("UNKNOWN");
  });
  it("applies the controller's label, region word and capabilities", () => {
    learnProviders([info("newcloud", { label: "New Cloud", region_word: "site", capabilities: { windows: false, host_key: "generated", currency: "CHF" } })]);
    const m = providerMeta("newcloud");
    expect(m.label).toBe("New Cloud");
    expect(m.region).toBe("site");
    expect(m.regions).toBe("sites");
    expect(m.terms.region).toBe("Site");
    expect(m.currency).toBe("CHF");
    expect(m.linuxOnly).toBe(true);
    // Known providers keep their short label.
    learnProviders([info("aws", { label: "Amazon Web Services", region_word: "region", capabilities: { windows: true, host_key: "console_output", currency: "USD" } })]);
    expect(providerLabel("aws")).toBe("AWS");
    expect(providerMeta("aws").name).toBe("Amazon Web Services");
  });
  it("offers only listed providers with a credential form; cards show offered ones plus any with accounts", () => {
    const got = consoleProviders([info("ovh"), info("fake"), info("aws", { available: false }), info("hetzner")]);
    expect(got.map((g) => [g.meta.id, g.available])).toEqual([
      ["aws", false],
      ["hetzner", true],
      ["ovh", true],
    ]);
    expect(shownProviders([info("vultr"), info("fake"), info("gcp", { available: false })], ["azure"])).toEqual(["azure", "vultr"]);
    expect(shownProviders(null, [])).toEqual(["aws", "azure", "gcp"]);
  });
  it("legacy list note uses the provider's region word", () => {
    const note = legacyListsNote({
      provider: "gcp",
      legacy_allow_lists: { migrated_at: "2026-12-01T00:00:00Z", regions: ["us-central1-a"] },
    } as never);
    expect(note?.rule).toContain("every zone");
  });
  it("OVH subsidiaries: a searchable list; only US changes the Keystone endpoint", () => {
    expect(OVH_SUBSIDIARIES.length).toBeGreaterThan(12);
    expect(OVH_SUBSIDIARIES.some((s) => s.value === "FR")).toBe(true);
    expect(ovhAuthURL("US")).toBe("https://auth.cloud.ovh.us/v3");
    expect(ovhAuthURL("DE")).toBe("");
  });
  it("search finds every provider and the currency rates page", () => {
    const words = sections.flatMap((s) => s.areas.flatMap((a) => a.keywords ?? []));
    for (const w of ["hetzner", "digitalocean", "vultr", "linode", "ovhcloud", "aws"]) expect(words).toContain(w);
    expect(sections.find((s) => s.id === "settings")?.areas.some((a) => a.id === "currency")).toBe(true);
    const prov = navGroupsOf(null).find((g) => g.id === "provisioning");
    expect(prov?.sections.map((s) => s.id)).toEqual(["cloud", "currency", "remote", "file-credentials"]);
    expect(CURRENCY_RATES_PATH).toBe("/settings/currency");
  });
});

const cx22: CloudSize = {
  id: "cx22",
  name: "CX22",
  type: "cx22",
  vcpu: 2,
  memory_mib: 4096,
  monthly_usd_micros: 4_957_200,
  price_state: "known",
  included_disk_gib: 40,
  included_traffic_bytes: 20 * 2 ** 40,
  native_currency: "EUR",
  monthly_native_micros: 4_590_000,
};

describe("sizes in another currency", () => {
  it("shows the provider price first and the USD equivalent", () => {
    expect(priceLabel(cx22)).toBe("€4.59/mo · ≈ $4.96");
    expect(priceLabel({ ...cx22, monthly_usd_micros: 0, price_state: "unavailable", currency_rate_missing: true })).toBe("€4.59/mo · no USD rate");
    expect(priceLabel({ id: "t3", name: "t3", monthly_usd_micros: 30_000_000 })).toBe("$30.00/mo");
  });
  it("shows included disk and traffic; missing traffic is unknown, never none", () => {
    expect(includedText(cx22)).toBe("40 GiB disk included · 20 TiB traffic included");
    expect(includedText({ ...cx22, included_traffic_bytes: undefined })).toBe("40 GiB disk included · included traffic unknown");
    expect(includedText({ id: "t3", name: "t3", monthly_usd_micros: 1 })).toBe("");
    expect(sizeOption(cx22).hint).toContain("20 TiB traffic included");
    expect(sizeOption(cx22).badge).toContain("€4.59");
  });
});

const est = (e: Partial<CloudEstimate>): CloudEstimate =>
  ({
    schema: "eridian.cloud_estimate/v1",
    currency: "USD",
    quantity: 2,
    compute_usd_micros: 4_957_200,
    disk_usd_micros: 0,
    per_server_usd_micros: 4_957_200,
    monthly_usd_micros: 9_914_400,
    ...e,
  }) as CloudEstimate;

describe("estimates", () => {
  const eur = est({
    native_currency: "EUR",
    monthly_native_micros: 9_180_000,
    compute_native_micros: 4_590_000,
    currency_rate: "1.08",
    disk_included: true,
    disk_gib: 40,
    included_traffic_bytes: 20 * 2 ** 40,
  });
  it("leads with EUR and names the USD amount and rate", () => {
    expect(nativeCurrency(eur)).toBe("EUR");
    expect(costText(eur)).toBe("€9.18 (≈ $9.91 at 1 EUR = 1.08 USD)");
    expect(amount(eur, eur.compute_usd_micros, eur.compute_native_micros)).toBe("€4.59");
    expect(trafficText(eur)).toBe("20 TiB per server");
  });
  it("says when no rate is set and when traffic is unknown", () => {
    const missing = est({ native_currency: "EUR", monthly_native_micros: 9_180_000, monthly_usd_micros: 0, currency_rate_missing: true, disk_included: true });
    expect(costText(missing)).toBe("€9.18 (no USD rate for EUR set)");
    expect(trafficText(missing)).toMatch(/^unknown/);
  });
  it("USD providers are unchanged", () => {
    const usd = est({});
    expect(nativeCurrency(usd)).toBe("");
    expect(costText(usd)).toBe("$9.91");
    expect(trafficText(usd)).toBe("");
  });
});

describe("currency rates page", () => {
  it("lists the non-USD currencies of offered providers", () => {
    learnProviders([]);
    const used = currenciesInUse([
      info("ovh", { capabilities: { windows: false, host_key: "console_output", currency: "EUR" } }),
      info("hetzner", { capabilities: { windows: false, host_key: "generated", currency: "EUR" } }),
      info("vultr", { capabilities: { windows: false, host_key: "generated", currency: "USD" } }),
      info("aws", { available: false, capabilities: { windows: true, host_key: "console_output", currency: "GBP" } }),
    ]);
    expect(used).toEqual([{ currency: "EUR", providers: ["Hetzner Cloud", "OVHcloud"] }]);
  });
});
