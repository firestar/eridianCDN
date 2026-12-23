// Typed client for the controller management API (api/v1). Every failure is
// surfaced as an ApiError carrying a stable api/v1 error code so views can
// branch on code (retry, sign in, reload on revision mismatch) instead of on
// message text.

import {
  Schemas,
  type APICredential,
  type APICredentialSecret,
  type Customer,
  type CustomerRequest,
  type CustomerUsage,
  type DeliveryState,
  type EffectivePermissions,
  type ErrorCode,
  type ErrorEnvelope,
  type FleetActionKind,
  type FleetActionResult,
  type FleetActionTarget,
  type FleetPage,
  type FleetQuery,
  type Group,
  type Health,
  type Invitation,
  type InvitationRequest,
  type EridianEvent,
  type MFASetup,
  type MFAStatus,
  type NodeHealth,
  type NodeIdentity,
  type NodeServicePlacement,
  type Page,
  type RecoveryCodes,
  type RemoteEnrollment,
  type RemoteTarget,
  type Service,
  type Session,
  type SessionInfo,
  type SetupJoin,
  type SetupMode,
  type SetupStatus,
  type SetupWizard,
  type Share,
  type ShareMember,
  type ShareRole,
  type Site,
  type Exposure,
  type TeamInvitation,
  type User,
  type UserUpdate,
  type VersionInfo,
} from "./types";

/** api/v1 CSRFHeader. */
export const CSRF_HEADER = "X-CSRF-Token";
/** api/v1 ConsoleOriginHeader. */
export const CONSOLE_ORIGIN_HEADER = "X-Eridian-Origin";

const retryableCodes: ReadonlySet<string> = new Set(["unavailable", "deadline_exceeded", "resource_exhausted"]);

/** HTTP status → api/v1 code, for responses without an error envelope. */
export function codeForStatus(status: number): ErrorCode {
  switch (status) {
    case 400:
      return "invalid_argument";
    case 401:
      return "unauthenticated";
    case 403:
      return "permission_denied";
    case 404:
      return "not_found";
    case 409:
      return "conflict";
    case 412:
      return "revision_mismatch";
    case 415:
      return "unsupported_schema";
    case 422:
      return "failed_precondition";
    case 429:
      return "resource_exhausted";
    case 499:
      return "canceled";
    case 501:
      return "not_implemented";
    case 502:
    case 503:
      return "unavailable";
    case 504:
      return "deadline_exceeded";
    default:
      return "internal";
  }
}

export class ApiError extends Error {
  readonly code: ErrorCode | (string & {});
  /** HTTP status; 0 when no response was received. */
  readonly status: number;
  readonly field?: string;
  readonly details?: Record<string, string>;

  constructor(
    code: ErrorCode | (string & {}),
    message: string,
    status: number,
    extra: { field?: string; details?: Record<string, string>; cause?: unknown } = {},
  ) {
    super(message, extra.cause === undefined ? undefined : { cause: extra.cause });
    this.name = "ApiError";
    this.code = code;
    this.status = status;
    if (extra.field !== undefined) this.field = extra.field;
    if (extra.details !== undefined) this.details = extra.details;
  }

  /** Whether the same request may succeed later without change. */
  get retryable(): boolean {
    return retryableCodes.has(this.code);
  }

  /** True when the controller could not be reached at all. */
  get offline(): boolean {
    return this.status === 0 && this.code === "unavailable";
  }
}

export function isApiError(e: unknown): e is ApiError {
  return e instanceof ApiError;
}

/**
 * Whether the field path of a server error belongs to a form field. The
 * server reports an element of a list by index ("domains[0]",
 * "targets.site_ids[2]") while a form edits the list in one control, so a
 * trailing index matches its list. An index in the middle
 * ("origin.endpoints[0].url") names a row's own field and matches exactly.
 */
export function fieldMatches(got: string | undefined, field: string): boolean {
  if (!got || !field) return false;
  return got === field || (got.startsWith(field) && /^(\[\d+\])+$/.test(got.slice(field.length)));
}

/** Sign-in needs a second factor (api/v1 Login detail mfa_required). */
export function mfaRequired(e: unknown): boolean {
  return isApiError(e) && e.code === "unauthenticated" && e.details?.["mfa_required"] === "true";
}

/**
 * Same rule as api/v1 CheckSchema: identical is fine; same kind with another
 * major version is unsupported_schema; anything else is invalid.
 */
export function checkSchema(got: unknown, want: string): ApiError | null {
  if (got === want) return null;
  if (typeof got !== "string" || got === "") {
    return new ApiError("invalid_argument", `response is missing schema ${want}`, 200, { field: "schema" });
  }
  const [gk, gv] = got.split("/", 2);
  const [wk] = want.split("/", 1);
  if (gk !== wk) {
    return new ApiError("invalid_argument", `response schema ${got} is not a ${want} document`, 200, { field: "schema" });
  }
  return new ApiError(
    "unsupported_schema",
    `controller sent schema version ${gv ?? "?"}; this console reads ${want}`,
    200,
    { field: "schema" },
  );
}

/** Renders a revision number as the strong entity tag api/v1 ETag uses. */
export function etagFor(revision: number): string {
  if (!Number.isSafeInteger(revision) || revision < 1) throw new RangeError(`invalid revision ${revision}`);
  return `"${revision}"`;
}

