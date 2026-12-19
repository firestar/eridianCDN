// Share management API (card 25): shares, memberships, placement (card 12)
// and conflicts/versions/actions (card 24). Wire types mirror api/v1
// share.go, placement.go and conflict.go; calls go through the shared
// ApiClient so CSRF, timeouts and error codes behave like every other view.

import { api, type ApiClient, type RequestOptions } from "./client";
import type { MemberState, Page, Share, ShareMember, ShareRole } from "./types";

export const ShareSchemas = {
  share: "meridian.share/v1",
  shareRequest: "meridian.share_request/v1",
  sharePause: "meridian.share_pause/v1",
  shareMember: "meridian.share_member/v1",
  shareMemberRequest: "meridian.share_member_request/v1",
  shareAssignment: "meridian.share_assignment/v1",
  shareAssignmentResult: "meridian.share_assignment_result/v1",
  placement: "meridian.share_placement/v1",
  placementPlanRequest: "meridian.placement_plan_request/v1",
  conflicts: "meridian.share_conflicts/v1",
  versions: "meridian.share_versions/v1",
  action: "meridian.share_action/v1",
  actionRequest: "meridian.share_action_request/v1",
  actionList: "meridian.share_action_list/v1",
} as const;

// ---- share.go ----

export type ScheduleMode = "continuous" | "manual" | "windows";
export const WEEKDAYS = ["mon", "tue", "wed", "thu", "fri", "sat", "sun"] as const;
export type Weekday = (typeof WEEKDAYS)[number];

export interface ScheduleWindow {
  days?: Weekday[];
  start: string;
  end: string;
}

export interface SharePlacement {
  copies: number;
  site_ids?: string[];
  group_ids?: string[];
}

export interface SharePolicy {
  schedule: { mode: ScheduleMode; windows?: ScheduleWindow[] };
  bandwidth: { per_transfer_bytes_per_second?: number; per_node_bytes_per_second?: number };
  retention: { days: number; versions: number };
  exclusions?: string[];
  placement?: SharePlacement;
}

/** api/v1 Share in full. */
export interface ShareDoc extends Share {
  pause_reason?: string;
  policy: SharePolicy;
}

export interface ShareRequest {
  name: string;
  description?: string;
  policy?: SharePolicy;
}

export interface ShareAssignmentItem {
  node_id: string;
  role: ShareRole;
  path: string;
  paused?: boolean;
}

export interface ShareAssignmentResult {
  schema: string;
  share_id: string;
  members: ShareMember[];
  removed: string[];
}

/** api/v1 limits mirrored for client-side hints (the controller decides). */
export const Limits = {
  maxExclusions: 256,
  maxWindows: 32,
  maxBatch: 1000,
  maxCopies: 16,
  maxFilters: 64,
  minBandwidth: 64 << 10,
  maxRetentionDays: 3650,
  maxRetentionVersions: 1000,
} as const;

// ---- placement.go ----

export type PlacementMode = "full" | "hashed";

export interface PlacementNode {
  node_id: string;
  name?: string;
  role: ShareRole;
  state: MemberState;
  eligible: boolean;
  lost?: boolean;
  lost_reason?: string;
  expected_bytes: number;
  files: number;
  bytes: number;
  free_bytes?: number;
  pending: number;
  surplus: number;
  over_capacity?: boolean;
  reported_at?: string;
}

export interface PlacementZone {
  site_id: string;
  site_name?: string;
  members: number;
  eligible: number;
  available: number;
  lost: number;
  copies: number;
  effective_copies: number;
  insufficient?: boolean;
  planned_bytes: number;
  nodes: PlacementNode[];
}

export interface PlacementStatus {
  schema: string;
  share_id: string;
  mode: PlacementMode;
  placement: SharePlacement;
  logical_bytes: number;
  logical_files: number;
  full_bytes: number;
  planned_bytes: number;
  under_replicated: boolean;
  insufficient_zones: number;
  over_capacity_nodes: number;
  pending: number;
  surplus: number;
  zones: PlacementZone[];
  generated_at: string;
}

// ---- conflict.go ----

export type ConflictResolution = "keep_both" | "keep_current" | "keep_copy";
export type ShareActionKind = "restore" | "resolve";
export type ShareActionState = "pending" | "done" | "failed";

export interface NodeConflict {
  node_id: string;
  id: string;
  path: string;
  copy_path: string;
  copy_hash: string;
  copy_size: number;
  winner_hash?: string;
  detected_at: string;
}

export interface ShareConflicts {
  schema: string;
  share_id: string;
  total: number;
  items: NodeConflict[];
}

export interface NodeVersion {
  node_id: string;
  id: string;
  path: string;
  hash: string;
  size: number;
  mtime: string;
  reason: "replaced" | "deleted" | "restored";
  retained_at: string;
}

export interface ShareVersions {
  schema: string;
  share_id: string;
  total: number;
  bytes: number;
  items: NodeVersion[];
}

export interface ShareActionRecord {
  schema: string;
  share_id: string;
  node_id: string;
  action: {
    id: string;
    kind: ShareActionKind;
    path: string;
    version_id?: string;
    conflict_id?: string;
    resolution?: ConflictResolution;
  };
  state: ShareActionState;
  message?: string;
  created_at: string;
  finished_at?: string;
  actor: { kind: string; id: string };
  revision: number;
}

export interface ShareActionRequest {
  node_id: string;
  kind: ShareActionKind;
  path: string;
  version_id?: string;
  conflict_id?: string;
  resolution?: ConflictResolution;
}

