// Pure helpers for the Operations, Automation and Alerts screens (card 38):
// wording, navigation from a subject to the console page that shows it,
// URL filter mapping and the automation rule editor's form model.

import type { EridianEvent } from "../api/types";
import { describeEvent } from "../accounts/model";
import { serviceHref, zoneDnsHref } from "../delivery/serviceModel";
import type {
  Action,
  AlertKind,
  AlertQuery,
  AlertSource,
  AlertState,
  ApprovalState,
  AuditQuery,
  Condition,
  Delivery,
  JobQuery,
  JobState,
  Mode,
  Outcome,
  RuleSpec,
  Subject,
} from "./api";

export const OPERATIONS = "/operations";
export const AUTOMATION = "/automation";
export const ALERTS = "/alerts";

export type Tone = "good" | "warn" | "bad" | "muted";

// ---- wording ----

export const JOB_STATES: { value: JobState; label: string; tone: Tone }[] = [
  { value: "queued", label: "Queued", tone: "muted" },
  { value: "running", label: "Running", tone: "warn" },
  { value: "succeeded", label: "Succeeded", tone: "good" },
  { value: "failed", label: "Failed", tone: "bad" },
  { value: "canceled", label: "Canceled", tone: "muted" },
];

/** Job type filter (small, known set; "x." matches every x.* type). */
export const JOB_TYPES: { value: string; label: string }[] = [
  { value: "", label: "All types" },
  { value: "ops.", label: "Automation and email (ops.*)" },
  { value: "ops.action", label: "Automated node action" },
  { value: "ops.email", label: "Notification email" },
  { value: "cloud.", label: "Cloud (cloud.*)" },
  { value: "cloud.provision", label: "Cloud provisioning" },
  { value: "cloud.cleanup", label: "Cloud cleanup" },
  { value: "enroll.remote", label: "Remote enrollment" },
];

const jobTypeText: Record<string, string> = {
  "ops.action": "Automated node action",
  "ops.email": "Notification email",
  "cloud.provision": "Cloud provisioning",
  "cloud.cleanup": "Cloud cleanup",
  "enroll.remote": "Remote enrollment",
};

export function jobTypeLabel(t: string): string {
  return jobTypeText[t] ?? t;
}

export function jobStateTone(s: JobState): Tone {
  return JOB_STATES.find((x) => x.value === s)?.tone ?? "muted";
}

export function jobStateLabel(s: JobState): string {
  return JOB_STATES.find((x) => x.value === s)?.label ?? s;
}

export const CONDITIONS: { value: Condition; label: string; link: boolean }[] = [
  { value: "link_failing", label: "Link failing", link: true },
  { value: "link_degraded", label: "Link degraded or failing", link: true },
  { value: "link_high_latency", label: "Link latency at or above a threshold", link: true },
  { value: "link_unknown", label: "Link not reported (receiver silent)", link: true },
  { value: "node_heartbeat_overdue", label: "Server heartbeat overdue", link: false },
  { value: "node_failing", label: "Server reports failing", link: false },
];

export const ACTIONS: { value: Action; label: string }[] = [
  { value: "alert", label: "Alert only" },
  { value: "maintenance", label: "Put the server into maintenance" },
  { value: "drain", label: "Drain the server's delivery" },
  { value: "redial", label: "Redial the link (receiver reconnects)" },
  { value: "alternate_path", label: "Route around the link for a while" },
  { value: "throttle", label: "Throttle the link for a while" },
  { value: "rescan", label: "Rescan the server's shares" },
];

/** Agent-side actions that act on one link from its receiving server (target to, link conditions only). */
export const isPeerAction = (a: Action) => a === "redial" || a === "alternate_path" || a === "throttle";
/** Agent-side actions whose effect lasts duration_seconds. */
export const isTimedAction = (a: Action) => a === "alternate_path" || a === "throttle";

/** Limits mirror api/v1/node_action.go. */
export const THROTTLE_MIN = 64 << 10;
export const THROTTLE_MAX = 10_000_000_000;
export const THROTTLE_DEFAULT = 5_000_000;
export const ACTION_DURATION_MIN = 60;
export const ACTION_DURATION_MAX = 86400;
export const ACTION_DURATION_DEFAULT = 900;

