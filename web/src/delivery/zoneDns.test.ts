import { describe, expect, it } from "vitest";
import { builtinSource, conditionLabel, zoneDnsAlertHref } from "../ops/model";
import type { DnsProvider } from "./acmeDns";
import { zoneDnsHref } from "./serviceModel";
import {
  countsText,
  dnsBadge,
  dnsDetail,
  dnsRollup,
  dnsSettingText,
  edgeHost,
  edgeLabel,
  foundParts,
  previewChange,
  previewRecords,
  providerChoices,
  publicAddrs,
  recordWhy,
  renamedHosts,
  settling,
  ttlOptions,
  until,
  usedByText,
  type PreviewNode,
  type ZoneDnsRecord,
  type ZoneDnsState,
  type ZoneDnsStatus,
} from "./zoneDns";

const rec = (name: string, state: ZoneDnsState, over: Partial<ZoneDnsRecord> = {}): ZoneDnsRecord => ({
  name,
  type: "A",
  role: "edge",
  wanted: ["203.0.113.1"],
  found: state === "in_sync" ? ["203.0.113.1"] : [],
  state,
  managed: state === "in_sync",
  checked_at: "2026-12-21T08:52:10Z",
  ...over,
});

function status(records: ZoneDnsRecord[], over: Partial<ZoneDnsStatus> = {}): ZoneDnsStatus {
  const n = (s: ZoneDnsState[]) => records.filter((r) => s.includes(r.state)).length;
  return {
    schema: "eridian.zone_dns_status/v1",
    zone_id: "zone_1",
    dns: { provider_id: "dnsp_1" },
    provider_name: "Cloudflare main",
    provider_kind: "cloudflare",
    records,
    in_sync: n(["in_sync"]),
    conflicts: n(["conflict"]),
    errors: n(["error"]),
    pending: n(["pending", "creating", "updating", "removing", "no_address"]),
    last_sync: "2026-12-21T08:52:10Z",
    ...over,
  };
}

const dns = { provider_id: "dnsp_1" };
const agoText = () => "2 min ago";

