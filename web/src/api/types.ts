// Wire types mirroring api/v1 (Go). Readers ignore unknown fields; v1 only
// grows additively, so every type here is a structural subset of the Go
// document. Keep names and JSON keys identical to api/v1.

export const Schemas = {
  node: "eridian.node/v1",
  inventory: "eridian.inventory/v1",
  revision: "eridian.revision/v1",
  event: "eridian.event/v1",
  error: "eridian.error/v1",
  version: "eridian.version/v1",
  health: "eridian.health/v1",
  user: "eridian.user/v1",
  session: "eridian.session/v1",
  setupStatus: "eridian.setup_status/v1",
  ownerSetup: "eridian.owner_setup/v1",
  login: "eridian.login/v1",
  invitation: "eridian.invitation/v1",
  nodeApproval: "eridian.node_approval/v1",
  share: "eridian.share/v1",
  shareMember: "eridian.share_member/v1",
  cluster: "eridian.cluster/v1",
  clusterRequest: "eridian.cluster_request/v1",
  setupWizard: "eridian.setup_wizard/v1",
  setupJoinRequest: "eridian.setup_join_request/v1",
  setupJoin: "eridian.setup_join/v1",
  setupShareRequest: "eridian.setup_share_request/v1",
  setupComplete: "eridian.setup_complete/v1",
  site: "eridian.site/v1",
  group: "eridian.group/v1",
  siteRequest: "eridian.site_request/v1",
  groupRequest: "eridian.group_request/v1",
  invitationRequest: "eridian.invitation_request/v1",
  nodeAssignment: "eridian.node_assignment/v1",
  nodeMaintenance: "eridian.node_maintenance/v1",
  nodeDelivery: "eridian.node_delivery/v1",
  nodeRename: "eridian.node_rename/v1",
  nodeHealth: "eridian.node_health/v1",
  remoteEnrollment: "eridian.remote_enrollment/v1",
  remoteEnrollmentRequest: "eridian.remote_enrollment_request/v1",
  fleetPage: "eridian.fleet_page/v1",
  fleetNode: "eridian.fleet_node/v1",
  fleetAction: "eridian.fleet_action/v1",
  fleetActionResult: "eridian.fleet_action_result/v1",
  nodeServicePlacement: "eridian.node_service_placement/v1",
  teamInvitation: "eridian.team_invitation/v1",
  teamInvitationToken: "eridian.team_invitation_token/v1",
  teamInvitationAccept: "eridian.team_invitation_accept/v1",
  teamInvitationRequest: "eridian.team_invitation_request/v1",
  userUpdate: "eridian.user_update/v1",
  profileUpdate: "eridian.profile_update/v1",
  passwordChange: "eridian.password_change/v1",
  mfaChallenge: "eridian.mfa_challenge/v1",
  mfaSetup: "eridian.mfa_setup/v1",
  mfaCode: "eridian.mfa_code/v1",
  mfaStatus: "eridian.mfa_status/v1",
  recoveryCodes: "eridian.recovery_codes/v1",
  sessionRevocation: "eridian.session_revocation/v1",
  apiCredential: "eridian.api_credential/v1",
  apiCredentialRequest: "eridian.api_credential_request/v1",
  apiCredentialRotate: "eridian.api_credential_rotate/v1",
  apiCredentialSecret: "eridian.api_credential_secret/v1",
  effectivePermissions: "eridian.effective_permissions/v1",
  customer: "eridian.customer/v1",
  customerRequest: "eridian.customer_request/v1",
  customerSuspension: "eridian.customer_suspension/v1",
  customerUsage: "eridian.customer_usage/v1",
  service: "eridian.service/v1",
} as const;

export type SchemaId = (typeof Schemas)[keyof typeof Schemas];

/** api/v1 errors.go Code. Clients branch on code, never on message. */
export type ErrorCode =
  | "invalid_argument"
  | "unauthenticated"
  | "permission_denied"
  | "not_found"
  | "already_exists"
  | "conflict"
  | "revision_mismatch"
  | "failed_precondition"
  | "unsupported_schema"
  | "resource_exhausted"
  | "unavailable"
  | "deadline_exceeded"
  | "canceled"
  | "not_implemented"
  | "internal";

