// Zone routes in the console (contract v44): the editor's form model and
// its conversions both ways, how a zone is named in lists (a global zone
// has no site), route test client positions and the IP geolocation
// database status. Kept free of React so it is unit-tested; the round
// trip zoneRequestOf(zoneFormOf(zone)) must never drop scope or site_ids.

import type { ClientLocation, GeoIPStatus, GeoLocation, GeoTrace, RoutingStrategy, ZoneRequest, ZoneRoute, ZoneScope } from "./api";
import type { ZoneDns } from "./zoneDns";

export const SCOPES: { value: ZoneScope; label: string; hint: string }[] = [
  { value: "site", label: "One site", hint: "Lookups and edges of one site answer the zone, with an optional fallback site." },
  { value: "global", label: "Global, nearest site", hint: "Each client is sent to the nearest site with a ready edge, located by its IP address." },
];

/** Records before v44 carry no scope: they are site zones. */
export const isGlobal = (z: Pick<ZoneRoute, "scope"> | undefined | null): boolean => z?.scope === "global";

export interface ZoneForm {
  service: string;
  scope: ZoneScope;
  /** Scope site. */
  site: string;
  fallback: string;
  /** Scope global: optional restriction (empty: every site). */
  siteIds: string[];
  hostname: string;
  edgeDomain: string;
  lookupIds: string[];
  strategy: RoutingStrategy;
}

/** Form state of an existing zone, or of a new one (optionally preset to a service and site). */
export function zoneFormOf(z: ZoneRoute | undefined, preset?: { serviceId?: string; siteId?: string; edgeDomain?: string }): ZoneForm {
  return {
    service: z?.service_id ?? preset?.serviceId ?? "",
    scope: isGlobal(z) ? "global" : "site",
    site: z?.site_id ?? preset?.siteId ?? "",
    fallback: z?.fallback_site_id ?? "",
    siteIds: [...(z?.site_ids ?? [])],
    hostname: z?.hostname ?? "",
    edgeDomain: z?.edge_domain ?? preset?.edgeDomain ?? "",
    lookupIds: [...(z?.lookup_node_ids ?? [])],
    strategy: z?.strategy ?? "least_utilization",
  };
}

/**
 * The request the form describes. A global zone sends scope and site_ids
 * and neither site_id nor fallback_site_id (the controller refuses them);
 * a site zone sends its site and fallback and no site_ids. dns: undefined
 * leaves the key out, null turns managed DNS off.
 */
export function zoneRequestOf(f: ZoneForm, dns?: ZoneDns | null): ZoneRequest {
  const req: ZoneRequest = {
    service_id: f.service,
    scope: f.scope,
    hostname: f.hostname.trim().toLowerCase(),
    edge_domain: f.edgeDomain.trim(),
    lookup_node_ids: [...f.lookupIds],
    strategy: f.strategy,
  };
  if (f.scope === "global") {
    if (f.siteIds.length) req.site_ids = [...f.siteIds];
  } else {
    req.site_id = f.site;
    if (f.fallback) req.fallback_site_id = f.fallback;
  }
  if (dns !== undefined) req.dns = dns;
  return req;
}

/** Whether the form has what a save needs (the controller validates the rest). */
export function zoneFormReady(f: ZoneForm): boolean {
  return !!(f.service && f.hostname.trim() && f.edgeDomain.trim() && (f.scope === "global" || f.site));
}

type SiteName = (id?: string) => string;
type ZoneSites = Pick<ZoneRoute, "scope" | "site_id" | "site_ids" | "fallback_site_id">;

/** "Global" or the zone's site name. */
export const zoneScopeLabel = (z: ZoneSites, siteName: SiteName): string => (isGlobal(z) ? "Global" : siteName(z.site_id));

/** The sites a zone routes to: "Every site", "FRA, SFO", or its one site. */
export function zoneSitesText(z: ZoneSites, siteName: SiteName): string {
  if (!isGlobal(z)) return siteName(z.site_id);
  return z.site_ids?.length ? z.site_ids.map((id) => siteName(id)).join(", ") : "Every site";
}