describe("zone DNS status summary", () => {
  it("shows not managed, checking and in sync", () => {
    expect(dnsBadge(null, undefined)).toEqual({ tone: "muted", text: "Not managed" });
    expect(dnsDetail(undefined, undefined, agoText)).toBe("records are yours to keep");
    expect(dnsBadge(dns, undefined)).toEqual({ tone: "muted", text: "Checking" });
    const st = status([rec("a.cdn.example.com", "in_sync"), rec("b.cdn.example.com", "in_sync"), rec("c.cdn.example.com", "in_sync")]);
    expect(dnsBadge(dns, st)).toEqual({ tone: "good", text: "In sync" });
    expect(dnsDetail(dns, st, agoText)).toBe("Cloudflare main · 3 records · 2 min ago");
    expect(countsText(st)).toBe("3 checked, 3 in sync");
    const bare = status([rec("a.cdn.example.com", "in_sync"), rec("zone.example.com", "no_address", { wanted: [] })]);
    expect(dnsBadge(dns, bare)).toEqual({ tone: "good", text: "In sync" });
    expect(dnsDetail(dns, bare, agoText)).toBe("Cloudflare main · 2 records (1 without an address) · 2 min ago");
    expect(countsText(bare)).toBe("2 checked, 1 in sync, 1 without an address");
    expect(countsText(status([rec("a.cdn.example.com", "creating"), rec("zone.example.com", "no_address", { wanted: [] })]))).toBe("2 checked, 0 in sync, 1 pending, 1 without an address");
  });

  it("puts errors before conflicts before pending work", () => {
    const conflict = rec("b.cdn.example.com", "conflict", { found: ["198.51.100.7"] });
    const one = status([rec("a.cdn.example.com", "in_sync"), conflict]);
    expect(dnsBadge(dns, one)).toEqual({ tone: "warn", text: "1 conflict" });
    expect(dnsDetail(dns, one, agoText)).toBe("b.cdn.example.com has another value");
    expect(countsText(one)).toBe("2 checked, 1 in sync, 1 conflict");
    const two = status([conflict, rec("c.cdn.example.com", "conflict"), rec("d.cdn.example.com", "error", { reason: "HTTP 500" }), rec("e.cdn.example.com", "creating")]);
    expect(dnsBadge(dns, two)).toEqual({ tone: "bad", text: "1 error" });
    expect(dnsDetail(dns, two, agoText)).toBe("d.cdn.example.com could not be written");
    expect(dnsBadge(dns, status([conflict, rec("c.cdn.example.com", "conflict")]))).toEqual({ tone: "warn", text: "2 conflicts" });
    expect(dnsDetail(dns, status([conflict, rec("c.cdn.example.com", "conflict")]), agoText)).toBe("b.cdn.example.com has another value · +1 more");
    expect(dnsBadge(dns, status([rec("a.cdn.example.com", "in_sync"), rec("e.cdn.example.com", "updating")]))).toEqual({ tone: "accent", text: "Pending" });
    expect(dnsBadge(dns, status([], { last_error: "401 from the provider" }))).toEqual({ tone: "bad", text: "Provider error" });
    expect(dnsBadge(dns, status([]))).toEqual({ tone: "muted", text: "No records" });
    expect(dnsBadge(dns, status([rec("a.cdn.example.com", "no_address", { wanted: [] })]))).toEqual({ tone: "muted", text: "No address" });
  });

  it("reports records still being removed after DNS was turned off", () => {
    const st = status([rec("a.cdn.example.com", "removing", { role: "stale", wanted: [], managed: true })], {});
    expect(dnsBadge(null, st)).toEqual({ tone: "accent", text: "Removing records" });
    expect(dnsDetail(null, st, agoText)).toBe("1 record left to remove");
  });

  it("polls only while a record is being checked or written", () => {
    expect(settling(undefined)).toBe(false);
    expect(settling(status([rec("a", "in_sync"), rec("b", "conflict"), rec("c", "error"), rec("d", "no_address")]))).toBe(false);
    for (const s of ["pending", "creating", "updating", "removing"] as const) expect(settling(status([rec("a", s)]))).toBe(true);
  });

  it("rolls the managed zones up for the list header", () => {
    const zones = [{ id: "z1", dns }, { id: "z2", dns }, { id: "z3" }, { id: "z4", dns }];
    const by = { z1: status([rec("a", "in_sync")]), z2: status([rec("b", "conflict")]) };
    expect(dnsRollup(zones, by)).toBe("DNS: 1 in sync · 1 needs attention · 1 pending");
    expect(dnsRollup([{ id: "z1", dns }], by)).toBe("DNS: 1 in sync");
    expect(dnsRollup([{ id: "z3" }, { id: "z5", dns: null }], by)).toBe("");
  });

  it("words the next pass and the setting", () => {
    const now = Date.parse("2026-12-21T09:00:00Z");
    expect(until("2026-12-21T09:04:00Z", now)).toBe("in 4 min");
    expect(until("2026-12-21T09:00:20Z", now)).toBe("in 20 s");
    expect(until("2026-12-21T08:59:00Z", now)).toBe("now");
    const name = (id: string) => (id === "dnsp_1" ? "Cloudflare main" : id);
    expect(dnsSettingText(null, name)).toBe("Not managed");
    expect(dnsSettingText({ provider_id: "dnsp_1" }, name)).toBe("Cloudflare main · TTL 300 s · IPv4 and IPv6 · take over off");
    expect(dnsSettingText({ provider_id: "dnsp_2", ttl: 60, adopt: true, families: "ipv4" }, name)).toBe("dnsp_2 · TTL 60 s · IPv4 only · take over on");
    expect(ttlOptions(300).map((t) => t.value)).toEqual([60, 300, 3600]);
    expect(ttlOptions(120).map((t) => t.value)).toEqual([60, 120, 300, 3600]);
  });

  it("explains each record and marks the values that differ", () => {
    expect(recordWhy(rec("a", "conflict", { found: ["198.51.100.7"], reason: "a A already holds 198.51.100.7" }))).toBe("Existing record not created by Eridian; take over is off.");
    expect(recordWhy(rec("a", "error", { reason: "HTTP 500 from the provider" }))).toBe("HTTP 500 from the provider");
    expect(recordWhy(rec("a", "in_sync", { role: "zone", node_names: ["sfo-lookup-01", "sfo-lookup-02"] }))).toBe("Lookup sfo-lookup-01, sfo-lookup-02");
    expect(recordWhy(rec("a", "in_sync", { role: "fallback_edge", node_names: ["lax-edge-01"] }))).toBe("Fallback edge lax-edge-01");
    expect(recordWhy(rec("a", "removing", { role: "stale", wanted: [] }))).toBe("Created by Eridian; nothing wants it any more.");
    expect(foundParts({ wanted: ["203.0.113.1", "203.0.113.2"], found: ["198.51.100.7", "203.0.113.2"] })).toEqual([
      { value: "198.51.100.7", differs: true },
      { value: "203.0.113.2", differs: false },
    ]);
  });
});