export interface WireError {
  code: ErrorCode;
  message: string;
  field?: string;
  details?: Record<string, string>;
}

export interface ErrorEnvelope {
  schema: string;
  error: WireError;
}

export type Role = "controller" | "agent" | "lookup" | "edge";

export interface Platform {
  os: string;
  arch: string;
}

export interface VersionInfo {
  schema: string;
  version: string;
  commit: string;
  build_date: string;
  go_version: string;
  platform: Platform;
  api_version: string;
  schemas: string[];
}

export type HealthStatus = "ok" | "starting" | "stopping";

export interface Health {
  schema: string;
  status: HealthStatus;
  role: Role;
  version: string;
}

export interface Page<T> {
  items: T[];
  next_cursor?: string;
}

export type MembershipState = "pending" | "approved" | "revoked" | "decommissioned";
export type DeliveryState = "held" | "active" | "draining";
/** api/v1 EnrollmentDirection: incoming = server enrolled with an invitation, outgoing = remote target, cloud = cloud provision. */
export type EnrollmentDirection = "incoming" | "outgoing" | "cloud";

export interface NodeIdentity {
  schema: string;
  id: string;
  name: string;
  hostname: string;
  fingerprint: string;
  platform: Platform;
  roles: Role[];
  site_id?: string;
  group_ids?: string[];
  membership: MembershipState;
  delivery: DeliveryState;
  maintenance: boolean;
  version: string;
  enrolled_at: string;
  revision: number;
  /** Client-facing listener addresses from heartbeats (card 17). */
  listeners?: { kind: "lookup_http" | "edge_http" | "edge_https"; address: string }[];
  /** How the node joined (v25 console); absent for nodes enrolled before it was recorded. */
  enrollment_direction?: EnrollmentDirection;
}

/** Mirrors NodeIdentity.Serving() in api/v1/node.go. */
export function nodeServing(n: Pick<NodeIdentity, "membership" | "delivery" | "maintenance">): boolean {
  return n.membership === "approved" && n.delivery === "active" && !n.maintenance;
}

export type ResourceKind =
  | "cluster"
  | "node"
  | "site"
  | "group"
  | "share"
  | "service"
  | "zone"
  | "customer"
  | "user"
  | "job";

export type ActorKind = "user" | "node" | "system";

export interface Actor {
  kind: ActorKind;
  id: string;
}

export interface Revision {
  schema: string;
  kind: ResourceKind;
  resource_id: string;
  number: number;
  parent: number;
  created_at: string;
  actor: Actor;
  summary?: string;
}

export interface EridianEvent {
  schema: string;
  id: string;
  seq: number;
  time: string;
  type: string;
  source: { role: Role; node_id?: string };
  actor: Actor;
  subject: { kind: ResourceKind; id: string };
  revision?: number;
  data?: Record<string, unknown>;
  redacted?: boolean;
}

// ---- auth (api/v1/auth.go) ----

export type UserRole = "owner" | "operator" | "viewer";

/** api/v1 UserScope; absent on older documents means infrastructure. */
export type UserScope = "infrastructure" | "customers";

/** internal/auth Permission names (Session.permissions). */
export type Permission =
  | "audit.read"
  | "team.read"
  | "team.manage"
  | "cluster.read"
  | "cluster.edit"
  | "customer.read"
  | "customer.edit"
  | "customer.manage"
  | "service.read"
  | "service.edit"
  | "setup.manage"
  | "credentials.secret_write"
  | "share_content.read"
  | "service_log.read"
  | "dns.read"
  | "dns.edit";

export interface User {
  schema: string;
  id: string;
  email: string;
  display_name: string;
  role: UserRole;
  status: "active" | "disabled";
  created_at: string;
  scope?: UserScope;
  customer_ids?: string[];
  mfa_enabled?: boolean;
  /** Last authenticated request (RFC3339; v25 console), at most a minute stale; absent: none recorded. */
  last_active?: string;
}

export interface Session {
  schema: string;
  id: string;
  user: User;
  csrf_token: string;
  created_at: string;
  expires_at: string;
  idle_expires_at: string;
  /** Effective permissions (card 20); absent from older controllers. */
  permissions?: (Permission | (string & {}))[];
}