/** Parses an entity tag produced by api/v1 ETag; null when malformed. */
export function revisionFromETag(tag: string | null | undefined): number | null {
  if (!tag || !/^"[1-9][0-9]*"$/.test(tag)) return null;
  const n = Number(tag.slice(1, -1));
  return Number.isSafeInteger(n) ? n : null;
}

export interface RequestOptions {
  query?: Record<string, string | number | boolean | undefined>;
  body?: unknown;
  /** Revision read earlier; sent as If-Match for optimistic concurrency. */
  ifMatch?: number;
  /** Expected response schema; checked before the value is returned. */
  schema?: string;
  signal?: AbortSignal;
  timeoutMs?: number;
  /** Return the body of these non-2xx statuses instead of throwing. */
  acceptStatus?: readonly number[];
}

export interface UploadOptions {
  query?: RequestOptions["query"];
  headers?: Record<string, string>;
  /** Bytes sent so far and the body's size. */
  onProgress?: (loaded: number, total: number) => void;
  /** Expected response schema. */
  schema?: string;
  signal?: AbortSignal;
}

export interface ApiResponse<T> {
  data: T;
  status: number;
  /** Revision from the ETag header, when the resource is versioned. */
  revision: number | null;
}

export interface ClientOptions {
  /** Origin and path prefix; defaults to the page origin. */
  baseUrl?: string;
  fetch?: typeof fetch;
  timeoutMs?: number;
}

type Method = "GET" | "POST" | "PUT" | "PATCH" | "DELETE";

export class ApiClient {
  private readonly baseUrl: string;
  private readonly fetchImpl: typeof fetch;
  private readonly timeoutMs: number;
  private csrf: string | null = null;

  constructor(opts: ClientOptions = {}) {
    this.baseUrl = (opts.baseUrl ?? "").replace(/\/+$/, "");
    this.fetchImpl = opts.fetch ?? ((input, init) => globalThis.fetch(input, init));
    this.timeoutMs = opts.timeoutMs ?? 15_000;
  }

  /** Session CSRF token sent on every state-changing request (null: none). */
  setCsrf(token: string | null): void {
    this.csrf = token;
  }

  url(path: string, query?: RequestOptions["query"]): string {
    if (!path.startsWith("/")) throw new Error(`path must be absolute: ${path}`);
    let u = this.baseUrl + path;
    if (query) {
      const q = new URLSearchParams();
      for (const [k, v] of Object.entries(query)) if (v !== undefined) q.set(k, String(v));
      const s = q.toString();
      if (s) u += (u.includes("?") ? "&" : "?") + s;
    }
    return u;
  }

  async request<T>(method: Method, path: string, opts: RequestOptions = {}): Promise<ApiResponse<T>> {
    const headers: Record<string, string> = { Accept: "application/json" };
    let body: string | undefined;
    if (opts.body !== undefined) {
      headers["Content-Type"] = "application/json";
      body = JSON.stringify(opts.body);
    }
    if (opts.ifMatch !== undefined) headers["If-Match"] = etagFor(opts.ifMatch);
    if (method !== "GET" && this.csrf) headers[CSRF_HEADER] = this.csrf;
    // api/v1 ConsoleOriginHeader (card PD4): the controller picks the
    // session cookie mode for the address this console is opened at
    // (LAN http and public https both sign in).
    const origin = globalThis.location?.origin;
    if (origin && origin !== "null") headers[CONSOLE_ORIGIN_HEADER] = origin;

    const ctl = new AbortController();
    let timedOut = false;
    const timer = setTimeout(() => {
      timedOut = true;
      ctl.abort();
    }, opts.timeoutMs ?? this.timeoutMs);
    const onAbort = () => ctl.abort();
    if (opts.signal) {
      if (opts.signal.aborted) ctl.abort();
      else opts.signal.addEventListener("abort", onAbort, { once: true });
    }

    let res: Response;
    try {
      const init: RequestInit = { method, headers, signal: ctl.signal, credentials: "same-origin", cache: "no-store" };
      if (body !== undefined) init.body = body;
      res = await this.fetchImpl(this.url(path, opts.query), init);
    } catch (cause) {
      if (timedOut) throw new ApiError("deadline_exceeded", `${method} ${path} timed out`, 0, { cause });
      if (opts.signal?.aborted) throw new ApiError("canceled", `${method} ${path} canceled`, 0, { cause });
      throw new ApiError("unavailable", "controller unreachable", 0, { cause });
    } finally {
      clearTimeout(timer);
      opts.signal?.removeEventListener("abort", onAbort);
    }

    const parsed = await readJSON(res);
    const accepted = res.ok || (opts.acceptStatus?.includes(res.status) ?? false);
    if (!accepted) throw errorFromResponse(res, parsed);
    if (opts.schema !== undefined && res.status !== 204) {
      const bad = checkSchema(parsed.ok ? (parsed.value as { schema?: unknown } | null)?.schema : undefined, opts.schema);
      if (bad) throw bad;
    }
    return { data: (parsed.ok ? parsed.value : undefined) as T, status: res.status, revision: revisionFromETag(res.headers.get("ETag")) };
  }

