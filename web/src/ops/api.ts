// Operations, automation and alerts API (card 37; screens card 38). Wire
// types mirror api/v1/ops.go; routes are listed in internal/ops/http.go.
// Reads need cluster.read, changes cluster.edit; the inbox, read marks and
// alert preferences belong to the signed-in user.

import { api } from "../api/client";
import type { EridianEvent, Page } from "../api/types";

export const OpsSchemas = {
  job: "eridian.job/v1",
  jobPage: "eridian.job_page/v1",
  rule: "eridian.automation_rule/v1",
  ruleRequest: "eridian.automation_rule_request/v1",
  dryRun: "eridian.automation_dry_run/v1",
  approval: "eridian.automation_approval/v1",
  approvalDecision: "eridian.approval_decision/v1",
  settings: "eridian.ops_settings/v1",
  alert: "eridian.alert/v1",
  alertPage: "eridian.alert_page/v1",
  inbox: "eridian.notification_inbox/v1",
  notificationRead: "eridian.notification_read/v1",
  preferences: "eridian.alert_preferences/v1",
  nodeActionList: "eridian.node_action_list/v1",
  configRetryRequest: "eridian.config_retry_request/v1",
  configRetryResult: "eridian.config_retry_result/v1",
} as const;

/** api/v1 Subject: the resource an event, job or alert is about. */
export interface Subject {
  kind: string;
  id: string;
}

// ---- jobs ----

export type JobState = "queued" | "running" | "succeeded" | "failed" | "canceled";

export interface Job {
  schema: string;
  id: string;
  type: string;
  state: JobState;
  attempts: number;
  max_attempts: number;
  run_after: string;
  last_error?: string;
  payload?: unknown;
  result?: unknown;
  subject?: Subject;
  retryable: boolean;
  cancelable: boolean;
  created_at: string;
  updated_at: string;
  /** GET /api/v1/jobs/{id} only, oldest first. */
  timeline?: EridianEvent[];
}

export type JobCounts = Record<JobState, number>;

export interface JobPage {
  schema: string;
  items: Job[];
  counts: JobCounts;
  next_cursor?: string;
}

export interface JobQuery {
  state?: JobState | "";
  /** Exact type, or a prefix ending in "." (e.g. "cloud."). */
  type?: string;
}

// ---- automation ----

export type Condition = "link_failing" | "link_degraded" | "link_high_latency" | "link_unknown" | "node_heartbeat_overdue" | "node_failing";
/** Alert conditions no automation rule can use: raised by the controller itself (api/v1/zone_dns.go, edge_log.go, dns.go, dns_move.go). */
export type AlertKind =
  | "zone_dns_conflict"
  | "zone_dns_error"
  | "access_log_dropped"
  | "geoip_missing"
  | "geoip_stale"
  | "dns_nameserver_down"
  | "dns_delegation"
  | "dns_provider_error"
  | "dns_copy_stale"
  | "dns_nameserver_address"
  // Automatic nameserver names (v50): the name's address records clash or cannot be kept.
  | "dns_nameserver_clash"
  | "dns_nameserver_record";
/** Controller-side (alert, maintenance, drain) and agent-side (card 37b) actions. */
export type Action = "alert" | "maintenance" | "drain" | "redial" | "alternate_path" | "throttle" | "rescan";
export type Mode = "enforce" | "dry_run";
export type LinkTarget = "from" | "to";
export type Delivery = "in_app" | "email" | "disabled";

export interface LinkRef {
  from_node_id: string;
  to_node_id: string;
}

export interface AutomationScope {
  site_ids?: string[];
  group_ids?: string[];
  node_ids?: string[];
  links?: LinkRef[];
}

export interface RuleSpec {
  name: string;
  enabled: boolean;
  mode: Mode;
  condition: Condition;
  action: Action;
  target?: LinkTarget | "";
  scope: AutomationScope;
  threshold_ms?: number;
  threshold_seconds?: number;
  consecutive: number;
  recovery: number;
  cooldown_seconds: number;
  budget: number;
  max_actions_per_hour: number;
  require_approval: boolean;
  delivery: Delivery;
  /** throttle only: link cap in bytes/s (65536 – 10^10, default 5000000). */
  throttle_bytes_per_second?: number;
  /** throttle and alternate_path only: seconds the effect lasts (60 – 86400, default 900). */
  duration_seconds?: number;
}