/** api/v1 TeamInvitation (token only in the create response). */
export interface TeamInvitation {
  schema: string;
  id: string;
  email: string;
  display_name?: string;
  role: UserRole;
  scope: UserScope;
  customer_ids?: string[];
  state: "pending" | "accepted" | "expired" | "revoked";
  created_by: string;
  created_at: string;
  expires_at: string;
  token?: string;
}

export interface SetupStatus {
  schema: string;
  bootstrapped: boolean;
}

// ---- enrollment and shares (api/v1/enroll.go, share.go) ----

export type InvitationState = "active" | "used" | "expired" | "revoked";

export interface Invitation {
  schema: string;
  id: string;
  label?: string;
  state: InvitationState;
  created_by: string;
  created_at: string;
  expires_at: string;
  used_at?: string;
  node_id?: string;
  revoked_at?: string;
  token?: string;
}

export type ShareRole = "read_write" | "receive_only" | "send_only";
export type MemberState = "pending" | "active" | "paused" | "rejected" | "unavailable";

export interface Share {
  schema: string;
  id: string;
  name: string;
  description?: string;
  paused: boolean;
  revision: number;
}

export interface ShareMember {
  schema: string;
  share_id: string;
  node_id: string;
  role: ShareRole;
  path: string;
  os: string;
  paused: boolean;
  revision: number;
  status?: {
    state: MemberState;
    message?: string;
    reported_at?: string;
    reported_revision?: number;
    /** Card ST2: whether the folder's mount is writable for the service (absent: unknown). */
    writable?: boolean;
    writable_root?: string;
  };
}

// ---- first-install wizard (api/v1/setup.go) ----

export type SetupMode = "single_host" | "invitation";
export type SetupStepId = "owner" | "cluster" | "join" | "approve" | "share" | "finish";
export type SetupStepState = "done" | "current" | "pending" | "skipped";

export interface Cluster {
  schema: string;
  id: string;
  name: string;
  created_at: string;
  setup: {
    mode?: SetupMode;
    invitation_id?: string;
    /** Card PD4: the controller-dialed join of a server elsewhere. */
    reach_enrollment_id?: string;
    node_id?: string;
    share_id?: string;
    skipped_servers?: boolean;
    completed_at?: string;
    completed_by?: string;
  };
  revision: number;
}

/** api/v1 SetupLocation (card PD4): where a joining server is. */
export type SetupLocation = "lan" | "elsewhere";

export interface SetupCommand {
  id: string;
  purpose: "enroll" | "validate" | "recovery";
  platform: "linux" | "windows" | "any";
  /** Card PD4: lan (invitation, connects to the controller) or elsewhere (control listener the controller dials); absent: any server. */
  location?: SetupLocation;
  title: string;
  command: string;
}

/** A controller-dialed enrollment as the wizard shows it (api/v1 ReachEnrollment). */
export interface SetupReach {
  id: string;
  address: string;
  public?: boolean;
  host_key?: string;
  state: "dialing" | "enrolled" | "cancelled" | "expired";
  node_id?: string;
  fingerprint?: string;
  dial: { last_ok?: string; last_attempt?: string; last_error?: string; failures?: number; connections: number; address?: string };
  created_at: string;
  expires_at: string;
}

export interface SetupWizard {
  schema: string;
  completed: boolean;
  current: SetupStepId;
  steps: { id: SetupStepId; state: SetupStepState; detail?: string }[];
  cluster?: Cluster;
  revision: number;
  node_listener: boolean;
  controller_url?: string;
  /** Card PD4: cluster CA fingerprint a server elsewhere pins. */
  ca_pin?: string;
  local_node: { available: boolean; reason?: string; node_id?: string };
  invitation?: Invitation;
  reach_enrollment?: SetupReach;
  node?: NodeIdentity;
  share?: Share;
  member?: ShareMember;
  commands: SetupCommand[];
}

export interface SetupJoin {
  schema: string;
  wizard: SetupWizard;
  token?: string;
  commands?: SetupCommand[];
}

/** api/v1 SetupTokenPlaceholder. */
export const TOKEN_PLACEHOLDER = "<invitation-token>";