/** Second line of a zone in lists: how it falls back. */
export function zoneRoutingText(z: ZoneSites, siteName: SiteName): string {
  if (isGlobal(z)) return z.site_ids?.length ? `nearest of ${zoneSitesText(z, siteName)}` : "nearest site · every site";
  return z.fallback_site_id ? `fallback ${siteName(z.fallback_site_id)}` : "local only";
}

/** "Global · cdn.example.com" / "SFO · sfo.cdn.example.com", for zone pickers. */
export const zoneOptionLabel = (z: ZoneSites & Pick<ZoneRoute, "hostname">, siteName: SiteName): string => `${zoneScopeLabel(z, siteName)} · ${z.hostname}`;

/** The site whose lookups a zone may use ("*": any site, for global zones). */
export const lookupSiteOf = (z: Pick<ZoneRoute, "scope" | "site_id"> | undefined): string => (!z ? "" : isGlobal(z) ? "*" : (z.site_id ?? ""));

/** Whether a zone answers for a site itself (a site zone's fallback site does not count). */
export function zoneOwnsSite(z: Pick<ZoneRoute, "scope" | "site_id" | "site_ids">, siteId: string): boolean {
  if (!siteId) return false;
  return isGlobal(z) ? !z.site_ids?.length || z.site_ids.includes(siteId) : z.site_id === siteId;
}

// ---- route test client position ----

export interface ClientCity extends ClientLocation {
  id: string;
  label: string;
}

/** Preset test positions (city centres, two decimals). */
export const CLIENT_CITIES: ClientCity[] = [
  { id: "fra", label: "Frankfurt, DE", latitude: 50.11, longitude: 8.68 },
  { id: "lon", label: "London, GB", latitude: 51.51, longitude: -0.13 },
  { id: "par", label: "Paris, FR", latitude: 48.86, longitude: 2.35 },
  { id: "nyc", label: "New York, US", latitude: 40.71, longitude: -74.01 },
  { id: "chi", label: "Chicago, US", latitude: 41.88, longitude: -87.63 },
  { id: "sfo", label: "San Francisco, US", latitude: 37.77, longitude: -122.42 },
  { id: "lax", label: "Los Angeles, US", latitude: 34.05, longitude: -118.24 },
  { id: "gru", label: "São Paulo, BR", latitude: -23.55, longitude: -46.63 },
  { id: "jnb", label: "Johannesburg, ZA", latitude: -26.2, longitude: 28.05 },
  { id: "dxb", label: "Dubai, AE", latitude: 25.2, longitude: 55.27 },
  { id: "bom", label: "Mumbai, IN", latitude: 19.08, longitude: 72.88 },
  { id: "sin", label: "Singapore, SG", latitude: 1.35, longitude: 103.82 },
  { id: "tyo", label: "Tokyo, JP", latitude: 35.68, longitude: 139.69 },
  { id: "syd", label: "Sydney, AU", latitude: -33.87, longitude: 151.21 },
];

export type ClientMode = "" | "ip" | "location";
export const CLIENT_MODES: { value: ClientMode; label: string; hint: string }[] = [
  { value: "", label: "Automatic", hint: "The controller's own address; a private address is routed from the lookup's site." },
  { value: "ip", label: "IP address", hint: "The lookup locates this address in its geolocation database." },
  { value: "location", label: "Location", hint: "Test from a city or from coordinates, without a database lookup." },
];

export interface ClientForm {
  mode: ClientMode;
  ip: string;
  /** Text of the number inputs. */
  lat: string;
  lon: string;
}

/** The preset city at exactly these coordinates ("" when none). */
export function cityAt(lat: string, lon: string): string {
  const a = Number(lat);
  const b = Number(lon);
  if (!lat.trim() || !lon.trim()) return "";
  return CLIENT_CITIES.find((c) => c.latitude === a && c.longitude === b)?.id ?? "";
}

