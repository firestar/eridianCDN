// Share management API (card 25): shares, memberships, placement (card 12)
// and conflicts/versions/actions (card 24). Wire types mirror api/v1
// share.go, placement.go and conflict.go; calls go through the shared
// ApiClient so CSRF, timeouts and error codes behave like every other view.

import { api, type ApiClient, type RequestOptions } from "./client";
import type { Connectivity, MemberState, Page, Share, ShareMember, ShareRole } from "./types";

export const ShareSchemas = {
  share: "eridian.share/v1",
  shareRequest: "eridian.share_request/v1",
  sharePause: "eridian.share_pause/v1",
  shareMember: "eridian.share_member/v1",
  shareMemberRequest: "eridian.share_member_request/v1",
  shareAssignment: "eridian.share_assignment/v1",
  shareAssignmentResult: "eridian.share_assignment_result/v1",
  placement: "eridian.share_placement/v1",
  placementPlanRequest: "eridian.placement_plan_request/v1",
  placementWhatIfRequest: "eridian.placement_whatif_request/v1",
  placementWhatIf: "eridian.placement_whatif/v1",
  conflicts: "eridian.share_conflicts/v1",
  versions: "eridian.share_versions/v1",
  files: "eridian.share_files/v1",
  fileUpload: "eridian.share_file_upload/v1",
  fileDelete: "eridian.share_file_delete/v1",
  action: "eridian.share_action/v1",
  actionRequest: "eridian.share_action_request/v1",
  actionList: "eridian.share_action_list/v1",
  catchup: "eridian.share_catchup/v1",
  nodeCatchup: "eridian.node_catchup/v1",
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
  maxWhatIfServers: 1024,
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
  /** PG6 what-if: a server that does not exist; node_id is not a node ID. */
  hypothetical?: boolean;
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
  /** Card PD3: sending/receiving members that cannot connect in either direction (at most 100; total counts all). */
  link_warnings?: PlacementLinkWarning[];
  link_warnings_total?: number;
}

/** api/v1 PlacementLinkWarning (card PD3). */
export interface PlacementLinkWarning {
  from_node_id: string;
  from_name?: string;
  to_node_id: string;
  to_name?: string;
  reason: string;
}

/** PG6: hypothetical receiving servers added to a site in a what-if. */
export interface PlacementExtraServers {
  site_id: string;
  count: number;
  group_ids?: string[];
}

export interface PlacementWhatIfRequest {
  placement?: SharePlacement;
  extra_servers?: PlacementExtraServers[];
  compare_copies?: number[];
}

export interface PlacementScenarioZone {
  site_id: string;
  available: number;
  effective_copies: number;
  insufficient?: boolean;
  planned_bytes: number;
  /** Each available eligible server's planned bytes (engine expected_bytes). */
  server_bytes: number;
}

export interface PlacementScenario {
  copies: number;
  mode: PlacementMode;
  full_bytes: number;
  planned_bytes: number;
  insufficient_zones: number;
  holders: number;
  zones: PlacementScenarioZone[];
}

/** api/v1 PlacementWhatIf (eridian.placement_whatif/v1). */
export interface PlacementWhatIf {
  schema: string;
  share_id: string;
  hypothetical_servers: number;
  plan: PlacementStatus;
  scenarios: PlacementScenario[];
}

// ---- conflict.go ----

export type ConflictResolution = "keep_both" | "keep_current" | "keep_copy";
export type ShareActionKind = "restore" | "resolve";
export type ShareActionState = "pending" | "done" | "failed";

/** Version vector in wire form: node ID → counter of its latest change included. */
export type VersionVector = Record<string, number>;

/** PG3: the rule that settled two versions of a path. */
export type VersionRule = "follows" | "conflict" | "edit_beats_delete" | "merged" | "mirror" | "restored";
/** PG3: the tie-break that picked the winner of concurrent versions. */
export type WinnerBy = "content_over_delete" | "later_mtime" | "larger_hash";

