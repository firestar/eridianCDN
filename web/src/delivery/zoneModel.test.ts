import { describe, expect, it } from "vitest";
import type { GeoTrace, ZoneRoute } from "./api";
import { topology, ruleText } from "./resilienceModel";
import { previewRecords, renamedHosts } from "./zoneDns";
import {
  cityAt,
  CLIENT_CITIES,
  clientLocationText,
  clientOf,
  distanceText,
  GEO_ATTRIBUTION,
  geoAgeText,
  geoCanRefresh,
  geoReasonText,
  geoStateInfo,
  isGlobal,
  lookupSiteOf,
  selectedSiteName,
  zoneFormOf,
  zoneFormReady,
  zoneOptionLabel,
  zoneOwnsSite,
  zoneRequestOf,
  zoneRoutingText,
  zoneScopeLabel,
  zoneSitesText,
} from "./zoneModel";

const siteName = (id?: string) => ({ site_fra: "FRA", site_sfo: "SFO", site_sin: "SIN" })[id ?? ""] ?? "—";

const base = { schema: "eridian.zone_route/v1", service_id: "svc_1", edge_domain: "cdn.example.com", strategy: "consistent_hash" as const, revision: 4 };
/** As the API returns a global zone created with eridian_zone_create: no site_id, no fallback. */
const globalAll: ZoneRoute = { ...base, id: "zone_g", scope: "global", hostname: "cdn.example.com", lookup_node_ids: ["node_l1", "node_l2"] };
const globalSome: ZoneRoute = { ...globalAll, id: "zone_r", site_ids: ["site_fra", "site_sin"] };
const siteZone: ZoneRoute = { ...base, id: "zone_s", scope: "site", site_id: "site_sfo", fallback_site_id: "site_fra", hostname: "sfo.cdn.example.com", lookup_node_ids: ["node_l1"] };
/** A record stored before v44: no scope at all. */
const legacy: ZoneRoute = { ...base, id: "zone_l", site_id: "site_sfo", hostname: "old.cdn.example.com", lookup_node_ids: [] };

/** What a zone's own request would be, to compare a round trip against. */
function wire(z: ZoneRoute) {
  const { schema: _s, id: _i, revision: _r, ...rest } = z;
  return { ...rest, scope: z.scope ?? "site" };
}

describe("zone editor round trip", () => {
  it("keeps scope and site_ids when a global zone is opened and saved unchanged", () => {
    for (const z of [globalAll, globalSome]) {
      const req = zoneRequestOf(zoneFormOf(z));
      expect(req).toEqual(wire(z));
      expect(req.scope).toBe("global");
      expect("site_id" in req).toBe(false);
      expect("fallback_site_id" in req).toBe(false);
    }
    expect(zoneRequestOf(zoneFormOf(globalSome)).site_ids).toEqual(["site_fra", "site_sin"]);
    expect("site_ids" in zoneRequestOf(zoneFormOf(globalAll))).toBe(false);
  });

  it("keeps them when another field of a global zone changes", () => {
    const form = { ...zoneFormOf(globalSome), strategy: "least_connections" as const, hostname: " CDN2.Example.com " };
    expect(zoneRequestOf(form)).toEqual({ ...wire(globalSome), strategy: "least_connections", hostname: "cdn2.example.com" });
  });

  it("round-trips site zones and records without a scope", () => {
    expect(zoneRequestOf(zoneFormOf(siteZone))).toEqual(wire(siteZone));
    const req = zoneRequestOf(zoneFormOf(legacy));
    expect(req).toEqual({ ...wire(legacy), scope: "site" });
    expect("site_ids" in req).toBe(false);
  });

  it("carries the DNS setting like before: kept, turned off explicitly, or absent", () => {
    const dns = { provider_id: "dnsp_1" };
    expect(zoneRequestOf(zoneFormOf(globalAll), dns).dns).toEqual(dns);
    expect(zoneRequestOf(zoneFormOf(globalAll), null).dns).toBeNull();
    expect("dns" in zoneRequestOf(zoneFormOf(globalAll))).toBe(false);
  });

  it("drops the site and fallback when a site zone becomes global, and site_ids the other way", () => {
    const toGlobal = zoneRequestOf({ ...zoneFormOf(siteZone), scope: "global", siteIds: ["site_fra"] });
    expect(toGlobal).toMatchObject({ scope: "global", site_ids: ["site_fra"] });
    expect("site_id" in toGlobal || "fallback_site_id" in toGlobal).toBe(false);
    const toSite = zoneRequestOf({ ...zoneFormOf(globalSome), scope: "site", site: "site_sfo" });
    expect(toSite).toMatchObject({ scope: "site", site_id: "site_sfo" });
    expect("site_ids" in toSite).toBe(false);
  });

  it("presets a new zone and needs a site only for site zones", () => {
    const f = zoneFormOf(undefined, { serviceId: "svc_1", siteId: "site_sfo", edgeDomain: "cdn.example.com" });
    expect(f).toMatchObject({ service: "svc_1", scope: "site", site: "site_sfo", edgeDomain: "cdn.example.com", strategy: "least_utilization" });
    expect(zoneFormReady({ ...f, hostname: "a.example.com" })).toBe(true);
    expect(zoneFormReady({ ...f, hostname: "a.example.com", site: "" })).toBe(false);
    expect(zoneFormReady({ ...f, hostname: "a.example.com", site: "", scope: "global" })).toBe(true);
  });
});

