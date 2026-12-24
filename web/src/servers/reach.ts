// Node reachability (card PD1, contract v36): who opens each server's
// control connection, explicit LAN/public addresses per port, controller
// URLs per server or group, and enrollments the controller performs by
// dialing a server. API: /api/v1/reach, /api/v1/{nodes,groups}/{id}/reach,
// /api/v1/reach/enrollments.

import { api } from "../api/client";
import type { Exposure } from "../api/types";

// Card PD3 (contract v38): edge exposure per server or group, whether the
// controller counts a server as on its private network, and the server's
// peer links that are reversed (the serving side dials) or impossible.
export type LinkMode = "direct" | "reverse" | "none";

export interface PeerLink {
  peer_id: string;
  pull?: LinkMode;
  serve?: LinkMode;
  address?: string;
  reason?: string;
}

export type ReachMode = "node_dials" | "controller_dials";
export type ReachRole = "control" | "peer" | "lookup_http" | "edge_http" | "edge_https" | "dns";

export const REACH_ROLES: readonly ReachRole[] = ["control", "peer", "lookup_http", "edge_http", "edge_https", "dns"];

export const roleText: Record<ReachRole, string> = {
  control: "Control listener",
  peer: "Peer transfers",
  lookup_http: "Lookup (HTTP)",
  edge_http: "Edge (HTTP)",
  edge_https: "Edge (HTTPS)",
  // Contract v48: public address of the nameserver (port 53) for glue and checks.
  dns: "Nameserver (DNS)",
};

export const modeText: Record<ReachMode, string> = {
  node_dials: "Server dials the controller",
  controller_dials: "Controller dials the server",
};

export interface ReachAddress {
  role: ReachRole;
  lan?: string;
  public?: string;
}

export interface NodeReach {
  schema: "eridian.node_reach/v1";
  scope: "node" | "group";
  id: string;
  mode?: ReachMode;
  addresses?: ReachAddress[];
  controller_urls?: string[];
  exposure?: Exposure;
  revision: number;
  updated_at?: string;
  updated_by?: string;
}

export interface ReachDirection {
  last_ok?: string;
  last_attempt?: string;
  last_error?: string;
  failures?: number;
  connections: number;
  address?: string;
}

export interface ReachReported {
  role: ReachRole;
  address: string;
  guessed: boolean;
}

export interface ReachStatus {
  schema: "eridian.reach_status/v1";
  node_id: string;
  name: string;
  mode: ReachMode;
  mode_from: string;
  addresses: ReachAddress[];
  reported: ReachReported[];
  guessed: ReachRole[];
  control_listen?: string;
  controller_urls: string[];
  controller_urls_from?: string;
  exposure?: Exposure;
  exposure_from?: string;
  on_lan?: boolean;
  peer_links?: PeerLink[];
  node_dials: ReachDirection;
  controller_dials: ReachDirection;
  record: NodeReach;
}

export type ReachEnrollState = "dialing" | "enrolled" | "cancelled" | "expired";

export interface ReachEnrollment {
  schema: "eridian.reach_enrollment/v1";
  id: string;
  address: string;
  public?: boolean;
  host_key?: string;
  name?: string;
  group_ids?: string[];
  state: ReachEnrollState;
  node_id?: string;
  fingerprint?: string;
  dial: ReachDirection;
  created_at: string;
  expires_at: string;
  revision: number;
}

/** The editable form of a record. */
export interface ReachDraft {
  mode: "" | ReachMode;
  addresses: ReachAddress[];
  urls: string[];
  /** Card PD3: "" inherits (group, then site, then public). */
  exposure?: "" | Exposure;
}

export function toDraft(r: NodeReach): ReachDraft {
  return {
    mode: r.mode ?? "",
    addresses: (r.addresses ?? []).map((a) => ({ ...a })),
    urls: [...(r.controller_urls ?? [])],
    exposure: r.exposure ?? "",
  };
}

export function sameDraft(a: ReachDraft, b: ReachDraft): boolean {
  return JSON.stringify(normalize(a)) === JSON.stringify(normalize(b));
}

function normalize(d: ReachDraft) {
  return {
    mode: d.mode,
    addresses: d.addresses
      .map((a) => ({ role: a.role, lan: (a.lan ?? "").trim(), public: (a.public ?? "").trim() }))
      .filter((a) => a.lan || a.public),
    urls: d.urls.map((u) => u.trim().replace(/\/+$/, "")).filter(Boolean),
    exposure: d.exposure ?? "",
  };
}

const hostPort = /^(\[[0-9a-fA-F:.]+\]|[A-Za-z0-9.-]+):([0-9]{1,5})$/;

/** Local checks before the controller's: field -> message. */
export function draftErrors(d: ReachDraft, scope: "node" | "group"): Record<string, string> {
  const out: Record<string, string> = {};
  const n = normalize(d);
  const seen = new Set<string>();
  n.addresses.forEach((a, i) => {
    if (seen.has(a.role)) out[`addresses.${i}.role`] = "Each port once.";
    seen.add(a.role);
    for (const k of ["lan", "public"] as const) {
      const v = a[k];
      if (!v) continue;
      const m = hostPort.exec(v);
      if (!m || Number(m[2]) < 1 || Number(m[2]) > 65535) out[`addresses.${i}.${k}`] = "Use host:port, for example 10.0.0.5:7405.";
    }
  });
  if (scope === "node" && n.mode === "controller_dials" && !seen.has("control")) {
    out["addresses"] = "The controller needs the address of the server's control listener.";
  }
  if (n.urls.length > 4) out["urls"] = "At most 4 URLs.";
  n.urls.forEach((u, i) => {
    let ok = false;
    try {
      const p = new URL(u);
      ok = p.protocol === "https:" && !!p.host && (p.pathname === "/" || p.pathname === "") && !p.search;
    } catch {
      ok = false;
    }
    if (!ok) out[`urls.${i}`] = "Use https://host[:port].";
  });
  return out;
}

