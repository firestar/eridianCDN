import { describe, expect, it } from "vitest";
import type { ServiceRequest } from "../api";
import { emptyForm, fromRequest, missing, toRequest } from "../serviceModel";
import { parseLogLines } from "./api";
import { COUNTRY_CODES, countryName, countryOptions } from "./countries";
import {
  accessSummary,
  base64url,
  becomesPublic,
  deliverySummary,
  fieldAt,
  fromEdge,
  linkHosts,
  logsSummary,
  lostProtection,
  missingEdge,
  newSigningKey,
  newTextRow,
  protectionChange,
  protections,
  rulesSummary,
  sectionOfField,
  toEdge,
  touched,
  unprotectFields,
  withCurrent,
  LINK_LIFETIMES,
} from "./model";
import type { EdgeFeatures } from "./types";

/** Every setting of contract section 5.1, as the API returns it. */
const full: EdgeFeatures = {
  compression: { mode: "gzip_br" },
  headers: {
    origin_security: "pass",
    hsts: { max_age_seconds: 86400, include_subdomains: false },
    set: [{ name: "Cache-Control", value: "public, max-age=300" }],
    remove: ["X-Robots-Tag"],
  },
  cors: { origins: ["https://app.example.com"], allow_headers: ["Range"], expose_headers: ["Content-Range"], max_age_seconds: 600 },
  signed_urls: { key_ids: ["scred_a", "scred_b"], max_lifetime_seconds: 604800 },
  access: { deny_ips: ["203.0.113.0/24"], allow_countries: ["DE", "AT"], unknown_country: "deny" },
  rate_limit: { requests: 600, window_seconds: 60 },
  rules: [
    { name: "old-docs", match: { kind: "prefix", path: "/docs/v1/" }, redirect: { to: "/docs/v2/", status: 308, keep_rest: true, keep_query: true } },
    { name: "assets", match: { kind: "suffix", path: ".js" }, cache: { mode: "ttl", ttl_seconds: 86400 }, headers: { set: [{ name: "X-Robots-Tag", value: "noindex" }] } },
  ],
  access_log: { enabled: true, client_ip: "truncated", retention_days: 7, max_total_bytes: 268435456 },
};

const proxyReq = (extra: Partial<ServiceRequest> = {}): ServiceRequest => ({
  name: "media",
  domains: ["media.example.com"],
  path_prefix: "/",
  listeners: ["http", "https"],
  origin: { kind: "proxy", endpoints: [{ name: "primary", kind: "upstream", url: "https://origin.example.com" }] },
  targets: { site_ids: ["site_1"] },
  cache: { default_ttl_seconds: 300, max_ttl_seconds: 0, query: "all", max_object_bytes: 0 },
  ...extra,
});

describe("opening and saving changes nothing", () => {
  it("writes every untouched setting back exactly as it came", () => {
    const s = fromEdge(full, { not_found_ttl_seconds: 30, redirect_ttl_seconds: 300 });
    const out = toEdge(s, true);
    expect(out.features).toEqual(full);
    expect(out.negative).toEqual({ not_found_ttl_seconds: 30, redirect_ttl_seconds: 300 });
  });

  it("adds nothing to a service without edge settings", () => {
    const req = proxyReq();
    const out = toRequest(fromRequest(req));
    for (const k of ["compression", "headers", "cors", "signed_urls", "access", "rate_limit", "rules", "access_log"]) expect(out).not.toHaveProperty(k);
    expect(out.cache).not.toHaveProperty("negative");
  });

  it("keeps settings the form does not show: unknown fields and sub-fields", () => {
    const req = { ...proxyReq(), ...full, future_setting: { on: true }, cors: { ...full.cors!, future: 1 }, cache: { ...proxyReq().cache!, future_cache: "x", negative: { not_found_ttl_seconds: 30 } } } as ServiceRequest;
    const out = toRequest(fromRequest(req)) as ServiceRequest & Record<string, unknown>;
    expect(out["future_setting"]).toEqual({ on: true });
    expect(out.cors).toEqual({ ...full.cors, future: 1 });
    expect((out.cache as unknown as Record<string, unknown>)["future_cache"]).toBe("x");
    expect(out.cache?.negative).toEqual({ not_found_ttl_seconds: 30 });
  });

  it("keeps a sub-field it does not show when the setting is edited", () => {
    const s = fromEdge({ cors: { origins: ["https://a.example"], max_age_seconds: 60 } });
    const out = toEdge({ ...s, corsMode: "any" }, true).features;
    expect(out.cors).toEqual({ origins: ["*"], max_age_seconds: 60 });
  });

  it("keeps an explicit off and an explicit drop", () => {
    const f: EdgeFeatures = { compression: { mode: "off" }, headers: { origin_security: "drop" }, access_log: { enabled: false, retention_days: 30 } };
    expect(toEdge(fromEdge(f), true).features).toEqual(f);
  });

  it("does not mistake changed row keys for a change", () => {
    const s = fromEdge(full);
    for (const k of ["compression", "headers", "cors", "signed_urls", "access", "rate_limit", "rules", "access_log", "negative"] as const) expect(touched(s, k)).toBe(false);
    expect(touched({ ...s, denyIps: [...s.denyIps, { ...newTextRow(), value: "192.0.2.1" }] }, "access")).toBe(true);
  });
});

