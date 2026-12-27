// Kind eridian in the console (contract v48 section 11.1): provider form
// logic without a credential, hosted-domain options, and the zone DNS
// view's records kept at a previous provider (remove_previous).

import { describe, expect, it } from "vitest";
import { ApiError } from "../api/client";
import { hostedZoneOptions, needsCredential, providerFormReady, type DnsKindInfo, type ProviderFormInput } from "./acmeDns";
import {
  countsText,
  dnsBadge,
  dnsDetail,
  keptAtPrevious,
  notInSyncRecords,
  previousProviderName,
  previousRecords,
  recordWhy,
  settling,
  type ZoneDnsRecord,
  type ZoneDnsState,
  type ZoneDnsStatus,
} from "./zoneDns";

const eridian: DnsKindInfo = { kind: "eridian", title: "Eridian nameservers (hosted domains)", credential_kind: "", credential_fields: [], settings: [], required_settings: [], help: "" };
const cloudflare: DnsKindInfo = { kind: "cloudflare", title: "Cloudflare", credential_kind: "dns.cloudflare", credential_fields: ["api_token"], settings: [], required_settings: [], help: "" };
const route53: DnsKindInfo = {
  kind: "route53",
  title: "Route 53",
  credential_kind: "dns.route53",
  credential_fields: ["access_key_id", "secret_access_key", "session_token"],
  settings: ["hosted_zone_id"],
  required_settings: [],
  help: "",
};

const form = (over: Partial<ProviderFormInput> = {}): ProviderFormInput => ({
  name: "Hosted",
  zones: ["example.com"],
  settings: {},
  mode: "new",
  stored: "",
  secret: {},
  password: "",
  ...over,
});

describe("provider form for kind eridian", () => {
  it("needs no credential for eridian, one for the others", () => {
    expect(needsCredential(eridian)).toBe(false);
    expect(needsCredential(cloudflare)).toBe(true);
    expect(needsCredential(undefined)).toBe(false);
  });

  it("is ready with a name and a hosted domain, no password or secret", () => {
    expect(providerFormReady(eridian, form())).toBe(true);
    expect(providerFormReady(eridian, form({ mode: "stored" }))).toBe(true);
    expect(providerFormReady(eridian, form({ zones: [] }))).toBe(false);
    expect(providerFormReady(eridian, form({ name: "  " }))).toBe(false);
  });

  it("keeps the credential rules for other kinds", () => {
    expect(providerFormReady(cloudflare, form())).toBe(false);
    expect(providerFormReady(cloudflare, form({ secret: { api_token: "t" } }))).toBe(false);
    expect(providerFormReady(cloudflare, form({ secret: { api_token: "t" }, password: "pw" }))).toBe(true);
    expect(providerFormReady(cloudflare, form({ mode: "stored" }))).toBe(false);
    expect(providerFormReady(cloudflare, form({ mode: "stored", stored: "scred_1" }))).toBe(true);
    // Editing a provider: its stored credential stays, nothing to enter.
    expect(providerFormReady(cloudflare, form({ mode: "keep" }))).toBe(true);
    expect(providerFormReady(cloudflare, form({ mode: "keep", zones: [] }))).toBe(false);
    // session_token is optional.
    expect(providerFormReady(route53, form({ secret: { access_key_id: "a", secret_access_key: "s" }, password: "pw" }))).toBe(true);
    expect(providerFormReady(undefined, form())).toBe(false);
  });

  it("offers hosted domains only, Unicode label, ASCII value, sorted", () => {
    const opts = hostedZoneOptions([
      { id: "dnsd_2", name: "zeta.example", backend: "eridian" },
      { id: "dnsd_3", name: "xn--bcher-kva.example", display_name: "bücher.example", backend: "eridian" },
      { id: "dnsd_1", name: "cf.example", backend: "provider" },
    ]);
    expect(opts.map((o) => o.value)).toEqual(["xn--bcher-kva.example", "zeta.example"]);
    expect(opts[0]).toEqual({ value: "xn--bcher-kva.example", label: "bücher.example", hint: "xn--bcher-kva.example · dnsd_3" });
    expect(opts[1]!.hint).toBe("dnsd_2");
  });
});