export function requestOf(d: ReachDraft) {
  const n = normalize(d);
  return {
    schema: "eridian.node_reach_request/v1",
    ...(n.mode ? { mode: n.mode } : {}),
    ...(n.addresses.length
      ? { addresses: n.addresses.map((a) => ({ role: a.role, ...(a.lan ? { lan: a.lan } : {}), ...(a.public ? { public: a.public } : {}) })) }
      : {}),
    ...(n.urls.length ? { controller_urls: n.urls } : {}),
    ...(n.exposure ? { exposure: n.exposure } : {}),
  };
}

/** Review rows for a group record (mode and controller URLs only; groups carry no addresses). */
export function groupChanges(origin: ReachDraft, draft: ReachDraft): { label: string; before: string; after: string }[] {
  const a = normalize(origin);
  const b = normalize(draft);
  const mode = (m: "" | ReachMode) => (m ? modeText[m] : "Inherit (server dials unless another group says otherwise)");
  const out: { label: string; before: string; after: string }[] = [];
  if (a.mode !== b.mode) out.push({ label: "Control connection", before: mode(a.mode), after: mode(b.mode) });
  if (a.urls.join() !== b.urls.join()) {
    out.push({ label: "Controller URLs", before: a.urls.join(", ") || "Inherit", after: b.urls.join(", ") || "Inherit" });
  }
  const ex = (e: "" | Exposure) => (e === "internal" ? "Internal" : e === "public" ? "Public" : "Inherit (site, else public)");
  if (a.exposure !== b.exposure) out.push({ label: "Edge exposure", before: ex(a.exposure), after: ex(b.exposure) });
  return out;
}

/** A group draft never carries addresses (the API refuses them). */
export function groupDraft(r: NodeReach): ReachDraft {
  return { ...toDraft(r), addresses: [] };
}


/** Where an effective value comes from, in words. */
export function fromText(from: string | undefined, groupName: (id: string) => string): string {
  if (!from) return "";
  if (from === "node") return "set for this server";
  if (from === "default") return "default";
  if (from === "site") return "from its site";
  if (from === "listen") return "cluster node URL (Settings → Listen addresses)";
  if (from.startsWith("group:")) return `from group ${groupName(from.slice(6))}`;
  return from;
}

export const enrollStateText: Record<ReachEnrollState, string> = {
  dialing: "Dialing",
  enrolled: "Enrolled",
  cancelled: "Cancelled",
  expired: "Expired",
};

export const reachApi = {
  async status(id: string, signal?: AbortSignal): Promise<ReachStatus> {
    return api.get<ReachStatus>(`/api/v1/nodes/${encodeURIComponent(id)}/reach`, { schema: "eridian.reach_status/v1", ...(signal ? { signal } : {}) });
  },
  async group(id: string, signal?: AbortSignal): Promise<NodeReach> {
    return api.get<NodeReach>(`/api/v1/groups/${encodeURIComponent(id)}/reach`, { schema: "eridian.node_reach/v1", ...(signal ? { signal } : {}) });
  },
  async put(kind: "nodes" | "groups", id: string, revision: number, d: ReachDraft): Promise<NodeReach> {
    const r = await api.request<NodeReach>("PUT", `/api/v1/${kind}/${encodeURIComponent(id)}/reach`, {
      body: requestOf(d),
      schema: "eridian.node_reach/v1",
      ...(revision > 0 ? { ifMatch: revision } : {}),
    });
    return r.data;
  },
  async clear(kind: "nodes" | "groups", id: string, revision: number): Promise<void> {
    await api.request("DELETE", `/api/v1/${kind}/${encodeURIComponent(id)}/reach`, { ifMatch: revision });
  },
  async enrollments(signal?: AbortSignal): Promise<{ items: ReachEnrollment[]; ca_pin: string }> {
    const p = await api.get<{ items: ReachEnrollment[]; ca_pin: string }>("/api/v1/reach/enrollments", {
      schema: "eridian.reach_enrollment_list/v1",
      ...(signal ? { signal } : {}),
    });
    return { items: p.items ?? [], ca_pin: p.ca_pin ?? "" };
  },
  async startEnrollment(req: { address: string; public: boolean; host_key: string; name: string; group_ids: string[] }): Promise<ReachEnrollment> {
    const body = {
      schema: "eridian.reach_enroll/v1",
      address: req.address.trim(),
      ...(req.public ? { public: true } : {}),
      ...(req.host_key.trim() ? { host_key: req.host_key.trim() } : {}),
      ...(req.name.trim() ? { name: req.name.trim() } : {}),
      ...(req.group_ids.length ? { group_ids: req.group_ids } : {}),
    };
    return (await api.request<ReachEnrollment>("POST", "/api/v1/reach/enrollments", { body, schema: "eridian.reach_enrollment/v1" })).data;
  },
  async cancelEnrollment(id: string): Promise<ReachEnrollment> {
    return (await api.request<ReachEnrollment>("DELETE", `/api/v1/reach/enrollments/${encodeURIComponent(id)}`, { schema: "eridian.reach_enrollment/v1" })).data;
  },
};