  async get<T>(path: string, opts: Omit<RequestOptions, "body" | "ifMatch"> = {}): Promise<T> {
    return (await this.request<T>("GET", path, opts)).data;
  }

  /**
   * Sends a raw body (a File) and reports upload progress. fetch reports
   * none, so this uses XMLHttpRequest; failures are ApiErrors like
   * request's. No timeout: a large upload takes as long as it takes.
   */
  upload<T>(method: "PUT" | "POST", path: string, body: Blob, opts: UploadOptions = {}): Promise<ApiResponse<T>> {
    return new Promise((resolve, reject) => {
      const canceled = () => new ApiError("canceled", `${method} ${path} canceled`, 0);
      if (opts.signal?.aborted) return reject(canceled());
      const xhr = new XMLHttpRequest();
      xhr.open(method, this.url(path, opts.query));
      xhr.setRequestHeader("Accept", "application/json");
      if (this.csrf) xhr.setRequestHeader(CSRF_HEADER, this.csrf);
      const origin = globalThis.location?.origin;
      if (origin && origin !== "null") xhr.setRequestHeader(CONSOLE_ORIGIN_HEADER, origin);
      for (const [k, v] of Object.entries(opts.headers ?? {})) xhr.setRequestHeader(k, v);
      xhr.upload.onprogress = (e) => opts.onProgress?.(e.loaded, e.lengthComputable ? e.total : body.size);
      const onAbort = () => xhr.abort();
      const done = () => opts.signal?.removeEventListener("abort", onAbort);
      xhr.onerror = () => {
        done();
        reject(new ApiError("unavailable", "controller unreachable", 0));
      };
      xhr.onabort = () => {
        done();
        reject(canceled());
      };
      xhr.onload = () => {
        done();
        const parsed = parseJSON(xhr.status === 204 ? "" : xhr.responseText);
        if (xhr.status < 200 || xhr.status >= 300) return reject(errorFromResponse(xhr, parsed));
        if (opts.schema !== undefined && xhr.status !== 204) {
          const bad = checkSchema(parsed.ok ? (parsed.value as { schema?: unknown } | null)?.schema : undefined, opts.schema);
          if (bad) return reject(bad);
        }
        resolve({ data: (parsed.ok ? parsed.value : undefined) as T, status: xhr.status, revision: revisionFromETag(xhr.getResponseHeader("ETag")) });
      };
      opts.signal?.addEventListener("abort", onAbort, { once: true });
      xhr.send(body);
    });
  }

  /** GET /api/v1/version (eridian.version/v1). */
  version(signal?: AbortSignal): Promise<VersionInfo> {
    return this.get<VersionInfo>("/api/v1/version", { schema: Schemas.version, ...(signal ? { signal } : {}) });
  }

  /**
   * GET /healthz (eridian.health/v1). A 503 while starting or draining is a
   * valid answer, not a failure, so its body is returned.
   */
  health(signal?: AbortSignal): Promise<Health> {
    return this.get<Health>("/healthz", {
      schema: Schemas.health,
      acceptStatus: [503],
      timeoutMs: 5_000,
      ...(signal ? { signal } : {}),
    });
  }

  // ---- setup and sessions (internal/auth) ----

  /** GET /api/v1/setup (public): does the owner exist yet? */
  setupStatus(signal?: AbortSignal): Promise<SetupStatus> {
    return this.get<SetupStatus>("/api/v1/setup", { schema: Schemas.setupStatus, ...(signal ? { signal } : {}) });
  }

  private async startSession(path: string, body: unknown): Promise<Session> {
    const s = (await this.request<Session>("POST", path, { body, schema: Schemas.session })).data;
    this.csrf = s.csrf_token;
    return s;
  }

  /** POST /api/v1/setup/owner: single-use first owner creation; signs in. */
  createOwner(req: { bootstrap_token: string; email: string; display_name: string; password: string }): Promise<Session> {
    return this.startSession("/api/v1/setup/owner", { schema: Schemas.ownerSetup, ...req });
  }

  /**
   * POST /api/v1/session. Users with MFA also send mfaCode (TOTP or recovery
   * code); without it a correct password fails with mfaRequired(e) true.
   */
  login(email: string, password: string, mfaCode?: string): Promise<Session> {
    return this.startSession("/api/v1/session", {
      schema: Schemas.login,
      email,
      password,
      ...(mfaCode ? { mfa_code: mfaCode } : {}),
    });
  }

  /** POST /api/v1/team/invitations/lookup (public): who is invited, with what access. */
  lookupInvitation(token: string): Promise<TeamInvitation> {
    return this.request<TeamInvitation>("POST", "/api/v1/team/invitations/lookup", {
      body: { schema: Schemas.teamInvitationToken, token },
      schema: Schemas.teamInvitation,
    }).then((r) => r.data);
  }

  /** POST /api/v1/team/invitations/accept (public): creates the account and signs in. */
  acceptInvitation(req: { token: string; display_name?: string; password: string }): Promise<Session> {
    return this.startSession("/api/v1/team/invitations/accept", { schema: Schemas.teamInvitationAccept, ...req });
  }

