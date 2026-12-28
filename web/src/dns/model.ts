// Pure logic of the DNS editor (card D6): staged changes, record forms per
// type, filtering, plain wording. No React here, so it is unit-tested.

import type {
  DnsAnswerState,
  DnsChange,
  DnsChangeSet,
  DnsDomain,
  DnsNameserver,
  DnsProblem,
  DnsRecordSet,
  NameserverFoundRecord,
  RecordType,
} from "./types";
import { CAA_TAGS, MAX_TTL, MIN_TTL } from "./types";

export const keyOf = (name: string, type: RecordType): string => `${name}/${type}`;
export const setKey = (s: Pick<DnsRecordSet, "name" | "type">): string => keyOf(s.name, s.type);

export function isEditable(s: DnsRecordSet): boolean {
  return !s.read_only && (!s.owner || s.owner === "user");
}

/** Absolute name of a relative record name in domain. */
export function fullName(name: string, domain: string): string {
  return name === "@" || name === "" ? domain : `${name}.${domain}`;
}

/** Relative record name of what the user typed (api/v1 NormalizeRecordName, roughly; the controller decides). */
export function relativeName(input: string, domain: string): string {
  let s = input.trim().toLowerCase();
  if (s === "" || s === "@") return "@";
  const abs = s.endsWith(".");
  if (abs) s = s.slice(0, -1);
  if (s === domain) return "@";
  if (s.endsWith("." + domain)) return s.slice(0, -domain.length - 1);
  return s;
}

// ---- staged changes ----

/** One staged change: base is the set as read (none: new); after is the result (none: delete). */
export interface Staged {
  key: string;
  base?: DnsRecordSet;
  after?: DnsRecordSet;
}

export type StagedMap = Record<string, Staged>;

export function stagedState(s: Staged | undefined): "new" | "changed" | "deleted" | "" {
  if (!s) return "";
  if (!s.after) return "deleted";
  return s.base ? "changed" : "new";
}

function sameSet(a: DnsRecordSet, b: DnsRecordSet): boolean {
  return (
    a.name === b.name &&
    a.type === b.type &&
    (a.ttl ?? 0) === (b.ttl ?? 0) &&
    (a.proxied ?? null) === (b.proxied ?? null) &&
    a.values.length === b.values.length &&
    [...a.values].sort().every((v, i) => v === [...b.values].sort()[i])
  );
}

/**
 * Stages the edit of set base (undefined: a new set) into after. A changed
 * name or type deletes the old key and writes the new one. Returns the new
 * map; an edit back to the original state drops the entry.
 */
export function stage(map: StagedMap, sets: ReadonlyMap<string, DnsRecordSet>, base: DnsRecordSet | undefined, after: DnsRecordSet): StagedMap {
  const out = { ...map };
  const newKey = setKey(after);
  if (base) {
    const oldKey = setKey(base);
    if (oldKey !== newKey) out[oldKey] = { key: oldKey, base, after: undefined };
  }
  const existing = sets.get(newKey);
  if (existing && sameSet(existing, after)) delete out[newKey];
  else out[newKey] = existing ? { key: newKey, base: existing, after } : { key: newKey, after };
  return out;
}

export function stageDelete(map: StagedMap, base: DnsRecordSet): StagedMap {
  const k = setKey(base);
  const out = { ...map };
  if (out[k] && !out[k]!.base) delete out[k]; // a new set: just drop it
  else out[k] = { key: k, base, after: undefined };
  return out;
}

export function unstage(map: StagedMap, key: string): StagedMap {
  const out = { ...map };
  delete out[key];
  return out;
}

/** The change set of the staged changes, in a stable order (deletes first). */
export function toChangeSet(map: StagedMap, revision: number, comment = ""): Omit<DnsChangeSet, "schema"> & { keys: string[] } {
  const entries = Object.values(map).sort((a, b) => Number(!!a.after) - Number(!!b.after) || a.key.localeCompare(b.key));
  const changes: DnsChange[] = entries.map((s) => {
    if (!s.after) return { op: "delete", name: s.base!.name, type: s.base!.type, ...(s.base!.version ? { version: s.base!.version } : {}) };
    const a = s.after;
    return {
      op: "upsert",
      name: a.name,
      type: a.type,
      ...(a.ttl ? { ttl: a.ttl } : {}),
      values: a.values,
      ...(a.proxied !== undefined ? { proxied: a.proxied } : {}),
      ...(s.base?.version ? { version: s.base.version } : {}),
    };
  });
  return { expected_revision: revision, changes, ...(comment ? { comment } : {}), keys: entries.map((e) => e.key) };
}

