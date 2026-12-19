// Wire types mirroring api/v1 (Go). Readers ignore unknown fields; v1 only
// grows additively, so every type here is a structural subset of the Go
// document. Keep names and JSON keys identical to api/v1.

export const Schemas = {
  node: "meridian.node/v1",
  inventory: "meridian.inventory/v1",
  revision: "meridian.revision/v1",
  event: "meridian.event/v1",
  error: "meridian.error/v1",
  version: "meridian.version/v1",
  health: "meridian.health/v1",
  user: "meridian.user/v1",
  session: "meridian.session/v1",
  setupStatus: "meridian.setup_status/v1",
  ownerSetup: "meridian.owner_setup/v1",
  login: "meridian.login/v1",
  invitation: "meridian.invitation/v1",
  nodeApproval: "meridian.node_approval/v1",
  share: "meridian.share/v1",
  shareMember: "meridian.share_member/v1",
  cluster: "meridian.cluster/v1",
  clusterRequest: "meridian.cluster_request/v1",
  setupWizard: "meridian.setup_wizard/v1",
  setupJoinRequest: "meridian.setup_join_request/v1",
  setupJoin: "meridian.setup_join/v1",
  setupShareRequest: "meridian.setup_share_request/v1",
  setupComplete: "meridian.setup_complete/v1",
  site: "meridian.site/v1",
  group: "meridian.group/v1",
  siteRequest: "meridian.site_request/v1",
  groupRequest: "meridian.group_request/v1",
  invitationRequest: "meridian.invitation_request/v1",
  nodeAssignment: "meridian.node_assignment/v1",
  nodeMaintenance: "meridian.node_maintenance/v1",
  nodeDelivery: "meridian.node_delivery/v1",
  nodeHealth: "meridian.node_health/v1",
  remoteEnrollment: "meridian.remote_enrollment/v1",
  remoteEnrollmentRequest: "meridian.remote_enrollment_request/v1",
  fleetPage: "meridian.fleet_page/v1",
  fleetNode: "meridian.fleet_node/v1",
  fleetAction: "meridian.fleet_action/v1",
  fleetActionResult: "meridian.fleet_action_result/v1",
  nodeServicePlacement: "meridian.node_service_placement/v1",
  teamInvitation: "meridian.team_invitation/v1",
  teamInvitationToken: "meridian.team_invitation_token/v1",
  teamInvitationAccept: "meridian.team_invitation_accept/v1",
  teamInvitationRequest: "meridian.team_invitation_request/v1",
  userUpdate: "meridian.user_update/v1",
  profileUpdate: "meridian.profile_update/v1",
  passwordChange: "meridian.password_change/v1",
  mfaChallenge: "meridian.mfa_challenge/v1",
  mfaSetup: "meridian.mfa_setup/v1",
  mfaCode: "meridian.mfa_code/v1",
  mfaStatus: "meridian.mfa_status/v1",
  recoveryCodes: "meridian.recovery_codes/v1",
  sessionRevocation: "meridian.session_revocation/v1",
  effectivePermissions: "meridian.effective_permissions/v1",
  customer: "meridian.customer/v1",
  customerRequest: "meridian.customer_request/v1",
  customerSuspension: "meridian.customer_suspension/v1",
  customerUsage: "meridian.customer_usage/v1",
  service: "meridian.service/v1",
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

export interface MeridianEvent {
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
  | "setup.manage";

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
  status?: { state: MemberState; message?: string; reported_at?: string; reported_revision?: number };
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
    node_id?: string;
    share_id?: string;
    skipped_servers?: boolean;
    completed_at?: string;
    completed_by?: string;
  };
  revision: number;
}

export interface SetupCommand {
  id: string;
  purpose: "enroll" | "validate" | "recovery";
  platform: "linux" | "windows" | "any";
  title: string;
  command: string;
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
  local_node: { available: boolean; reason?: string; node_id?: string };
  invitation?: Invitation;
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
  revision: number;
}
export type Group = Site;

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