  /** GET /api/v1/session; null when not signed in. */
  async session(signal?: AbortSignal): Promise<Session | null> {
    try {
      const s = await this.get<Session>("/api/v1/session", { schema: Schemas.session, ...(signal ? { signal } : {}) });
      this.csrf = s.csrf_token;
      return s;
    } catch (e) {
      if (isApiError(e) && e.code === "unauthenticated") {
        this.csrf = null;
        return null;
      }
      throw e;
    }
  }

  /** DELETE /api/v1/session. */
  async logout(): Promise<void> {
    await this.request("DELETE", "/api/v1/session");
    this.csrf = null;
  }

  // ---- first-install wizard (internal/setup) ----

  wizard(signal?: AbortSignal): Promise<SetupWizard> {
    return this.get<SetupWizard>("/api/v1/setup/wizard", { schema: Schemas.setupWizard, ...(signal ? { signal } : {}) });
  }

  private async wizardWrite<T>(method: Method, path: string, body: unknown, revision: number, schema: string): Promise<T> {
    const opts: RequestOptions = { body, schema };
    if (revision > 0) opts.ifMatch = revision;
    return (await this.request<T>(method, path, opts)).data;
  }

  nameCluster(name: string, revision: number): Promise<SetupWizard> {
    return this.wizardWrite("PUT", "/api/v1/setup/cluster", { schema: Schemas.clusterRequest, name }, revision, Schemas.setupWizard);
  }

  /** Card PD4: location "elsewhere" has the controller dial address (the server's control listener); no invitation is shown. */
  joinFirstServer(
    req: { mode: SetupMode; name?: string; expires_in?: number; location?: "lan" | "elsewhere"; address?: string; host_key?: string; public?: boolean },
    revision: number,
  ): Promise<SetupJoin> {
    return this.wizardWrite("POST", "/api/v1/setup/join", { schema: Schemas.setupJoinRequest, ...req }, revision, Schemas.setupJoin);
  }

  createFirstShare(req: { name: string; path: string; role: ShareRole }, revision: number): Promise<SetupWizard> {
    return this.wizardWrite("POST", "/api/v1/setup/share", { schema: Schemas.setupShareRequest, ...req }, revision, Schemas.setupWizard);
  }

  completeSetup(skipServers: boolean, revision: number): Promise<SetupWizard> {
    return this.wizardWrite(
      "POST",
      "/api/v1/setup/complete",
      { schema: Schemas.setupComplete, skip_servers: skipServers },
      revision,
      Schemas.setupWizard,
    );
  }

  /** POST /api/v1/nodes/{id}/approve: identity confirmation by fingerprint. */
  async approveNode(id: string, revision: number, fingerprint: string): Promise<NodeIdentity> {
    return (
      await this.request<NodeIdentity>("POST", `/api/v1/nodes/${encodeURIComponent(id)}/approve`, {
        body: { schema: Schemas.nodeApproval, fingerprint },
        ifMatch: revision,
        schema: Schemas.node,
      })
    ).data;
  }

  /** POST /api/v1/nodes/{id}/revoke. */
  async revokeNode(id: string, revision: number): Promise<NodeIdentity> {
    return (
      await this.request<NodeIdentity>("POST", `/api/v1/nodes/${encodeURIComponent(id)}/revoke`, { ifMatch: revision, schema: Schemas.node })
    ).data;
  }

  // ---- fleet (internal/fleet, control, enroll, remote) ----

  /** GET /api/v1/fleet: filtered, name-sorted inventory page. */
  fleet(query: FleetQuery, after?: string, limit?: number, signal?: AbortSignal): Promise<FleetPage> {
    const q: Record<string, string | number | undefined> = {};
    for (const [k, v] of Object.entries(query)) if (v) q[k] = v;
    if (after) q.after = after;
    if (limit) q.limit = limit;
    return this.get<FleetPage>("/api/v1/fleet", { query: q, schema: Schemas.fleetPage, ...(signal ? { signal } : {}) });
  }

  /** POST /api/v1/fleet/actions: per-node results, never all-or-nothing. */
  async fleetAction(
    action: FleetActionKind,
    nodes: FleetActionTarget[],
    extra: { reason?: string; site_id?: string; group_id?: string } = {},
  ): Promise<FleetActionResult> {
    return (
      await this.request<FleetActionResult>("POST", "/api/v1/fleet/actions", {
        body: { schema: Schemas.fleetAction, action, nodes, ...extra },
        schema: Schemas.fleetActionResult,
        timeoutMs: 180_000,
      })
    ).data;
  }

  node(id: string, signal?: AbortSignal): Promise<NodeIdentity> {
    return this.get<NodeIdentity>(`/api/v1/nodes/${encodeURIComponent(id)}`, { schema: Schemas.node, ...(signal ? { signal } : {}) });
  }

  nodeHealth(id: string, signal?: AbortSignal): Promise<NodeHealth> {
    return this.get<NodeHealth>(`/api/v1/nodes/${encodeURIComponent(id)}/health`, { schema: Schemas.nodeHealth, ...(signal ? { signal } : {}) });
  }

  async nodeShares(id: string, signal?: AbortSignal): Promise<ShareMember[]> {
    return (await this.get<Page<ShareMember>>(`/api/v1/nodes/${encodeURIComponent(id)}/shares`, signal ? { signal } : {})).items;
  }