/** Bytes/s as MB/s (10^6), trimmed: 5000000 → "5", 65536 → "0.065536". */
export function mbps(bytes: number): string {
  return String(Number((bytes / 1e6).toFixed(6)));
}

/** One-line description of an agent-side or controller action on a server, with its link peer. */
export function actionText(a: Action, node: string, peer?: string, rate?: number, seconds?: number): string {
  const span = seconds ? ` for ${duration(seconds)}` : "";
  switch (a) {
    case "drain":
      return `Drain ${node}`;
    case "maintenance":
      return `Maintenance for ${node}`;
    case "alert":
      return `Alert for ${node}`;
    case "redial":
      return `Redial ${peer ?? "peer"} → ${node}`;
    case "alternate_path":
      return `Route ${node} around ${peer ?? "peer"}${span}`;
    case "throttle":
      return `Throttle ${peer ?? "peer"} → ${node}${rate ? ` to ${mbps(rate)} MB/s` : ""}${span}`;
    case "rescan":
      return `Rescan ${node}`;
  }
  return `${a} ${node}`;
}

export const DELIVERIES: { value: Delivery; label: string }[] = [
  { value: "in_app", label: "Console inbox" },
  { value: "email", label: "Inbox and email (opted-in users)" },
  { value: "disabled", label: "No notification" },
];

export const OUTCOMES: Record<Outcome, { label: string; tone: Tone }> = {
  would_act: { label: "Would act now", tone: "bad" },
  needs_approval: { label: "Would request approval", tone: "warn" },
  waiting: { label: "Waiting for more samples", tone: "warn" },
  cooldown: { label: "In cooldown", tone: "muted" },
  budget_exhausted: { label: "Budget used up", tone: "muted" },
  rate_limited: { label: "Rate limited", tone: "muted" },
  paused: { label: "Automation paused", tone: "muted" },
  not_actable: { label: "Not actionable", tone: "muted" },
};

/** Built-in alert kinds: raised by the controller, not selectable as a rule condition. */
export const ALERT_KINDS: Record<AlertKind, string> = {
  zone_dns_conflict: "DNS conflict",
  zone_dns_error: "DNS provider error",
  dns_nameserver_down: "Nameserver not serving",
  dns_delegation: "DNS delegation problem",
  dns_provider_error: "DNS provider domain unreadable",
  dns_copy_stale: "Nameserver copy out of date",
  dns_nameserver_address: "Nameserver address changed",
  dns_nameserver_clash: "Nameserver name used by other records",
  dns_nameserver_record: "Nameserver address records not kept",
  access_log_dropped: "Access log lines dropped",
  geoip_missing: "Country and location database missing",
  geoip_stale: "Country and location database out of date",
};
export const conditionLabel = (c: Condition | AlertKind) => CONDITIONS.find((x) => x.value === c)?.label ?? ALERT_KINDS[c as AlertKind] ?? c;
/** What raised an alert without a rule, in words. */
const BUILTIN_SOURCES: Record<Exclude<AlertSource, "rule">, string> = { heartbeat: "Heartbeat", zone_dns: "Zone DNS records", access_log: "Access logs", geoip: "IP geolocation database", dns: "DNS hosting" };
/** Alert sources the API filters by (GET /api/v1/alerts?source=). */
export const ALERT_SOURCES: AlertSource[] = ["heartbeat", "rule", "zone_dns", "access_log", "geoip", "dns"];
export const builtinSource = (s: AlertSource) => BUILTIN_SOURCES[s as Exclude<AlertSource, "rule">] ?? s;
/** A service's page with its access log open (Delivery reads tool=log). */
export const serviceLogHref = (serviceId: string) => `/delivery?service=${encodeURIComponent(serviceId)}&tool=log#services`;
/** The DNS records view of the zone a zone_dns alert is about; "" for other alerts. */
export function zoneDnsAlertHref(a: { source: AlertSource; subject: Subject }): string {
  return a.source === "zone_dns" && a.subject.kind === "zone" && a.subject.id ? zoneDnsHref(a.subject.id) : "";
}
/**
 * Where a nameserver's address records are fixed (take over the records in
 * the way, or give the server another name); "" for other alerts.
 */