describe("new services", () => {
  it("start with compression gzip_br and, for a proxy, the origin's security headers passed on", () => {
    const f = { ...emptyForm(), originKind: "proxy" as const };
    const out = toRequest(f);
    expect(out.compression).toEqual({ mode: "gzip_br" });
    expect(out.headers).toEqual({ origin_security: "pass" });
    for (const k of ["cors", "signed_urls", "access", "rate_limit", "rules", "access_log"]) expect(out).not.toHaveProperty(k);
  });

  it("send no origin security setting for a share folder", () => {
    const out = toRequest(emptyForm());
    expect(out.compression).toEqual({ mode: "gzip_br" });
    expect(out).not.toHaveProperty("headers");
  });

  it("do not get the defaults when the service exists", () => {
    expect(fromRequest(proxyReq()).edge.compression).toBe("off");
    expect(fromRequest(proxyReq()).edge.originSecurity).toBe("drop");
  });
});

describe("building settings", () => {
  const base = fromEdge(undefined);

  it("headers: set and remove rows, HSTS with 0 to undo it", () => {
    const s = { ...base, hstsOn: true, hstsMaxAge: "0", headers: [{ key: 1, action: "set" as const, name: " X-A ", value: "1" }, { key: 2, action: "remove" as const, name: "X-B", value: "" }, { key: 3, action: "set" as const, name: "", value: "ignored" }] };
    expect(toEdge(s, true).features.headers).toEqual({ hsts: { max_age_seconds: 0 }, set: [{ name: "X-A", value: "1" }], remove: ["X-B"] });
  });

  it("a service that became a share service loses pass", () => {
    const s = fromEdge({ headers: { origin_security: "pass", remove: ["X-A"] } });
    expect(toEdge(s, false).features.headers).toEqual({ remove: ["X-A"] });
    expect(toEdge(fromEdge({ headers: { origin_security: "pass" } }), false).features).not.toHaveProperty("headers");
  });

  it("CORS: any site is * alone; a list keeps its order", () => {
    expect(toEdge({ ...base, corsMode: "any" }, true).features.cors).toEqual({ origins: ["*"] });
    const list = { ...base, corsMode: "list" as const, corsOrigins: [{ key: 1, value: "https://b.example" }, { key: 2, value: " " }, { key: 3, value: "https://a.example" }], corsAllow: "Range, X-A" };
    expect(toEdge(list, true).features.cors).toEqual({ origins: ["https://b.example", "https://a.example"], allow_headers: ["Range", "X-A"] });
  });

  it("signed links: the first key signs; an empty second place is not sent", () => {
    expect(toEdge({ ...base, signedOn: true, keyIds: ["scred_a", ""], signedLifetime: "3600" }, true).features.signed_urls).toEqual({ key_ids: ["scred_a"], max_lifetime_seconds: 3600 });
  });

  it("access: one country list, and no unknown_country without one", () => {
    const s = { ...base, denyIps: [{ key: 1, value: "203.0.113.0/24" }], countryMode: "deny" as const, countries: ["RU"], unknownCountry: "allow" as const };
    expect(toEdge(s, true).features.access).toEqual({ deny_ips: ["203.0.113.0/24"], deny_countries: ["RU"], unknown_country: "allow" });
    expect(toEdge({ ...s, countryMode: "off" }, true).features.access).toEqual({ deny_ips: ["203.0.113.0/24"] });
    expect(toEdge({ ...base, unknownCountry: "deny" }, true).features).not.toHaveProperty("access");
  });

  it("removing a whole setting sends it as absent", () => {
    const s = fromEdge(full);
    const out = toEdge({ ...s, signedOn: false, rateOn: false, logOn: false, rules: [], corsMode: "off" }, true).features;
    for (const k of ["signed_urls", "rate_limit", "access_log", "rules", "cors"]) expect(out).not.toHaveProperty(k);
  });

  it("rules: a redirect has nothing else; keep_rest only with a prefix", () => {
    const s = fromEdge({ rules: full.rules! });
    const first = { ...s.rules[0]!, matchKind: "exact" as const };
    const out = toEdge({ ...s, rules: [first, { ...s.rules[1]!, action: "cache" as const, cacheMode: "bypass" as const }] }, true).features.rules!;
    expect(out[0]).toEqual({ name: "old-docs", match: { kind: "exact", path: "/docs/v1/" }, redirect: { to: "/docs/v2/", status: 308, keep_query: true } });
    expect(out[1]).toEqual({ name: "assets", match: { kind: "suffix", path: ".js" }, cache: { mode: "bypass" } });
  });

  it("the negative cache exists only with a proxy origin", () => {
    const s = { ...base, notFoundTtl: "30", redirectTtl: "" };
    expect(toEdge(s, true).negative).toEqual({ not_found_ttl_seconds: 30 });
    expect(toEdge(s, false).negative).toBeUndefined();
    const req = toRequest({ ...fromRequest(proxyReq()), edge: { ...fromRequest(proxyReq()).edge, notFoundTtl: "30" } });
    expect(req.cache?.negative).toEqual({ not_found_ttl_seconds: 30 });
  });

  it("says what is still needed", () => {
    expect(missingEdge({ ...base, signedOn: true })).toEqual(["a signing key"]);
    expect(missingEdge({ ...base, corsMode: "list" })).toEqual(["a site for CORS"]);
    expect(missingEdge({ ...base, countryMode: "allow" })).toEqual(["a country"]);
    expect(missing({ ...fromRequest(proxyReq()), edge: { ...base, rateOn: true } })).toContain("a number of requests for the rate limit");
    expect(missingEdge(fromEdge(full))).toEqual([]);
  });
});

