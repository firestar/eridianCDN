// Runtime settings (card ST1, contract v31; api/v1/cluster_settings.go):
// one versioned cluster document of values by catalog key, validated on
// the controller, written conditionally (If-Match), delivered to approved
// servers and tracked per server. Pure helpers here are unit-tested.

import { api } from "../api/client";
import type { Connectivity } from "../api/types";

export const SettingsSchemas = {
  document: "eridian.settings_document/v1",
  view: "eridian.settings/v1",
  validation: "eridian.settings_validation/v1",
  rollback: "eridian.settings_rollback/v1",
  catalog: "eridian.settings_catalog/v1",
} as const;

export type SettingType =
  | "int"
  | "bool"
  | "string"
  | "enum"
  | "url"
  | "cidr_list"
  | "secret_ref"
  | "duration"
  | "text"
  | "string_list"
  | "object_list";

/** One field of an object_list item (card ST2). */
export interface SettingField {
  name: string;
  title: string;
  help?: string;
  type: "string" | "int" | "bool" | "enum" | "string_list" | "secret_ref";
  required?: boolean;
  options?: string[];
  min?: number;
  max?: number;
  max_len?: number;
  max_items?: number;
  secret_kinds?: string[];
}
export type SettingSource = "default" | "file" | "cluster" | "group" | "server";
export type JsonValue = null | boolean | number | string | JsonValue[] | { [k: string]: JsonValue };

export interface SettingSection {
  id: string;
  title: string;
  description?: string;
}

export interface SettingKey {
  key: string;
  section: string;
  scope: "cluster" | "node";
  title: string;
  help?: string;
  type: SettingType;
  default: JsonValue;
  min?: number;
  max?: number;
  options?: string[];
  max_items?: number;
  max_len?: number;
  secret_kind?: string;
  file_key?: string;
  applies_to: "controller" | "nodes";
  fields?: SettingField[];
  format?: string;
  /** Trust or secret change: needs the signed-in user's password. */
  reauth?: boolean;
  /**
   * The value is the ID of a resource of this kind, or "" for none (v50):
   * never a text input, always a list of those resources. "dns_domain" is
   * the only kind so far.
   */
  ref?: "dns_domain" | (string & {});
}

export interface SettingsCatalog {
  schema: string;
  sections: SettingSection[];
  keys: SettingKey[];
}

export interface SettingsDocument {
  schema: string;
  scope: string;
  revision: number;
  values: Record<string, JsonValue>;
  note?: string;
  updated_at?: string;
  updated_by?: string;
}

export interface SettingValue {
  key: string;
  value: JsonValue;
  source: SettingSource;
  file_value?: JsonValue;
  file_shadowed?: boolean;
}

export type NodeState = "applied" | "pending" | "offline" | "failed";

export interface SettingsNode {
  node_id: string;
  hostname?: string;
  site_id?: string;
  conn: Connectivity;
  state: NodeState;
  applied_revision: number;
  applied_known: boolean;
  error?: string;
}

export interface Settings {
  schema: string;
  scope: string;
  current: SettingsDocument;
  effective: SettingValue[];
  history: SettingsDocument[];
  imported: string[];
  counts: Record<NodeState, number>;
  nodes: SettingsNode[];
  /** Values the console offers for unset keys (none since callback URLs were retired, PD2/PD4). */
  suggested?: Record<string, JsonValue>;
}

export interface SettingsProblem {
  field?: string;
  message: string;
}

export interface SettingsChange {
  key: string;
  from?: JsonValue;
  to?: JsonValue;
}

export interface SettingsValidation {
  schema: string;
  valid: boolean;
  errors: SettingsProblem[];
  warnings: SettingsProblem[];
  changes: SettingsChange[];
  base_revision: number;
  targets: number;
  offline: number;
}

export interface Reauth {
  password: string;
  code?: string;
}

const doc = (values: Record<string, JsonValue>, note: string, reauth?: Reauth) => ({
  schema: SettingsSchemas.document,
  scope: "cluster",
  values,
  ...(note ? { note } : {}),
  ...(reauth ? { reauth } : {}),
});

/** A deprecated file credential (card ST2). */
export interface FileCredential {
  source: "cloud" | "remote" | "smtp";
  name: string;
  kind: string;
  user?: string;
  file: string;
  used_by: string[];
  deprecated: boolean;
}