export function nameserverAlertHref(a: { source: AlertSource; condition: string }): string {
  return a.source === "dns" && (a.condition === "dns_nameserver_clash" || a.condition === "dns_nameserver_record") ? "/dns/servers" : "";
}
export const actionLabel = (a: Action) => ACTIONS.find((x) => x.value === a)?.label ?? a;
export const deliveryLabel = (d: Delivery) => DELIVERIES.find((x) => x.value === d)?.label ?? d;
export const isLinkCondition = (c: Condition) => c.startsWith("link_");

export const APPROVAL_STATES: { value: ApprovalState | ""; label: string }[] = [
  { value: "pending", label: "Pending" },
  { value: "approved", label: "Approved" },
  { value: "rejected", label: "Rejected" },
  { value: "expired", label: "Expired" },
  { value: "", label: "All" },
];

export function approvalTone(s: ApprovalState): Tone {
  return s === "pending" ? "warn" : s === "approved" ? "good" : s === "rejected" ? "bad" : "muted";
}

/** Seconds as a short duration ("90 s", "5 min", "2 h", "1 d"). */
export function duration(s: number): string {
  if (s < 120) return `${s} s`;
  if (s < 7200) return `${Math.round(s / 60)} min`;
  if (s < 172800) return `${Math.round(s / 3600)} h`;
  return `${Math.round(s / 86400)} d`;
}

// ---- subjects -> console pages ----

const subjectText: Record<string, string> = {
  node: "Server",
  site: "Site",
  group: "Group",
  share: "Share",
  share_member: "Share member",
  share_action: "Share action",
  service: "Service",
  service_draft: "Service draft",
  service_rollout: "Rollout",
  service_cache: "Service cache",
  zone: "Zone",
  certificate: "Certificate",
  customer: "Customer",
  user: "Team member",
  session: "Session",
  team_invitation: "Team invitation",
  invitation: "Enrollment invitation",
  remote_enrollment: "Remote enrollment",
  cloud_account: "Cloud account",
  cloud_provision: "Cloud provisioning",
  transport: "Transport settings",
  job: "Job",
  automation_rule: "Automation rule",
  automation_approval: "Approval",
  ops_settings: "Alert and automation settings",
  alert: "Alert",
  notification: "Notification",
  cluster: "Cluster",
  setup: "Setup",
};

export function subjectKindLabel(kind: string): string {
  return subjectText[kind] ?? kind;
}

/** Subject kinds offered by the audit filter, in display order. */
export const AUDIT_SUBJECT_KINDS = [
  "node",
  "site",
  "group",
  "share",
  "service",
  "zone",
  "certificate",
  "customer",
  "user",
  "cloud_account",
  "cloud_provision",
  "remote_enrollment",
  "transport",
  "job",
  "automation_rule",
  "automation_approval",
  "ops_settings",
  "alert",
  "notification",
  "session",
  "cluster",
] as const;

/** Event type filter (prefix families plus the operations events). */
export const AUDIT_TYPES: { value: string; label: string }[] = [
  { value: "", label: "All events" },
  { value: "job.", label: "Jobs (job.*)" },
  { value: "automation.", label: "Automation (automation.*)" },
  { value: "alert.", label: "Alerts (alert.*)" },
  { value: "notification.", label: "Notifications (notification.*)" },
  { value: "automation_rule.", label: "Rule changes (automation_rule.*)" },
  { value: "ops_settings.", label: "Alert settings changes (ops_settings.*)" },
  { value: "node.", label: "Servers (node.*)" },
  { value: "share.", label: "Shares (share.*)" },
  { value: "service.", label: "Services (service.*)" },
  { value: "zone.", label: "Zones (zone.*)" },
  { value: "user.", label: "Team members (user.*)" },
  { value: "session.", label: "Sign-ins (session.*)" },
  { value: "access.denied", label: "Access denied" },
  { value: "customer.", label: "Customers (customer.*)" },
  { value: "cloud.", label: "Cloud (cloud.*)" },
];

