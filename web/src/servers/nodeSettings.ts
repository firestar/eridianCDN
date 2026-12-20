// Node settings (card ST3, contract v33; api/v1/node_settings.go): the
// configuration-file node keys (edge capacity, cache size, public HTTPS
// port, origin networks, peer advertise address, transfer concurrency and
// free-space reserve, log level/format, shutdown timeout) set per cluster
// default, group or server. Resolution: server → defaults group →
// cluster default → the server's file → built-in. Records are the agent
// settings records (card 42b); these keys live in their `values`.

import { api } from "../api/client";
import { settingsApi, type SettingKey } from "../settings/api";
import { AgentSchemas, agentApi, type AgentSettings, type AgentSource, type AgentValidation, type NodeValues } from "./agentSettings";

export const NodeDefaultsSchema = "eridian.node_defaults/v1";

/** The card 42b knobs edited by the agent settings panel, not here. */
export const TYPED_KEYS = ["agent.transfer_cap_mib_per_second", "agent.report_interval_seconds", "agent.scan_interval_minutes"];

export interface NodeDefaults {
  schema: string;
  settings: AgentSettings;
  keys: SettingKey[];
  servers: number;
  inheriting: number;
  heartbeat_limit_seconds: number;
}

export type NodeTarget = { kind: "nodes" | "groups"; id: string } | { kind: "cluster" };

/** Keys this panel edits (node scope, not the typed knobs), catalog order. */
export function valueKeys(keys: SettingKey[]): SettingKey[] {
  return keys.filter((k) => k.scope === "node" && !TYPED_KEYS.includes(k.key));
}

/** Form text of a value ("" = inherit). Lists: one per line. */
export function toText(k: SettingKey, v: unknown): string {
  if (v === undefined || v === null) return "";
  if (Array.isArray(v)) return v.join("\n");
  return String(v);
}

/** Value of form text (undefined = inherit). Numbers that do not parse are sent as text for the controller to refuse. */
export function fromText(k: SettingKey, text: string): unknown {
  const t = text.trim();
  if (t === "") return undefined;
  switch (k.type) {
    case "int": {
      const n = Number(t);
      return Number.isFinite(n) ? n : t;
    }
    case "cidr_list":
    case "string_list":
      return t
        .split(/[\n,]/)
        .map((s) => s.trim())
        .filter(Boolean);
    default:
      return t;
  }
}

export type ValueDraft = Record<string, string>;

export function toValueDraft(keys: SettingKey[], values?: NodeValues | null): ValueDraft {
  const out: ValueDraft = {};
  for (const k of keys) out[k.key] = toText(k, values?.[k.key]);
  return out;
}

export function draftValues(keys: SettingKey[], d: ValueDraft): NodeValues {
  const out: NodeValues = {};
  for (const k of keys) {
    const v = fromText(k, d[k.key] ?? "");
    if (v !== undefined) out[k.key] = v;
  }
  return out;
}

/** Client-side checks (the controller validates again). */
export function valueErrors(keys: SettingKey[], d: ValueDraft): Record<string, string> {
  const out: Record<string, string> = {};
  for (const k of keys) {
    const t = (d[k.key] ?? "").trim();
    if (!t) continue;
    if (k.type === "int") {
      const n = Number(t);
      if (!Number.isInteger(n) || (k.min !== undefined && n < k.min) || (k.max !== undefined && n > k.max)) {
        out[k.key] = `Whole number${k.min !== undefined ? ` ${k.min}` : ""}${k.max !== undefined ? `–${k.max}` : ""}, or empty to inherit.`;
      }
    } else if (k.type === "enum" && k.options && !k.options.includes(t)) {
      out[k.key] = `One of ${k.options.join(", ")}.`;
    } else if (k.key === "agent.advertise" && !/^.+:\d{1,5}$/.test(t)) {
      out[k.key] = "host:port, e.g. 10.0.0.5:7443.";
    }
  }
  return out;
}

export function sameValueDraft(a: ValueDraft, b: ValueDraft): boolean {
  return Object.keys({ ...a, ...b }).every((k) => (a[k] ?? "").trim() === (b[k] ?? "").trim());
}

/** The whole record body: typed knobs and defaults group kept, values replaced. */
export function recordBody(rec: AgentSettings, values: NodeValues): Record<string, unknown> {
  const body: Record<string, unknown> = { schema: AgentSchemas.settings };
  for (const f of ["transfer_cap_mib_per_second", "report_interval_seconds", "scan_interval_minutes", "defaults_group_id"] as const) {
    if (rec[f] !== undefined && rec[f] !== "") body[f] = rec[f];
  }
  if (Object.keys(values).length) body["values"] = values;
  return body;
}

export function fmtValue(k: SettingKey | undefined, v: unknown): string {
  if (v === undefined || v === null) return "—";
  if (Array.isArray(v)) return v.length ? v.join(", ") : "none";
  if (k?.type === "int" && typeof v === "number" && /bytes/.test(k.key)) return fmtBytes(v) + (/per_second$/.test(k.key) ? "/s" : "");
  return String(v);
}

export function fmtBytes(n: number): string {
  const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
  let i = 0;
  let x = n;
  while (x >= 1024 && i < units.length - 1 && x % 1024 === 0) {
    x /= 1024;
    i++;
  }
  return `${x.toLocaleString()} ${units[i]}`;
}

export const valueSourceText: Record<AgentSource | "file", string> = {
  node: "This server",
  group: "Group default",
  cluster: "Cluster default",
  default: "Built-in",
  file: "Configuration file",
};

const enc = encodeURIComponent;
const path = (t: NodeTarget) => (t.kind === "cluster" ? "/api/v1/settings/node" : `/api/v1/${t.kind}/${enc(t.id)}/agent-settings`);

export const nodeSettingsApi = {
  catalog: async (signal?: AbortSignal) => valueKeys((await settingsApi.catalog(signal)).keys),
  defaults: (signal?: AbortSignal) => api.get<NodeDefaults>("/api/v1/settings/node", { schema: NodeDefaultsSchema, ...(signal ? { signal } : {}) }),
  record: async (t: NodeTarget, signal?: AbortSignal): Promise<AgentSettings> => {
    if (t.kind === "cluster") return (await nodeSettingsApi.defaults(signal)).settings;
    if (t.kind === "nodes") return (await agentApi.node(t.id, signal)).override;
    return (await agentApi.group(t.id, signal)).settings;
  },
  async validate(t: NodeTarget, rec: AgentSettings, values: NodeValues): Promise<AgentValidation> {
    return (await api.request<AgentValidation>("POST", `${path(t)}/validate`, { body: recordBody(rec, values), schema: AgentSchemas.validation })).data;
  },
  async apply(t: NodeTarget, rec: AgentSettings, values: NodeValues): Promise<void> {
    await api.request<unknown>("PUT", path(t), {
      body: recordBody(rec, values),
      ...(rec.revision > 0 ? { ifMatch: rec.revision } : {}),
      schema: t.kind === "cluster" ? NodeDefaultsSchema : t.kind === "groups" ? AgentSchemas.group : AgentSchemas.node,
    });
  },
};