  async nodeServices(id: string, signal?: AbortSignal): Promise<NodeServicePlacement[]> {
    return (await this.get<Page<NodeServicePlacement>>(`/api/v1/nodes/${encodeURIComponent(id)}/services`, signal ? { signal } : {})).items;
  }

  private async nodeWrite(id: string, op: string, revision: number, body?: unknown): Promise<NodeIdentity> {
    const opts: RequestOptions = { ifMatch: revision, schema: Schemas.node };
    if (body !== undefined) opts.body = body;
    return (await this.request<NodeIdentity>("POST", `/api/v1/nodes/${encodeURIComponent(id)}/${op}`, opts)).data;
  }

  setDelivery(id: string, revision: number, delivery: DeliveryState, reason?: string): Promise<NodeIdentity> {
    return this.nodeWrite(id, "delivery", revision, { schema: Schemas.nodeDelivery, delivery, ...(reason ? { reason } : {}) });
  }

  setMaintenance(id: string, revision: number, maintenance: boolean, reason?: string): Promise<NodeIdentity> {
    return this.nodeWrite(id, "maintenance", revision, { schema: Schemas.nodeMaintenance, maintenance, ...(reason ? { reason } : {}) });
  }

  setAssignment(id: string, revision: number, siteId: string, groupIds: string[]): Promise<NodeIdentity> {
    return this.nodeWrite(id, "assignment", revision, {
      schema: Schemas.nodeAssignment,
      ...(siteId ? { site_id: siteId } : {}),
      group_ids: groupIds,
    });
  }

  /**
   * PUT /api/v1/nodes/{id}/name: the operator-facing name (1-128 characters on one line).
   * already_exists (field name) when another server has the name or its edge label.
   */
  async renameNode(id: string, revision: number, name: string): Promise<NodeIdentity> {
    return (
      await this.request<NodeIdentity>("PUT", `/api/v1/nodes/${encodeURIComponent(id)}/name`, {
        body: { schema: Schemas.nodeRename, name },
        ifMatch: revision,
        schema: Schemas.node,
      })
    ).data;
  }

  /** POST /api/v1/nodes/{id}/decommission: delivery must be held. */
  decommissionNode(id: string, revision: number): Promise<NodeIdentity> {
    return this.nodeWrite(id, "decommission", revision);
  }

  /** Pages through a cursor list endpoint (at most max items). */
  private async all<T>(path: string, signal?: AbortSignal, max = 5000): Promise<T[]> {
    const out: T[] = [];
    let after: string | undefined;
    do {
      const p = await this.get<Page<T>>(path, { query: { limit: 1000, after }, ...(signal ? { signal } : {}) });
      out.push(...p.items);
      after = p.next_cursor || undefined;
    } while (after && out.length < max);
    return out;
  }

  sites(signal?: AbortSignal): Promise<Site[]> {
    return this.all<Site>("/api/v1/sites", signal);
  }

  groups(signal?: AbortSignal): Promise<Group[]> {
    return this.all<Group>("/api/v1/groups", signal);
  }

  shares(signal?: AbortSignal): Promise<Share[]> {
    return this.all<Share>("/api/v1/shares", signal);
  }

  async createLabel(kind: "sites" | "groups", name: string, description: string, exposure?: Exposure): Promise<Site> {
    const schema = kind === "sites" ? Schemas.siteRequest : Schemas.groupRequest;
    return (
      await this.request<Site>("POST", `/api/v1/${kind}`, {
        body: { schema, name, ...(description ? { description } : {}), ...(kind === "sites" && exposure === "internal" ? { exposure } : {}) },
        schema: kind === "sites" ? Schemas.site : Schemas.group,
      })
    ).data;
  }

  /** Replaces a site or group. For sites, `current` keeps what the form does not edit: a location override and (unless `exposure` is given) the exposure (card PD3). */
  async updateLabel(kind: "sites" | "groups", id: string, revision: number, name: string, description: string, current?: Site, exposure?: Exposure): Promise<Site> {
    const schema = kind === "sites" ? Schemas.siteRequest : Schemas.groupRequest;
    const keep: Record<string, unknown> = {};
    if (kind === "sites" && current) {
      if (current.location_source === "override") {
        if (current.city) keep.city = current.city;
        if (current.latitude !== undefined && current.longitude !== undefined) {
          keep.latitude = current.latitude;
          keep.longitude = current.longitude;
        }
      }
      const ex = exposure ?? current.exposure;
      if (ex === "internal") keep.exposure = ex;
    }
    return (
      await this.request<Site>("PUT", `/api/v1/${kind}/${encodeURIComponent(id)}`, {
        body: { schema, name, ...(description ? { description } : {}), ...keep },
        ifMatch: revision,
        schema: kind === "sites" ? Schemas.site : Schemas.group,
      })
    ).data;
  }

  async deleteLabel(kind: "sites" | "groups", id: string, revision: number): Promise<void> {
    await this.request("DELETE", `/api/v1/${kind}/${encodeURIComponent(id)}`, { ifMatch: revision });
  }

  // ---- enrollment, both directions ----

  async invitations(signal?: AbortSignal): Promise<Invitation[]> {
    return this.all<Invitation>("/api/v1/invitations", signal, 2000);
  }