describe("summaries", () => {
  it("say in one line what is on", () => {
    const s = fromEdge(full);
    expect(deliverySummary(s, true, true)).toBe("Compression gzip and Brotli · origin security headers passed on · HTTPS only for 1 d · 2 header changes · 1 site may read");
    expect(accessSummary(s)).toBe("Signed links only · 1 address blocked · only 2 countries · 600 requests per minute");
    expect(rulesSummary(s)).toBe("2 rules · 1 redirect");
    expect(logsSummary(s)).toBe("On · shortened addresses · kept 7 days, at most 256 MiB per server");
  });
  it("say so when nothing is on", () => {
    const s = fromEdge(undefined);
    expect([deliverySummary(s, true, false), accessSummary(s), rulesSummary(s), logsSummary(s)]).toEqual(["Nothing on", "Open to everyone", "No rules", "Off"]);
  });
  it("do not claim origin security headers for a share folder", () => {
    expect(deliverySummary(fromEdge(undefined, undefined, true), false, false)).toBe("Compression gzip and Brotli");
  });
});

describe("protection", () => {
  it("lists the protecting settings", () => {
    expect(protections(full).map((p) => p.field)).toEqual(["signed_urls", "access.deny_ips", "access.allow_countries"]);
    expect(protections({ compression: { mode: "gzip" }, rate_limit: { requests: 1, window_seconds: 1 }, cors: { origins: ["*"] } })).toEqual([]);
  });

  it("names what a change removes, as the server does", () => {
    expect(lostProtection(full, { ...full, signed_urls: undefined })).toEqual(["signed_urls"]);
    expect(lostProtection(full, { ...full, access: undefined })).toEqual(["access"]);
    expect(lostProtection(full, { ...full, access: { allow_countries: ["DE"] } })).toEqual(["access.deny_ips"]);
    expect(lostProtection(full, full)).toEqual([]);
    const alone = { access: { allow_ips: ["192.0.2.1"] } };
    expect(lostProtection(alone, { access: { ...alone.access, allow_countries: ["DE"] } })).toEqual(["access.allow_ips"]);
    expect(lostProtection({ access: { ...alone.access, allow_countries: ["DE"] } }, alone)).toEqual(["access.allow_countries"]);
    expect(lostProtection(undefined, full)).toEqual([]);
    expect(lostProtection(full, undefined)).toEqual(["signed_urls", "access"]);
  });

  it("names what a change adds", () => {
    expect(protectionChange({}, full)).toEqual({ added: ["signed_urls", "access"] });
    expect(protectionChange(full, { compression: full.compression! })).toEqual({ removed: ["signed_urls", "access"] });
    expect(protectionChange(full, full)).toBeNull();
  });

  it("says in plain words what becomes public", () => {
    const l = becomesPublic(["signed_urls", "access.allow_countries", "path_prefix", "future"]);
    expect(l[0]).toMatchObject({ name: "Signed links" });
    expect(l[0]!.effect).toMatch(/Anyone who knows or guesses an address/);
    expect(l[1]!.effect).toMatch(/every country/);
    expect(l[2]!.effect).toMatch(/Another service on the same domain/);
    expect(l[3]).toEqual({ field: "future", name: "future", effect: "The protection future is removed." });
  });

  it("recognises the refusal that asks for allow_unprotect", () => {
    expect(unprotectFields({ code: "failed_precondition", field: "signed_urls", details: { reason: "unprotect", fields: "signed_urls,access.deny_ips" } })).toEqual(["signed_urls", "access.deny_ips"]);
    expect(unprotectFields({ code: "failed_precondition", field: "path_prefix", details: { reason: "unprotect" } })).toEqual(["path_prefix"]);
    expect(unprotectFields({ code: "failed_precondition", details: { reason: "feature_not_built" } })).toBeNull();
    expect(unprotectFields({ code: "conflict", details: { reason: "unprotect" } })).toBeNull();
    expect(unprotectFields(null)).toBeNull();
  });
});

