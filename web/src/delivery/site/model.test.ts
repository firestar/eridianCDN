import { describe, expect, it } from "vitest";
import type { DnsProvider } from "../acmeDns";
import type { ServiceRequest } from "../api";
import { emptyForm, fromRequest, missing, toRequest, withMode } from "../serviceModel";
import {
  bodyProblem,
  bodyText,
  bodyUnits,
  byDomain,
  DEFAULT_BODY_BYTES,
  dnsChanges,
  fromDelivery,
  isSite,
  joinBytes,
  missingSite,
  modeLabel,
  modeOf,
  modeShort,
  modeSwitch,
  siteDnsBadge,
  siteDnsSettling,
  siteDnsText,
  siteErrorText,
  siteProviderChoices,
  siteRecordWhy,
  siteState,
  siteProblemText,
  splitBytes,
  suggestRateLimit,
  switchProblems,
  toDelivery,
  type ServiceDnsStatus,
  type SiteDnsRecord,
} from "./model";

const site: ServiceRequest = {
  name: "app",
  domains: ["app.example.com", "www.example.com"],
  path_prefix: "/",
  listeners: ["http", "https"],
  origin: {
    kind: "proxy",
    endpoints: [
      { name: "primary", kind: "upstream", url: "https://app.internal:8443", host_from_client: true },
      { name: "fallback-1", kind: "upstream", url: "https://app2.internal:8443", host_header: "app.internal" },
    ],
  },
  targets: { site_ids: ["site_a"] },
  cache: { default_ttl_seconds: 0, max_ttl_seconds: 86400, query: "all", max_object_bytes: 0 },
  tls: { certificate_id: "crt_x" },
  delivery: { mode: "site", max_body_bytes: 33554432, dns: { provider_id: "dnsp_1", ttl: 60 } },
};

const files: ServiceRequest = {
  name: "media",
  domains: ["media.example.com"],
  path_prefix: "/",
  listeners: ["http"],
  origin: { kind: "proxy", endpoints: [{ name: "primary", kind: "upstream", url: "https://origin.example.com", host_header: "origin.example.com" }] },
  targets: { site_ids: ["site_a"] },
  cache: {
    default_ttl_seconds: 300,
    max_ttl_seconds: 86400,
    override_origin: true,
    query: "all",
    max_object_bytes: 0,
    share: { share_id: "shr_1", max_object_bytes: 0, max_total_bytes: 0 },
  },
};

const rec = (name: string, type: "A" | "AAAA", state: SiteDnsRecord["state"], extra: Partial<SiteDnsRecord> = {}): SiteDnsRecord => ({
  name,
  type,
  role: "site",
  wanted: type === "A" ? ["203.0.113.10"] : ["2001:db8::10"],
  found: type === "A" ? ["203.0.113.10"] : ["2001:db8::10"],
  state,
  managed: true,
  checked_at: "2027-01-01T00:00:00Z",
  ...extra,
});
const status = (records: SiteDnsRecord[], extra: Partial<ServiceDnsStatus> = {}): ServiceDnsStatus => ({
  schema: "eridian.service_dns_status/v1",
  service_id: "svc_1",
  dns: { provider_id: "dnsp_1", ttl: 60 },
  records,
  in_sync: records.filter((r) => r.state === "in_sync").length,
  conflicts: records.filter((r) => r.state === "conflict").length,
  errors: records.filter((r) => r.state === "error").length,
  pending: records.filter((r) => !["in_sync", "conflict", "error"].includes(r.state)).length,
  ...extra,
});
const provider = (id: string, name: string, zones: string[]): DnsProvider => ({
  schema: "eridian.dns_provider/v1",
  id,
  name,
  kind: "cloudflare",
  auth_ref: "",
  zones,
  settings: {},
  created_at: "2027-01-01T00:00:00Z",
  used_by: 0,
  revision: 1,
});
const names = { provider: (id: string) => (id === "dnsp_1" ? "Cloudflare main" : id), zones: [] as string[] };