const keptReason =
  "kept at the previous DNS provider Cloudflare main (dnsp_cf): resolvers use it until the domain's delegation moves to the new provider; remove it with POST /api/v1/zones/zone_1/dns/sync?remove_previous=true once the delegation changed";

const rec = (name: string, state: ZoneDnsState, over: Partial<ZoneDnsRecord> = {}): ZoneDnsRecord => ({
  name,
  type: "A",
  role: "edge",
  wanted: ["203.0.113.1"],
  found: state === "in_sync" ? ["203.0.113.1"] : [],
  state,
  managed: true,
  checked_at: "2026-12-24T08:00:00Z",
  ...over,
});
const kept = (name: string, over: Partial<ZoneDnsRecord> = {}) => rec(name, "removing", { role: "stale", wanted: [], found: ["203.0.113.1"], reason: keptReason, ...over });

function status(records: ZoneDnsRecord[]): ZoneDnsStatus {
  const n = (s: ZoneDnsState[]) => records.filter((r) => s.includes(r.state)).length;
  return {
    schema: "eridian.zone_dns_status/v1",
    zone_id: "zone_1",
    dns: { provider_id: "dnsp_h" },
    provider_name: "Hosted",
    provider_kind: "eridian",
    records,
    in_sync: n(["in_sync"]),
    conflicts: n(["conflict"]),
    errors: n(["error"]),
    pending: n(["pending", "creating", "updating", "removing", "no_address"]),
    last_sync: "2026-12-24T08:00:00Z",
  };
}

describe("records kept at the previous provider", () => {
  const st = status([rec("sfo.cdn.example.com", "in_sync", { role: "zone" }), rec("sfo-edge-01.cdn.example.com", "in_sync"), kept("sfo.cdn.example.com"), kept("sfo-edge-01.cdn.example.com")]);

  it("tells kept records from ordinary stale ones", () => {
    expect(keptAtPrevious(kept("a"))).toBe(true);
    expect(keptAtPrevious(rec("a", "removing", { role: "stale", reason: "" }))).toBe(false);
    expect(keptAtPrevious(rec("a", "in_sync", { reason: keptReason }))).toBe(false);
    // A failed removal keeps the wording (internal/dnsrecords/retired.go).
    expect(keptAtPrevious(kept("a", { state: "error", reason: "kept at the previous DNS provider Cloudflare main (dnsp_cf); removing it failed: 403" }))).toBe(true);
    expect(previousRecords(st)).toHaveLength(2);
    expect(previousProviderName(kept("a"))).toBe("Cloudflare main");
  });

  it("does not poll fast or show Pending for records waiting on the operator", () => {
    expect(settling(st)).toBe(false);
    expect(settling(status([rec("a", "removing", { role: "stale" })]))).toBe(true);
    expect(dnsBadge(st.dns, st)).toEqual({ tone: "warn", text: "2 records at previous provider" });
    expect(dnsDetail(st.dns, st, () => "just now")).toBe("Hosted · 2 records, 2 kept at the previous provider · just now");
    expect(countsText(st)).toBe("4 checked, 2 in sync, 2 kept at the previous provider");
  });

  it("says why in plain words", () => {
    expect(recordWhy(kept("a"))).toBe("Kept at the previous DNS provider Cloudflare main: resolvers use it until the domain's delegation moves. Remove it once it has.");
  });

  it("reads the not_in_sync refusal", () => {
    const refused = new ApiError("failed_precondition", "not in sync", 412, { details: { reason: "not_in_sync", records: "sfo.cdn.example.com A (error),sfo-edge-01.cdn.example.com A (pending)" } });
    expect(notInSyncRecords(refused)).toEqual(["sfo.cdn.example.com A (error)", "sfo-edge-01.cdn.example.com A (pending)"]);
    expect(notInSyncRecords(new ApiError("unavailable", "down", 503))).toBeNull();
    expect(notInSyncRecords(null)).toBeNull();
  });
});