// ---- client ----

const enc = encodeURIComponent;
const sig = (signal?: AbortSignal): Pick<RequestOptions, "signal"> => (signal ? { signal } : {});

/** Share endpoints bound to an ApiClient (the page client by default). */
export function shareApi(c: ApiClient = api) {
  const base = (id: string) => `/api/v1/shares/${enc(id)}`;
  async function pages<T>(path: string, signal?: AbortSignal, max = 10_000): Promise<T[]> {
    const out: T[] = [];
    let after: string | undefined;
    do {
      const p = await c.get<Page<T>>(path, { query: { limit: 1000, after }, ...sig(signal) });
      out.push(...p.items);
      after = p.next_cursor || undefined;
    } while (after && out.length < max);
    return out;
  }
  return {
    list: (signal?: AbortSignal) => pages<ShareDoc>("/api/v1/shares", signal),
    get: (id: string, signal?: AbortSignal) => c.get<ShareDoc>(base(id), { schema: ShareSchemas.share, ...sig(signal) }),
    create: async (req: ShareRequest) =>
      (await c.request<ShareDoc>("POST", "/api/v1/shares", { body: { schema: ShareSchemas.shareRequest, ...req }, schema: ShareSchemas.share })).data,
    update: async (id: string, revision: number, req: ShareRequest) =>
      (
        await c.request<ShareDoc>("PUT", base(id), {
          body: { schema: ShareSchemas.shareRequest, ...req },
          ifMatch: revision,
          schema: ShareSchemas.share,
        })
      ).data,
    remove: async (id: string, revision: number) => {
      await c.request("DELETE", base(id), { ifMatch: revision });
    },
    pause: async (id: string, revision: number, paused: boolean, reason?: string) =>
      (
        await c.request<ShareDoc>("POST", `${base(id)}/pause`, {
          body: { schema: ShareSchemas.sharePause, paused, ...(reason ? { reason } : {}) },
          ifMatch: revision,
          schema: ShareSchemas.share,
        })
      ).data,

    members: (id: string, signal?: AbortSignal) => pages<ShareMember>(`${base(id)}/members`, signal),
    /** PUT one membership; revision 0 creates it. */
    putMember: async (id: string, node: string, revision: number, req: { role: ShareRole; path: string; paused?: boolean }) => {
      const opts: RequestOptions = { body: { schema: ShareSchemas.shareMemberRequest, ...req }, schema: ShareSchemas.shareMember };
      if (revision > 0) opts.ifMatch = revision;
      return (await c.request<ShareMember>("PUT", `${base(id)}/members/${enc(node)}`, opts)).data;
    },
    removeMember: async (id: string, node: string, revision: number) => {
      await c.request("DELETE", `${base(id)}/members/${enc(node)}`, { ifMatch: revision });
    },
    pauseMember: async (id: string, node: string, revision: number, paused: boolean, reason?: string) =>
      (
        await c.request<ShareMember>("POST", `${base(id)}/members/${enc(node)}/pause`, {
          body: { schema: ShareSchemas.sharePause, paused, ...(reason ? { reason } : {}) },
          ifMatch: revision,
          schema: ShareSchemas.shareMember,
        })
      ).data,
    /** All-or-nothing bulk add/replace/remove. */
    assign: async (id: string, assign: ShareAssignmentItem[], remove: string[] = []) =>
      (
        await c.request<ShareAssignmentResult>("POST", `${base(id)}/assignments`, {
          body: { schema: ShareSchemas.shareAssignment, ...(assign.length ? { assign } : {}), ...(remove.length ? { remove } : {}) },
          schema: ShareSchemas.shareAssignmentResult,
          timeoutMs: 120_000,
        })
      ).data,

    placement: (id: string, signal?: AbortSignal) => c.get<PlacementStatus>(`${base(id)}/placement`, { schema: ShareSchemas.placement, ...sig(signal) }),
    /** Dry run: the status a policy would have (null = full replication). */
    plan: async (id: string, placement: SharePlacement | null, signal?: AbortSignal) =>
      (
        await c.request<PlacementStatus>("POST", `${base(id)}/placement/plan`, {
          body: { schema: ShareSchemas.placementPlanRequest, ...(placement ? { placement } : {}) },
          schema: ShareSchemas.placement,
          ...sig(signal),
        })
      ).data,

    conflicts: (id: string, signal?: AbortSignal) => c.get<ShareConflicts>(`${base(id)}/conflicts`, { schema: ShareSchemas.conflicts, ...sig(signal) }),
    versions: (id: string, q: { node_id?: string; path?: string } = {}, signal?: AbortSignal) =>
      c.get<ShareVersions>(`${base(id)}/versions`, {
        query: { node_id: q.node_id || undefined, path: q.path || undefined },
        schema: ShareSchemas.versions,
        ...sig(signal),
      }),
    actions: (id: string, signal?: AbortSignal) => c.get<{ schema: string; share_id: string; items: ShareActionRecord[] }>(`${base(id)}/actions`, { schema: ShareSchemas.actionList, ...sig(signal) }),
    createAction: async (id: string, req: ShareActionRequest) =>
      (
        await c.request<ShareActionRecord>("POST", `${base(id)}/actions`, {
          body: { schema: ShareSchemas.actionRequest, ...req },
          schema: ShareSchemas.action,
        })
      ).data,
  };
}

export type ShareApi = ReturnType<typeof shareApi>;
export const shares = shareApi();