const enc = encodeURIComponent;

/**
 * Console page that shows a subject, or "" when none does. Resources with
 * a detail page open it; others land on the list that contains them.
 */
export function subjectHref(s: Subject | undefined | null): string {
  if (!s || !s.id) return "";
  switch (s.kind) {
    case "node":
      return `/servers/nodes/${enc(s.id)}`;
    case "site":
      return `/servers?site=${enc(s.id)}#inventory`;
    case "group":
      return `/servers?group=${enc(s.id)}#inventory`;
    case "share":
      return `/shares/${enc(s.id)}`;
    case "service":
      return serviceHref(s.id);
    case "service_cache":
      return "/delivery#origins";
    case "service_draft":
    case "service_rollout":
      return "/delivery#rollouts";
    case "zone":
      return "/delivery#zones";
    case "certificate":
      return "/delivery#domains";
    case "customer":
      return "/accounts#customers";
    case "user":
    case "team_invitation":
      return "/accounts#team";
    case "cloud_account":
      return "/accounts#cloud";
    case "cloud_provision":
      return "/provisioning#jobs";
    case "remote_enrollment":
    case "invitation":
      return "/servers#enrollment";
    case "transport":
      return "/protocols";
    case "job":
      return `${OPERATIONS}?job=${enc(s.id)}#jobs`;
    case "automation_rule":
      return `${AUTOMATION}?rule=${enc(s.id)}#rules`;
    case "automation_approval":
      return `${AUTOMATION}#approvals`;
    case "ops_settings":
      return `${AUTOMATION}#settings`;
    case "alert":
      return `${ALERTS}?alert=${enc(s.id)}#alerts`;
    case "notification":
      return `${ALERTS}#inbox`;
    default:
      return "";
  }
}

/** Audit history of one resource. */
export function auditHref(kind: string, id: string): string {
  return `${OPERATIONS}?${new URLSearchParams({ subject_kind: kind, subject_id: id }).toString()}#audit`;
}

/** Directional link view in Network. */
export function linkHref(from: string, to: string): string {
  return `/network?${new URLSearchParams({ link: `${from}|${to}` }).toString()}#links`;
}

/** Alerts about one server (subject or either link end). */
/** New automation rule prefilled with one directional link. */
export function newLinkRuleHref(from: string, to: string): string {
  return `${AUTOMATION}?${new URLSearchParams({ rule: "new", link: `${from}|${to}` }).toString()}#rules`;
}

/** New automation rule prefilled with one server (heartbeat overdue). */
export function newNodeRuleHref(nodeId: string): string {
  return `${AUTOMATION}?${new URLSearchParams({ rule: "new", node: nodeId }).toString()}#rules`;
}
export function nodeAlertsHref(nodeId: string, state: AlertState | "" = "open"): string {
  return alertsHref({ node: nodeId, state });
}

// ---- URL filters ----

function build(path: string, params: Record<string, string | undefined>, hash: string): string {
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) if (v) p.set(k, v);
  const s = p.toString();
  return `${path}${s ? `?${s}` : ""}#${hash}`;
}

const jobStates = new Set<string>(JOB_STATES.map((s) => s.value));

export function jobQueryOf(search: string): JobQuery & { job: string } {
  const p = new URLSearchParams(search);
  const state = p.get("state") ?? "";
  return { state: jobStates.has(state) ? (state as JobState) : "", type: p.get("type") ?? "", job: p.get("job") ?? "" };
}

export function jobsHref(q: JobQuery & { job?: string }): string {
  return build(OPERATIONS, { state: q.state, type: q.type, job: q.job }, "jobs");
}

export function auditQueryOf(search: string): AuditQuery {
  const p = new URLSearchParams(search);
  return { type: p.get("type") ?? "", subject_kind: p.get("subject_kind") ?? "", subject_id: p.get("subject_id") ?? "", user: p.get("user") ?? "" };
}