describe("delivery mode", () => {
  it("reads absent and files as files, site as site", () => {
    expect(modeOf({})).toBe("files");
    expect(modeOf({ delivery: { mode: "files" } })).toBe("files");
    expect(isSite({ delivery: { mode: "site" } })).toBe(true);
    expect(isSite(undefined)).toBe(false);
    expect(modeLabel("files")).toBe("Files (cache CDN)");
    expect(modeLabel("site")).toBe("Whole site (pass logins and forms)");
    expect(modeLabel("mirror")).toBe("mirror");
    expect(modeShort("site")).toBe("Whole site");
    expect(modeShort("files")).toBe("Files");
  });

  it("a new service is in files mode and sends no delivery", () => {
    const f = emptyForm();
    expect(f.site.mode).toBe("files");
    expect(toRequest(f).delivery).toBeUndefined();
    expect("delivery" in toRequest(f)).toBe(false);
  });
});

describe("request body limit", () => {
  it("splits bytes into the largest exact unit", () => {
    expect(splitBytes(33554432)).toEqual({ value: "32", unit: "MiB" });
    expect(splitBytes(2 ** 30)).toEqual({ value: "1", unit: "GiB" });
    expect(splitBytes(1024)).toEqual({ value: "1", unit: "KiB" });
    expect(splitBytes(1536 * 1024)).toEqual({ value: "1536", unit: "KiB" });
    expect(splitBytes(1500)).toEqual({ value: "1500", unit: "B" });
  });

  it("joins a number and a unit", () => {
    expect(joinBytes("32", "MiB")).toBe(33554432);
    expect(joinBytes("1.5", "MiB")).toBe(1572864);
    expect(joinBytes(" 1 ", "GiB")).toBe(2 ** 30);
    expect(joinBytes("", "MiB")).toBeUndefined();
    expect(joinBytes("abc", "MiB")).toBeNaN();
    expect(joinBytes("-1", "MiB")).toBeNaN();
  });

  it("offers plain bytes only while a stored value needs them", () => {
    expect(bodyUnits("MiB").map((u) => u.value)).toEqual(["KiB", "MiB", "GiB"]);
    expect(bodyUnits("B").map((u) => u.value)).toEqual(["B", "KiB", "MiB", "GiB"]);
  });

  it("says what is wrong with a limit", () => {
    expect(bodyProblem({ bodyValue: "32", bodyUnit: "MiB" })).toBeUndefined();
    expect(bodyProblem({ bodyValue: "", bodyUnit: "MiB" })).toBeUndefined();
    expect(bodyProblem({ bodyValue: "1", bodyUnit: "KiB" })).toBeUndefined();
    expect(bodyProblem({ bodyValue: "1", bodyUnit: "GiB" })).toBeUndefined();
    expect(bodyProblem({ bodyValue: "0.5", bodyUnit: "KiB" })).toBe("At least 1 KiB.");
    expect(bodyProblem({ bodyValue: "2", bodyUnit: "GiB" })).toBe("At most 1 GiB.");
    expect(bodyProblem({ bodyValue: "x", bodyUnit: "MiB" })).toMatch(/number/);
  });

  it("names a limit", () => {
    expect(bodyText(33554432)).toBe("32 MiB");
    expect(bodyText(undefined)).toBe("32 MiB");
    expect(bodyText(0)).toBe("32 MiB");
    expect(bodyText(2 ** 30)).toBe("1 GiB");
    expect(bodyText(1500)).toBe("1500 bytes");
    expect(DEFAULT_BODY_BYTES).toBe(33554432);
  });
});