const prov = (id: string, name: string, zones: string[], used_by = 0, used_by_zones?: number): DnsProvider => ({
  schema: "eridian.dns_provider/v1",
  id,
  name,
  kind: "cloudflare",
  auth_ref: "scred_x",
  zones,
  settings: {},
  created_at: "",
  used_by,
  ...(used_by_zones === undefined ? {} : { used_by_zones }),
  revision: 1,
});

describe("DNS provider coverage", () => {
  const ps = [prov("dnsp_net", "Route 53 prod", ["example.net"]), prov("dnsp_com", "Cloudflare main", ["example.com"]), prov("dnsp_eu", "Azure eu", ["eu.cdn.example.com"])];

  it("offers providers covering both names and disables the rest with the reason", () => {
    const out = providerChoices(ps, "EU.cdn.example.com.", "cdn.example.com");
    expect(out.map((c) => [c.provider.id, c.covers])).toEqual([
      ["dnsp_com", true],
      ["dnsp_eu", false],
      ["dnsp_net", false],
    ]);
    expect(out[1]!.reason).toBe("does not cover cdn.example.com");
    expect(out[2]!.reason).toBe("does not cover these names");
  });

  it("needs the edge domain covered too and does not check empty names", () => {
    expect(providerChoices(ps, "eu.cdn.example.com", "edge.example.net").every((c) => !c.covers)).toBe(true);
    expect(providerChoices(ps, "", "").every((c) => c.covers)).toBe(true);
    expect(providerChoices(ps, "eu.cdn.example.com", "").filter((c) => c.covers).map((c) => c.provider.id)).toEqual(["dnsp_eu", "dnsp_com"]);
  });

  it("counts certificates and zones apart", () => {
    expect(usedByText(prov("a", "a", [], 4, 3))).toBe("used by 1 certificate · 3 zones");
    expect(usedByText(prov("a", "a", [], 2))).toBe("used by 2 certificates");
    expect(usedByText(prov("a", "a", [], 1, 1))).toBe("used by 1 zone");
    expect(usedByText(prov("a", "a", [], 0, 0))).toBe("not used");
  });
});