/** Change index of a problem/error field ("changes[3].values[0]" -> 3). */
export function changeIndex(field: string | undefined): number | null {
  const m = /^changes\[(\d+)\]/.exec(field ?? "");
  return m ? Number(m[1]) : null;
}

/** Value row of a problem field ("changes[3].values[1]" -> 1). */
export function valueIndex(field: string | undefined): number | null {
  const m = /\.values\[(\d+)\]/.exec(field ?? "");
  return m ? Number(m[1]) : null;
}

/** Problems of a preview grouped by the staged key they belong to ("" = the whole set). */
export function problemsByKey(problems: readonly DnsProblem[] | undefined, keys: readonly string[]): Record<string, DnsProblem[]> {
  const out: Record<string, DnsProblem[]> = {};
  for (const p of problems ?? []) {
    const i = changeIndex(p.field);
    const k = i !== null && keys[i] !== undefined ? keys[i]! : "";
    (out[k] ??= []).push(p);
  }
  return out;
}

/** The records list with staged changes applied (for the middle pane). */
export function withStaged(sets: readonly DnsRecordSet[], map: StagedMap): DnsRecordSet[] {
  const added = Object.values(map)
    .filter((s) => s.after && !s.base)
    .map((s) => s.after!);
  const byKey = new Map(Object.values(map).map((s) => [s.key, s]));
  const out = sets.map((s) => byKey.get(setKey(s))?.after ?? s);
  out.push(...added.filter((a) => !sets.some((s) => setKey(s) === setKey(a))));
  return sortSets(out);
}

export function sortSets(sets: DnsRecordSet[]): DnsRecordSet[] {
  const nameOrder = (n: string) => (n === "@" ? "" : n.split(".").reverse().join("."));
  return sets.sort((a, b) => nameOrder(a.name).localeCompare(nameOrder(b.name)) || a.name.localeCompare(b.name) || String(a.type).localeCompare(String(b.type)));
}

// ---- record form ----

export interface ValueRow {
  text: string; // A, AAAA, CNAME, ALIAS, NS target; TXT text
  priority: string; // MX, SRV
  weight: string; // SRV
  port: string; // SRV
  flags: string; // CAA
  tag: string; // CAA
}

export const emptyRow = (): ValueRow => ({ text: "", priority: "10", weight: "5", port: "", flags: "0", tag: "issue" });

export interface RecordForm {
  name: string;
  type: RecordType;
  /** "0" = default/automatic, a preset or "custom". */
  ttl: string;
  ttlCustom: string;
  rows: ValueRow[];
  proxied: boolean;
}

export const TTL_PRESETS = [60, 300, 3600, 86400] as const;

export function rowFromValue(type: RecordType, v: string): ValueRow {
  const r = emptyRow();
  const f = v.split(/\s+/);
  switch (type) {
    case "MX":
      r.priority = f[0] ?? "";
      r.text = f.slice(1).join(" ");
      break;
    case "SRV":
      r.priority = f[0] ?? "";
      r.weight = f[1] ?? "";
      r.port = f[2] ?? "";
      r.text = f.slice(3).join(" ");
      break;
    case "CAA": {
      const m = /^(\d+)\s+(\S+)\s+"?(.*?)"?$/.exec(v.trim());
      if (m) {
        r.flags = m[1]!;
        r.tag = m[2]!;
        r.text = m[3]!;
      } else r.text = v;
      break;
    }
    default:
      r.text = v;
  }
  return r;
}

export function valueFromRow(type: RecordType, r: ValueRow): string {
  const t = type === "TXT" ? r.text : r.text.trim();
  switch (type) {
    case "MX":
      return `${r.priority.trim()} ${t}`;
    case "SRV":
      return `${r.priority.trim()} ${r.weight.trim()} ${r.port.trim()} ${t}`;
    case "CAA":
      return `${r.flags.trim() || "0"} ${r.tag} "${t}"`;
    default:
      return t;
  }
}