export interface FileCredentialImported {
  schema: string;
  credential: { id: string; name: string; kind: string };
  repointed: string[];
  settings_revision?: number;
}

export const settingsApi = {
  catalog: (signal?: AbortSignal) => api.get<SettingsCatalog>("/api/v1/settings/catalog", { schema: SettingsSchemas.catalog, ...(signal ? { signal } : {}) }),
  cluster: (signal?: AbortSignal) => api.get<Settings>("/api/v1/settings/cluster", { schema: SettingsSchemas.view, ...(signal ? { signal } : {}) }),
  async validate(values: Record<string, JsonValue>, note: string): Promise<SettingsValidation> {
    return (await api.request<SettingsValidation>("POST", "/api/v1/settings/cluster/validate", { body: doc(values, note), schema: SettingsSchemas.validation })).data;
  },
  /**
   * confirmNameserver (v50): the user confirmed that this change renames or
   * un-names nameservers (dns.nameserver_domain); without it the controller
   * refuses such a change with failed_precondition.
   */
  async apply(revision: number, values: Record<string, JsonValue>, note: string, reauth?: Reauth, opts: { confirmNameserver?: boolean } = {}): Promise<Settings> {
    return (
      await api.request<Settings>("PUT", "/api/v1/settings/cluster", {
        body: doc(values, note, reauth),
        ...(revision > 0 ? { ifMatch: revision } : {}),
        ...(opts.confirmNameserver ? { query: { confirm_nameserver: "true" } } : {}),
        schema: SettingsSchemas.view,
      })
    ).data;
  },
  /** confirmNameserver: as for apply, when the restored version renames or un-names nameservers. */
  async rollback(current: number, to: number, reauth?: Reauth, opts: { confirmNameserver?: boolean } = {}): Promise<Settings> {
    return (
      await api.request<Settings>("POST", "/api/v1/settings/cluster/rollback", {
        body: { schema: SettingsSchemas.rollback, revision: to, ...(reauth ? { reauth } : {}) },
        ...(current > 0 ? { ifMatch: current } : {}),
        ...(opts.confirmNameserver ? { query: { confirm_nameserver: "true" } } : {}),
        schema: SettingsSchemas.view,
      })
    ).data;
  },
  fileCredentials: (signal?: AbortSignal) =>
    api.get<{ schema: string; items: FileCredential[] }>("/api/v1/settings/file-credentials", { ...(signal ? { signal } : {}) }),
  async importFileCredential(source: string, name: string, storedName: string, reauth: Reauth): Promise<FileCredentialImported> {
    return (
      await api.request<FileCredentialImported>("POST", "/api/v1/settings/file-credentials/import", {
        body: { schema: "eridian.file_credential_import/v1", source, name, ...(storedName ? { stored_name: storedName } : {}), ...reauth },
      })
    ).data;
  },
  async testEmail(): Promise<void> {
    await api.request("POST", "/api/v1/ops/test-email", { body: {} });
  },
};

// ---- pure helpers ----

/** Draft of one key: unset (use default) or the editor text. */
export interface KeyDraft {
  set: boolean;
  text: string;
}
export type Draft = Record<string, KeyDraft>;

const LINE_LISTS: SettingType[] = ["cidr_list", "string_list"];

/** Editor text for a value of key k (object lists: JSON text). */
export function toText(k: SettingKey, v: JsonValue | undefined): string {
  if (v === undefined || v === null) return k.type === "object_list" ? "[]" : "";
  if (LINE_LISTS.includes(k.type) && Array.isArray(v)) return v.join("\n");
  if (typeof v === "string") return v;
  return JSON.stringify(v);
}

/** Draft from a document: only keys the document sets are "set". */
export function draftOf(keys: SettingKey[], values: Record<string, JsonValue>): Draft {
  const d: Draft = {};
  for (const k of keys) d[k.key] = { set: k.key in values, text: toText(k, values[k.key] ?? k.default) };
  return d;
}