/** Route test options for the chosen client, or why they cannot be sent. */
export function clientOf(f: ClientForm): { clientIp?: string; clientLocation?: ClientLocation; error?: string } {
  if (f.mode === "ip") {
    const ip = f.ip.trim();
    if (!ip) return { error: "Enter the client's IPv4 or IPv6 address." };
    return { clientIp: ip };
  }
  if (f.mode === "location") {
    const lat = Number(f.lat);
    const lon = Number(f.lon);
    if (!f.lat.trim() || !f.lon.trim() || !Number.isFinite(lat) || !Number.isFinite(lon)) return { error: "Choose a city or enter latitude and longitude." };
    if (lat < -90 || lat > 90 || lon < -180 || lon > 180) return { error: "Latitude must be -90 to 90 and longitude -180 to 180." };
    return { clientLocation: { latitude: lat, longitude: lon } };
  }
  return {};
}

// ---- site decision of a trace ----

/** "8,943 km"; unknown (-1) when the site or the origin has no location. */
export function distanceText(km: number): string {
  if (!(km >= 0)) return "Unknown";
  return `${Math.round(km).toLocaleString("en-US")} km`;
}

const coords = (l: ClientLocation) => `${l.latitude.toFixed(2)}, ${l.longitude.toFixed(2)}`;

/** Where the lookup placed the client: "203.0.113.5 · Berlin, DE (52.52, 13.40)" or "Test location Frankfurt, DE (50.11, 8.68)". */
export function clientLocationText(l: GeoLocation | undefined): string {
  if (!l) return "Unknown";
  if (l.source === "request") {
    const city = CLIENT_CITIES.find((c) => c.latitude === l.latitude && c.longitude === l.longitude)?.label;
    return `Test location ${city ? `${city} ` : ""}(${coords(l)})`;
  }
  const place = [l.city, l.country].filter(Boolean).join(", ");
  return `${[l.ip, place].filter(Boolean).join(" · ")} (${coords(l)})`;
}

/** Why the sites were tried in this order. */
export function geoReasonText(g: Pick<GeoTrace, "reason" | "detail">): string {
  const detail = g.detail ? ` (${g.detail})` : "";
  if (g.reason === "nearest_to_client") return `Nearest site to the client${detail}`;
  if (g.reason === "lookup_site") return `Client location unknown${detail}: the lookup's own site first, then the sites nearest to it`;
  return `${g.reason}${detail}`;
}

/** The selected site's name from a trace's site decision ("" when none was selected). */
export function selectedSiteName(g: GeoTrace | undefined, siteName: SiteName): string {
  if (!g) return "";
  const s = g.sites.find((x) => x.selected) ?? g.sites.find((x) => x.site_id === g.selected_site_id);
  return s ? s.name || siteName(s.site_id) : g.selected_site_id ? siteName(g.selected_site_id) : "";
}

// ---- IP geolocation database status ----

/** Required by the database's CC BY 4.0 licence wherever locations or the status show. */
export const GEO_ATTRIBUTION = { text: "IP geolocation by DB-IP", href: "https://db-ip.com" } as const;

export type GeoTone = "good" | "warn" | "bad" | "muted";

export function geoStateInfo(state: string): { label: string; tone: GeoTone; hint: string } {
  switch (state) {
    case "ok":
      return { label: "Up to date", tone: "good", hint: "" };
    case "stale":
      return { label: "Out of date", tone: "warn", hint: "The database is older than 60 days; locations may be wrong until a refresh succeeds." };
    case "missing":
      return { label: "Not downloaded", tone: "bad", hint: "No database yet: clients are routed from the lookup's own site until one is downloaded." };
    case "disabled":
      return { label: "Off", tone: "muted", hint: "Downloads are off (setting geoip.enabled): clients are routed from the lookup's own site." };
    case "not_needed":
      return { label: "Not needed", tone: "muted", hint: "No global zone exists, so nothing is downloaded." };
    default:
      return { label: state || "Unknown", tone: "muted", hint: "" };
  }
}

/** "today", "1 day old", "12 days old"; "—" without a database. */
export function geoAgeText(s: Pick<GeoIPStatus, "version" | "sha256" | "age_days">): string {
  if (!s.version && !s.sha256) return "—";
  const d = s.age_days ?? 0;
  return d <= 0 ? "Less than a day old" : d === 1 ? "1 day old" : `${d} days old`;
}

/** Refresh is refused while the database is off or not needed. */
export const geoCanRefresh = (s: Pick<GeoIPStatus, "enabled" | "needed">): boolean => s.enabled && s.needed;