describe("delivery form state", () => {
  it("files mode is sent as absent", () => {
    expect(toDelivery(fromDelivery(undefined))).toBeUndefined();
    expect(toDelivery(fromDelivery({ mode: "files" }))).toBeUndefined();
  });

  it("a new site gets the 32 MiB default and no DNS", () => {
    const s = { ...fromDelivery(undefined), mode: "site" };
    expect(s.bodyValue).toBe("32");
    expect(s.bodyUnit).toBe("MiB");
    expect(toDelivery(s)).toEqual({ mode: "site", max_body_bytes: 33554432 });
  });

  it("an empty limit leaves the default to the server", () => {
    expect(toDelivery({ ...fromDelivery(undefined), mode: "site", bodyValue: "" })).toEqual({ mode: "site" });
  });

  it("writes an untouched site setting back as it came", () => {
    for (const d of [
      { mode: "site" as const, max_body_bytes: 33554432 },
      { mode: "site" as const, max_body_bytes: 1500 },
      { mode: "site" as const, max_body_bytes: 8 * 2 ** 20, dns: { provider_id: "dnsp_1", ttl: 60 } },
      { mode: "site" as const, max_body_bytes: 2 ** 30, dns: { provider_id: "dnsp_1", ttl: 120, adopt: true, families: "ipv4" as const } },
      { mode: "site" as const, max_body_bytes: 2 ** 30, dns: { provider_id: "dnsp_1", ttl: 300, adopt: false, families: "dual" as const } },
    ])
      expect(toDelivery(fromDelivery(d))).toEqual(d);
  });

  it("keeps fields this console does not show", () => {
    const d = { mode: "site", max_body_bytes: 1024, later: { x: 1 }, dns: { provider_id: "dnsp_1", ttl: 60, weight: 3 } } as never;
    expect(toDelivery(fromDelivery(d))).toEqual(d);
  });

  it("keeps a mode set outside the console untouched", () => {
    const d = { mode: "mirror", max_body_bytes: 5 } as never;
    expect(toDelivery(fromDelivery(d))).toEqual(d);
  });

  it("builds the DNS setting from the form", () => {
    const s = { ...fromDelivery(undefined), mode: "site", dnsProvider: "dnsp_9", dnsTtl: 300, dnsAdopt: true, dnsFamilies: "ipv4" as const };
    expect(toDelivery(s)).toEqual({ mode: "site", max_body_bytes: 33554432, dns: { provider_id: "dnsp_9", ttl: 300, adopt: true, families: "ipv4" } });
    // Turning adopt off on a service that had it on says so.
    const had = fromDelivery({ mode: "site", dns: { provider_id: "dnsp_1", ttl: 60, adopt: true } });
    expect(toDelivery({ ...had, dnsAdopt: false })?.dns).toEqual({ provider_id: "dnsp_1", ttl: 60, adopt: false });
    // No provider: DNS is the operator's.
    expect(toDelivery({ ...had, dnsProvider: "" })?.dns).toBeUndefined();
  });

  it("defaults the site TTL to 60 s", () => {
    expect(fromDelivery({ mode: "site" }).dnsTtl).toBe(60);
    expect(fromDelivery({ mode: "site", dns: { provider_id: "dnsp_1" } }).dnsTtl).toBe(60);
  });
});