export function auditListHref(q: AuditQuery): string {
  return build(OPERATIONS, { type: q.type, subject_kind: q.subject_kind, subject_id: q.subject_id, user: q.user }, "audit");
}

export function alertQueryOf(search: string): AlertQuery & { alert: string } {
  const p = new URLSearchParams(search);
  const state = p.get("state");
  const source = p.get("source") ?? "";
  return {
    // Open alerts by default; "all" shows both states.
    state: state === null ? "open" : state === "open" || state === "resolved" ? state : "",
    node: p.get("node") ?? "",
    rule: p.get("rule") ?? "",
    source: (ALERT_SOURCES as string[]).includes(source) ? (source as AlertSource) : "",
    alert: p.get("alert") ?? "",
  };
}

export function alertsHref(q: AlertQuery & { alert?: string }): string {
  const state = q.state === undefined ? undefined : q.state === "" ? "all" : q.state === "open" ? undefined : q.state;
  return build(ALERTS, { state, node: q.node, rule: q.rule, source: q.source, alert: q.alert }, "alerts");
}

// ---- events ----

const opsEventText: Record<string, string> = {
  "job.queued": "Queued",
  "job.started": "Started",
  "job.succeeded": "Succeeded",
  "job.failed": "Failed",
  "job.retry_scheduled": "Retry scheduled",
  "job.retried": "Retried by an operator",
  "job.canceled": "Canceled",
  "automation.triggered": "Rule triggered",
  "automation.recovered": "Condition recovered",
  "automation.dry_run": "Dry run: would have acted",
  "automation.rate_limited": "Action rate limited",
  "automation.budget_exhausted": "Action budget used up",
  "automation.action_applied": "Automated action applied",
  "automation.action_failed": "Automated action failed",
  "automation.approval_requested": "Approval requested",
  "automation.approval_approved": "Approval granted",
  "automation.approval_rejected": "Approval rejected",
  "automation.approval_expired": "Approval expired",
  "automation.paused": "Automation paused",
  "automation.resumed": "Automation resumed",
  "alert.opened": "Alert opened",
  "alert.resolved": "Alert resolved",
  "alert.acknowledged": "Alert acknowledged",
  "notification.created": "Notification created",
  "notification.email_sent": "Email sent",
  "notification.email_failed": "Email failed",
};

function str(v: unknown): string {
  return typeof v === "string" ? v : typeof v === "number" || typeof v === "boolean" ? String(v) : "";
}

/** One-line description of any audit event. */
export function eventSummary(ev: EridianEvent): { title: string; detail: string; bad: boolean } {
  const base = describeEvent(ev);
  const d = (ev.data ?? {}) as Record<string, unknown>;
  let title = opsEventText[ev.type] ?? base.title;
  // Resource lifecycle events ("<kind>.created" etc.) read as "<Kind> created".
  const life = /^([a-z_]+)\.(created|updated|deleted)$/.exec(ev.type);
  if (title === ev.type && life && subjectText[life[1] ?? ""]) title = `${subjectText[life[1] ?? ""]} ${life[2]}`;
  else if (title === ev.type) {
    // Any other "<family>.<verb_phrase>" reads as "<Family> <verb phrase>".
    const [fam = "", ...rest] = ev.type.split(".");
    const words = rest.join(" ").replace(/_/g, " ");
    if (words) title = `${subjectText[fam] ?? fam.charAt(0).toUpperCase() + fam.slice(1).replace(/_/g, " ")} ${words}`;
  }
  const bits: string[] = base.detail ? [base.detail] : [];
  for (const k of ["error", "reason", "action", "detail", "state", "note"]) {
    const v = str(d[k]);
    if (v && !bits.some((b) => b.includes(v))) bits.push(k === "error" ? `error: ${v}` : v.replace(/_/g, " "));
  }
  const attempt = d.attempts ?? d.attempt;
  if (typeof attempt === "number" && attempt > 0) bits.push(`attempt ${attempt}`);
  const bad = /(_failed|\.failed|access\.denied|_rejected|_exhausted|rate_limited)$/.test(ev.type);
  return { title, detail: bits.join(" · "), bad };
}

