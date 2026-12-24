import { describe, expect, it } from "vitest";
import type { CloudSettings } from "./api";
import { ratesText, settingsForm, settingsFromForm, settingsProblems } from "./catalogModel";

// Contract v49: USD rates of billing currencies in the cloud settings.
describe("currency rates", () => {
  const cur: CloudSettings = { schema: "eridian.cloud_settings/v1", revision: 3, high_cost_threshold_usd_micros: 1, catalog_ttl_seconds: 600, price_ttl_seconds: 86400 };
  it("keeps stored rates untouched when none are set", () => {
    const f = settingsForm(cur);
    expect(f.rates).toBeUndefined();
    expect(settingsFromForm(cur, f)).not.toHaveProperty("currency_rates");
    expect(ratesText(undefined)).toBe("none");
  });
  it("round-trips rates sorted by currency and clears with no rows", () => {
    const withRates = { ...cur, currency_rates: { GBP: "1.27", EUR: "1.08" } };
    const f = settingsForm(withRates);
    expect(f.rates).toEqual([
      { currency: "EUR", rate: "1.08" },
      { currency: "GBP", rate: "1.27" },
    ]);
    expect(settingsFromForm(withRates, { ...f, rates: [{ currency: "EUR", rate: " 1.10 " }] }).currency_rates).toEqual({ EUR: "1.10" });
    expect(settingsFromForm(withRates, { ...f, rates: [] }).currency_rates).toEqual({});
    // Settings card edit (rates on their own page): stored rates are not resent.
    expect(settingsFromForm(withRates, { ...f, rates: undefined })).not.toHaveProperty("currency_rates");
    expect(ratesText(withRates.currency_rates)).toBe("EUR 1.08, GBP 1.27");
  });
  it("checks rates like the controller", () => {
    const f = settingsForm(cur);
    for (const [rate, ok] of [["1.08", true], ["0.000001", true], ["0", false], ["1.0000001", false], ["1e3", false], ["", false], ["abc", false]] as const) {
      expect(settingsProblems({ ...f, rates: [{ currency: "EUR", rate }] }).rates === undefined).toBe(ok);
    }
    expect(settingsProblems({ ...f, rates: [{ currency: "USD", rate: "1" }] }).rates).toMatch(/currency/);
    expect(
      settingsProblems({
        ...f,
        rates: [
          { currency: "EUR", rate: "1" },
          { currency: "EUR", rate: "2" },
        ],
      }).rates,
    ).toMatch(/twice/);
  });
});