describe("service form in site mode", () => {
  it("round-trips a site service", () => {
    expect(toRequest(fromRequest(site))).toEqual(site);
  });

  it("round-trips a files service without a delivery field", () => {
    const back = toRequest(fromRequest(files));
    expect(back).toEqual(files);
    expect("delivery" in back).toBe(false);
  });

  it("switching to a whole site leaves out what site mode does not have", () => {
    const f0 = fromRequest(files);
    const f = { ...f0, ...withMode(f0, "site") };
    const req = toRequest(f);
    expect(req.delivery).toEqual({ mode: "site", max_body_bytes: 33554432 });
    expect(req.cache?.default_ttl_seconds).toBe(0);
    expect(req.cache?.override_origin).toBeUndefined();
    expect(req.cache?.share).toBeUndefined();
    expect(req.cache?.max_ttl_seconds).toBe(86400);
    // Switching back restores every setting: nothing in the form was rewritten.
    expect(toRequest({ ...f, ...withMode(f, "files") })).toEqual(files);
  });

  it("a share origin becomes a proxy with one endpoint", () => {
    const f0 = emptyForm();
    expect(f0.originKind).toBe("share");
    const p = withMode(f0, "site");
    expect(p.originKind).toBe("proxy");
    expect(p.endpoints).toHaveLength(1);
    expect(p.site?.mode).toBe("site");
    // A proxy origin keeps its endpoints.
    const f1 = fromRequest(files);
    expect(withMode(f1, "site").endpoints).toBeUndefined();
    expect(withMode(f1, "site").originKind).toBeUndefined();
  });

  it("sends the visitor's host name only in site mode, and never with a fixed one", () => {
    const f = fromRequest(site);
    expect(f.endpoints[0]!.hostFromClient).toBe(true);
    expect(f.endpoints[1]!.hostFromClient).toBe(false);
    // The fixed name typed before is kept in the form but not sent with the flag.
    f.endpoints[0] = { ...f.endpoints[0]!, hostHeader: "app.internal" };
    const e0 = toRequest(f).origin.endpoints![0]!;
    expect(e0.host_from_client).toBe(true);
    expect(e0.host_header).toBeUndefined();
    // In files mode the flag is not sent and the fixed name is.
    const e1 = toRequest({ ...f, ...withMode(f, "files") }).origin.endpoints![0]!;
    expect(e1.host_from_client).toBeUndefined();
    expect(e1.host_header).toBe("app.internal");
  });

  it("names what a whole site still needs", () => {
    const f0 = fromRequest(site);
    expect(missing(f0)).toEqual([]);
    expect(missing({ ...f0, site: { ...f0.site, bodyValue: "2", bodyUnit: "GiB" } })).toContain("a request body limit between 1 KiB and 1 GiB");
    const object = { ...f0, endpoints: [{ ...f0.endpoints[0]!, kind: "object" as const }] };
    expect(missing(object)).toContain("HTTP(S) upstream endpoints only for the whole site");
    expect(missingSite(f0.site, { proxy: false, endpointKinds: [] })).toEqual(["a proxy origin for the whole site"]);
    // Files mode asks for none of it.
    expect(missingSite({ ...f0.site, mode: "files", bodyValue: "x" }, { proxy: false, endpointKinds: ["object"] })).toEqual([]);
  });

  it("suggests a rate limit for a whole site without one", () => {
    expect(suggestRateLimit({ mode: "site" }, { rateOn: false })).toBe(true);
    expect(suggestRateLimit({ mode: "site" }, { rateOn: true })).toBe(false);
    expect(suggestRateLimit({ mode: "files" }, { rateOn: false })).toBe(false);
  });
});

describe("DNS provider for the domains", () => {
  const providers = [provider("dnsp_2", "Other", ["other.net"]), provider("dnsp_1", "Main", ["example.com"]), provider("dnsp_3", "Half", ["app.example.com"])];

  it("puts providers that cover every domain first and says why the others cannot be chosen", () => {
    const c = siteProviderChoices(providers, ["app.example.com", "WWW.example.com."]);
    expect(c.map((x) => [x.provider.id, x.covers])).toEqual([
      ["dnsp_1", true],
      ["dnsp_3", false],
      ["dnsp_2", false],
    ]);
    expect(c[1]!.reason).toBe("does not cover www.example.com");
    expect(c[2]!.reason).toBe("does not cover these domains");
  });

  it("does not check before a domain is entered", () => {
    expect(siteProviderChoices(providers, []).every((c) => c.covers)).toBe(true);
  });

  it("names the setting in one line", () => {
    expect(siteDnsText(undefined, names.provider)).toBe("Not kept by Eridian");
    expect(siteDnsText({ provider_id: "dnsp_1", ttl: 60 }, names.provider)).toBe("Cloudflare main · TTL 60 s · IPv4 and IPv6 · adopt existing records off");
    expect(siteDnsText({ provider_id: "dnsp_1", adopt: true, families: "ipv4" }, names.provider)).toBe("Cloudflare main · TTL 60 s · IPv4 only · adopt existing records on");
  });
});