export function actorLabel(ev: EridianEvent, userName?: (id: string) => string | undefined): string {
  if (ev.actor.kind === "system") return ev.actor.id && ev.actor.id !== "system" ? `system (${ev.actor.id})` : "system";
  if (ev.actor.kind === "node") return `server ${ev.actor.id}`;
  return userName?.(ev.actor.id) ?? ev.actor.id;
}

// ---- rule editor form ----

/** Editor state: numbers as strings so fields can be cleared while typing. */
export interface RuleForm {
  name: string;
  enabled: boolean;
  mode: Mode;
  condition: Condition;
  action: Action;
  target: "from" | "to";
  site_ids: string[];
  group_ids: string[];
  node_ids: string[];
  links: string[]; // "from|to"
  threshold_ms: string;
  threshold_seconds: string;
  consecutive: string;
  recovery: string;
  cooldown_seconds: string;
  budget: string;
  max_actions_per_hour: string;
  require_approval: boolean;
  delivery: Delivery;
  throttle_mbps: string; // MB/s (10^6 bytes), throttle only
  duration_seconds: string; // throttle and alternate_path only
}

/** Defaults match AutomationRuleSpec.Normalize (api/v1/ops.go). New rules start in dry run. */
export function emptyRuleForm(): RuleForm {
  return {
    name: "",
    enabled: true,
    mode: "dry_run",
    condition: "link_failing",
    action: "alert",
    target: "from",
    site_ids: [],
    group_ids: [],
    node_ids: [],
    links: [],
    threshold_ms: "500",
    threshold_seconds: "300",
    consecutive: "2",
    recovery: "2",
    cooldown_seconds: "300",
    budget: "3",
    max_actions_per_hour: "10",
    require_approval: false,
    delivery: "in_app",
    throttle_mbps: mbps(THROTTLE_DEFAULT),
    duration_seconds: String(ACTION_DURATION_DEFAULT),
  };
}

export function ruleFormOf(r: RuleSpec): RuleForm {
  return {
    name: r.name,
    enabled: r.enabled,
    mode: r.mode,
    condition: r.condition,
    action: r.action,
    target: r.target === "to" ? "to" : "from",
    site_ids: [...(r.scope.site_ids ?? [])],
    group_ids: [...(r.scope.group_ids ?? [])],
    node_ids: [...(r.scope.node_ids ?? [])],
    links: (r.scope.links ?? []).map((l) => `${l.from_node_id}|${l.to_node_id}`),
    threshold_ms: String(r.threshold_ms || 500),
    threshold_seconds: String(r.threshold_seconds || 300),
    consecutive: String(r.consecutive),
    recovery: String(r.recovery),
    cooldown_seconds: String(r.cooldown_seconds),
    budget: String(r.budget),
    max_actions_per_hour: String(r.max_actions_per_hour),
    require_approval: r.require_approval,
    delivery: r.delivery,
    throttle_mbps: mbps(r.throttle_bytes_per_second || THROTTLE_DEFAULT),
    duration_seconds: String(r.duration_seconds || ACTION_DURATION_DEFAULT),
  };
}

const bounds: Record<string, [number, number, string]> = {
  threshold_ms: [1, 60000, "Latency threshold"],
  threshold_seconds: [10, 86400, "Silence threshold"],
  consecutive: [1, 60, "Consecutive samples"],
  recovery: [1, 60, "Recovery samples"],
  cooldown_seconds: [5, 86400, "Cooldown"],
  budget: [1, 20, "Budget"],
  max_actions_per_hour: [1, 1000, "Actions per hour"],
  duration_seconds: [ACTION_DURATION_MIN, ACTION_DURATION_MAX, "Duration"],
};