describe("edge host names", () => {
  it("uses the name when it is a DNS label, else the host name's first label", () => {
    expect(edgeLabel({ name: "SFO-Edge-01", hostname: "ip-10-0-0-5.internal" })).toBe("sfo-edge-01");
    expect(edgeLabel({ name: "San Francisco 1", hostname: "ip-10-0-0-5.internal" })).toBe("ip-10-0-0-5");
    expect(edgeLabel({ name: "edge.one", hostname: "12345" })).toBe("");
    expect(edgeLabel({ name: "-bad", hostname: "" })).toBe("");
    expect(edgeHost({ name: "sfo-edge-01", hostname: "h" }, "cdn.example.com")).toBe("sfo-edge-01.cdn.example.com");
    expect(edgeHost({ name: "edge.one", hostname: "12345" }, "cdn.example.com")).toBe("");
  });

  it("lists the host names a rename changes, once per edge domain", () => {
    const n = { name: "sfo-edge-01", hostname: "ip-10-0-0-5.internal", site_id: "site_sfo", roles: ["agent", "edge"] };
    const zones = [
      { site_id: "site_sfo", edge_domain: "cdn.example.com", dns: { provider_id: "dnsp_1" } },
      { site_id: "site_lax", fallback_site_id: "site_sfo", edge_domain: "cdn.example.com" },
      { site_id: "site_lax", fallback_site_id: "site_sfo", edge_domain: "media.example.com" },
      { site_id: "site_lax", edge_domain: "other.example.com" },
    ];
    expect(renamedHosts(n, " sfo-a ", zones)).toEqual([
      { domain: "cdn.example.com", from: "sfo-edge-01.cdn.example.com", to: "sfo-a.cdn.example.com", managed: true },
      { domain: "media.example.com", from: "sfo-edge-01.media.example.com", to: "sfo-a.media.example.com", managed: false },
    ]);
    // Not a label: the host name's label takes over.
    expect(renamedHosts(n, "SFO edge A", zones)[0]!.to).toBe("ip-10-0-0-5.cdn.example.com");
    expect(renamedHosts(n, "SFO-EDGE-01", zones)).toEqual([]);
    expect(renamedHosts({ ...n, roles: ["lookup"] }, "sfo-a", zones)).toEqual([]);
    expect(renamedHosts({ ...n, site_id: undefined }, "sfo-a", zones)).toEqual([]);
  });
});