describe("DNS status per domain", () => {
  const st = status([
    rec("app.example.com", "AAAA", "in_sync"),
    rec("app.example.com", "A", "in_sync"),
    rec("www.example.com", "A", "conflict", { found: ["198.51.100.7"], managed: false }),
    rec("api.example.com", "A", "error", { reason: "provider: rate limited", found: [] }),
  ]);

  it("lists the service's domains in order, each with its worst state", () => {
    const d = byDomain(["app.example.com", "www.example.com", "api.example.com", "new.example.com"], st);
    expect(d.map((x) => [x.domain, x.state, x.records.map((r) => r.type).join("+")])).toEqual([
      ["app.example.com", "in_sync", "A+AAAA"],
      ["www.example.com", "conflict", "A"],
      ["api.example.com", "error", "A"],
      // Not written yet.
      ["new.example.com", "pending", ""],
    ]);
  });

  it("keeps a name that is still being removed", () => {
    const d = byDomain(["app.example.com"], status([rec("app.example.com", "A", "in_sync"), rec("old.example.com", "A", "removing", { role: "stale", wanted: [] })]));
    expect(d.map((x) => [x.domain, x.state])).toEqual([
      ["app.example.com", "in_sync"],
      ["old.example.com", "removing"],
    ]);
  });

  it("gives one badge: errors, then conflicts, kept, pending, in sync", () => {
    const dns = { provider_id: "dnsp_1" };
    expect(siteDnsBadge(undefined, null)).toEqual({ tone: "muted", text: "Not kept by Eridian" });
    expect(siteDnsBadge(dns, null)).toEqual({ tone: "muted", text: "Checking" });
    expect(siteDnsBadge(dns, st)).toEqual({ tone: "bad", text: "1 error" });
    expect(siteDnsBadge(dns, status([rec("a.example.com", "A", "conflict"), rec("b.example.com", "A", "conflict")]))).toEqual({ tone: "warn", text: "2 conflicts" });
    expect(siteDnsBadge(dns, status([rec("a.example.com", "A", "kept")]))).toEqual({ tone: "warn", text: "No edge serving" });
    expect(siteDnsBadge(dns, status([rec("a.example.com", "A", "creating")]))).toEqual({ tone: "accent", text: "Pending" });
    expect(siteDnsBadge(dns, status([rec("a.example.com", "A", "in_sync")]))).toEqual({ tone: "good", text: "In sync" });
    expect(siteDnsBadge(dns, status([], { last_error: "timeout" }))).toEqual({ tone: "bad", text: "Provider error" });
    expect(siteDnsBadge(undefined, status([rec("a.example.com", "A", "removing")]))).toEqual({ tone: "accent", text: "Removing records" });
  });

  it("polls faster only while a record is being written", () => {
    expect(siteDnsSettling(status([rec("a.example.com", "A", "updating")]))).toBe(true);
    expect(siteDnsSettling(status([rec("a.example.com", "A", "kept"), rec("a.example.com", "AAAA", "conflict")]))).toBe(false);
    expect(siteDnsSettling(null)).toBe(false);
  });

  it("says why in plain words", () => {
    expect(siteRecordWhy(rec("a.example.com", "A", "conflict"))).toMatch(/Adopt it/);
    expect(siteRecordWhy(rec("a.example.com", "A", "error", { reason: "provider: rate limited" }))).toBe("provider: rate limited");
    expect(siteRecordWhy(rec("a.example.com", "A", "kept"))).toMatch(/No edge can serve/);
    expect(siteRecordWhy(rec("a.example.com", "A", "in_sync", { node_names: ["sfo-edge-01", "lax-edge-01"] }))).toBe("Edges serving the site: sfo-edge-01, lax-edge-01");
    expect(siteRecordWhy(rec("a.example.com", "A", "removing", { role: "stale" }))).toMatch(/no longer wanted/);
  });

  it("badges a state a newer controller sends", () => {
    expect(siteState("kept")).toEqual({ label: "Kept", tone: "warn" });
    expect(siteState("half_open")).toEqual({ label: "half open", tone: "muted" });
  });
});