/** Field → message for values the controller would refuse (it validates again). */
export function ruleFormErrors(f: RuleForm): Record<string, string> {
  const e: Record<string, string> = {};
  if (!f.name.trim()) e.name = "Give the rule a name.";
  else if (f.name.trim().length > 128) e.name = "At most 128 characters.";
  const check = (k: keyof RuleForm) => {
    const b = bounds[k as string];
    if (!b) return;
    const v = Number(f[k]);
    if (!Number.isInteger(v) || v < b[0] || v > b[1]) e[k as string] = `${b[2]} must be a whole number from ${b[0]} to ${b[1]}.`;
  };
  if (f.condition === "link_high_latency") check("threshold_ms");
  if (f.condition === "node_heartbeat_overdue") check("threshold_seconds");
  for (const k of ["consecutive", "recovery", "cooldown_seconds", "budget", "max_actions_per_hour"] as const) check(k);
  if (f.require_approval && f.action === "alert") e.require_approval = "Approval needs an action other than alert.";
  if (isPeerAction(f.action)) {
    if (!isLinkCondition(f.condition)) e.action = "This action runs on a link's receiving server: pick a link condition.";
    else if (f.target !== "to") e.target = "This action runs on the receiving server: act on the receiving server.";
  }
  if (isTimedAction(f.action)) check("duration_seconds");
  if (f.action === "throttle") {
    const v = Number(f.throttle_mbps);
    const b = Math.round(v * 1e6);
    if (f.throttle_mbps.trim() === "" || !Number.isFinite(v) || b < THROTTLE_MIN || b > THROTTLE_MAX)
      e.throttle_bytes_per_second = `Rate must be from ${mbps(THROTTLE_MIN)} to ${mbps(THROTTLE_MAX)} MB/s.`;
  }
  if (f.links.length && !isLinkCondition(f.condition)) e.links = "Specific links apply to link conditions only.";
  return e;
}

/** Request body for a valid form (fields that do not apply are left out). */
export function ruleSpecOf(f: RuleForm): RuleSpec {
  const link = isLinkCondition(f.condition);
  const scope: RuleSpec["scope"] = {};
  if (f.site_ids.length) scope.site_ids = f.site_ids;
  if (f.group_ids.length) scope.group_ids = f.group_ids;
  if (f.node_ids.length) scope.node_ids = f.node_ids;
  if (link && f.links.length)
    scope.links = f.links.map((k) => {
      const [from, to] = k.split("|");
      return { from_node_id: from ?? "", to_node_id: to ?? "" };
    });
  const spec: RuleSpec = {
    name: f.name.trim(),
    enabled: f.enabled,
    mode: f.mode,
    condition: f.condition,
    action: f.action,
    scope,
    consecutive: Number(f.consecutive),
    recovery: Number(f.recovery),
    cooldown_seconds: Number(f.cooldown_seconds),
    budget: Number(f.budget),
    max_actions_per_hour: Number(f.max_actions_per_hour),
    require_approval: f.action !== "alert" && f.require_approval,
    delivery: f.delivery,
  };
  if (link) spec.target = f.target;
  if (f.condition === "link_high_latency") spec.threshold_ms = Number(f.threshold_ms);
  if (f.condition === "node_heartbeat_overdue") spec.threshold_seconds = Number(f.threshold_seconds);
  if (f.action === "throttle") spec.throttle_bytes_per_second = Math.round(Number(f.throttle_mbps) * 1e6);
  if (isTimedAction(f.action)) spec.duration_seconds = Number(f.duration_seconds);
  return spec;
}

/** Plain-language rule summary for lists and the review line. */
export function ruleSummary(r: RuleSpec, scopeText: string): string {
  let cond = conditionLabel(r.condition);
  if (r.condition === "link_high_latency") cond = `Link latency ≥ ${r.threshold_ms ?? 500} ms`;
  if (r.condition === "node_heartbeat_overdue") cond = `No heartbeat for ${duration(r.threshold_seconds ?? 300)}`;
  const who = isLinkCondition(r.condition) ? `the ${r.target === "to" ? "receiving" : "sending"} server` : "the server";
  const span = r.duration_seconds ? ` for ${duration(r.duration_seconds)}` : "";
  const acts: Record<Action, string> = {
    alert: "alert",
    maintenance: `put ${who} into maintenance`,
    drain: `drain ${who}`,
    redial: "redial the link from the receiving server",
    alternate_path: `route the receiving server around the link${span}`,
    throttle: `throttle the link to ${mbps(r.throttle_bytes_per_second || THROTTLE_DEFAULT)} MB/s${span}`,
    rescan: `rescan ${who}'s shares`,
  };
  const act = acts[r.action] ?? r.action;
  return `${scopeText} · ${cond} for ${r.consecutive} samples → ${act}${r.require_approval ? " (after approval)" : ""}`;
}