// ---- fleet (api/v1/control.go, remote.go, fleet.go) ----

export interface Site {
  schema: string;
  id: string;
  name: string;
  description?: string;
  /** Location (v25 console map): the operator's override, else the built-in table for IATA-style codes. Absent: unknown. */
  city?: string;
  latitude?: number;
  longitude?: number;
  location_source?: "override" | "builtin";
  /** Card PD3: internal sites' edges serve only clients on private networks. Absent: public. */
  exposure?: Exposure;
  /** Responses only: distinct shares with a member on a stale or offline node of the site; absent when 0. */
  shares_affected?: number;
  revision: number;
}
export type Group = Site;
export type Exposure = "public" | "internal";
export const EXPOSURES: { value: Exposure; label: string; help: string }[] = [
  { value: "public", label: "Public", help: "Edges serve any client." },
  { value: "internal", label: "Internal", help: "Edges serve only clients on private networks; lookups never send public clients to them." },
];
export type Connectivity = "unknown" | "online" | "stale" | "offline";
export type NodeStatus = "ok" | "degraded" | "failing";

export interface HealthCheck {
  name: string;
  status: NodeStatus;
  message?: string;
}

export interface NodeHealth {
  schema: string;
  node_id: string;
  name: string;
  membership: MembershipState;
  delivery: DeliveryState;
  maintenance: boolean;
  site_id?: string;
  group_ids?: string[];
  connectivity: Connectivity;
  status?: NodeStatus;
  checks?: HealthCheck[];
  last_heartbeat_at?: string;
  boot_id?: string;
  agent_started_at?: string;
  version?: string;
  desired_revision: number;
  applied_revision: number;
  in_sync: boolean;
  apply_error?: string;
  in_flight: number;
  drained: boolean;
  eligible: boolean;
  /** Host gauges (0-1) of the last heartbeat that carried them (v25 console); absent: not reported. */
  cpu_ratio?: number;
  mem_ratio?: number;
  /** Effective reach mode and last heartbeat per direction (card PD1, v36). */
  reach_mode?: "node_dials" | "controller_dials";
  last_node_dialed_at?: string;
  last_controller_dialed_at?: string;
}

export interface FleetNode {
  schema: string;
  node: NodeIdentity & { peer_address?: string };
  health: NodeHealth;
  shares: number;
}

export interface FleetCounts {
  pending: number;
  approved: number;
  revoked: number;
  decommissioned: number;
  held: number;
  active: number;
  draining: number;
  maintenance: number;
  online: number;
  stale: number;
  offline: number;
  unknown: number;
  /** By effective reach mode (card PD1, v36; absent from older controllers). */
  node_dials?: number;
  controller_dials?: number;
}

export interface FleetPage {
  schema: string;
  items: FleetNode[];
  next_cursor?: string;
  matching: number;
  total: number;
  counts: FleetCounts;
  versions: string[];
}

/** GET /api/v1/fleet filters; empty values do not filter. */
export interface FleetQuery {
  q?: string;
  site?: string; // site ID or "none"
  group?: string;
  share?: string;
  membership?: MembershipState | "";
  delivery?: DeliveryState | "";
  maintenance?: "true" | "false" | "";
  connectivity?: Connectivity | "";
  role?: Role | "";
  version?: string;
  os?: "linux" | "windows" | "";
  reach?: "node_dials" | "controller_dials" | "";
}

export type FleetActionKind =
  | "approve"
  | "revoke"
  | "release"
  | "hold"
  | "drain"
  | "maintenance_on"
  | "maintenance_off"
  | "decommission"
  | "set_site"
  | "add_group"
  | "remove_group";

export interface FleetActionTarget {
  id: string;
  revision: number;
  fingerprint?: string;
}

export interface FleetActionItem {
  id: string;
  ok: boolean;
  changed: boolean;
  revision?: number;
  detail?: string;
  error?: WireError;
}

export interface FleetActionResult {
  schema: string;
  action: FleetActionKind;
  succeeded: number;
  failed: number;
  items: FleetActionItem[];
}

export type TargetState =
  | "serving"
  | "excluded"
  | "not_edge"
  | "not_approved"
  | "no_member"
  | "held"
  | "draining"
  | "maintenance"
  | "folder_unavailable";