describe("switching a live service between modes", () => {
  it("is nothing when the mode stays", () => {
    expect(modeSwitch(files, { ...files, domains: ["other.example.com"] }, names)).toBeNull();
    expect(modeSwitch(site, site, names)).toBeNull();
    // A new service is not a switch.
    expect(modeSwitch(undefined, site, names)).toBeNull();
  });

  it("files to site: requests, cache, DNS and what to settle", () => {
    const next: ServiceRequest = { ...files, cache: { ...files.cache!, default_ttl_seconds: 0 }, delivery: { mode: "site", max_body_bytes: 8 * 2 ** 20, dns: { provider_id: "dnsp_1", ttl: 60 } } };
    delete next.cache!.override_origin;
    delete next.cache!.share;
    const sw = modeSwitch(files, next, { ...names, zones: ["sfo.cdn.example.com"] })!;
    expect([sw.from, sw.to]).toEqual(["files", "site"]);
    expect(sw.requests[0]).toMatch(/GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS/);
    expect(sw.requests[0]).toMatch(/8 MiB/);
    expect(sw.requests.join(" ")).toMatch(/Cookies and sign-in headers are passed to the origin/);
    expect(sw.requests.join(" ")).toMatch(/media\.example\.com .*without a redirect/);
    expect(sw.cache.join(" ")).toMatch(/cookie or a sign-in header always go to the origin/);
    expect(sw.dns[0]).toMatch(/media\.example\.com at Cloudflare main \(TTL 60 s\)/);
    expect(sw.dns[1]).toMatch(/reported as conflicts/);
    expect(sw.notes.join(" ")).toMatch(/Zone routes still point at this service \(sfo\.cdn\.example\.com\)/);
    expect(sw.notes.join(" ")).toMatch(/No rate limit is set/);
  });

  it("files to site says which cache settings end", () => {
    // The draft still carries them when it was made through the API.
    const sw = modeSwitch(files, { ...files, delivery: { mode: "site" } }, names)!;
    const text = sw.cache.join(" ");
    expect(text).toMatch(/default cache time of 5 min ends/);
    expect(text).toMatch(/Ignore origin max-age/);
    expect(text).toMatch(/Saving cached files to a share ends/);
    expect(sw.dns).toEqual(["DNS stays yours: point media.example.com at the edges that serve the site."]);
  });

  it("files to site without a cache says every request goes to the origin", () => {
    const { cache: _c, ...bare } = files;
    expect(modeSwitch(bare, { ...bare, delivery: { mode: "site" } }, names)!.cache).toEqual(["Nothing is cached: edge caching is off, so every request goes to the origin."]);
  });

  it("leaves out notes that are already settled", () => {
    const sw = modeSwitch(files, { ...files, delivery: { mode: "site" }, rate_limit: { requests: 600, window_seconds: 60 }, headers: { origin_security: "pass" } }, names)!;
    expect(sw.notes).toEqual([]);
  });

  it("site to files: logins stop, cookies stop, DNS records are removed", () => {
    const { delivery: _d, ...next } = site;
    const sw = modeSwitch(site, { ...next, cache: { ...site.cache!, default_ttl_seconds: 300 } }, names)!;
    expect([sw.from, sw.to]).toEqual(["site", "files"]);
    expect(sw.requests.join(" ")).toMatch(/POST, PUT, PATCH and DELETE get 405/);
    expect(sw.cache[0]).toMatch(/default cache time of 5 min, for everybody/);
    expect(sw.dns[0]).toMatch(/removes the ones it created at Cloudflare main/);
  });
});

describe("DNS records that change with a draft", () => {
  const { delivery: _d, ...asFiles } = site;

  it("a new site with DNS creates a record per domain and family", () => {
    const c = dnsChanges(asFiles, site, null);
    expect(c.map((x) => `${x.name} ${x.type} ${x.change}`)).toEqual(["app.example.com A create", "app.example.com AAAA create", "www.example.com A create", "www.example.com AAAA create"]);
  });

  it("IPv4 only creates no AAAA", () => {
    const next = { ...site, delivery: { mode: "site" as const, dns: { provider_id: "dnsp_1", families: "ipv4" as const } } };
    expect(dnsChanges(asFiles, next, null).map((x) => x.type)).toEqual(["A", "A"]);
  });

  it("no DNS setting changes nothing", () => {
    expect(dnsChanges(asFiles, { ...site, delivery: { mode: "site" } }, null)).toEqual([]);
    expect(dnsChanges(files, files, null)).toEqual([]);
  });

  it("leaving site mode removes the records Eridian keeps", () => {
    const st = status([rec("app.example.com", "A", "in_sync"), rec("www.example.com", "A", "conflict", { managed: false, found: ["198.51.100.7"] })]);
    const c = dnsChanges(site, asFiles, st);
    // The record Eridian never owned is not touched.
    expect(c).toEqual([{ name: "app.example.com", type: "A", change: "remove", detail: "203.0.113.10 is removed" }]);
  });

  it("a record that is already there is adopted or reported as a conflict", () => {
    const st = status([rec("app.example.com", "A", "conflict", { managed: false, found: ["198.51.100.7"] })]);
    const next = (adopt: boolean) => ({ ...site, domains: ["app.example.com"], delivery: { mode: "site" as const, dns: { provider_id: "dnsp_1", families: "ipv4" as const, adopt } } });
    expect(dnsChanges(site, next(false), st)[0]).toMatchObject({ change: "conflict" });
    expect(dnsChanges(site, next(true), st)[0]).toMatchObject({ change: "adopt", detail: "198.51.100.7 is replaced by the edges serving the site" });
  });

  it("a dropped domain loses its records, a changed TTL updates them", () => {
    const st = status([rec("app.example.com", "A", "in_sync"), rec("www.example.com", "A", "in_sync")]);
    const next = { ...site, domains: ["app.example.com"], delivery: { mode: "site" as const, dns: { provider_id: "dnsp_1", ttl: 300, families: "ipv4" as const } } };
    expect(dnsChanges(site, next, st).map((x) => `${x.name} ${x.type} ${x.change}`)).toEqual(["app.example.com A update", "www.example.com A remove"]);
  });

  it("another provider removes the old records and creates new ones", () => {
    const st = status([rec("app.example.com", "A", "in_sync")]);
    const next = { ...site, domains: ["app.example.com"], delivery: { mode: "site" as const, dns: { provider_id: "dnsp_2", families: "ipv4" as const } } };
    expect(dnsChanges(site, next, st).map((x) => x.change).sort()).toEqual(["create", "remove"]);
  });
});