  async createInvitation(label: string, expiresIn: number): Promise<Invitation> {
    return (
      await this.request<Invitation>("POST", "/api/v1/invitations", {
        body: { schema: Schemas.invitationRequest, ...(label ? { label } : {}), expires_in: expiresIn },
        schema: Schemas.invitation,
      })
    ).data;
  }

  async revokeInvitation(id: string): Promise<Invitation> {
    return (await this.request<Invitation>("DELETE", `/api/v1/invitations/${encodeURIComponent(id)}`, { schema: Schemas.invitation })).data;
  }

  async remoteTargets(signal?: AbortSignal): Promise<RemoteTarget[]> {
    return (await this.get<Page<RemoteTarget>>("/api/v1/remote-targets", signal ? { signal } : {})).items;
  }

  remoteEnrollments(signal?: AbortSignal): Promise<RemoteEnrollment[]> {
    return this.all<RemoteEnrollment>("/api/v1/remote-enrollments", signal, 2000);
  }

  async createRemoteEnrollment(target: string, name: string, maxAttempts: number): Promise<RemoteEnrollment> {
    return (
      await this.request<RemoteEnrollment>("POST", "/api/v1/remote-enrollments", {
        body: { schema: Schemas.remoteEnrollmentRequest, target, ...(name ? { name } : {}), max_attempts: maxAttempts },
        schema: Schemas.remoteEnrollment,
      })
    ).data;
  }

  async remoteEnrollmentOp(id: string, op: "cancel" | "retry", revision: number): Promise<RemoteEnrollment> {
    return (
      await this.request<RemoteEnrollment>("POST", `/api/v1/remote-enrollments/${encodeURIComponent(id)}/${op}`, {
        ifMatch: revision,
        schema: Schemas.remoteEnrollment,
      })
    ).data;
  }

  // ---- customers (internal/tenancy, card 19) ----

  customers(signal?: AbortSignal): Promise<Customer[]> {
    return this.all<Customer>("/api/v1/customers", signal);
  }

  async customer(id: string, signal?: AbortSignal): Promise<Customer> {
    return this.get<Customer>(`/api/v1/customers/${encodeURIComponent(id)}`, { schema: Schemas.customer, ...(signal ? { signal } : {}) });
  }

  async createCustomer(req: CustomerRequest): Promise<Customer> {
    return (
      await this.request<Customer>("POST", "/api/v1/customers", { body: { schema: Schemas.customerRequest, ...req }, schema: Schemas.customer })
    ).data;
  }

  async updateCustomer(id: string, revision: number, req: CustomerRequest): Promise<Customer> {
    return (
      await this.request<Customer>("PUT", `/api/v1/customers/${encodeURIComponent(id)}`, {
        body: { schema: Schemas.customerRequest, ...req },
        ifMatch: revision,
        schema: Schemas.customer,
      })
    ).data;
  }

  async deleteCustomer(id: string, revision: number): Promise<void> {
    await this.request("DELETE", `/api/v1/customers/${encodeURIComponent(id)}`, { ifMatch: revision });
  }

  /** POST /api/v1/customers/{id}/suspension: suspend, or resume (restore) delivery. */
  async setSuspension(id: string, revision: number, suspended: boolean, reason?: string): Promise<Customer> {
    return (
      await this.request<Customer>("POST", `/api/v1/customers/${encodeURIComponent(id)}/suspension`, {
        body: { schema: Schemas.customerSuspension, suspended, ...(reason ? { reason } : {}) },
        ifMatch: revision,
        schema: Schemas.customer,
      })
    ).data;
  }

  /** GET /api/v1/events (audit.read), newest first. */
  events(
    q: { subject_kind?: string; subject_id?: string; type?: string; user?: string },
    before?: string,
    signal?: AbortSignal,
  ): Promise<Page<EridianEvent>> {
    return this.get<Page<EridianEvent>>("/api/v1/events", { query: { ...q, order: "desc", limit: 50, before }, ...(signal ? { signal } : {}) });
  }

  customerUsage(id: string, period?: string, signal?: AbortSignal): Promise<CustomerUsage> {
    return this.get<CustomerUsage>(`/api/v1/customers/${encodeURIComponent(id)}/usage`, {
      schema: Schemas.customerUsage,
      query: { period },
      ...(signal ? { signal } : {}),
    });
  }

  /** Services in the caller's scope (customer-scoped users see their customers' only). */
  services(signal?: AbortSignal): Promise<Service[]> {
    return this.all<Service>("/api/v1/services", signal);
  }

  // ---- team (internal/auth team_http.go, card 20) ----

  users(signal?: AbortSignal): Promise<User[]> {
    return this.all<User>("/api/v1/users", signal);
  }

  async user(id: string, signal?: AbortSignal): Promise<User & { revision: number }> {
    const r = await this.request<User>("GET", `/api/v1/users/${encodeURIComponent(id)}`, { schema: Schemas.user, ...(signal ? { signal } : {}) });
    return { ...r.data, revision: r.revision ?? 0 };
  }

