// Settings layout (A2 redesign): one page per section at /settings/<id>,
// listed under Settings in the main rail in five groups. Catalog sections
// the layout does not know are still shown (group "Other"), and keys a
// section's card map does not name go to its first card, so a new catalog
// entry never disappears from the console.

import type { JsonValue, SettingKey, SettingSection } from "./api";

export const SETTINGS_PATH = "/settings";

/** Console-only pages (not catalog sections). */
export const PAGE_SECTIONS: SettingSection[] = [
  { id: "listen", title: "Listen addresses", description: "Addresses the controller API and node listeners bind to; changes run as a trial with automatic revert." },
  { id: "file-credentials", title: "File credentials", description: "Secrets still read from files on the controller; import each into a stored credential." },
  // v49 budget clouds: USD rates of the currencies providers bill in (cloud settings currency_rates).
  { id: "currency", title: "Currency rates", description: "USD value of each currency a cloud provider bills in; estimates, limits and the high-cost check use USD." },
  { id: "delivery", title: "Rollout status", description: "Which approved servers have applied the current cluster settings revision." },
  { id: "history", title: "History", description: "Earlier cluster settings revisions; roll back by storing one again as a new revision." },
];

export interface SettingsGroup {
  id: string;
  title: string;
  sections: string[];
}

export const SETTINGS_GROUPS: SettingsGroup[] = [
  // shares: uploads into a share go through the controller (v45). geoip: the database global zones route by (v44).
  // dns: the domain automatic nameserver names are in (v50).
  { id: "controller", title: "Controller", sections: ["console", "listen", "smtp", "mcp", "shares"] },
  { id: "delivery", title: "Delivery", sections: ["origins", "acme", "geoip", "dns"] },
  { id: "servers", title: "Servers", sections: ["edge", "node", "listeners", "agents"] },
  { id: "provisioning", title: "Provisioning", sections: ["cloud", "currency", "remote", "file-credentials"] },
  { id: "audit", title: "Audit", sections: ["delivery", "history"] },
];

/** Shorter rail labels where the catalog title is long. */
export const NAV_TITLE: Record<string, string> = {
  acme: "Certificates (ACME)",
  node: "Logging & shutdown",
  cloud: "Cloud provisioning",
  shares: "Share uploads",
};

/** Sub-cards per section: title and the keys in it, in order. */
export const SECTION_CARDS: Record<string, { title: string; keys: string[] }[]> = {
  origins: [
    { title: "Private networks", keys: ["origins.allow_networks"] },
    { title: "Credential owners", keys: ["origins.credentials"] },
  ],
  cloud: [
    { title: "Reaching this controller", keys: ["cloud.egress_addresses", "cloud.egress_probe_url"] },
    { title: "Timeouts and concurrency", keys: ["cloud.reach_timeout", "cloud.enroll_timeout", "cloud.concurrency"] },
    { title: "Packages and release feed", keys: ["cloud.packages", "cloud.release_feed_url", "cloud.release_keys"] },
  ],
  remote: [
    { title: "Targets", keys: ["remote.targets"] },
    { title: "Package trust", keys: ["remote.package_dir", "remote.trusted_keys"] },
    { title: "Limits", keys: ["remote.concurrency"] },
  ],
  acme: [
    { title: "Account", keys: ["acme.directory_url", "acme.email", "acme.accept_terms"] },
    { title: "Advanced", keys: ["acme.ca_pem"] },
  ],
  smtp: [
    { title: "Server", keys: ["smtp.host", "smtp.port", "smtp.security"] },
    { title: "Sender and login", keys: ["smtp.from", "smtp.username", "smtp.password"] },
    { title: "Advanced", keys: ["smtp.hello_name", "smtp.timeout", "smtp.ca_pem"] },
  ],
  mcp: [
    { title: "Endpoint", keys: ["mcp.enabled", "mcp.allowed_origins"] },
    { title: "Tokens", keys: ["mcp.access_token_ttl", "mcp.refresh_token_ttl"] },
    { title: "Clients", keys: ["mcp.dynamic_registration", "mcp.clients"] },
  ],
};

/** Path of a settings section. */
export const sectionPath = (id: string) => `${SETTINGS_PATH}/${id}`;

/** Section id of a /settings/<id> path ("" for /settings itself). */
export function sectionOfPath(path: string): string {
  if (!path.startsWith(SETTINGS_PATH + "/")) return "";
  return decodeURIComponent(path.slice(SETTINGS_PATH.length + 1).split("/")[0] ?? "");
}

/** Old one-page anchors that are not section ids. */
const LEGACY_HASH: Record<string, string> = { "area-delivery": "delivery", "area-history": "history", "area-listen": "listen" };