export interface AutomationRule extends RuleSpec {
  schema: string;
  id: string;
  revision: number;
  created_at: string;
  updated_at: string;
  updated_by?: string;
}

export type Outcome = "would_act" | "needs_approval" | "waiting" | "cooldown" | "budget_exhausted" | "rate_limited" | "paused" | "not_actable";

export interface AutomationMatch {
  node_id: string;
  from_node_id?: string;
  to_node_id?: string;
  detail: string;
  outcome: Outcome;
  samples?: number;
}

export interface DryRun {
  schema: string;
  rule_id?: string;
  rule: RuleSpec;
  evaluated_at: string;
  candidates: number;
  matches: AutomationMatch[];
  truncated?: boolean;
  actions_left_this_hour: number;
}

export type ApprovalState = "pending" | "approved" | "rejected" | "expired";

export interface Approval {
  schema: string;
  id: string;
  rule_id: string;
  alert_id?: string;
  action: Action;
  node_id: string;
  /** Sending end of the link for redial, alternate_path and throttle (card 37b). */
  peer_node_id?: string;
  reason: string;
  state: ApprovalState;
  requested_at: string;
  expires_at: string;
  decided_at?: string;
  decided_by?: string;
  note?: string;
  job_id?: string;
}

// ---- node actions (card 37b; api/v1/node_action.go) ----

export type NodeActionKind = "redial" | "alternate_path" | "throttle" | "rescan";
export type NodeActionState = "pending" | "done" | "failed";

export interface NodeAction {
  id: string;
  kind: NodeActionKind;
  peer_node_id?: string;
  rate_bytes_per_second?: number;
  duration_seconds?: number;
  reason?: string;
  issued_at: string;
  expires_at: string;
}

export interface NodeActionRecord {
  schema: string;
  node_id: string;
  action: NodeAction;
  state: NodeActionState;
  message?: string;
  created_at: string;
  finished_at?: string;
  actor: { kind: string; id: string };
  rule_id?: string;
  revision: number;
}

export interface NodeActionList {
  schema: string;
  node_id: string;
  items: NodeActionRecord[];
}

export interface HeartbeatAlerts {
  enabled: boolean;
  overdue_seconds: number;
  delivery: Delivery;
  include_maintenance: boolean;
}

export interface OpsSettings {
  schema: string;
  revision: number;
  automation_paused: boolean;
  heartbeat: HeartbeatAlerts;
  max_actions_per_hour: number;
  max_emails_per_hour: number;
  approval_ttl_seconds: number;
  updated_at?: string;
  updated_by?: string;
  email_configured: boolean;
}

// ---- alerts and notifications ----

export type Severity = "warning" | "critical";
export type AlertState = "open" | "resolved";
/** zone_dns: raised by the managed zone DNS reconciler (v41); subject is the zone. access_log: an edge dropped access log lines (v47); subject is the edge. */
/** geoip: the IP geolocation database is missing or stale (v44, api/v1/geo.go). */
export type AlertSource = "heartbeat" | "rule" | "zone_dns" | "access_log" | "geoip" | "dns";

export interface Alert {
  schema: string;
  id: string;
  key: string;
  source: AlertSource;
  rule_id?: string;
  /** A rule condition, or a built-in alert kind (zone_dns_conflict, zone_dns_error). */
  condition: Condition | AlertKind;
  severity: Severity;
  state: AlertState;
  subject: Subject;
  from_node_id?: string;
  to_node_id?: string;
  message: string;
  dry_run?: boolean;
  opened_at: string;
  last_seen_at: string;
  resolved_at?: string;
  occurrences: number;
  actions: number;
  acknowledged_at?: string;
  acknowledged_by?: string;
}

export interface AlertPage {
  schema: string;
  items: Alert[];
  counts: { open: number; resolved: number };
  next_cursor?: string;
}

export interface AlertQuery {
  state?: AlertState | "";
  node?: string;
  rule?: string;
  source?: AlertSource | "";
}

export type NotificationKind = "alert_opened" | "alert_resolved" | "action_failed" | "approval_pending";
export type EmailState = "none" | "queued" | "sent" | "failed" | "suppressed";