/** Parse editor text into a JSON value; a string error names what is wrong locally (the controller checks bounds). */
export function parseText(k: SettingKey, text: string): JsonValue | { error: string } {
  const t = text.trim();
  switch (k.type) {
    case "int": {
      if (!/^-?\d+$/.test(t)) return { error: "Enter a whole number." };
      return Number(t);
    }
    case "bool":
      return t === "true";
    case "cidr_list":
      return t
        .split(/[\s,]+/)
        .map((s) => s.trim())
        .filter(Boolean);
    case "string_list":
      return t
        .split(/\n+/)
        .map((s) => s.trim())
        .filter(Boolean);
    case "object_list": {
      try {
        const v = JSON.parse(t || "[]") as JsonValue;
        if (!Array.isArray(v)) return { error: "Must be a list." };
        return v;
      } catch {
        return { error: "Not a valid list." };
      }
    }
    case "text":
      return text.replace(/\r\n/g, "\n").trim();
    case "duration":
      if (!/^(\d+(\.\d+)?(ns|us|µs|ms|s|m|h))+$/.test(t)) return { error: "Enter a duration such as 30m, 1h or 45s." };
      return t;
    default:
      return t;
  }
}

/** Values to send: every set key, parsed. Local parse errors by key. */
export function valuesOf(keys: SettingKey[], d: Draft): { values: Record<string, JsonValue>; errors: Record<string, string> } {
  const values: Record<string, JsonValue> = {};
  const errors: Record<string, string> = {};
  for (const k of keys) {
    const e = d[k.key];
    if (!e?.set) continue;
    const v = parseText(k, e.text);
    if (v !== null && typeof v === "object" && !Array.isArray(v) && "error" in v) errors[k.key] = String(v.error);
    else values[k.key] = v as JsonValue;
  }
  return { values, errors };
}

/** Whether a draft differs from the document's values. */
export function draftDirty(keys: SettingKey[], d: Draft, values: Record<string, JsonValue>): boolean {
  return draftChanges(keys, d, values).length > 0;
}

/** Keys whose draft differs from the document's values (unsaved count). */
export function draftChanges(keys: SettingKey[], d: Draft, values: Record<string, JsonValue>): string[] {
  const base = draftOf(keys, values);
  return keys.filter((k) => d[k.key]?.set !== base[k.key]?.set || (d[k.key]?.set && d[k.key]?.text.trim() !== base[k.key]?.text.trim())).map((k) => k.key);
}
/** Keys with reauth whose value a change touches (trust/secret changes). */
export function reauthKeys(keys: SettingKey[], changes: { key: string }[]): SettingKey[] {
  const byKey = new Map(keys.map((k) => [k.key, k]));
  return changes.map((c) => byKey.get(c.key)).filter((k): k is SettingKey => !!k?.reauth);
}

/**
 * Short display of a value ("default" when absent). refNames gives the names
 * of the resources a key with ref points to, by ID, so no ID is shown.
 */
export function fmtValue(k: SettingKey | undefined, v: JsonValue | undefined, refNames?: Record<string, string>): string {
  if (v === undefined) return "default";
  if (Array.isArray(v)) {
    if (!v.length) return "none";
    if (k?.type === "object_list") return `${v.length} ${v.length === 1 ? "entry" : "entries"}`;
    return v.join(", ");
  }
  if (k?.ref) return typeof v === "string" && v ? (refNames?.[v] ?? v) : "none";
  if (v === null || v === "") return "not set";
  if (k?.type === "secret_ref") return `credential ${String(v)}`;
  if (k?.type === "text" && typeof v === "string") return `${v.split("-----BEGIN").length - 1 || 1} PEM block(s)`;
  return typeof v === "string" ? v : JSON.stringify(v);
}

/** The key a nameserver-rename confirmation belongs to (v50). */
export const NAMESERVER_DOMAIN_KEY = "dns.nameserver_domain";

/**
 * A save or rollback the controller refused (422) until the user confirms
 * that nameservers are renamed or lose their name (contract v50, 22.1): the
 * request may be repeated with confirm_nameserver=true. The validate
 * warning is no sign of it: it also appears when no name changes.
 */
export function needsNameserverConfirm(e: { code?: string; field?: string; details?: Record<string, string> } | null | undefined): boolean {
  if (!e || e.code !== "failed_precondition") return false;
  return e.field === "confirm_nameserver" || e.details?.["reason"] === "nameserver_renamed";
}

/** Changing dns.nameserver_domain was refused (403): it needs the permission to edit DNS besides cluster settings. */
export function needsDnsEdit(e: { code?: string; details?: Record<string, string> } | null | undefined): boolean {
  return !!e && e.code === "permission_denied" && e.details?.["permission"] === "dns.edit";
}