describe("refusals in plain words", () => {
  const ctx = {
    domains: ["app.example.com", "www.example.com"],
    zone: (id: string) => (id === "zone_1" ? "sfo.cdn.example.com" : undefined),
    service: (id: string) => (id === "svc_2" ? "shop" : undefined),
    site: true,
  };
  const e = (field: string, reason = "", details: Record<string, string> = {}, message = "raw") => ({ code: "x", field, message, details: { ...(reason ? { reason } : {}), ...details } });

  it("explains the mode refusals", () => {
    expect(siteErrorText(e("delivery.mode", "feature_not_built", { feature: "site_delivery" }), ctx)).toMatch(/cannot serve whole sites yet/);
    expect(siteErrorText(e("delivery.mode", "site_has_zones", { zone_ids: "zone_1, zone_9" }), ctx)).toBe(
      "Zone routes still point at this service (sfo.cdn.example.com, zone_9). Remove them first: a whole site is served on its own domains, without a lookup redirect.",
    );
    expect(siteErrorText(e("delivery.mode", "unsupported"), ctx)).toMatch(/Upgrade the servers first/);
    expect(siteErrorText(e("spec.delivery.mode"), ctx)).toBe("Choose Files or Whole site.");
  });

  it("names the domain and what holds it", () => {
    expect(siteErrorText(e("domains[1]", "zone_hostname", { zone_id: "zone_1" }), ctx)).toBe(
      "www.example.com is already the hostname of a zone route. A whole site cannot share a domain with a zone route: remove the zone route or use another domain.",
    );
    expect(siteErrorText(e("domains[0]", "edge_domain", { zone_id: "zone_1" }), ctx)).toMatch(/edge domain of zone “sfo\.cdn\.example\.com”/);
    expect(siteErrorText(e("domains[0]", "edge_domain", { zone_id: "zone_x" }), ctx)).toMatch(/^app\.example\.com sits one level below the edge domain of another zone/);
    expect(siteErrorText(e("domains[0]", "domain_dns_owner", { service_id: "svc_2" }), ctx)).toMatch(/kept by service “shop”/);
    // A service the user may not see is not named.
    expect(siteErrorText(e("domains[0]", "domain_dns_owner", { service_id: "svc_hidden" }), ctx)).toMatch(/kept by another service/);
  });

  it("explains the zone editor's refusals", () => {
    expect(siteErrorText(e("service_id", "site_mode"))).toMatch(/cannot have a zone route/);
    expect(siteErrorText(e("hostname", "site_domain", { service_id: "svc_2" }), ctx)).toBe("This hostname is a domain of whole-site service “shop”. Use another hostname.");
    expect(siteErrorText(e("edge_domain", "site_domain", { service_id: "svc_2" }), ctx)).toMatch(/one level below this edge domain/);
  });

  it("explains the field limits", () => {
    expect(siteErrorText(e("delivery.max_body_bytes", "", {}, "max_body_bytes must be 1024-1073741824"), ctx)).toBe("The request body limit must be between 1 KiB and 1 GiB.");
    expect(siteErrorText(e("delivery.max_body_bytes", "", {}, "max_body_bytes applies to delivery mode site only"), ctx)).toMatch(/only applies in Whole site mode/);
    expect(siteErrorText(e("delivery.dns.ttl"), ctx)).toBe("The DNS TTL must be between 30 and 86400 seconds.");
    expect(siteErrorText(e("delivery.dns.provider_id"), ctx)).toMatch(/Choose one that covers them all/);
    expect(siteErrorText(e("delivery.dns"), ctx)).toMatch(/only kept in Whole site mode/);
    expect(siteErrorText(e("origin.endpoints[0].host_from_client", "", {}, "host_from_client needs delivery mode site"), ctx)).toMatch(/only be sent in Whole site mode/);
    expect(siteErrorText(e("origin.endpoints[1].host_from_client", "", {}, "host_from_client cannot be set with host_header"), ctx)).toMatch(/not both/);
  });

  it("explains cache and origin refusals only for a whole site", () => {
    expect(siteErrorText(e("cache.default_ttl_seconds"), ctx)).toMatch(/no default cache time/);
    expect(siteErrorText(e("cache.share"), ctx)).toMatch(/not available in Whole site mode/);
    expect(siteErrorText(e("origin.kind"), ctx)).toMatch(/needs a proxy origin/);
    expect(siteErrorText(e("origin.endpoints[0].kind"), ctx)).toMatch(/Object storage cannot answer logins/);
    // A files service keeps the controller's own message.
    expect(siteErrorText(e("cache.default_ttl_seconds", "", {}, "default_ttl_seconds must be 0-31536000"), { ...ctx, site: false })).toBeUndefined();
    // The controller's message says it even when the form does not know.
    expect(siteErrorText(e("origin.kind", "", {}, "delivery mode site needs a proxy origin (origin.kind proxy)"))).toMatch(/needs a proxy origin/);
  });

  it("leaves other refusals alone", () => {
    expect(siteErrorText(e("name"), ctx)).toBeUndefined();
    expect(siteErrorText(e("domains[0]", "", { service_id: "svc_2" }), ctx)).toBeUndefined();
  });
});