describe("zone naming", () => {
  it("names a global zone Global, never an empty site", () => {
    expect(isGlobal(globalAll)).toBe(true);
    expect(isGlobal(legacy)).toBe(false);
    expect(zoneScopeLabel(globalAll, siteName)).toBe("Global");
    expect(zoneScopeLabel(siteZone, siteName)).toBe("SFO");
    expect(zoneOptionLabel(globalAll, siteName)).toBe("Global · cdn.example.com");
    expect(zoneSitesText(globalAll, siteName)).toBe("Every site");
    expect(zoneSitesText(globalSome, siteName)).toBe("FRA, SIN");
    expect(zoneSitesText(siteZone, siteName)).toBe("SFO");
  });

  it("describes the fallback without a wrong one for global zones", () => {
    expect(zoneRoutingText(globalAll, siteName)).toBe("nearest site · every site");
    expect(zoneRoutingText(globalSome, siteName)).toBe("nearest of FRA, SIN");
    expect(zoneRoutingText(siteZone, siteName)).toBe("fallback FRA");
    expect(zoneRoutingText(legacy, siteName)).toBe("local only");
  });

  it("knows the lookups and sites a zone uses", () => {
    expect(lookupSiteOf(globalAll)).toBe("*");
    expect(lookupSiteOf(siteZone)).toBe("site_sfo");
    expect(lookupSiteOf(undefined)).toBe("");
    expect(zoneOwnsSite(globalAll, "site_sfo")).toBe(true);
    expect(zoneOwnsSite(globalSome, "site_sfo")).toBe(false);
    expect(zoneOwnsSite(globalSome, "site_sin")).toBe(true);
    expect(zoneOwnsSite(siteZone, "site_sfo")).toBe(true);
    expect(zoneOwnsSite(siteZone, "site_fra")).toBe(false);
    expect(zoneOwnsSite(globalAll, "")).toBe(false);
  });
});

describe("route test client", () => {
  it("sends nothing for an automatic client", () => {
    expect(clientOf({ mode: "", ip: "203.0.113.5", lat: "1", lon: "2" })).toEqual({});
  });

  it("sends the address or the coordinates, never both", () => {
    expect(clientOf({ mode: "ip", ip: " 203.0.113.5 ", lat: "1", lon: "2" })).toEqual({ clientIp: "203.0.113.5" });
    expect(clientOf({ mode: "location", ip: "203.0.113.5", lat: "50.11", lon: "8.68" })).toEqual({ clientLocation: { latitude: 50.11, longitude: 8.68 } });
  });

  it("explains what is missing or out of range", () => {
    expect(clientOf({ mode: "ip", ip: " ", lat: "", lon: "" }).error).toBeTruthy();
    expect(clientOf({ mode: "location", ip: "", lat: "", lon: "8" }).error).toBeTruthy();
    expect(clientOf({ mode: "location", ip: "", lat: "91", lon: "8" }).error).toContain("-90 to 90");
    expect(clientOf({ mode: "location", ip: "", lat: "0", lon: "0" })).toEqual({ clientLocation: { latitude: 0, longitude: 0 } });
  });

  it("matches preset cities by their coordinates", () => {
    const fra = CLIENT_CITIES.find((c) => c.id === "fra")!;
    expect(cityAt(String(fra.latitude), String(fra.longitude))).toBe("fra");
    expect(cityAt("50.2", "8.68")).toBe("");
    expect(cityAt("", "")).toBe("");
    expect(new Set(CLIENT_CITIES.map((c) => c.id)).size).toBe(CLIENT_CITIES.length);
    for (const c of CLIENT_CITIES) expect(clientOf({ mode: "location", ip: "", lat: String(c.latitude), lon: String(c.longitude) }).error).toBeUndefined();
  });
});