export interface Notification {
  schema: string;
  id: string;
  kind: NotificationKind;
  severity: Severity;
  title: string;
  body: string;
  alert_id?: string;
  subject?: Subject;
  email: EmailState;
  read: boolean;
  created_at: string;
}

export interface Inbox {
  schema: string;
  items: Notification[];
  unread: number;
  next_cursor?: string;
}

export interface AlertPreferences {
  schema: string;
  email: boolean;
  min_severity: Severity;
  updated_at?: string;
}

// ---- audit ----

// ---- pending configuration (docs/console-data-contract.md §8) ----

export interface ConfigRetryResult {
  schema: string;
  /** Snapshot revision targeted. */
  revision: number;
  /** Online servers not in sync, woken to fetch now. */
  retried: string[];
  skipped: { node_id: string; reason: "offline" | "stale" | "unknown" | "in_sync" }[];
}
export interface AuditQuery {
  type?: string;
  subject_kind?: string;
  subject_id?: string;
  user?: string;
}

const enc = encodeURIComponent;
const sig = (signal?: AbortSignal) => (signal ? { signal } : {});
const PAGE = 50;

async function post<T>(path: string, schema: string, body?: unknown): Promise<T> {
  return (await api.request<T>("POST", path, { schema, ...(body !== undefined ? { body } : {}) })).data;
}

