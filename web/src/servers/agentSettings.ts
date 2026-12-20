// Agent settings (card 42b): per-group defaults and per-server overrides
// of the per-transfer cap, report interval and scan interval. Wire types
// mirror api/v1/agent_settings.go.

import { api } from "../api/client";

export const AgentSchemas = {
  settings: "eridian.agent_settings/v1",
  group: "eridian.group_agent_settings/v1",
  node: "eridian.node_agent_settings/v1",
  list: "eridian.agent_settings_list/v1",
  validation: "eridian.agent_settings_validation/v1",
} as const;

export type AgentKnob = "transfer_cap_mib_per_second" | "report_interval_seconds" | "scan_interval_minutes";

/** The knobs with their api/v1 bounds (agentFields), in display order. */
export const AGENT_KNOBS: { key: AgentKnob; label: string; unit: string; min: number; max: number; hint: string; fallback: string }[] = [
  {
    key: "transfer_cap_mib_per_second",
    label: "Per transfer",
    unit: "MiB/s",
    min: 1,
    max: 10000,
    hint: "Caps each incoming file transfer; the lower of this and the share's per-transfer limit applies.",
    fallback: "unlimited (share limits only)",
  },
  {
    key: "report_interval_seconds",
    label: "Report interval",
    unit: "s",
    min: 2,
    max: 60,
    hint: "Longest wait between status reports while nothing changes.",
    fallback: "controller heartbeat",
  },
  {
    key: "scan_interval_minutes",
    label: "Scan interval",
    unit: "min",
    min: 1,
    max: 1440,
    hint: "Full inventory reconcile; file change notifications still apply at once.",
    fallback: "agent.scan_interval (10 min unless configured)",
  },
];

export interface AgentSettings {
  schema: string;
  revision: number;
  transfer_cap_mib_per_second?: number;
  report_interval_seconds?: number;
  scan_interval_minutes?: number;
  defaults_group_id?: string;
  /** Card ST3: other node keys by catalog key; keys imported once from the file. */
  values?: NodeValues;
  imported?: string[];
  updated_at?: string;
  updated_by?: string;
}

export type AgentEffective = Partial<Record<AgentKnob, number>>;
export type AgentSource = "node" | "group" | "cluster" | "default";
export type AgentApplyState = "applied" | "pending" | "offline" | "failed" | "not_delivered";

export interface AgentGroupRef {
  group_id: string;
  name: string;
  settings?: AgentSettings;
}
export interface NodeAgentSettings {
  schema: string;
  node_id: string;
  override: AgentSettings;
  groups: AgentGroupRef[];
  defaults_group_id?: string;
  effective: AgentEffective;
  sources: Record<AgentKnob, AgentSource>;
  state: AgentApplyState;
  error?: string;
  heartbeat_limit_seconds: number;
  /** Card ST3: cluster default record, resolved node values with sources, configuration file report. */
  cluster?: AgentSettings;
  values?: NodeValues | null;
  value_sources?: Record<string, AgentSource> | null;
  file?: NodeFileState;
}

/** Node setting values by catalog key (card ST3). */
export type NodeValues = Record<string, unknown>;

export interface NodeFileState {
  reported: boolean;
  values?: NodeValues;
  shadowed?: string[];
  certificate_files?: number;
  certificate_names?: string[];
  roots?: { share_id: string; path: string }[];
  origin_credential_names?: string[];
}

export interface GroupAgentSettings {
  schema: string;
  group_id: string;
  name: string;
  settings: AgentSettings;
  members: number;
  inheriting: number;
  overrides: number;
  heartbeat_limit_seconds: number;
}

export interface AgentSettingsList {
  schema: string;
  groups: { id: string; settings: AgentSettings }[];
  nodes: { id: string; settings: AgentSettings }[];
  heartbeat_limit_seconds: number;
}

export interface AgentProblem {
  field?: string;
  message: string;
}

export interface AgentChange {
  field: AgentKnob | "defaults_group_id";
  from: string;
  to: string;
}

export interface AgentValidation {
  schema: string;
  valid: boolean;
  errors: AgentProblem[];
  warnings: AgentProblem[];
  changes: AgentChange[];
  base_revision: number;
  affected: number;
}

/** Form state: "" = inherit. */
export interface AgentDraft {
  transfer_cap_mib_per_second: string;
  report_interval_seconds: string;
  scan_interval_minutes: string;
  defaults_group_id: string;
}

export function toDraft(s: AgentSettings): AgentDraft {
  const v = (n?: number) => (n === undefined ? "" : String(n));
  return {
    transfer_cap_mib_per_second: v(s.transfer_cap_mib_per_second),
    report_interval_seconds: v(s.report_interval_seconds),
    scan_interval_minutes: v(s.scan_interval_minutes),
    defaults_group_id: s.defaults_group_id ?? "",
  };
}

