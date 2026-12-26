// Provider currency next to USD (contract v49 section 5). Providers that do
// not bill in USD show their own amounts first; the USD equivalent the
// controller computed (at the rate in cloud settings currency_rates) drives
// limits, the high-cost check and the cost confirmation. Pure helpers.

import type { CloudEstimate } from "./api";
import { bytesText } from "./catalogModel";
import { money } from "./model";

/** Settings page for the USD rates (Settings > Provisioning > Currency rates). */
export const CURRENCY_RATES_PATH = "/settings/currency";

/** The estimate's native currency when it is not USD ("" otherwise). */
export const nativeCurrency = (e: Pick<CloudEstimate, "native_currency">) => (e.native_currency && e.native_currency !== "USD" ? e.native_currency : "");

/** "1 EUR = 1.08 USD" ("" without a rate). */
export const rateText = (currency: string, rate?: string) => (rate ? `1 ${currency} = ${rate} USD` : "");

/** The monthly total: provider currency first, then the USD equivalent and its rate, or that no rate is set. */
export function costText(e: CloudEstimate): string {
  const nat = nativeCurrency(e);
  if (!nat) return money(e.monthly_usd_micros, e.currency);
  const native = money(e.monthly_native_micros ?? 0, nat);
  if (e.currency_rate_missing) return `${native} (no USD rate for ${nat} set)`;
  return `${native} (\u2248 ${money(e.monthly_usd_micros, "USD")} at ${rateText(nat, e.currency_rate)})`;
}

/** Compact monthly cost for lists: "€4.59/mo (≈ $4.96)", "$30.00/mo" for USD providers. */
export function monthlyText(e: CloudEstimate): string {
  const nat = nativeCurrency(e);
  if (!nat) return `${money(e.monthly_usd_micros, e.currency)}/mo`;
  const native = `${money(e.monthly_native_micros ?? 0, nat)}/mo`;
  return e.currency_rate_missing ? native : `${native} (≈ ${money(e.monthly_usd_micros, "USD")})`;
}
/** One amount of the breakdown in the estimate's leading currency. */
export function amount(e: CloudEstimate, usd: number, native: number | undefined): string {
  const nat = nativeCurrency(e);
  return nat ? money(native ?? 0, nat) : money(usd, e.currency);
}

/** Included traffic per server: known amount, or "unknown" when the provider does not say (never "none"). */
export function trafficText(e: Pick<CloudEstimate, "included_traffic_bytes" | "disk_included" | "native_currency">): string {
  if (e.included_traffic_bytes !== undefined && e.included_traffic_bytes !== null) return `${bytesText(e.included_traffic_bytes)} per server`;
  return e.disk_included || nativeCurrency(e) ? "unknown (the provider lists none for this size)" : "";
}