export interface NodeServicePlacement {
  schema: string;
  service_id: string;
  service_name: string;
  domains: string[];
  path_prefix: string;
  share_id: string;
  state: TargetState;
  delivered: boolean;
  path?: string;
}

export type RemoteTransport = "agent" | "ssh" | "winrm";
export type RemoteState =
  | "queued"
  | "connecting"
  | "installing"
  | "enrolling"
  | "awaiting_approval"
  | "approved"
  | "rejected"
  | "failed"
  | "canceled";

/** Mirrors RemoteState.Terminal() in api/v1/remote.go. */
export function remoteTerminal(s: RemoteState): boolean {
  return ["awaiting_approval", "approved", "rejected", "failed", "canceled"].includes(s);
}

export interface RemoteTarget {
  schema: string;
  name: string;
  transport: RemoteTransport;
  address: string;
  host_key: string;
  credential?: string;
  platform?: Platform;
  package?: string;
  roles?: Role[];
  /** Card PD4: lan or remote (elsewhere), and the control listener the controller dials to enroll it. */
  network?: "lan" | "remote";
  control_listen?: string;
}

export interface RemoteEnrollment {
  schema: string;
  id: string;
  revision: number;
  target: string;
  transport: RemoteTransport;
  address: string;
  name?: string;
  state: RemoteState;
  step?: string;
  attempts: number;
  max_attempts: number;
  job_id?: string;
  host_key?: string;
  package?: { name: string; sha256: string; signer: string };
  invitation_id?: string;
  /** Card PD4: the controller-dialed enrollment the node enrolled over. */
  reach_enrollment_id?: string;
  node_id?: string;
  fingerprint?: string;
  cleanup?: string;
  error_code?: string;
  error?: string;
  created_by: string;
  created_at: string;
  updated_at: string;
}

// ---- team and my account (api/v1/team.go, card 20) ----

export interface UserUpdate {
  display_name: string;
  role: UserRole;
  scope?: UserScope;
  customer_ids?: string[];
  status: User["status"];
}

export interface InvitationRequest {
  email: string;
  display_name?: string;
  role: UserRole;
  scope?: UserScope;
  customer_ids?: string[];
  ttl_seconds?: number;
}

export interface PermissionGrant {
  permission: Permission | (string & {});
  /** "all" or "customers". */
  scope: string;
}

export interface EffectivePermissions {
  schema: string;
  user_id: string;
  role: UserRole;
  status: User["status"];
  scope: UserScope;
  customer_ids?: string[];
  granted: PermissionGrant[];
  denied: string[];
}

export interface SessionInfo {
  schema: string;
  id: string;
  user_id: string;
  created_at: string;
  last_seen_at: string;
  expires_at: string;
  client_ip?: string;
  user_agent?: string;
  current?: boolean;
}

export interface MFAStatus {
  schema: string;
  enabled: boolean;
  pending: boolean;
  enabled_at?: string;
  recovery_codes_remaining: number;
}

/** API credential (card MCP1, docs/api-credentials.md). Never the secret. */
export interface APICredential {
  schema: string;
  id: string;
  user_id: string;
  name: string;
  permissions: string[];
  effective_permissions: string[];
  hint: string;
  state: "active" | "expired" | "revoked";
  created_at: string;
  expires_at: string;
  rotated_at?: string;
  last_used_at?: string;
  last_used_ip?: string;
  revoked_at?: string;
  revoke_reason?: string;
}

/** Create/rotate reply: the only time the secret is returned. */
export interface APICredentialSecret {
  schema: string;
  credential: APICredential;
  token: string;
}

export interface MFASetup {
  schema: string;
  secret: string;
  otpauth_uri: string;
  algorithm: string;
  digits: number;
  period: number;
}

export interface RecoveryCodes {
  schema: string;
  codes: string[];
  generated_at: string;
}

// ---- customers and services (api/v1/customer.go, service.go, card 19) ----

export type QuotaAction = "advisory" | "suspend";
export type CustomerState = "active" | "suspended" | "over_quota";

export interface CustomerQuota {
  requests: number;
  bytes: number;
  action: QuotaAction | "";
}