describe("fields", () => {
  it("finds the section of a server field", () => {
    expect(sectionOfField("spec.cors.origins[1]")).toBe("delivery");
    expect(sectionOfField("headers.hsts.max_age_seconds")).toBe("delivery");
    expect(sectionOfField("access.deny_ips[2]")).toBe("access");
    expect(sectionOfField("signed_urls")).toBe("access");
    expect(sectionOfField("rules[3].redirect.to")).toBe("rules");
    expect(sectionOfField("access_log.retention_days")).toBe("logs");
    expect(sectionOfField("cache.negative")).toBeNull();
    expect(sectionOfField("domains[0]")).toBeNull();
    expect(sectionOfField(undefined)).toBeNull();
  });
  it("matches a path and what is below it, not a longer name", () => {
    expect(fieldAt("spec.access.deny_ips[2]", "access.deny_ips")).toBe(true);
    expect(fieldAt("access", "access.deny_ips")).toBe(false);
    expect(fieldAt("access_log", "access")).toBe(false);
    expect(fieldAt("rules[1].match.path", "rules[1]")).toBe(true);
    expect(fieldAt("rules[10]", "rules[1]")).toBe(false);
  });
  it("keeps a stored value that is not among the choices", () => {
    expect(withCurrent(LINK_LIFETIMES, "7200", (v) => `${v} s`).at(-1)).toEqual({ value: "7200", label: "7200 s" });
    expect(withCurrent(LINK_LIFETIMES, "3600", (v) => v)).toHaveLength(LINK_LIFETIMES.length);
  });
});