/** The PUT/validate body: empty fields are left out (inherit). Non-numeric input is sent as-is for the server to refuse. */
export function fromDraft(d: AgentDraft): Record<string, unknown> {
  const body: Record<string, unknown> = { schema: AgentSchemas.settings };
  for (const k of AGENT_KNOBS) {
    const raw = d[k.key].trim();
    if (raw === "") continue;
    const n = Number(raw);
    body[k.key] = Number.isFinite(n) ? n : raw;
  }
  if (d.defaults_group_id) body["defaults_group_id"] = d.defaults_group_id;
  return body;
}

/** Client-side bounds check (the server validates again). */
export function draftErrors(d: AgentDraft): Partial<Record<AgentKnob, string>> {
  const out: Partial<Record<AgentKnob, string>> = {};
  for (const k of AGENT_KNOBS) {
    const raw = d[k.key].trim();
    if (raw === "") continue;
    const n = Number(raw);
    if (!Number.isInteger(n) || n < k.min || n > k.max) out[k.key] = `Whole number ${k.min}–${k.max}, or empty to inherit.`;
  }
  return out;
}

export function sameDraft(a: AgentDraft, b: AgentDraft): boolean {
  return (Object.keys(a) as (keyof AgentDraft)[]).every((k) => a[k].trim() === b[k].trim());
}

export const emptyDraft = (): AgentDraft => ({ transfer_cap_mib_per_second: "", report_interval_seconds: "", scan_interval_minutes: "", defaults_group_id: "" });

function hasValues(s?: AgentSettings): boolean {
  return !!s && AGENT_KNOBS.some((k) => s[k.key] !== undefined);
}

/** Mirrors apiv1.DefaultsGroup: the picked group when the node is in it, else the first group by name (then ID) with settings. */
export function defaultsGroup(picked: string, groups: AgentGroupRef[]): AgentGroupRef | undefined {
  if (picked) {
    const g = groups.find((x) => x.group_id === picked);
    if (g) return g;
  }
  return [...groups]
    .filter((g) => hasValues(g.settings))
    .sort((a, b) => (a.name === b.name ? (a.group_id < b.group_id ? -1 : 1) : a.name < b.name ? -1 : 1))[0];
}

/** What an empty field inherits, for placeholders. */
export function inherited(k: (typeof AGENT_KNOBS)[number], group?: AgentGroupRef, heartbeat?: number): string {
  const v = group?.settings?.[k.key];
  if (v !== undefined) return `${v} ${k.unit} from ${group!.name}`;
  if (k.key === "report_interval_seconds" && heartbeat) return `${heartbeat} s (controller heartbeat)`;
  return k.fallback;
}

export function fmtAgent(k: AgentKnob, v?: number): string {
  if (v === undefined || v === 0) return "Agent default";
  const knob = AGENT_KNOBS.find((x) => x.key === k)!;
  return `${v} ${knob.unit}`;
}

export function knobLabel(f: string): string {
  if (f === "defaults_group_id") return "Defaults group";
  return AGENT_KNOBS.find((k) => k.key === f)?.label ?? f;
}

export const sourceText: Record<AgentSource, string> = { node: "This server", group: "Group default", cluster: "Cluster default", default: "Agent default" };
export const stateText: Record<AgentApplyState, string> = {
  applied: "Applied",
  pending: "Delivering",
  offline: "Offline — applies on reconnect",
  failed: "Rejected",
  not_delivered: "Not delivered until approved",
};

const enc = encodeURIComponent;
const sig = (signal?: AbortSignal) => (signal ? { signal } : {});
const base = (kind: "groups" | "nodes", id: string) => `/api/v1/${kind}/${enc(id)}/agent-settings`;
export const agentApi = {
  list: (signal?: AbortSignal) => api.get<AgentSettingsList>("/api/v1/agent-settings", { schema: AgentSchemas.list, ...sig(signal) }),
  group: (id: string, signal?: AbortSignal) => api.get<GroupAgentSettings>(base("groups", id), { schema: AgentSchemas.group, ...sig(signal) }),
  node: (id: string, signal?: AbortSignal) => api.get<NodeAgentSettings>(base("nodes", id), { schema: AgentSchemas.node, ...sig(signal) }),
  /** values: the record's node setting values (card ST3), kept as they are: PUT replaces the whole record. */
  async validate(kind: "groups" | "nodes", id: string, d: AgentDraft, values?: NodeValues): Promise<AgentValidation> {
    return (await api.request<AgentValidation>("POST", `${base(kind, id)}/validate`, { body: withValues(fromDraft(d), values), schema: AgentSchemas.validation }))
      .data;
  },
  async apply(kind: "groups" | "nodes", id: string, revision: number, d: AgentDraft, values?: NodeValues): Promise<void> {
    await api.request<unknown>("PUT", base(kind, id), {
      body: withValues(fromDraft(d), values),
      ...(revision > 0 ? { ifMatch: revision } : {}),
      schema: kind === "groups" ? AgentSchemas.group : AgentSchemas.node,
    });
  },
};

function withValues(body: Record<string, unknown>, values?: NodeValues): Record<string, unknown> {
  if (values && Object.keys(values).length) body["values"] = values;
  return body;
}