  async updateUser(id: string, revision: number, upd: UserUpdate): Promise<User & { revision: number }> {
    const r = await this.request<User>("PUT", `/api/v1/users/${encodeURIComponent(id)}`, {
      body: { schema: Schemas.userUpdate, ...upd },
      ifMatch: revision,
      schema: Schemas.user,
    });
    return { ...r.data, revision: r.revision ?? 0 };
  }

  async deleteUser(id: string, revision: number): Promise<void> {
    await this.request("DELETE", `/api/v1/users/${encodeURIComponent(id)}`, { ifMatch: revision });
  }

  userPermissions(id: string, signal?: AbortSignal): Promise<EffectivePermissions> {
    return this.get<EffectivePermissions>(`/api/v1/users/${encodeURIComponent(id)}/permissions`, {
      schema: Schemas.effectivePermissions,
      ...(signal ? { signal } : {}),
    });
  }

  /** What a member would hold after upd; nothing changes. Fails like the write would (e.g. last owner). */
  async previewUser(id: string, upd: UserUpdate, signal?: AbortSignal): Promise<EffectivePermissions> {
    return (
      await this.request<EffectivePermissions>("POST", `/api/v1/users/${encodeURIComponent(id)}/permissions/preview`, {
        body: { schema: Schemas.userUpdate, ...upd },
        schema: Schemas.effectivePermissions,
        ...(signal ? { signal } : {}),
      })
    ).data;
  }

  async previewInvitation(req: InvitationRequest, signal?: AbortSignal): Promise<EffectivePermissions> {
    return (
      await this.request<EffectivePermissions>("POST", "/api/v1/team/invitations/preview", {
        body: { schema: Schemas.teamInvitationRequest, ...req },
        schema: Schemas.effectivePermissions,
        ...(signal ? { signal } : {}),
      })
    ).data;
  }

  /** Newest-first access history of a member (audit.read). */
  userActivity(id: string, before?: string, signal?: AbortSignal): Promise<Page<EridianEvent>> {
    return this.get<Page<EridianEvent>>(`/api/v1/users/${encodeURIComponent(id)}/activity`, {
      query: { limit: 50, before },
      ...(signal ? { signal } : {}),
    });
  }

  async userSessions(id: string, signal?: AbortSignal): Promise<SessionInfo[]> {
    return (await this.get<Page<SessionInfo>>(`/api/v1/users/${encodeURIComponent(id)}/sessions`, signal ? { signal } : {})).items;
  }

  async revokeUserSessions(id: string): Promise<number> {
    return (await this.request<{ revoked: number }>("DELETE", `/api/v1/users/${encodeURIComponent(id)}/sessions`, { schema: Schemas.sessionRevocation }))
      .data.revoked;
  }

  async resetUserMFA(id: string): Promise<User> {
    return (await this.request<User>("DELETE", `/api/v1/users/${encodeURIComponent(id)}/mfa`, { schema: Schemas.user })).data;
  }

  teamInvitations(signal?: AbortSignal): Promise<TeamInvitation[]> {
    return this.get<Page<TeamInvitation>>("/api/v1/team/invitations", signal ? { signal } : {}).then((p) => p.items);
  }

  async createTeamInvitation(req: InvitationRequest): Promise<TeamInvitation> {
    return (
      await this.request<TeamInvitation>("POST", "/api/v1/team/invitations", {
        body: { schema: Schemas.teamInvitationRequest, ...req },
        schema: Schemas.teamInvitation,
      })
    ).data;
  }

  async revokeTeamInvitation(id: string): Promise<void> {
    await this.request("DELETE", `/api/v1/team/invitations/${encodeURIComponent(id)}`);
  }

  // ---- my account ----

  async me(signal?: AbortSignal): Promise<User & { revision: number }> {
    const r = await this.request<User>("GET", "/api/v1/me", { schema: Schemas.user, ...(signal ? { signal } : {}) });
    return { ...r.data, revision: r.revision ?? 0 };
  }

  async updateProfile(revision: number, req: { display_name: string; email: string; current_password?: string }): Promise<User & { revision: number }> {
    const r = await this.request<User>("PUT", "/api/v1/me/profile", {
      body: { schema: Schemas.profileUpdate, ...req },
      ifMatch: revision,
      schema: Schemas.user,
    });
    return { ...r.data, revision: r.revision ?? 0 };
  }

  /** Changes the password; other sessions are revoked. Returns how many. */
  async changePassword(current: string, next: string): Promise<number> {
    return (
      await this.request<{ revoked: number }>("PUT", "/api/v1/me/password", {
        body: { schema: Schemas.passwordChange, current_password: current, new_password: next },
        schema: Schemas.sessionRevocation,
      })
    ).data.revoked;
  }

  myPermissions(signal?: AbortSignal): Promise<EffectivePermissions> {
    return this.get<EffectivePermissions>("/api/v1/me/permissions", { schema: Schemas.effectivePermissions, ...(signal ? { signal } : {}) });
  }

  myActivity(before?: string, signal?: AbortSignal): Promise<Page<EridianEvent>> {
    return this.get<Page<EridianEvent>>("/api/v1/me/activity", { query: { limit: 50, before }, ...(signal ? { signal } : {}) });
  }

  async mySessions(signal?: AbortSignal): Promise<SessionInfo[]> {
    return (await this.get<Page<SessionInfo>>("/api/v1/me/sessions", signal ? { signal } : {})).items;
  }