export interface ServiceUsage {
  service_id: string;
  requests: number;
  bytes: number;
}

export interface CustomerUsage {
  schema: string;
  customer_id: string;
  period: string;
  start: string;
  end: string;
  requests: number;
  bytes: number;
  exceeded_at?: string;
  services?: ServiceUsage[];
}

export interface Customer {
  schema: string;
  id: string;
  name: string;
  email: string;
  domains: string[];
  share_ids: string[];
  quota: CustomerQuota;
  suspended: boolean;
  suspend_reason?: string;
  revision: number;
  state?: CustomerState;
  usage?: CustomerUsage;
}

export interface CustomerRequest {
  name: string;
  email: string;
  domains: string[];
  share_ids: string[];
  quota: CustomerQuota;
}

/** Subset of api/v1 Service used by account views. */
export interface Service {
  schema: string;
  id: string;
  name: string;
  domains: string[];
  path_prefix: string;
  customer_id?: string;
  origin: { kind?: string; share_id?: string; path?: string };
  policy_ttl_seconds: number;
  revision: number;
}
// ---- console data (v25; docs/console-data-contract.md, api/v1/console_data.go) ----
// Every field is optional on the wire: older controllers and nodes omit it.

/** GET /api/v1/services `rates[id]`, /services/{id}/targets `rate`, /telemetry/services items. */
export interface ServiceRateDoc {
  service_id: string;
  rps: number;
  /** Response bytes per second. */
  egress_bps: number;
  window_seconds: number;
}

/** GET /api/v1/services page: rates of listed services that reported usage. */
export interface ServicePageDoc<S = Service> extends Page<S> {
  rates?: Record<string, ServiceRateDoc>;
}

/** GET /api/v1/shares page: per-share stats and fleet-wide open conflicts. */
export interface SharePageDoc extends Page<Share> {
  /** stalled_members: active members with pending work and nothing received for over 5 min; absent: unknown. */
  stats?: Record<string, { transfer_bps?: number; conflicts: number; stalled_members?: number }>;
  conflicts?: number;
  shares_with_conflicts?: number;
  /** Fleet-wide stalled members over every share; absent: unknown. */
  stalled_transfers?: number;
}

/** GET /api/v1/telemetry/shares (eridian.share_rates/v1). */
export interface ShareRatesDoc {
  schema: string;
  window_seconds: number;
  items: { share_id: string; transfer_bps: number; window_seconds: number }[];
}

/** GET /api/v1/telemetry/services (eridian.service_rates/v1). */
export interface ServiceRatesDoc {
  schema: string;
  window_seconds: number;
  items: ServiceRateDoc[];
  /** Per-edge cache sync (v42) and cache to share (v43) counters over window_seconds (the last hour); absent when no edge reported cache activity. Edges count all their services together. */
  cache_sync?: {
    window_seconds: number;
    nodes: {
      node_id: string;
      cache_sync_out: number;
      cache_sync_in: number;
      cache_sync_dropped: number;
      peer_hits: number;
      cache_hits: number;
      cache_share_written?: number;
      cache_share_hits?: number;
      cache_share_dropped?: number;
      cache_share_evicted?: number;
    }[];
  };
}

/** GET /api/v1/telemetry/events items (eridian.cdn_event_page/v1), newest first. */
export interface CDNEventDoc {
  id: string;
  at: string;
  site_id: string;
  kind: "latency.open" | "latency.escalate" | "latency.recover";
  severity: "warning" | "critical" | "info";
  latency_ms: number;
  latency_p95_ms?: number;
  threshold_ms: number;
  requests: number;
}

export interface CDNEventPageDoc {
  schema: string;
  items: CDNEventDoc[];
  next_cursor?: string;
}

/** POST /api/v1/config/retry-reachable body (optional; empty: every node). */
export interface ConfigRetryRequestDoc {
  schema: "eridian.config_retry_request/v1";
  node_ids?: string[];
}

/** POST /api/v1/config/retry-reachable answer (eridian.config_retry_result/v1). */
export interface ConfigRetryResultDoc {
  schema: string;
  revision: number;
  retried: string[];
  skipped: { node_id: string; reason: "offline" | "stale" | "unknown" | "in_sync" }[];
}