describe("preview problems of a switch", () => {
  it("keeps the ones about the mode, old servers and the site notes", () => {
    const problems = [
      { code: "unsupported", field: "delivery.mode", details: { reason: "unsupported" } },
      { code: "warning", field: "signed_urls", details: { reason: "site_signed" } },
      { code: "warning", field: "headers.origin_security", details: { reason: "site_origin_security" } },
      { code: "warning", field: "domains[0]", details: { reason: "site_domain_shared" } },
      { code: "warning", field: "cache.sync" },
      { code: "warning", field: "delivery.dns.provider_id" },
    ];
    expect(switchProblems(problems).map((p) => p.field)).toEqual(["delivery.mode", "signed_urls", "headers.origin_security", "domains[0]", "delivery.dns.provider_id"]);
  });
});

describe("preview problems in the editor", () => {
  it("puts an error in plain words and keeps a warning's own message", () => {
    const error = { severity: "error", code: "failed_precondition", field: "delivery.mode", message: "service has zone routes (zone_1)", details: { reason: "site_has_zones", zone_ids: "zone_1" } };
    expect(siteProblemText(error, { zone: () => "sfo.cdn.example.com" })).toMatch(/^Zone routes still point at this service \(sfo\.cdn\.example\.com\)/);
    // The warning names the server; the plain text for the error would say no server can serve the site.
    const warning = { severity: "warning", code: "unsupported", field: "delivery.mode", message: "lax-edge-01 does not support site_delivery", details: { reason: "unsupported" } };
    expect(siteProblemText(warning)).toBe("lax-edge-01 does not support site_delivery");
    // Anything else stays as the controller said it.
    expect(siteProblemText({ severity: "error", code: "invalid_argument", field: "name", message: "name is required" })).toBe("name is required");
  });
});