describe("signing keys and links", () => {
  it("encodes a key as base64url without padding (contract 9.2 test key)", () => {
    expect(base64url(Uint8Array.from({ length: 32 }, (_, i) => i))).toBe("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8");
    expect(base64url(new Uint8Array([251, 255, 254]))).toBe("-__-");
  });
  it("makes 32 random bytes", () => {
    const k = newSigningKey((b) => b.fill(255));
    expect(k).toBe("__________________________________________8");
    expect(newSigningKey()).toMatch(/^[A-Za-z0-9_-]{43}$/);
    expect(newSigningKey()).not.toBe(newSigningKey());
  });
  it("offers the service's domains and zone hosts for a link", () => {
    const zones = [
      { service_id: "svc_a", hostname: "sfo.cdn.example" },
      { service_id: "svc_b", hostname: "other.example" },
      { service_id: "svc_a", hostname: "a.example" },
    ];
    expect(linkHosts(["a.example", "b.example"], zones, "svc_a")).toEqual(["a.example", "b.example", "sfo.cdn.example"]);
  });
});

describe("access log lines", () => {
  it("reads JSON lines and skips what is not an object", () => {
    const text = '{"time":"2026-12-23T10:00:00Z","status":200,"path":"/a"}\n\nnot json\n[1]\n{"time":"2026-12-23T10:00:01Z","status":403,"refused":"address_denied"}\n{"time":"cut';
    expect(parseLogLines(text)).toEqual([
      { time: "2026-12-23T10:00:00Z", status: 200, path: "/a" },
      { time: "2026-12-23T10:00:01Z", status: 403, refused: "address_denied" },
    ]);
  });
});

describe("countries", () => {
  it("has ISO 3166-1 alpha-2 plus XK, without duplicates", () => {
    expect(COUNTRY_CODES).toHaveLength(250);
    expect(new Set(COUNTRY_CODES).size).toBe(250);
    expect(COUNTRY_CODES.every((c) => /^[A-Z]{2}$/.test(c))).toBe(true);
    for (const c of ["DE", "AT", "US", "XK", "ZW"]) expect(COUNTRY_CODES).toContain(c);
  });
  it("names them and sorts by name", () => {
    expect(countryName("DE")).toBe("Germany");
    expect(countryName("XK")).toBe("Kosovo");
    const o = countryOptions();
    expect(o.find((x) => x.value === "AT")).toEqual({ value: "AT", label: "Austria", hint: "AT" });
    expect(o.map((x) => x.label)).toEqual([...o.map((x) => x.label)].sort((a, b) => a.localeCompare(b)));
  });
});

// ---- review notes of P0 and packages B, C/F, G ----

import { checkGaps, onlyServerSentUnknown, sizeText, stepName } from "./model";

describe("pass-through of a whole service (P0 review)", () => {
  it("round-trips every v47 field plus an unknown one, unchanged and in place", () => {
    const req = { ...proxyReq(), ...full, cache: { ...proxyReq().cache!, negative: { not_found_ttl_seconds: 30, redirect_ttl_seconds: 300 } }, zz_future: { deep: [1, { x: true }] } } as ServiceRequest;
    const out = toRequest(fromRequest(req));
    expect(out).toEqual(req);
  });

  it("changing one setting leaves all the others as they came", () => {
    const req = { ...proxyReq(), ...full, zz_future: 1 } as ServiceRequest;
    const f = fromRequest(req);
    const out = toRequest({ ...f, description: "edited", edge: { ...f.edge, compression: "gzip" } });
    expect(out).toEqual({ ...req, description: "edited", compression: { mode: "gzip" } });
  });

  it("sends an emptied protecting list as absent, never as an empty list, and reports the lost protection", () => {
    const f = fromEdge(full);
    const out = toEdge({ ...f, denyIps: [], countries: [] }, true).features;
    expect(out).not.toHaveProperty("access");
    expect(lostProtection(full, out)).toEqual(["access"]);
    const one = toEdge({ ...f, denyIps: [{ key: 1, value: "  " }] }, true).features;
    expect(one.access).toEqual({ allow_countries: ["DE", "AT"], unknown_country: "deny" });
    expect(one.access).not.toHaveProperty("deny_ips");
    expect(lostProtection(full, one)).toEqual(["access.deny_ips"]);
  });
});