/**
 * Where an old or bare settings URL goes: /settings#smtp → /settings/smtp,
 * /settings → the first section. null: already a section page.
 */
export function settingsRedirect(path: string, hash: string, known: (id: string) => boolean, first: string): string | null {
  if (path !== SETTINGS_PATH && path !== SETTINGS_PATH + "/") return null;
  const h = hash.replace(/^#/, "");
  const id = LEGACY_HASH[h] ?? h.replace(/^area-/, "");
  return sectionPath(id && known(id) ? id : first);
}

export interface NavSection {
  id: string;
  title: string;
  description?: string;
}
export interface NavGroup {
  id: string;
  title: string;
  sections: NavSection[];
}

/**
 * Rail groups from the catalog sections plus the console pages. Catalog
 * sections without a cluster or node key in the catalog are kept (the
 * agents section has typed keys only); unknown ones go to "Other".
 */
export function navGroupsOf(catalog: SettingSection[] | null): NavGroup[] {
  const all = new Map<string, SettingSection>();
  for (const s of [...(catalog ?? fallbackSections()), ...PAGE_SECTIONS]) if (!all.has(s.id)) all.set(s.id, s);
  const placed = new Set<string>();
  const out: NavGroup[] = [];
  const nav = (s: SettingSection): NavSection => ({ id: s.id, title: NAV_TITLE[s.id] ?? s.title, ...(s.description ? { description: s.description } : {}) });
  for (const g of SETTINGS_GROUPS) {
    const secs = g.sections.map((id) => all.get(id)).filter((s): s is SettingSection => !!s);
    secs.forEach((s) => placed.add(s.id));
    if (secs.length) out.push({ id: g.id, title: g.title, sections: secs.map(nav) });
  }
  const rest = [...all.values()].filter((s) => !placed.has(s.id));
  if (rest.length) out.push({ id: "other", title: "Other", sections: rest.map(nav) });
  return out;
}

/** Sections known before the catalog loads (rail labels only). */
function fallbackSections(): SettingSection[] {
  const titles: Record<string, string> = {
    console: "Console addresses",
    smtp: "Email (SMTP)",
    mcp: "Remote MCP",
    origins: "Origins",
    acme: "Managed certificates (ACME)",
    geoip: "IP geolocation",
    dns: "DNS nameservers",
    shares: "Shares",
    edge: "Edge",
    node: "Servers",
    listeners: "Listeners",
    agents: "Agents",
    cloud: "Cloud provisioning",
    remote: "Remote enrollment",
  };
  return Object.entries(titles).map(([id, title]) => ({ id, title }));
}

/** Cards of one section: the map's cards with keys present, unmapped keys added to the first card. */
export function cardsOf(section: string, keys: SettingKey[]): { title: string; keys: SettingKey[] }[] {
  const mine = keys.filter((k) => k.section === section);
  const map = SECTION_CARDS[section];
  if (!map) return mine.length ? [{ title: "", keys: mine }] : [];
  const byKey = new Map(mine.map((k) => [k.key, k]));
  const used = new Set<string>();
  const cards = map.map((c) => ({
    title: c.title,
    keys: c.keys.flatMap((id) => {
      const k = byKey.get(id);
      if (!k) return [];
      used.add(id);
      return [k];
    }),
  }));
  const extra = mine.filter((k) => !used.has(k.key));
  if (extra.length) {
    if (cards[0]) cards[0].keys.push(...extra);
    else cards.push({ title: "", keys: extra });
  }
  return cards.filter((c) => c.keys.length > 0);
}

/**
 * The full cluster document to send for a section save: every value the
 * latest document sets outside this section, plus this section's set keys.
 * PUT replaces all values, so other sections must be carried over as is.
 */
export function mergeSection(current: Record<string, JsonValue>, sectionKeys: SettingKey[], sectionValues: Record<string, JsonValue>): Record<string, JsonValue> {
  const mine = new Set(sectionKeys.map((k) => k.key));
  const out: Record<string, JsonValue> = {};
  for (const [k, v] of Object.entries(current)) if (!mine.has(k)) out[k] = v;
  return { ...out, ...sectionValues };
}

/** Feature that is off until a key is set: rail shows "Off". */
export function sectionOff(section: string, effective: (key: string) => JsonValue | undefined): boolean {
  const empty = (v: JsonValue | undefined) => v === undefined || v === null || v === "";
  if (section === "smtp") return empty(effective("smtp.host"));
  if (section === "acme") return empty(effective("acme.directory_url"));
  if (section === "mcp") return effective("mcp.enabled") === false;
  // Automatic nameserver names are off until a domain is chosen.
  if (section === "dns") return empty(effective("dns.nameserver_domain"));
  return false;
}