/** What to tell someone who may change cluster settings but not DNS. */
export const DNS_EDIT_NEEDED = "Changing the nameserver domain renames nameservers and writes DNS records, so it also needs permission to edit DNS. Ask an owner or operator.";

export interface NameserverRename {
  node_id: string;
  node_name: string;
  from: string;
  /** "" = the server is left without a name. */
  to: string;
}

/** What a refused nameserver-domain change would do (details of the 422). */
export interface NameserverRenames {
  /** At most 100 of the servers whose name changes. */
  servers: NameserverRename[];
  /** How many servers change in all. */
  count: number;
  /** Hosted domains with such a server among their nameservers: their registrars must list the new names. */
  domains: string[];
  /** Those of them left without any named nameserver: they stop being answered. */
  orphaned: string[];
}

const commaList = (s: string | undefined) => (s ?? "").split(",").map((x) => x.trim()).filter(Boolean);

/** Reads the details of a nameserver_renamed refusal; servers is a JSON array carried in a string. */
export function nameserverRenames(details: Record<string, string> | undefined): NameserverRenames {
  let servers: NameserverRename[] = [];
  try {
    const raw = JSON.parse(details?.["servers"] || "[]") as unknown;
    if (Array.isArray(raw)) {
      servers = raw
        .filter((x): x is Record<string, unknown> => !!x && typeof x === "object")
        .map((x) => ({ node_id: String(x["node_id"] ?? ""), node_name: String(x["node_name"] ?? ""), from: String(x["from"] ?? ""), to: String(x["to"] ?? "") }))
        .filter((x) => x.from !== "");
    }
  } catch {
    servers = [];
  }
  const n = Number(details?.["server_count"]);
  return {
    servers,
    count: Number.isInteger(n) && n > servers.length ? n : servers.length,
    domains: commaList(details?.["domains"]),
    orphaned: commaList(details?.["domains_without_nameservers"]),
  };
}

const nameList = (names: string[]) => (names.length <= 1 ? (names[0] ?? "") : `${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}`);

/** The warning for domains that would lose every nameserver ("" when none would). */
export function orphanedWarning(r: Pick<NameserverRenames, "orphaned">): string {
  const n = r.orphaned.length;
  if (!n) return "";
  return `${nameList(r.orphaned)} would have no nameserver with a name left: ${n === 1 ? "it stops" : "they stop"} being answered until ${n === 1 ? "it has" : "they have"} one again.`;
}

/**
 * The registrar reminder for domains that use a renamed nameserver ("" when
 * none does). When every listed server only loses its name there are no new
 * names to list: the old ones simply stop existing.
 */
export function registrarNote(r: Pick<NameserverRenames, "domains"> & Partial<Pick<NameserverRenames, "servers">>): string {
  const n = r.domains.length;
  if (!n) return "";
  const servers = r.servers ?? [];
  if (servers.length > 0 && servers.every((s) => s.to === "")) {
    return `The registrar of ${nameList(r.domains)} still lists nameserver names that stop existing: update it once ${n === 1 ? "the domain has" : "the domains have"} nameservers with names again.`;
  }
  return `Update the registrar of ${nameList(r.domains)}: ${n === 1 ? "it" : "they"} must list the new nameserver names.`;
}

export const SOURCE_LABEL: Record<SettingSource, string> = {
  default: "Default",
  file: "File seed",
  cluster: "Cluster",
  group: "Group",
  server: "Server",
};

/** "values.origins.allow_networks" → "origins.allow_networks";
 * "values.remote.targets[2].host_key" → "remote.targets". */
export const problemKey = (field?: string) => {
  const f = field?.startsWith("values.") ? field.slice(7) : field ?? "";
  const i = f.indexOf("[");
  return i >= 0 ? f.slice(0, i) : f;
};

/** "values.remote.targets[2].host_key" → "Entry 3, host_key: " ("" for the key itself). */
export function problemPrefix(field?: string): string {
  const m = /\[(\d+)\](?:\.(\w+))?$/.exec(field ?? "");
  if (!m) return "";
  return `Entry ${Number(m[1]) + 1}${m[2] ? `, ${m[2]}` : ""}: `;
}

export const NODE_STATES: { value: NodeState; label: string }[] = [
  { value: "applied", label: "Applied" },
  { value: "pending", label: "Pending" },
  { value: "offline", label: "Offline" },
  { value: "failed", label: "Failed" },
];