describe("strict writes", () => {
  const refusal = (fields: string) => ({ code: "invalid_argument", field: fields.split(",")[0]!, details: { reason: "unknown_field", fields } });
  const server = { name: "a", zz_future: { on: true }, cors: { origins: ["*"], zz: 1 } };

  it("lets a field through that the server itself sent and the form did not change", () => {
    expect(onlyServerSentUnknown(refusal("spec.zz_future"), server, { ...server, name: "b" })).toBe(true);
    expect(onlyServerSentUnknown(refusal("spec.zz_future,spec.cors.zz"), server, server)).toBe(true);
  });

  it("keeps the refusal for a field the console added or changed", () => {
    expect(onlyServerSentUnknown(refusal("spec.deny_ipz"), server, { ...server, deny_ipz: ["192.0.2.1"] })).toBe(false);
    expect(onlyServerSentUnknown(refusal("spec.zz_future"), server, { ...server, zz_future: { on: false } })).toBe(false);
    expect(onlyServerSentUnknown(refusal("spec.zz_future,spec.other"), server, { ...server, other: 1 })).toBe(false);
  });

  it("keeps the refusal when the list of fields was cut short, and for other errors", () => {
    expect(onlyServerSentUnknown(refusal("spec.zz_future,..."), server, server)).toBe(false);
    expect(onlyServerSentUnknown({ code: "invalid_argument", field: "spec.zz_future", details: { reason: "other" } }, server, server)).toBe(false);
    expect(onlyServerSentUnknown({ code: "failed_precondition", details: { reason: "unknown_field", fields: "spec.zz_future" } }, server, server)).toBe(false);
    expect(onlyServerSentUnknown(null, server, server)).toBe(false);
  });
});

describe("edge check answers", () => {
  it("names steps in words and keeps an unknown one", () => {
    expect(stepName("rate_limit")).toBe("Rate limit");
    expect(stepName("future_step")).toBe("future_step");
  });
  it("lists the steps that were not checked, never as passed", () => {
    const steps = [
      { step: "method", result: "pass" },
      { step: "access", result: "not_checked" },
      { step: "rate_limit", result: "not_checked" },
      { step: "signature", result: "not_used" },
    ];
    expect(checkGaps(steps)).toBe("Not checked: Address and country rules, Rate limit.");
    expect(checkGaps(steps.filter((s) => s.result !== "not_checked"))).toBe("");
  });
});

describe("log file sizes", () => {
  it("are readable from bytes to GiB", () => {
    expect([0, 812, 1024, 14 * 1024, 3.2 * 2 ** 20, 256 * 2 ** 20, 2 ** 31].map(sizeText)).toEqual(["0 B", "812 B", "1 KiB", "14 KiB", "3.2 MiB", "256 MiB", "2 GiB"]);
  });
});

import { orderSteps } from "./model";

describe("edge check steps on screen", () => {
  it("puts a stop and unchecked steps first and keeps unused ones aside", () => {
    const s = (step: string, result: string) => ({ step, result });
    const steps = [s("route", "pass"), s("protected_path", "not_used"), s("method", "pass"), s("access", "not_checked"), s("rate_limit", "not_used"), s("signature", "stop")];
    const o = orderSteps(steps);
    expect(o.shown.map((x) => x.step)).toEqual(["access", "signature", "route", "method"]);
    expect(o.unused.map((x) => x.step)).toEqual(["protected_path", "rate_limit"]);
    expect(orderSteps([s("route", "pass")])).toEqual({ shown: [s("route", "pass")], unused: [] });
  });
});

import { logTime, reasonText } from "./model";

describe("reasons and log times in words", () => {
  it("says a refusal in plain words and keeps an unknown code readable", () => {
    expect(reasonText("address_denied")).toBe("the visitor's address is blocked");
    expect(reasonText("signature_missing")).toBe("the link is not signed");
    expect(reasonText("rate_limited")).toBe("too many requests from this visitor");
    expect(reasonText("some_new_reason")).toBe("some new reason");
  });
  it("shortens a log time and leaves anything else alone", () => {
    expect(logTime("2026-12-23T22:01:13.482Z")).toBe("12-23 22:01:13");
    expect(logTime("2026-12-23T22:01:13Z")).toBe("12-23 22:01:13");
    expect(logTime("yesterday")).toBe("yesterday");
  });
});