/** What an ops.action job does (payload of internal/ops actionPayload), or null for other jobs. */
export interface ActionJobInfo {
  action: Action;
  node_id: string;
  peer_node_id?: string;
  rate_bytes_per_second?: number;
  duration_seconds?: number;
}

export function actionJobOf(job: { type: string; payload?: unknown }): ActionJobInfo | null {
  if (job.type !== "ops.action" || !job.payload || typeof job.payload !== "object") return null;
  const p = job.payload as Record<string, unknown>;
  if (typeof p.action !== "string" || typeof p.node_id !== "string") return null;
  const str = (v: unknown) => (typeof v === "string" && v ? v : undefined);
  const num = (v: unknown) => (typeof v === "number" && v > 0 ? v : undefined);
  return {
    action: p.action as Action,
    node_id: p.node_id,
    peer_node_id: str(p.peer_node_id),
    rate_bytes_per_second: num(p.rate_bytes_per_second),
    duration_seconds: num(p.duration_seconds),
  };
}
// ---- detail fields (job payloads and results) ----

const SCHEMA_ID = /^[a-z]+\.[a-z0-9_.]+\/v\d+$/;

function fieldLabel(path: string[]): string {
  const text = path.map((p) => p.replace(/_/g, " ")).join(" › ");
  return text.charAt(0).toUpperCase() + text.slice(1);
}

/**
 * A JSON document as label/value rows for display. Wire-format bookkeeping
 * (the "schema" key and schema identifiers) is left out; nested objects
 * flatten to "parent › child", lists of scalars join with commas.
 */
export function fieldRows(value: unknown, max = 60): { label: string; value: string }[] {
  const out: { label: string; value: string }[] = [];
  const walk = (v: unknown, path: string[]) => {
    if (out.length >= max || v === null || v === undefined || v === "") return;
    if (Array.isArray(v)) {
      if (v.every((x) => x === null || typeof x !== "object")) {
        if (v.length) out.push({ label: fieldLabel(path), value: v.map(String).join(", ") });
        return;
      }
      v.forEach((x, i) => walk(x, [...path, String(i + 1)]));
      return;
    }
    if (typeof v === "object") {
      for (const [k, x] of Object.entries(v as Record<string, unknown>)) {
        if (k === "schema") continue;
        walk(x, [...path, k]);
      }
      return;
    }
    const text = String(v);
    if (typeof v === "string" && SCHEMA_ID.test(text)) return;
    out.push({ label: path.length ? fieldLabel(path) : "Value", value: text });
  };
  walk(value, []);
  return out;
}

// ---- desired configuration (Operations summary) ----

/** A server's delivery state of the desired configuration, as the transport API reports it. */
export interface ConfigNode {
  state: "applied" | "pending" | "offline" | "failed";
  conn: string;
  applied_known: boolean;
}

/**
 * Servers behind the desired revision, split by whether a retry can reach
 * them now: ready = connected, unreachable = not connected; unknown counts
 * servers whose applied revision the controller has not been told.
 */
export function pendingSplit(nodes: readonly ConfigNode[]): { ready: number; unreachable: number; unknown: number } {
  let ready = 0;
  let unreachable = 0;
  let unknown = 0;
  for (const n of nodes) {
    if (!n.applied_known) unknown++;
    if (n.state === "applied") continue;
    if (n.conn === "online") ready++;
    else unreachable++;
  }
  return { ready, unreachable, unknown };
}