export function formFromSet(s: DnsRecordSet | undefined, defaults: { type?: RecordType; name?: string } = {}): RecordForm {
  if (!s) return { name: defaults.name ?? "", type: defaults.type ?? "A", ttl: "0", ttlCustom: "", rows: [emptyRow()], proxied: false };
  const ttl = s.ttl ?? 0;
  const preset = ttl === 0 || (TTL_PRESETS as readonly number[]).includes(ttl);
  return {
    name: s.name,
    type: s.type,
    ttl: preset ? String(ttl) : "custom",
    ttlCustom: preset ? "" : String(ttl),
    rows: s.values.length ? s.values.map((v) => rowFromValue(s.type, v)) : [emptyRow()],
    proxied: !!s.proxied,
  };
}

export function formTTL(f: RecordForm): number {
  return f.ttl === "custom" ? Number(f.ttlCustom.trim()) : Number(f.ttl);
}

const ipv4 = /^(25[0-5]|2[0-4]\d|1?\d?\d)(\.(25[0-5]|2[0-4]\d|1?\d?\d)){3}$/;
const hostRe = /^(?=.{1,253}\.?$)([a-z0-9_*]([a-z0-9_-]{0,61}[a-z0-9_])?\.)*[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9])?\.?$/i;
const u16 = (s: string) => /^\d{1,5}$/.test(s.trim()) && Number(s) <= 65535;