describe("record preview", () => {
  const node = (id: string, name: string, site: string, roles: string[], membership = "approved"): PreviewNode => ({ id, name, hostname: `${name}.internal`, site_id: site, membership, roles });
  const nodes = [
    node("node_3", "sfo-edge-02", "site_sfo", ["agent", "edge"]),
    node("node_1", "sfo-lookup-01", "site_sfo", ["lookup"]),
    node("node_2", "sfo-edge-01", "site_sfo", ["agent", "edge"]),
    node("node_4", "lax-edge-01", "site_lax", ["agent", "edge"]),
    node("node_5", "sfo-lookup-02", "site_sfo", ["lookup"]),
    node("node_6", "sfo-edge-03", "site_sfo", ["agent", "edge"], "pending"),
    node("node_7", "nyc-edge-01", "site_nyc", ["agent", "edge"]),
  ];
  const reach = {
    node_1: [{ role: "lookup_http", lan: "10.0.0.1:8080", public: "203.0.113.10:80" }],
    node_5: [{ role: "lookup_http", public: "203.0.113.11:80" }],
    node_2: [
      { role: "peer", public: "203.0.113.99:7405" },
      { role: "edge_http", public: "203.0.113.20:80" },
      { role: "edge_https", public: "[2001:DB8::20]:443" },
    ],
    node_3: [{ role: "edge_http", lan: "10.0.0.3:80" }],
    node_4: [{ role: "edge_http", public: "edge.lax.example.net:80" }, { role: "peer", public: "203.0.113.40:7405" }],
  };
  const input = { hostname: "SFO.cdn.example.com", edgeDomain: "cdn.example.com", siteId: "site_sfo", fallbackSiteId: "site_lax", lookupIds: ["node_1", "node_5", "node_9"], families: "dual" as const };

  it("prefers the port's own public address and skips host names", () => {
    expect(publicAddrs(reach.node_2, "edge_http")).toEqual({ v4: "203.0.113.20", v6: "2001:db8::20" });
    expect(publicAddrs(reach.node_4, "edge_http")).toEqual({ v4: "203.0.113.40", v6: "" });
    expect(publicAddrs(reach.node_3, "edge_http")).toEqual({ v4: "", v6: "" });
    expect(publicAddrs(undefined, "edge_http")).toEqual({ v4: "", v6: "" });
  });

  it("points the zone hostname at its lookups and each edge name at its edge", () => {
    expect(previewRecords(input, nodes, reach)).toEqual([
      { name: "sfo.cdn.example.com", type: "A", role: "zone", nodeNames: ["sfo-lookup-01", "sfo-lookup-02"], wanted: ["203.0.113.10", "203.0.113.11"] },
      { name: "sfo-edge-01.cdn.example.com", type: "A", role: "edge", nodeNames: ["sfo-edge-01"], wanted: ["203.0.113.20"] },
      { name: "sfo-edge-01.cdn.example.com", type: "AAAA", role: "edge", nodeNames: ["sfo-edge-01"], wanted: ["2001:db8::20"] },
      { name: "sfo-edge-02.cdn.example.com", type: "A", role: "edge", nodeNames: ["sfo-edge-02"], wanted: [] },
      { name: "lax-edge-01.cdn.example.com", type: "A", role: "fallback_edge", nodeNames: ["lax-edge-01"], wanted: ["203.0.113.40"] },
    ]);
  });

  it("drops AAAA for IPv4 only, the fallback edges without a fallback site, and everything without names", () => {
    const v4 = previewRecords({ ...input, families: "ipv4", fallbackSiteId: "" }, nodes, reach);
    expect(v4.map((r) => `${r.name} ${r.type}`)).toEqual(["sfo.cdn.example.com A", "sfo-edge-01.cdn.example.com A", "sfo-edge-02.cdn.example.com A"]);
    expect(previewRecords({ ...input, edgeDomain: " " }, nodes, reach)).toEqual([]);
    expect(previewRecords({ ...input, siteId: "" }, nodes, reach)).toEqual([]);
  });

  it("says what saving does to each record", () => {
    const at = "2026-12-21T08:52:10Z";
    const want = ["203.0.113.20"];
    expect(previewChange(want, undefined, false)).toBe("unknown");
    expect(previewChange(want, { found: [], managed: false }, false)).toBe("unknown");
    expect(previewChange(want, { found: [], managed: false, checked_at: at }, false)).toBe("create");
    expect(previewChange(want, { found: ["203.0.113.20"], managed: false, checked_at: at }, false)).toBe("adopt");
    expect(previewChange(want, { found: ["203.0.113.20"], managed: true, checked_at: at }, false)).toBe("none");
    expect(previewChange(want, { found: ["198.51.100.7"], managed: true, checked_at: at }, false)).toBe("update");
    expect(previewChange(want, { found: ["198.51.100.7"], managed: false, checked_at: at }, false)).toBe("conflict");
    expect(previewChange(want, { found: ["198.51.100.7"], managed: false, checked_at: at }, true)).toBe("takeover");
    expect(previewChange([], undefined, true)).toBe("no_address");
    expect(previewChange([], { found: ["203.0.113.20"], managed: true, checked_at: at }, true)).toBe("remove");
  });
});

describe("zone DNS links", () => {
  it("opens a zone's DNS records and keeps the service filter", () => {
    expect(zoneDnsHref("zone_1")).toBe("/zones?dns=zone_1#zones");
    expect(zoneDnsHref("zone_1", "svc_1")).toBe("/zones?service=svc_1&dns=zone_1#zones");
  });

  it("links zone DNS alerts to that view and names them", () => {
    expect(zoneDnsAlertHref({ source: "zone_dns", subject: { kind: "zone", id: "zone_1" } })).toBe("/zones?dns=zone_1#zones");
    expect(zoneDnsAlertHref({ source: "heartbeat", subject: { kind: "node", id: "node_1" } })).toBe("");
    expect(zoneDnsAlertHref({ source: "rule", subject: { kind: "zone", id: "zone_1" } })).toBe("");
    expect(conditionLabel("zone_dns_conflict")).toBe("DNS conflict");
    expect(conditionLabel("zone_dns_error")).toBe("DNS provider error");
    expect(conditionLabel("link_failing")).toBe("Link failing");
    expect(builtinSource("zone_dns")).toBe("Zone DNS records");
    expect(builtinSource("heartbeat")).toBe("Heartbeat");
  });
});