/** api/v1 VersionDecision: how a member settled its version against a peer's. */
export interface VersionDecision {
  rule: VersionRule;
  winner_by?: WinnerBy;
  local?: VersionVector;
  local_mtime?: string;
  local_deleted?: boolean;
  peer?: VersionVector;
  peer_node_id?: string;
  peer_mtime?: string;
  peer_deleted?: boolean;
  result?: VersionVector;
  at: string;
}

export interface NodeConflict {
  node_id: string;
  id: string;
  path: string;
  copy_path: string;
  copy_hash: string;
  copy_size: number;
  winner_hash?: string;
  detected_at: string;
  /** Absent from older agents. */
  decision?: VersionDecision;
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
  /** Absent from older agents. */
  decision?: VersionDecision;
}

export interface ShareVersions {
  schema: string;
  share_id: string;
  total: number;
  bytes: number;
  items: NodeVersion[];
}
// ---- PG3: versions across members ----

export type FileRelation = "latest" | "ancestor" | "concurrent";
export type FileSyncState = "in_sync" | "behind" | "concurrent";

export interface FileVersion {
  path: string;
  kind: "file" | "dir" | "symlink";
  hash?: string;
  size?: number;
  mtime?: string;
  deleted?: boolean;
  version: VersionVector;
  decision?: VersionDecision;
}

export interface NodeFileVersion extends FileVersion {
  node_id: string;
  relation: FileRelation;
}

export interface ShareFile {
  path: string;
  state: FileSyncState;
  members: number;
  versions: number;
  latest: VersionVector;
  latest_mtime?: string;
  deleted?: boolean;
  copies?: NodeFileVersion[];
}