/** Field errors of a form (keys: name, ttl, rows.<i>, rows.<i>.priority ...). The controller checks again. */
export function formErrors(f: RecordForm, domain: string, opts: { hosted: boolean } = { hosted: true }): Record<string, string> {
  const e: Record<string, string> = {};
  const name = relativeName(f.name, domain);
  if (!f.name.trim()) e["name"] = "Enter a name, or @ for the domain itself.";
  else if (name !== "@" && !hostRe.test(name)) e["name"] = "Use letters, digits, hyphens and dots, such as www or mail.";
  if (f.type === "CNAME" && name === "@") e["type"] = "The domain itself cannot be a CNAME. Use ALIAS instead.";
  if (f.type === "ALIAS" && (name !== "@" || !opts.hosted)) e["type"] = "ALIAS works only on the domain itself (@) of a domain on your servers.";
  if (f.type === "SRV" && name !== "@" && !/^_[a-z0-9-]+\._(tcp|udp|tls|[a-z0-9-]+)(\.|$)/i.test(name)) e["name"] = "An SRV name starts with _service._protocol, such as _sip._tcp.";
  const ttl = formTTL(f);
  if (!Number.isInteger(ttl) || (ttl !== 0 && (ttl < MIN_TTL || ttl > MAX_TTL))) e["ttl"] = `Between ${MIN_TTL} and ${MAX_TTL} seconds.`;
  const rows = f.rows;
  if ((f.type === "CNAME" || f.type === "ALIAS") && rows.length > 1) e["rows"] = `A ${f.type} has exactly one value.`;
  const seen = new Set<string>();
  rows.forEach((r, i) => {
    const t = f.type === "TXT" ? r.text : r.text.trim();
    const at = `rows.${i}`;
    if (!t && !(f.type === "TXT" && r.text.length)) {
      e[at] = "Enter a value.";
      return;
    }
    switch (f.type) {
      case "A":
        if (!ipv4.test(t)) e[at] = "An address like 192.0.2.10.";
        break;
      case "AAAA":
        if (!t.includes(":") || !/^[0-9a-f:.]+$/i.test(t)) e[at] = "An IPv6 address like 2001:db8::10.";
        break;
      case "CNAME":
      case "ALIAS":
      case "NS":
        if (!hostRe.test(t) || !t.replace(/\.$/, "").includes(".")) e[at] = "A full name such as host.example.com.";
        break;
      case "MX":
        if (!u16(r.priority)) e[`${at}.priority`] = "0 to 65535.";
        if (t !== "." && (!hostRe.test(t) || !t.includes("."))) e[at] = "The mail server's full name, such as mail.example.com.";
        break;
      case "SRV":
        if (!u16(r.priority)) e[`${at}.priority`] = "0 to 65535.";
        if (!u16(r.weight)) e[`${at}.weight`] = "0 to 65535.";
        if (!u16(r.port)) e[`${at}.port`] = "0 to 65535.";
        if (t !== "." && (!hostRe.test(t) || !t.includes("."))) e[at] = "The server's full name, or . for none.";
        break;
      case "CAA":
        if (!(CAA_TAGS as readonly string[]).includes(r.tag)) e[`${at}.tag`] = "Choose a tag.";
        if (/["\\]/.test(t) || /[^\x20-\x7e]/.test(t)) e[at] = "Plain ASCII without quotes or backslashes.";
        break;
      case "TXT":
        if (new TextEncoder().encode(t).length > 4000) e[at] = "At most 4000 bytes.";
        break;
    }
    const v = valueFromRow(f.type, r);
    if (seen.has(v)) e[at] = "This value is listed twice.";
    seen.add(v);
  });
  return e;
}

/** The record set a form describes (values in form order; the controller sorts them). */
export function setFromForm(f: RecordForm, domain: string, proxiable: boolean): DnsRecordSet {
  const ttl = formTTL(f);
  return {
    name: relativeName(f.name, domain),
    type: f.type,
    ...(ttl ? { ttl } : {}),
    values: f.rows.map((r) => valueFromRow(f.type, r)),
    ...(proxiable && (f.type === "A" || f.type === "AAAA" || f.type === "CNAME") ? { proxied: f.proxied } : {}),
  };
}

export function sameForm(a: RecordForm, b: RecordForm): boolean {
  return JSON.stringify(a) === JSON.stringify(b);
}

// ---- wording ----

export function fmtTTL(ttl: number | undefined, hosted: boolean, domainDefault = 3600): string {
  if (!ttl) return hosted ? `Default (${fmtSeconds(domainDefault)})` : "Automatic";
  return fmtSeconds(ttl);
}

export function fmtSeconds(s: number): string {
  if (s < 120) return `${s} s`;
  if (s < 3600 && s % 60 === 0) return `${s / 60} min`;
  if (s < 172800 && s % 3600 === 0) return `${s / 3600} h`;
  if (s % 86400 === 0) return `${s / 86400} d`;
  return `${s} s`;
}

/** Plain words for what a record does. */
export function describe(s: Pick<DnsRecordSet, "name" | "type" | "values">): string {
  const v = s.values[0] ?? "";
  switch (s.type) {
    case "A":
      return "Goes to server";
    case "AAAA":
      return "Goes to server (IPv6)";
    case "CNAME":
      return "Same as another name";
    case "ALIAS":
      return "Same addresses as another name";
    case "MX":
      return "Mail delivered to";
    case "NS":
      return "Handled by other nameservers";
    case "SRV":
      return "Service at";
    case "CAA":
      return "Certificates allowed from";
    case "SOA":
      return "Domain settings";
    case "TXT":
      if (/^v=spf1/i.test(v)) return "Who may send mail";
      if (/^v=DMARC1/i.test(v)) return "Mail policy";
      if (s.name.startsWith("_acme-challenge")) return "Certificate proof";
      if (/_domainkey/.test(s.name)) return "Mail signature key";
      return "Text note";
    default:
      return String(s.type);
  }
}

export const ownerText: Record<string, string> = {
  zone: "Zone",
  acme: "Certificate",
  system: "Eridian",
  nameserver: "Nameserver",
};

/** Why a set cannot be edited, in plain words. */
export function lockReason(s: DnsRecordSet): string {
  if (s.owner === "system") return "Eridian keeps this record from the domain's nameservers. Change the nameservers to change it.";
  if (s.owner === "zone") return "A zone keeps this record pointing at its servers. Change it in the zone.";
  if (s.owner === "acme") return "A certificate request uses this record for a few minutes. It disappears when the request ends.";
  if (s.owner === "nameserver") return "Eridian keeps this record so the name leads to one of your nameservers. It follows the nameserver domain and the server's addresses.";
  if (s.read_only) return s.read_only_reason || "The provider stores options the editor cannot show. Change it at the provider.";
  return "";
}

/** Link to the owner of a locked set. */
export function ownerHref(s: DnsRecordSet): string {
  if (s.owner === "zone" && s.owner_ref) return `/zones?zone=${encodeURIComponent(s.owner_ref)}#zones`;
  if (s.owner === "acme") return "/delivery#domains";
  if (s.owner === "nameserver") return "/dns/servers";
  return "";
}

export interface AnswerView {
  tone: "good" | "warn" | "bad" | "muted" | "info";
  text: string;
}

export function answerView(state: DnsAnswerState | "checking", values: readonly string[] | undefined, error?: string): AnswerView {
  const vals = (values ?? []).join(", ");
  switch (state) {
    case "checking":
      return { tone: "info", text: "Checking…" };
    case "match":
      return { tone: "good", text: "Answers the saved value" };
    case "different":
      return { tone: "warn", text: `Wrong answer: ${vals}` };
    case "missing":
      return { tone: "warn", text: "Answers nothing yet" };
    case "absent":
      return { tone: "muted", text: "No record (as saved)" };
    case "answered":
      return { tone: "muted", text: `Answers ${vals}` };
    case "not_authoritative":
      return { tone: "bad", text: "Does not answer for this domain" };
    case "refused":
      return { tone: "bad", text: `Refused${error ? `: ${error.replace(/^answered /, "")}` : ""}` };
    case "unreachable":
      return { tone: "bad", text: `Unreachable${error ? ` (${shortError(error)})` : ""}` };
  }
}

function shortError(e: string): string {
  if (/timeout/i.test(e)) return "no answer in time";
  if (/refused/i.test(e)) return "connection refused";
  return e.length > 60 ? e.slice(0, 57) + "…" : e;
}

export const delegationText: Record<string, { tone: AnswerView["tone"]; text: string }> = {
  ok: { tone: "good", text: "Working" },
  unchecked: { tone: "muted", text: "Not checked yet" },
  not_delegated: { tone: "warn", text: "Waiting for registrar" },
  mismatch: { tone: "warn", text: "Registrar lists other nameservers" },
  lame: { tone: "bad", text: "A nameserver does not answer" },
  stale_serial: { tone: "warn", text: "A nameserver has an old copy" },
  error: { tone: "bad", text: "Check failed" },
};

export function domainState(d: DnsDomain): { tone: AnswerView["tone"]; text: string } {
  if (d.backend === "provider") return { tone: "muted", text: "At provider" };
  if (!d.nameserver_node_ids?.length) return { tone: "warn", text: "No nameservers" };
  return delegationText[d.delegation ?? "unchecked"] ?? { tone: "muted", text: String(d.delegation) };
}

// ---- filtering ----

export function matchesRecord(s: DnsRecordSet, q: string, domain: string, type: string): boolean {
  if (type && s.type !== type) return false;
  if (!q) return true;
  const n = q.toLowerCase();
  return fullName(s.name, domain).includes(n) || s.name.includes(n) || s.values.some((v) => v.toLowerCase().includes(n));
}

export function matchesDomain(d: DnsDomain, q: string): boolean {
  if (!q) return true;
  const n = q.trim().toLowerCase();
  return d.name.includes(n) || (d.display_name ?? "").toLowerCase().includes(n);
}

/**
 * Rows of the middle list, grouped by name: the first set of a name starts
 * a group (a divider and the name); further sets of that name follow.
 */
export interface ListRow {
  set: DnsRecordSet;
  key: string;
  first: boolean;
}

export function listRows(sets: readonly DnsRecordSet[]): ListRow[] {
  let last: string | null = null;
  return sets.map((s) => {
    const first = s.name !== last;
    last = s.name;
    return { set: s, key: setKey(s), first };
  });
}

// ---- nameservers ----

export interface NsWarning {
  level: "warn" | "bad";
  text: string;
}

/** Warnings for a domain's chosen nameservers (fewer than two, one site only, unsupported). */
export function nameserverWarnings(ids: readonly string[], servers: readonly DnsNameserver[], siteOf: (nodeId: string) => string): NsWarning[] {
  const out: NsWarning[] = [];
  if (ids.length === 0) out.push({ level: "bad", text: "No nameserver chosen: nobody can find this domain." });
  else if (ids.length === 1) out.push({ level: "warn", text: "Only one nameserver. If it stops, nobody can find this domain. Use at least two." });
  const sites = new Set(ids.map(siteOf).filter(Boolean));
  if (ids.length >= 2 && sites.size === 1) out.push({ level: "warn", text: "All nameservers are in one site. An outage there takes the domain offline. Choose servers in different sites." });
  for (const id of ids) {
    const s = servers.find((x) => x.node_id === id);
    if (!s) continue;
    if (!s.enabled) out.push({ level: "warn", text: `${s.node_name}: its nameserver is off, so it does not answer yet.` });
    else if (s.report && !s.report.listening) out.push({ level: "warn", text: `${s.node_name}: not listening${s.report.last_error ? ` (${s.report.last_error})` : ""}.` });
  }
  return out;
}

/** Why a server cannot be a nameserver for a domain ("" = it can). */
export function unsupportedReason(s: DnsNameserver): string {
  if (!s.supported) return `Its Eridian version${s.version ? ` (${s.version})` : ""} has no nameserver. Upgrade it first.`;
  if (!s.public_name) return "No public name set. Set one under Nameservers.";
  return "";
}

/** host_firewall of a server filtered only by Eridian's own nftables (OVHcloud without security groups, card B11). */
export const HOST_FIREWALL_ERIDIAN = "eridian-nftables";

/** The listen address to suggest: the first public address (IPv4 first) on port 53, else an example. */
export function suggestedListen(s: Pick<DnsNameserver, "addresses">): string {
  const addrs = s.addresses ?? [];
  const a = addrs.find((x) => !x.includes(":")) ?? addrs[0];
  if (!a) return "203.0.113.5:53";
  return a.includes(":") ? `[${a}]:53` : `${a}:53`;
}

export interface PortAdvice {
  /** Under the nameserver switch. */
  switchHint: string;
  /** Under the listen address field. */
  listenHint: string;
  /** Shown when the switch is on and the server is not listening ("" = nothing extra). */
  notListening: string;
  /** Open the listen address section without a click. */
  openListen: boolean;
}

/** Port 53 advice for one server: host-firewall servers have no cloud rule to change; systemd-resolved is the usual blocker. */
export function portAdvice(s: DnsNameserver): PortAdvice {
  const ex = suggestedListen(s);
  const custom = !!s.listen && s.listen !== ":53";
  const notListening = s.enabled && s.supported && !!s.report && !s.report.listening;
  if (s.host_firewall === HOST_FIREWALL_ERIDIAN) {
    return {
      switchHint:
        "Answers on port 53 for the domains assigned to it. This server's own firewall (nftables) opens UDP and TCP 53 while the switch is on; there is no cloud security group to change.",
      listenHint: `Leave empty for every address on port 53. If systemd-resolved holds 127.0.0.53:53 (Ubuntu does by default), use the public address: ${ex}.`,
      notListening: notListening
        ? custom
          ? `On, but not listening on ${s.listen}. The firewall is not the cause here: check that ${s.listen} is this server's own address.`
          : `On, but not listening. The firewall is not the cause: on Ubuntu, systemd-resolved holds 127.0.0.53:53. Set the listen address (nameserver.listen) to the public address, ${ex}, and save.`
        : "",
      openListen: notListening && !custom,
    };
  }
  return {
    switchHint: "Answers on port 53 for the domains assigned to it.",
    listenHint: `Leave empty for every address on port 53. If another DNS service holds port 53, use the public address, such as ${ex}.`,
    notListening: "",
    openListen: false,
  };
}

// ---- automatic nameserver names (v50) ----

/** The choice that turns automatic names off, on the Nameservers page. */
export const NAMES_BY_HAND = "None (type names by hand)";

export interface DomainOption {
  value: string;
  label: string;
  hint?: string;
}

/**
 * Options of a list of DNS domains: the empty choice first, then the domains
 * by name. A chosen ID the list does not have stays selectable, so the value
 * is never dropped silently (still loading, or the domain is gone).
 */
export function domainOptions(domains: readonly DnsDomain[], value: string, loaded: boolean, none = "None"): DomainOption[] {
  const out: DomainOption[] = [{ value: "", label: none }];
  for (const d of [...domains].sort((a, b) => a.name.localeCompare(b.name))) {
    const where = d.backend === "provider" ? "At a DNS provider" : "On your servers";
    out.push({ value: d.id, label: d.display_name || d.name, hint: d.display_name && d.display_name !== d.name ? `${d.name} · ${where}` : where });
  }
  if (value && !domains.some((d) => d.id === value)) out.push({ value, label: loaded ? "A domain that no longer exists" : "Loading…" });
  return out;
}

/** Where a server's nameserver name comes from, in a few words ("" = nothing to say). */
export function nameSourceText(s: Pick<DnsNameserver, "public_name" | "public_name_source" | "number">, nameserverDomain: string): string {
  if (!s.public_name) return nameserverDomain ? "No name yet: it gets one when its nameserver is on." : "";
  if (s.public_name_source === "auto") return `Automatic${s.number ? `, number ${s.number}` : ""}${nameserverDomain ? ` in ${nameserverDomain}` : ""}`;
  if (!nameserverDomain) return "";
  const auto = s.number ? `ns${s.number}.${nameserverDomain}` : "";
  return auto && auto !== s.public_name ? `Set by hand on this server (its automatic name would be ${auto})` : "Set by hand on this server";
}

export interface RecordStateView {
  tone: "good" | "warn" | "bad";
  text: string;
}

/** State of the address records Eridian keeps for a nameserver's name (null: none kept). */
export function recordStateView(s: Pick<DnsNameserver, "record_state">): RecordStateView | null {
  switch (s.record_state) {
    case "in_sync":
      return { tone: "good", text: "Address records in sync" };
    case "pending":
      return { tone: "warn", text: "Address records pending" };
    case "clash":
      return { tone: "bad", text: "Name used by other records" };
    case "error":
      return { tone: "bad", text: "Address records not written" };
    default:
      return null;
  }
}

/** The sentence under a record state that is not in sync ("" when in sync or nothing kept). */
export function recordStateDetail(s: Pick<DnsNameserver, "record_state" | "record_error" | "public_name">): string {
  if (s.record_state === "pending") return s.record_error || "Eridian is writing the address records. This takes up to a minute.";
  if (s.record_state === "error") return s.record_error || "Eridian could not write the address records.";
  if (s.record_state === "clash") return `${s.public_name || "This name"} already has records Eridian did not make. Eridian never overwrites them on its own.`;
  return "";
}

/** One found record set in words: "A 203.0.113.7 (proxied)". */
export function foundText(f: NameserverFoundRecord): string {
  const notes: string[] = [];
  if (f.proxied) notes.push("proxied");
  if (f.owner === "zone") notes.push("kept by a zone");
  else if (f.owner === "acme") notes.push("used by a certificate request");
  else if (f.owner === "system" || f.owner === "nameserver") notes.push("kept by Eridian");
  if (f.read_only) notes.push("read only at the provider");
  return `${f.type} ${f.values.join(", ") || "(no value)"}${notes.length ? ` (${notes.join(", ")})` : ""}`;
}

/** Why Eridian cannot replace the records found at a name, and what to do instead. */
export function takeOverBlocker(found: readonly NameserverFoundRecord[] | undefined): string {
  const list = found ?? [];
  const zone = list.find((f) => f.owner === "zone");
  if (zone) return "A zone keeps a record at this name pointing at its servers. Give the zone another host name, or give this server another name.";
  const acme = list.find((f) => f.owner === "acme");
  if (acme) return "A certificate request is using this name for a few minutes. It clears by itself; look again shortly.";
  const other = list.find((f) => f.type !== "A" && f.type !== "AAAA");
  if (other) return `A ${other.type} record holds this name, and Eridian only replaces address records. Delete or move it in the domain's records, or give this server another name.`;
  if (list.some((f) => f.read_only)) return "The DNS provider stores this record in a form Eridian cannot write. Delete or move it at the provider, or give this server another name.";
  return "Eridian cannot replace these records. Delete or move them in the domain's records, or give this server another name.";
}

export interface TakeOverRow {
  type: "A" | "AAAA";
  /** Values there now (empty: no such set). */
  from: string[];
  /** The server's addresses that replace them (empty: the set is removed). */
  to: string[];
}

/**
 * What a take-over does at a name: the A and AAAA sets found are replaced
 * with the server's public addresses; a set without an address of that
 * family is removed.
 */
export function takeOverPlan(found: readonly NameserverFoundRecord[] | undefined, addresses: readonly string[] | undefined): TakeOverRow[] {
  const v4 = (addresses ?? []).filter((a) => !a.includes(":"));
  const v6 = (addresses ?? []).filter((a) => a.includes(":"));
  const rows: TakeOverRow[] = [];
  for (const [type, to] of [
    ["A", v4],
    ["AAAA", v6],
  ] as const) {
    const from = (found ?? []).filter((f) => f.type === type).flatMap((f) => f.values);
    if (from.length || to.length) rows.push({ type, from, to });
  }
  return rows;
}

/** A refused take-over in plain words (reason of failed_precondition, else the controller's message). */
export function takeOverRefusal(e: { code?: string; message: string; details?: Record<string, string> }): string {
  switch (e.details?.["reason"]) {
    case "feature_off":
      return "Automatic nameserver names were turned off meanwhile, so there is nothing to take over. Choose a nameserver domain first.";
    case "no_record_name":
      return "This server has no name in the nameserver domain any more: its nameserver is off, or its name is in another domain.";
    case "duplicate_public_name":
      return "Another server already has this name. Give one of them another name, then try again.";
    case "no_public_address":
      return "This server has no public address to publish. Add a public address for DNS on the server's page, then try again.";
    case "not_replaceable": {
      // details name the first set in the way: a type that is no address, a
      // set a zone or certificate keeps, or a read-only provider record.
      const type = e.details["type"] || "A";
      const owner = (e.details["owner"] ?? "") as NameserverFoundRecord["owner"];
      const address = type === "A" || type === "AAAA";
      return takeOverBlocker([{ type, values: [], ...(owner ? { owner } : {}), ...(address && owner !== "zone" && owner !== "acme" && e.details["type"] ? { read_only: true } : {}) }]);
    }
  }
  if (e.code === "revision_mismatch") return "The records at this name changed just now. Look at what is there and try again.";
  return e.message;
}

/** A refused delete of a domain: true when it is the one automatic nameserver names are in. */
export function isNameserverDomainRefusal(e: { code?: string; details?: Record<string, string> }): boolean {
  return e.code === "failed_precondition" && e.details?.["reason"] === "nameserver_domain";
}

export interface NameChange {
  server: string;
  from: string;
  /** "" = the server is left without a name. */
  to: string;
  /** Another server that already has the new name, typed by hand: the two will clash. */
  takenBy?: string;
}

/**
 * What another nameserver domain ("" = none) does to the automatic names of
 * today: every server keeps its number, in the new domain. Names typed by
 * hand stay as they are and are not listed; one that equals a new automatic
 * name is flagged, since two servers cannot share a name.
 */
export function nameChanges(servers: readonly DnsNameserver[], toDomain: string): NameChange[] {
  const typed = new Map(servers.filter((s) => s.public_name_source !== "auto" && !!s.public_name).map((s) => [s.public_name ?? "", s.node_name]));
  return servers
    .filter((s) => s.public_name_source === "auto" && !!s.public_name && !!s.number)
    .sort((a, b) => (a.number ?? 0) - (b.number ?? 0))
    .map((s) => {
      const to = toDomain ? `ns${s.number}.${toDomain}` : "";
      const takenBy = to ? typed.get(to) : undefined;
      return { server: s.node_name, from: s.public_name ?? "", to, ...(takenBy ? { takenBy } : {}) };
    })
    .filter((c) => c.from !== c.to);
}

// ---- zone file ----

/** Rough count of records in zone file text (lines that are not comments, directives or blank). */
export function zoneFileLines(text: string): number {
  return text.split(/\r?\n/).filter((l) => {
    const t = l.trim();
    return t && !t.startsWith(";") && !t.startsWith("$") && !/^\)/.test(t);
  }).length;
}