describe("site decision", () => {
  const geo: GeoTrace = {
    reason: "nearest_to_client",
    client_location: { source: "ip", ip: "203.0.113.5", country: "DE", city: "Berlin", latitude: 52.52, longitude: 13.4 },
    sites: [
      { site_id: "site_fra", name: "FRA", distance_km: 423.4, selected: true },
      { site_id: "site_sfo", name: "SFO", distance_km: 9105.7 },
      { site_id: "site_sin", distance_km: -1 },
    ],
    selected_site_id: "site_fra",
    database: "2026-12",
  };

  it("formats distances, the client and the reason", () => {
    expect(distanceText(423.4)).toBe("423 km");
    expect(distanceText(9105.7)).toBe("9,106 km");
    expect(distanceText(-1)).toBe("Unknown");
    expect(clientLocationText(geo.client_location)).toBe("203.0.113.5 · Berlin, DE (52.52, 13.40)");
    expect(clientLocationText({ source: "request", latitude: 50.11, longitude: 8.68 })).toBe("Test location Frankfurt, DE (50.11, 8.68)");
    expect(clientLocationText({ source: "request", latitude: 10, longitude: 20 })).toBe("Test location (10.00, 20.00)");
    expect(clientLocationText(undefined)).toBe("Unknown");
    expect(geoReasonText(geo)).toBe("Nearest site to the client");
    expect(geoReasonText({ reason: "lookup_site", detail: "private address" })).toContain("Client location unknown (private address)");
  });

  it("names the selected site", () => {
    expect(selectedSiteName(geo, siteName)).toBe("FRA");
    expect(selectedSiteName({ ...geo, sites: geo.sites.map((s) => ({ ...s, selected: false })), selected_site_id: "site_sin" }, siteName)).toBe("SIN");
    expect(selectedSiteName({ reason: "lookup_site", sites: [] }, siteName)).toBe("");
    expect(selectedSiteName(undefined, siteName)).toBe("");
  });

  it("puts every site of a global trace on the resilience route, in the order tried", () => {
    const topo = topology(globalAll, { geo, candidates: [{ node_id: "node_e1", site_id: "site_sfo", host: "sfo-1", state: "serving" }] } as never, ["site_fra", "site_sfo", "site_sin", "site_x"]);
    expect(topo.sites.map((s) => [s.id, s.role])).toEqual([
      ["site_fra", "primary"],
      ["site_sfo", "primary"],
      ["site_sin", "primary"],
      ["site_x", "none"],
    ]);
    expect(ruleText(globalAll, siteName)).toContain("nearest to the client first");
    expect(ruleText(siteZone, siteName)).toContain("SFO first, then FRA");
  });
});

describe("global zone DNS", () => {
  const nodes = [
    { id: "node_l1", name: "fra-lookup", hostname: "fra-lookup", site_id: "site_fra", membership: "approved", roles: ["lookup"] },
    { id: "node_e1", name: "fra-edge", hostname: "fra-edge", site_id: "site_fra", membership: "approved", roles: ["edge"] },
    { id: "node_e2", name: "sfo-edge", hostname: "sfo-edge", site_id: "site_sfo", membership: "approved", roles: ["edge"] },
  ];
  const input = { hostname: "cdn.example.com", edgeDomain: "edge.example.com", siteId: "", lookupIds: ["node_l1"], families: "dual" as const };

  it("previews an edge record for every site, or only the restricted ones", () => {
    expect(previewRecords(input, nodes, {})).toEqual([]);
    expect(previewRecords({ ...input, global: true }, nodes, {}).map((r) => [r.name, r.role])).toEqual([
      ["cdn.example.com", "zone"],
      ["fra-edge.edge.example.com", "edge"],
      ["sfo-edge.edge.example.com", "edge"],
    ]);
    expect(previewRecords({ ...input, global: true, siteIds: ["site_sfo"] }, nodes, {}).map((r) => r.name)).toEqual(["cdn.example.com", "sfo-edge.edge.example.com"]);
  });

  it("reports edge host renames for global zones that cover the server's site", () => {
    const n = { name: "sfo-edge", hostname: "sfo-edge", site_id: "site_sfo", roles: ["edge"] };
    expect(renamedHosts(n, "sfo-new", [globalAll]).map((h) => h.to)).toEqual(["sfo-new.cdn.example.com"]);
    expect(renamedHosts(n, "sfo-new", [globalSome])).toEqual([]);
    expect(renamedHosts(n, "sfo-new", [siteZone])).toHaveLength(1);
  });
});

describe("geolocation status", () => {
  it("labels every state", () => {
    expect(geoStateInfo("ok")).toMatchObject({ label: "Up to date", tone: "good" });
    expect(geoStateInfo("stale").tone).toBe("warn");
    expect(geoStateInfo("missing").tone).toBe("bad");
    expect(geoStateInfo("disabled").label).toBe("Off");
    expect(geoStateInfo("not_needed").label).toBe("Not needed");
    expect(geoStateInfo("later").label).toBe("later");
  });

  it("shows the age only when a database is held", () => {
    expect(geoAgeText({})).toBe("—");
    expect(geoAgeText({ version: "2026-12" })).toBe("Less than a day old");
    expect(geoAgeText({ version: "2026-12", age_days: 1 })).toBe("1 day old");
    expect(geoAgeText({ sha256: "ab", age_days: 61 })).toBe("61 days old");
  });

  it("offers a refresh only while enabled and needed", () => {
    expect(geoCanRefresh({ enabled: true, needed: true })).toBe(true);
    expect(geoCanRefresh({ enabled: false, needed: true })).toBe(false);
    expect(geoCanRefresh({ enabled: true, needed: false })).toBe(false);
  });

  it("carries the attribution the licence requires", () => {
    expect(GEO_ATTRIBUTION).toEqual({ text: "IP geolocation by DB-IP", href: "https://db-ip.com" });
  });
});