  async revokeMySession(id: string): Promise<void> {
    await this.request("DELETE", `/api/v1/me/sessions/${encodeURIComponent(id)}`);
  }

  async revokeOtherSessions(): Promise<number> {
    return (await this.request<{ revoked: number }>("DELETE", "/api/v1/me/sessions", { schema: Schemas.sessionRevocation })).data.revoked;
  }

  mfaStatus(signal?: AbortSignal): Promise<MFAStatus> {
    return this.get<MFAStatus>("/api/v1/me/mfa", { schema: Schemas.mfaStatus, ...(signal ? { signal } : {}) });
  }

  private async mfaPost<T>(path: string, body: Record<string, unknown>, schema: string): Promise<T> {
    return (await this.request<T>("POST", `/api/v1/me/mfa/${path}`, { body, schema })).data;
  }

  /** Starts TOTP enrollment (password); MFA is enforced only after enableMFA. */
  beginMFA(password: string): Promise<MFASetup> {
    return this.mfaPost("setup", { schema: Schemas.mfaChallenge, password }, Schemas.mfaSetup);
  }

  enableMFA(code: string): Promise<RecoveryCodes> {
    return this.mfaPost("enable", { schema: Schemas.mfaCode, code }, Schemas.recoveryCodes);
  }

  disableMFA(password: string, code: string): Promise<MFAStatus> {
    return this.mfaPost("disable", { schema: Schemas.mfaChallenge, password, code }, Schemas.mfaStatus);
  }

  regenerateRecoveryCodes(password: string, code: string): Promise<RecoveryCodes> {
    return this.mfaPost("recovery-codes", { schema: Schemas.mfaChallenge, password, code }, Schemas.recoveryCodes);
  }

  // ---- API credentials (card MCP1, docs/api-credentials.md) ----

  async myAPICredentials(signal?: AbortSignal): Promise<APICredential[]> {
    return (await this.get<Page<APICredential>>("/api/v1/me/api-credentials", signal ? { signal } : {})).items;
  }

  /** Issues a credential; the reply carries the secret, shown once. */
  async createAPICredential(req: {
    name: string;
    permissions: string[];
    expires_in_days: number;
    password: string;
    code?: string;
  }): Promise<APICredentialSecret> {
    return (
      await this.request<APICredentialSecret>("POST", "/api/v1/me/api-credentials", {
        body: { schema: Schemas.apiCredentialRequest, ...req },
        schema: Schemas.apiCredentialSecret,
      })
    ).data;
  }

  async rotateAPICredential(id: string, req: { expires_in_days: number; password: string; code?: string }): Promise<APICredentialSecret> {
    return (
      await this.request<APICredentialSecret>("POST", `/api/v1/me/api-credentials/${encodeURIComponent(id)}/rotate`, {
        body: { schema: Schemas.apiCredentialRotate, ...req },
        schema: Schemas.apiCredentialSecret,
      })
    ).data;
  }

  async revokeAPICredential(id: string): Promise<void> {
    await this.request("DELETE", `/api/v1/me/api-credentials/${encodeURIComponent(id)}`);
  }

  /** A member's credentials (team.manage, card MCP3). Never the secrets. */
  async userAPICredentials(userID: string, signal?: AbortSignal): Promise<APICredential[]> {
    return (await this.get<Page<APICredential>>(`/api/v1/users/${encodeURIComponent(userID)}/api-credentials`, signal ? { signal } : {})).items;
  }

  /** Revokes a member's credential (team.manage); reason revoked_by_admin. */
  async revokeUserAPICredential(userID: string, id: string): Promise<void> {
    await this.request("DELETE", `/api/v1/users/${encodeURIComponent(userID)}/api-credentials/${encodeURIComponent(id)}`);
  }
}

type Parsed = { ok: true; value: unknown } | { ok: false };

async function readJSON(res: Response): Promise<Parsed> {
  if (res.status === 204) return { ok: false };
  return parseJSON(await res.text().catch(() => ""));
}

function parseJSON(text: string): Parsed {
  if (!text) return { ok: false };
  try {
    return { ok: true, value: JSON.parse(text) };
  } catch {
    return { ok: false };
  }
}

function errorFromResponse(res: { status: number; statusText: string }, parsed: Parsed): ApiError {
  if (parsed.ok && isEnvelope(parsed.value)) {
    const e = parsed.value.error;
    const extra: { field?: string; details?: Record<string, string> } = {};
    if (e.field) extra.field = e.field;
    if (e.details) extra.details = e.details;
    return new ApiError(e.code, e.message || e.code, res.status, extra);
  }
  return new ApiError(codeForStatus(res.status), `HTTP ${res.status}${res.statusText ? " " + res.statusText : ""}`, res.status);
}

function isEnvelope(v: unknown): v is ErrorEnvelope {
  if (typeof v !== "object" || v === null) return false;
  const env = v as { schema?: unknown; error?: unknown };
  if (env.schema !== Schemas.error || typeof env.error !== "object" || env.error === null) return false;
  return typeof (env.error as { code?: unknown }).code === "string";
}

/** Shared client for the page origin. */
export const api = new ApiClient();