export interface ShareFiles {
  schema: string;
  share_id: string;
  total: number;
  items: ShareFile[];
  reporting: number;
  silent?: string[];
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

// ---- catchup.go (PG7) ----

export type CatchupStatus = "caught_up" | "syncing" | "behind" | "offline" | "sending" | "unknown";

export interface CatchupTransfer {
  path: string;
  size: number;
  chunks: number;
  chunks_done: number;
  resumed_chunks?: number;
  bytes_done: number;
  from?: string;
  started_at: string;
}

export interface CatchupFile {
  path: string;
  size: number;
  bytes: number;
  chunks: number;
  staged_chunks?: number;
}

/** A receiving member's remaining work (ShareReport.Catchup). */
export interface ShareCatchup {
  files: number;
  bytes: number;
  chunks: number;
  staged_files?: number;
  staged_bytes?: number;
  staged_chunks?: number;
  partial?: boolean;
  scanned?: number;
  received_chunks: number;
  resumed_chunks?: number;
  skipped_versions?: number;
  active?: CatchupTransfer[];
  top?: CatchupFile[];
}

export interface CatchupChanged {
  files: number;
  bytes: number;
  paths?: string[];
}

export interface CatchupMember {
  node_id: string;
  name?: string;
  share_id: string;
  share_name?: string;
  role: ShareRole;
  connectivity: Connectivity;
  last_seen_at?: string;
  state: MemberState;
  status: CatchupStatus;
  reported_at?: string;
  catchup?: ShareCatchup;
  versions_behind: number;
  will_skip: number;
  changed_since_seen?: CatchupChanged;
  progress: number;
}

export interface CatchupTotals {
  members: number;
  online: number;
  offline: number;
  caught_up: number;
  syncing: number;
  behind: number;
  files: number;
  bytes: number;
  chunks: number;
  staged_bytes: number;
  versions_behind: number;
}

export interface ShareCatchupStatus {
  schema: string;
  share_id: string;
  share_name: string;
  generated_at: string;
  totals: CatchupTotals;
  sources: { node_id: string; name?: string; index_seq: number }[];
  total: number;
  items: CatchupMember[];
}

export interface NodeCatchupStatus {
  schema: string;
  node_id: string;
  connectivity: Connectivity;
  last_seen_at?: string;
  generated_at: string;
  items: CatchupMember[];
}

// ---- file upload and delete (contract v45, api/v1/sharefile.go) ----

export interface ShareFileUpload {
  schema: string;
  share_id: string;
  path: string;
  member_node_id: string;
  size: number;
  sha256: string;
  replaced: boolean;
}

export interface ShareFileDelete {
  schema: string;
  share_id: string;
  path: string;
  member_node_id: string;
  size: number;
}

/** Share-relative path as URL path segments ("a b/c" -> "a%20b/c"). */
export const filePathSegments = (path: string) => path.split("/").map(encodeURIComponent).join("/");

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
    /** PG6 dry run: the policy over the members plus hypothetical servers, and a copies comparison. */
    whatIf: async (id: string, req: PlacementWhatIfRequest, signal?: AbortSignal) =>
      (
        await c.request<PlacementWhatIf>("POST", `${base(id)}/placement/whatif`, {
          body: { schema: ShareSchemas.placementWhatIfRequest, ...req },
          schema: ShareSchemas.placementWhatIf,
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
    /** PG3: reported versions across members; with path, every member's copy. */
    files: (id: string, path?: string, signal?: AbortSignal) =>
      c.get<ShareFiles>(`${base(id)}/files`, { query: { path: path || undefined }, schema: ShareSchemas.files, ...sig(signal) }),
    /**
     * v45: writes one file through a writing member. replace=false sends
     * If-None-Match: * (409 already_exists when the file is there).
     */
    uploadFile: async (
      id: string,
      path: string,
      file: Blob,
      o: { replace?: boolean; mtime?: Date; onProgress?: (loaded: number, total: number) => void; signal?: AbortSignal } = {},
    ) =>
      (
        await c.upload<ShareFileUpload>("PUT", `${base(id)}/files/${filePathSegments(path)}`, file, {
          headers: { ...(o.replace ? {} : { "If-None-Match": "*" }), ...(o.mtime ? { "X-Eridian-Mtime": o.mtime.toISOString() } : {}) },
          schema: ShareSchemas.fileUpload,
          ...(o.onProgress ? { onProgress: o.onProgress } : {}),
          ...sig(o.signal),
        })
      ).data,
    /** v45: deletes one file on a writing member; the deletion replicates to every member. */
    deleteFile: async (id: string, path: string) =>
      (await c.request<ShareFileDelete>("DELETE", `${base(id)}/files/${filePathSegments(path)}`, { schema: ShareSchemas.fileDelete, timeoutMs: 60_000 })).data,
    actions: (id: string, signal?: AbortSignal) => c.get<{ schema: string; share_id: string; items: ShareActionRecord[] }>(`${base(id)}/actions`, { schema: ShareSchemas.actionList, ...sig(signal) }),
    createAction: async (id: string, req: ShareActionRequest) =>
      (
        await c.request<ShareActionRecord>("POST", `${base(id)}/actions`, {
          body: { schema: ShareSchemas.actionRequest, ...req },
          schema: ShareSchemas.action,
        })
      ).data,
    /** PG7: every member's catch-up row; with nodeId only that server's, with every reported file. */
    catchup: (id: string, nodeId?: string, signal?: AbortSignal) =>
      c.get<ShareCatchupStatus>(`${base(id)}/catchup`, { query: { node_id: nodeId || undefined }, schema: ShareSchemas.catchup, ...sig(signal) }),
    /** PG7: one server's catch-up row in each of its shares. */
    nodeCatchup: (nodeId: string, signal?: AbortSignal) =>
      c.get<NodeCatchupStatus>(`/api/v1/nodes/${enc(nodeId)}/catchup`, { schema: ShareSchemas.nodeCatchup, ...sig(signal) }),
  };
}

export type ShareApi = ReturnType<typeof shareApi>;
export const shares = shareApi();