export const ops = {
  // jobs
  jobs: (q: JobQuery, before?: string, signal?: AbortSignal) =>
    api.get<JobPage>("/api/v1/jobs", {
      schema: OpsSchemas.jobPage,
      query: { state: q.state || undefined, type: q.type || undefined, before, limit: PAGE },
      ...sig(signal),
    }),
  job: (id: string, signal?: AbortSignal) => api.get<Job>(`/api/v1/jobs/${enc(id)}`, { schema: OpsSchemas.job, ...sig(signal) }),
  retryJob: (id: string) => post<Job>(`/api/v1/jobs/${enc(id)}/retry`, OpsSchemas.job),
  cancelJob: (id: string) => post<Job>(`/api/v1/jobs/${enc(id)}/cancel`, OpsSchemas.job),

  /** Wakes online servers that are behind the desired configuration (cluster.edit). */
  retryReachable: (nodeIds?: string[]) =>
    post<ConfigRetryResult>("/api/v1/config/retry-reachable", OpsSchemas.configRetryResult, {
      schema: OpsSchemas.configRetryRequest,
      ...(nodeIds?.length ? { node_ids: nodeIds } : {}),
    }),

  // audit (GET /api/v1/events, audit.read), newest first
  audit: (q: AuditQuery, before?: string, signal?: AbortSignal) =>
    api.get<Page<EridianEvent>>("/api/v1/events", {
      query: {
        order: "desc",
        limit: PAGE,
        before,
        type: q.type || undefined,
        subject_kind: q.subject_kind || undefined,
        subject_id: q.subject_id || undefined,
        user: q.user || undefined,
      },
      ...sig(signal),
    }),

  // automation rules
  async rules(signal?: AbortSignal): Promise<AutomationRule[]> {
    return (await api.get<Page<AutomationRule>>("/api/v1/automation/rules", sig(signal))).items;
  },
  async rule(id: string, signal?: AbortSignal): Promise<AutomationRule> {
    const r = await api.request<AutomationRule>("GET", `/api/v1/automation/rules/${enc(id)}`, { schema: OpsSchemas.rule, ...sig(signal) });
    return { ...r.data, revision: r.revision ?? r.data.revision };
  },
  createRule: (spec: RuleSpec) => post<AutomationRule>("/api/v1/automation/rules", OpsSchemas.rule, { schema: OpsSchemas.ruleRequest, ...spec }),
  async updateRule(id: string, revision: number, spec: RuleSpec): Promise<AutomationRule> {
    return (
      await api.request<AutomationRule>("PUT", `/api/v1/automation/rules/${enc(id)}`, {
        body: { schema: OpsSchemas.ruleRequest, ...spec },
        ifMatch: revision,
        schema: OpsSchemas.rule,
      })
    ).data;
  },
  async deleteRule(id: string, revision: number): Promise<void> {
    await api.request("DELETE", `/api/v1/automation/rules/${enc(id)}`, { ifMatch: revision });
  },
  /** What a draft rule would do now; writes nothing. */
  dryRun: (spec: RuleSpec, signal?: AbortSignal) =>
    api
      .request<DryRun>("POST", "/api/v1/automation/dry-run", { body: { schema: OpsSchemas.ruleRequest, ...spec }, schema: OpsSchemas.dryRun, ...sig(signal) })
      .then((r) => r.data),
  /** A stored rule with its live sample counts, cooldowns and budgets. */
  dryRunRule: (id: string) => post<DryRun>(`/api/v1/automation/rules/${enc(id)}/dry-run`, OpsSchemas.dryRun),

  // approvals
  approvals: (state: ApprovalState | "", before?: string, signal?: AbortSignal) =>
    api.get<Page<Approval>>("/api/v1/automation/approvals", { query: { state: state || undefined, before, limit: PAGE }, ...sig(signal) }),
  decide: (id: string, approve: boolean, note: string) =>
    post<Approval>(`/api/v1/automation/approvals/${enc(id)}/${approve ? "approve" : "reject"}`, OpsSchemas.approval, {
      schema: OpsSchemas.approvalDecision,
      ...(note ? { note } : {}),
    }),

  // settings
  settings: (signal?: AbortSignal) => api.get<OpsSettings>("/api/v1/ops/settings", { schema: OpsSchemas.settings, ...sig(signal) }),
  async putSettings(next: OpsSettings): Promise<OpsSettings> {
    // note belongs to the stored version (history), never re-sent
    const { email_configured: _e, updated_at: _u, updated_by: _b, note: _n, ...body } = next as OpsSettings & { note?: string };
    return (
      await api.request<OpsSettings>("PUT", "/api/v1/ops/settings", {
        body: { ...body, schema: OpsSchemas.settings },
        ...(next.revision > 0 ? { ifMatch: next.revision } : {}),
        schema: OpsSchemas.settings,
      })
    ).data;
  },
  // agent-side actions delivered to one node, newest first (cluster.read)
  nodeActions: (nodeId: string, signal?: AbortSignal) =>
    api.get<NodeActionList>(`/api/v1/nodes/${enc(nodeId)}/actions`, { schema: OpsSchemas.nodeActionList, ...sig(signal) }),
  testEmail: () => post<Job>("/api/v1/ops/test-email", OpsSchemas.job),

  // alerts
  alerts: (q: AlertQuery, before?: string, signal?: AbortSignal) =>
    api.get<AlertPage>("/api/v1/alerts", {
      schema: OpsSchemas.alertPage,
      query: { state: q.state || undefined, node: q.node || undefined, rule: q.rule || undefined, source: q.source || undefined, before, limit: PAGE },
      ...sig(signal),
    }),
  alert: (id: string, signal?: AbortSignal) => api.get<Alert>(`/api/v1/alerts/${enc(id)}`, { schema: OpsSchemas.alert, ...sig(signal) }),
  acknowledge: (id: string) => post<Alert>(`/api/v1/alerts/${enc(id)}/acknowledge`, OpsSchemas.alert),

  // inbox and preferences (the caller's own)
  inbox: (unread: boolean, before?: string, signal?: AbortSignal, limit = PAGE) =>
    api.get<Inbox>("/api/v1/notifications", { schema: OpsSchemas.inbox, query: { unread: unread || undefined, before, limit }, ...sig(signal) }),
  async markRead(ids: string[] | "all"): Promise<void> {
    await api.request("POST", "/api/v1/notifications/read", {
      body: ids === "all" ? { schema: OpsSchemas.notificationRead, all: true } : { schema: OpsSchemas.notificationRead, ids },
    });
  },
  preferences: (signal?: AbortSignal) => api.get<AlertPreferences>("/api/v1/me/alert-preferences", { schema: OpsSchemas.preferences, ...sig(signal) }),
  async setPreferences(p: { email: boolean; min_severity: Severity }): Promise<AlertPreferences> {
    return (
      await api.request<AlertPreferences>("PUT", "/api/v1/me/alert-preferences", {
        body: { schema: OpsSchemas.preferences, ...p },
        schema: OpsSchemas.preferences,
      })
    ).data;
  },
};
