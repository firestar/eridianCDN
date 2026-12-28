// Alerts section (card 38, v25 design): the signed-in user's notifications
// as compact rows, the alert list (one open alert per condition and target;
// repeats raise occurrences) with inline acknowledgement, and the settings
// cards: heartbeat thresholds, delivery channels and the user's own
// preferences. Filters live in the URL: ?node= from a server page, ?rule=
// from a rule, ?alert= opens one alert.

import { useEffect, useState, type FormEvent, type MouseEvent, type Ref } from "react";
import { can } from "../access";
import { api, type ApiError } from "../api/client";
import type { Session } from "../api/types";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import type { Section } from "../nav";
import { useNodeNames, type NodeNames } from "../network/NetworkPage";
import { navigate, useLocation } from "../router";
import { nodePath, usePoll, when } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import { Card, Dialog, EntryList, EntryRow, PageHeader, ReviewDialog, Segmented, StatusBadge, useToast, type ReviewChange } from "../ui";
import {
  ops,
  type Alert,
  type AlertPage,
  type AlertPreferences,
  type AlertState,
  type AutomationRule,
  type Delivery,
  type HeartbeatAlerts,
  type Inbox,
  type Notification,
  type OpsSettings,
  type Severity,
} from "./api";
import { zoneDnsHref } from "../delivery/serviceModel";
import {
  ALERTS,
  alertQueryOf,
  alertsHref,
  auditHref,
  AUTOMATION,
  builtinSource,
  conditionLabel,
  DELIVERIES,
  deliveryLabel,
  jobsHref,
  linkHref,
  nameserverAlertHref,
  subjectHref,
  zoneDnsAlertHref,
} from "./model";
import { Clip, Link, MoreButton, Notice, SubjectLink, Tabs, usePaged } from "./ui";
import { serviceLogHref } from "./model";

const tabs = [
  { id: "inbox", title: "Notifications" },
  { id: "alerts", title: "Alerts" },
  { id: "preferences", title: "Settings" },
] as const;

/** Tells the topbar unread counter to refresh after read marks. */
export const INBOX_CHANGED = "eridian:inbox-changed";
const inboxChanged = () => window.dispatchEvent(new Event(INBOX_CHANGED));

export function AlertsPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const names = useNodeNames();
  const tab = tabs.find((t) => t.id === loc.hash)?.id ?? (new URLSearchParams(loc.search).has("alert") ? "alerts" : "inbox");
  return (
    <>
      <PageHeader ref={headingRef} title={section.title} summary={section.summary} />
      <Tabs label="Alerts views" tabs={tabs} current={tab} hrefOf={(id) => `${ALERTS}#${id}`} />
      {tab === "inbox" ? <InboxView names={names} /> : null}
      {tab === "alerts" ? <AlertsView session={session} names={names} search={loc.search} /> : null}
      {tab === "preferences" ? <SettingsView session={session} /> : null}
    </>
  );
}

const sevTone = (s: Severity) => (s === "critical" ? "bad" : "warn");
const sevLabel = (s: Severity) => (s === "critical" ? "Critical" : "Warning");
const emailText: Record<Notification["email"], string> = {
  none: "",
  queued: "email queued",
  sent: "emailed",
  failed: "email failed",
  suppressed: "email suppressed (hourly limit)",
};
const kindText: Record<Notification["kind"], string> = {
  alert_opened: "Alert opened",
  alert_resolved: "Alert resolved",
  action_failed: "Action failed",
  approval_pending: "Approval needed",
};

// ---- notifications ----

function InboxView({ names }: { names: NodeNames }) {
  const [unread, setUnread] = useState(false);
  const paged = usePaged<Notification, Inbox>((before, signal) => ops.inbox(unread, before, signal), [unread]);
  usePoll(() => paged.reload(true), 30_000, !paged.cursor);
  const [busy, setBusy] = useState(false);
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [notice, setNotice] = useState("");
  const count = paged.first?.unread ?? 0;

  const mark = async (ids: string[] | "all") => {
    setBusy(true);
    setOpError(null);
    setNotice("");
    try {
      await ops.markRead(ids);
      setNotice(ids === "all" ? "Every notification marked read." : "Marked read.");
      paged.reload(true);
      inboxChanged();
    } catch (e) {
      setOpError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const open = (n: Notification, href: string) => {
    if (!n.read) void ops.markRead([n.id]).then(inboxChanged, () => undefined);
    navigate(href);
  };

  return (
    <Card
      title="Notifications"
      titleId="area-inbox"
      meta={paged.first ? (count ? `${count.toLocaleString()} unread` : "all read") : undefined}
      flush
      actions={
        <>
          <label className="check">
            <input type="checkbox" checked={unread} onChange={(e) => setUnread(e.target.checked)} />
            Unread only
          </label>
          <button type="button" disabled={busy || count === 0} onClick={() => void mark("all")}>
            Mark all read
          </button>
        </>
      }
    >
      {notice || opError || paged.error ? (
        <div className="ops-pad">
          <Notice text={notice} />
          <InlineError error={opError} />
          {paged.error ? <ErrorState error={paged.error} onRetry={() => paged.reload()} /> : null}
        </div>
      ) : null}
      {paged.loading ? <Loading label="Loading notifications" /> : null}
      {!paged.loading && !paged.error && !paged.items.length ? <Empty title={unread ? "Nothing unread" : "No notifications yet"}>Alerts, failed actions and approval requests appear here.</Empty> : null}
      {paged.items.length ? (
        <EntryList label="Notifications">
          {paged.items.map((n) => {
            const approval = n.kind === "approval_pending";
            const alertHref = n.alert_id ? alertsHref({ alert: n.alert_id, state: "" }) : "";
            // Zone alerts come from managed DNS records: their resource is the zone's DNS view.
            const zoneDns = !approval && n.alert_id && n.subject?.kind === "zone" ? zoneDnsHref(n.subject.id) : "";
            const subHref = approval ? `${AUTOMATION}#approvals` : zoneDns || (n.subject?.kind === "alert" ? "" : subjectHref(n.subject));
            const main = approval ? subHref : alertHref || subHref;
            const other = main === alertHref ? subHref : alertHref;
            const email = emailText[n.email];
            return (
              <EntryRow
                key={n.id}
                tone={n.read ? "muted" : sevTone(n.severity)}
                primary={
                  <span className={n.read ? undefined : "ops-unread"}>
                    {n.read ? null : <span className="visually-hidden">Unread: </span>}
                    {main ? (
                      <a href={main} onClick={(e) => clickThrough(e, () => open(n, main))}>
                        {n.title}
                      </a>
                    ) : (
                      n.title
                    )}
                  </span>
                }
                secondary={<Clip text={`${kindText[n.kind] ?? n.kind}${n.body ? ` · ${n.body}` : ""}${email ? ` · ${email}` : ""}`} />}
                meta={
                  <span className="ops-row-meta">
                    <StatusBadge tone={sevTone(n.severity)}>{sevLabel(n.severity)}</StatusBadge>
                    <time className="muted small" dateTime={n.created_at}>
                      {when(n.created_at)}
                    </time>
                  </span>
                }
                actions={
                  other || !n.read ? (
                    <>
                      {other ? (
                        <a href={other} onClick={(e) => clickThrough(e, () => open(n, other))}>
                          {other === alertHref ? "Open alert" : zoneDns ? "Open DNS records" : n.subject?.kind === "node" ? `Open ${names.name(n.subject.id)}` : "Open resource"}
                        </a>
                      ) : null}
                      {n.read ? null : (
                        <button type="button" disabled={busy} onClick={() => void mark([n.id])} aria-label={`Mark “${n.title}” read`}>
                          Mark read
                        </button>
                      )}
                    </>
                  ) : undefined
                }
              />
            );
          })}
        </EntryList>
      ) : null}
      {paged.cursor ? (
        <div className="ops-pad ops-more">
          <MoreButton paged={paged} label="notifications" />
        </div>
      ) : null}
    </Card>
  );
}

/** Plain left click → fn (client navigation); modified clicks keep browser behavior. */
function clickThrough(e: MouseEvent<HTMLAnchorElement>, fn: () => void) {
  if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  e.preventDefault();
  fn();
}

// ---- alerts ----

function AlertsView({ session, names, search }: { session: Session; names: NodeNames; search: string }) {
  const edit = can(session, "cluster.edit");
  const toast = useToast();
  const q = alertQueryOf(search);
  const paged = usePaged<Alert, AlertPage>((before, signal) => ops.alerts(q, before, signal), [q.state, q.node, q.rule, q.source]);
  usePoll(() => paged.reload(true), 30_000, !paged.cursor);
  const [rules, setRules] = useState<AutomationRule[]>([]);
  const [busy, setBusy] = useState("");
  const [opError, setOpError] = useState<ApiError | null>(null);
  useEffect(() => {
    const ctl = new AbortController();
    ops.rules(ctl.signal).then((r) => !ctl.signal.aborted && setRules(r.sort((a, b) => a.name.localeCompare(b.name))), () => undefined);
    return () => ctl.abort();
  }, []);
  const set = (patch: Partial<typeof q>) => navigate(alertsHref({ ...q, ...patch }), { replace: true });
  const counts = paged.first?.counts;
  const ruleName = (id: string) => rules.find((r) => r.id === id)?.name ?? id;
  const ruleOptions = [{ value: "", label: "Any rule" }, ...rules.map((r) => ({ value: r.id, label: r.name, hint: r.id }))];
  if (q.rule && !rules.some((r) => r.id === q.rule)) ruleOptions.push({ value: q.rule, label: q.rule, hint: "" });
  const nodeOptions = [{ value: "", label: "Any server" }, ...names.options];
  if (q.node && !names.options.some((o) => o.value === q.node)) nodeOptions.push({ value: q.node, label: q.node, hint: "" });
  const filtered = q.node || q.rule || q.source || q.state !== "open";
  const stateOptions: { value: AlertState | "all"; label: string }[] = [
    { value: "open", label: counts ? `Open ${counts.open.toLocaleString()}` : "Open" },
    { value: "resolved", label: counts ? `Resolved ${counts.resolved.toLocaleString()}` : "Resolved" },
    { value: "all", label: "All" },
  ];

  const acknowledge = async (a: Alert) => {
    setBusy(a.id);
    setOpError(null);
    try {
      await ops.acknowledge(a.id);
      toast({ tone: "good", title: "Alert acknowledged", detail: a.message });
      paged.reload(true);
    } catch (e) {
      setOpError(toApiError(e));
    } finally {
      setBusy("");
    }
  };

  return (
    <Card title="Alerts" titleId="area-alerts" flush>
      <p className="ops-note">One alert per condition and target; repeated detections count as occurrences instead of new alerts.</p>
      <div className="ops-pad">
        <div className="ops-scroll ops-seg-row">
          <Segmented label="Alert state" options={stateOptions} value={q.state || "all"} onChange={(v) => set({ state: v === "all" ? "" : v, alert: "" })} />
        </div>
        <div className="filters" role="search" aria-label="Filter alerts">
          <Field label="Source">
            {(p) => (
              <select {...p} value={q.source ?? ""} onChange={(e) => set({ source: e.target.value as typeof q.source, alert: "" })}>
                <option value="">Any source</option>
                <option value="heartbeat">Heartbeat overdue (built-in)</option>
                <option value="zone_dns">Zone DNS records (built-in)</option>
                <option value="access_log">Access logs (built-in)</option>
                <option value="geoip">IP geolocation database (built-in)</option>
                <option value="dns">DNS hosting (built-in)</option>
                <option value="rule">Automation rule</option>
              </select>
            )}
          </Field>
          <Field label="Server">
            {(p) => <Combobox id={p.id} value={q.node ?? ""} options={nodeOptions} placeholder="Search servers" onChange={(v) => set({ node: v, alert: "" })} />}
          </Field>
          <Field label="Rule">
            {(p) => <Combobox id={p.id} value={q.rule ?? ""} options={ruleOptions} placeholder="Search rules" onChange={(v) => set({ rule: v, alert: "" })} />}
          </Field>
          {filtered ? (
            <div className="filters-end">
              <button type="button" onClick={() => navigate(`${ALERTS}#alerts`, { replace: true })}>
                Clear filters
              </button>
            </div>
          ) : null}
        </div>
        <InlineError error={opError} />
        {paged.error ? <ErrorState error={paged.error} onRetry={() => paged.reload()} /> : null}
      </div>
      {paged.loading ? <Loading label="Loading alerts" /> : null}
      {!paged.loading && !paged.error && !paged.items.length ? <Empty title={q.state === "open" ? "No open alerts" : "No alerts match these filters"} /> : null}
      {paged.items.length ? (
        <EntryList label="Alerts, newest first">
          {paged.items.map((a) => (
            <EntryRow
              key={a.id}
              tone={a.state === "resolved" ? "good" : sevTone(a.severity)}
              primary={a.from_node_id && a.to_node_id ? `${names.name(a.from_node_id)} → ${names.name(a.to_node_id)}` : a.subject.kind === "node" ? names.name(a.subject.id) : a.message}
              to={alertsHref({ ...q, alert: a.id })}
              secondary={
                <>
                  {conditionLabel(a.condition)} · {a.message} · {a.source === "rule" && a.rule_id ? <Link to={`${AUTOMATION}?rule=${encodeURIComponent(a.rule_id)}#rules`}>{ruleName(a.rule_id)}</Link> : builtinSource(a.source)} · last
                  seen {when(a.last_seen_at)}
                  {a.occurrences > 1 ? ` · ${a.occurrences.toLocaleString()} occurrences` : ""}
                </>
              }
              meta={
                <span className="ops-row-meta">
                  <StatusBadge tone={sevTone(a.severity)}>{sevLabel(a.severity)}</StatusBadge>
                  {a.state === "resolved" ? <StatusBadge tone="good">Resolved</StatusBadge> : null}
                  {a.acknowledged_at ? <StatusBadge>Acknowledged</StatusBadge> : null}
                  {a.dry_run ? <StatusBadge>Dry run</StatusBadge> : null}
                </span>
              }
              actions={
                zoneDnsAlertHref(a) || nameserverAlertHref(a) || (edit && a.state === "open" && !a.acknowledged_at) ? (
                  <>
                    {zoneDnsAlertHref(a) ? <Link to={zoneDnsAlertHref(a)}>DNS records</Link> : null}
                    {nameserverAlertHref(a) ? <Link to={nameserverAlertHref(a)}>Nameserver names</Link> : null}
                    {edit && a.state === "open" && !a.acknowledged_at ? (
                      <button type="button" disabled={!!busy} aria-label={`Acknowledge alert: ${a.message}`} onClick={() => void acknowledge(a)}>
                        Acknowledge
                      </button>
                    ) : null}
                  </>
                ) : undefined
              }
            />
          ))}
        </EntryList>
      ) : null}
      {paged.cursor ? (
        <div className="ops-pad ops-more">
          <MoreButton paged={paged} label="alerts" />
        </div>
      ) : null}
      {q.alert ? <AlertDetail id={q.alert} session={session} names={names} ruleName={ruleName} onChanged={() => paged.reload(true)} onClose={() => set({ alert: "" })} /> : null}
    </Card>
  );
}

function Affects({ a, names }: { a: Alert; names: NodeNames }) {
  if (a.from_node_id && a.to_node_id)
    return (
      <Link to={linkHref(a.from_node_id, a.to_node_id)}>
        {names.name(a.from_node_id)} → {names.name(a.to_node_id)}
      </Link>
    );
  if (a.subject.kind === "node") return <Link to={nodePath(a.subject.id)}>{names.name(a.subject.id)}</Link>;
  if (zoneDnsAlertHref(a)) return <Link to={zoneDnsAlertHref(a)}>Zone DNS records</Link>;
  return <SubjectLink subject={a.subject} />;
}

function AlertDetail({
  id,
  session,
  names,
  ruleName,
  onChanged,
  onClose,
}: {
  id: string;
  session: Session;
  names: NodeNames;
  ruleName: (id: string) => string;
  onChanged: () => void;
  onClose: () => void;
}) {
  const edit = can(session, "cluster.edit");
  const audit = can(session, "audit.read");
  const [a, setA] = useState<Alert | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    const ctl = new AbortController();
    ops.alert(id, ctl.signal).then(
      (x) => {
        if (ctl.signal.aborted) return;
        setA(x);
        setError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [id, nonce]);
  const ack = async () => {
    setBusy(true);
    setOpError(null);
    try {
      setA(await ops.acknowledge(id));
      onChanged();
    } catch (e) {
      setOpError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const nodeId = a ? (a.subject.kind === "node" ? a.subject.id : a.from_node_id) : "";
  return (
    <Dialog
      open
      title={a ? conditionLabel(a.condition) : "Alert"}
      onClose={onClose}
      dismissible={!busy}
      footer={
        <>
          <button type="button" onClick={onClose} disabled={busy}>
            Close
          </button>
          {a && edit && a.state === "open" && !a.acknowledged_at ? (
            <button type="button" className="primary" disabled={busy} onClick={() => void ack()}>
              Acknowledge
            </button>
          ) : null}
        </>
      }
    >
      {error ? <ErrorState error={error} onRetry={() => setNonce((n) => n + 1)} /> : null}
      {!a && !error ? <Loading label="Loading alert" /> : null}
      {a ? (
        <div className="stack">
          <p>{a.message}</p>
          <div className="badges">
            <StatusBadge tone={sevTone(a.severity)}>{sevLabel(a.severity)}</StatusBadge>
            <StatusBadge tone={a.state === "open" ? "bad" : "good"}>{a.state === "open" ? "Open" : "Resolved"}</StatusBadge>
            {a.dry_run ? <StatusBadge>Dry run: no action taken</StatusBadge> : null}
            {a.acknowledged_at ? (
              <span className="muted small">
                acknowledged by {a.acknowledged_by === session.user.id ? "you" : a.acknowledged_by} {when(a.acknowledged_at)}
              </span>
            ) : null}
          </div>
          <dl className="kv">
            <div>
              <dt>Affects</dt>
              <dd>
                <Affects a={a} names={names} />
              </dd>
            </div>
            <div>
              <dt>Source</dt>
              <dd>
                {a.source === "rule" && a.rule_id ? (
                  <Link to={`${AUTOMATION}?rule=${encodeURIComponent(a.rule_id)}#rules`}>{ruleName(a.rule_id)}</Link>
                ) : a.source === "zone_dns" ? (
                  "Built-in zone DNS records alert"
                ) : a.source === "dns" ? (
                  "Built-in DNS hosting alert (hosted domains and their nameservers)"
                ) : a.source === "geoip" ? (
                  <>
                    Built-in IP geolocation database alert. <Link to="/zones#zones">Open Zones</Link> to see the database and refresh it.
                  </>
                ) : a.source === "access_log" ? (
                  <>
                    Built-in access log alert: this server could not write every line (full queue, write error or full disk).
                    {nodeId ? <AccessLogLinks nodeId={nodeId} /> : null}
                  </>
                ) : (
                  "Built-in heartbeat alert"
                )}
              </dd>
            </div>
            <div>
              <dt>Opened</dt>
              <dd>{when(a.opened_at)}</dd>
            </div>
            <div>
              <dt>Last seen</dt>
              <dd>
                {when(a.last_seen_at)} · {a.occurrences} occurrence{a.occurrences === 1 ? "" : "s"}
              </dd>
            </div>
            {a.resolved_at ? (
              <div>
                <dt>Resolved</dt>
                <dd>{when(a.resolved_at)}</dd>
              </div>
            ) : null}
            <div>
              <dt>Actions taken</dt>
              <dd>{a.actions}</dd>
            </div>
          </dl>
          <InlineError error={opError} />
          <div className="actions">
            {nodeId ? <Link to={nodePath(nodeId)}>Open server</Link> : null}
            {a.from_node_id && a.to_node_id ? <Link to={linkHref(a.from_node_id, a.to_node_id)}>Open link in Network</Link> : null}
            {zoneDnsAlertHref(a) ? <Link to={zoneDnsAlertHref(a)}>Open DNS records</Link> : null}
            {nameserverAlertHref(a) ? <Link to={nameserverAlertHref(a)}>Open nameserver names</Link> : null}
            {audit ? <Link to={auditHref("alert", a.id)}>Alert history</Link> : null}
          </div>
        </div>
      ) : null}
    </Dialog>
  );
}

// ---- settings: thresholds, channels, your preferences ----

function SettingsView({ session }: { session: Session }) {
  return (
    <div className="stack wide">
      {can(session, "cluster.read") ? <ClusterAlertSettings session={session} /> : null}
      <PreferencesCard session={session} />
    </div>
  );
}

/** Cluster-wide heartbeat thresholds and delivery channels (ops settings; changes need cluster.edit). */
function ClusterAlertSettings({ session }: { session: Session }) {
  const edit = can(session, "cluster.edit");
  const toast = useToast();
  const [cur, setCur] = useState<OpsSettings | null>(null);
  const [hb, setHb] = useState<HeartbeatAlerts | null>(null);
  const [emails, setEmails] = useState("");
  const [error, setError] = useState<ApiError | null>(null);
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const [review, setReview] = useState<"" | "heartbeat" | "channels">("");
  const [notice, setNotice] = useState("");
  const [testJob, setTestJob] = useState("");
  const [nonce, setNonce] = useState(0);
  const adopt = (s: OpsSettings) => {
    setCur(s);
    setHb(s.heartbeat);
    setEmails(String(s.max_emails_per_hour));
  };
  useEffect(() => {
    const ctl = new AbortController();
    ops.settings(ctl.signal).then(
      (s) => {
        if (ctl.signal.aborted) return;
        adopt(s);
        setError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [nonce]);

  if (error) return error.status === 403 ? null : <ErrorState error={error} onRetry={() => setNonce((n) => n + 1)} />;
  if (!cur || !hb) return <Loading label="Loading alert settings" />;

  const intIn = (v: number, lo: number, hi: number) => Number.isInteger(v) && v >= lo && v <= hi;
  const overdueOk = intIn(hb.overdue_seconds, 10, 3600);
  const emailsN = emails.trim() === "" ? NaN : Number(emails);
  const emailsOk = intIn(emailsN, 1, 10000);
  const onOff = (b: boolean) => (b ? "On" : "Off");
  const hbChanges: ReviewChange[] = [];
  if (hb.enabled !== cur.heartbeat.enabled) hbChanges.push({ label: "Alert on overdue heartbeats", before: onOff(cur.heartbeat.enabled), after: onOff(hb.enabled) });
  if (hb.delivery !== cur.heartbeat.delivery) hbChanges.push({ label: "Delivery", before: deliveryLabel(cur.heartbeat.delivery), after: deliveryLabel(hb.delivery) });
  if (hb.overdue_seconds !== cur.heartbeat.overdue_seconds) hbChanges.push({ label: "Heartbeat overdue", before: `${cur.heartbeat.overdue_seconds} s`, after: `${hb.overdue_seconds} s` });
  if (hb.include_maintenance !== cur.heartbeat.include_maintenance)
    hbChanges.push({ label: "Servers in maintenance", before: cur.heartbeat.include_maintenance ? "Included" : "Excluded", after: hb.include_maintenance ? "Included" : "Excluded" });
  const emailsDirty = emailsN !== cur.max_emails_per_hour;

  const save = async (next: OpsSettings, done: string) => {
    setBusy(true);
    setOpError(null);
    setNotice("");
    try {
      adopt(await ops.putSettings(next));
      setReview("");
      setNotice(done);
      toast({ tone: "good", title: done });
    } catch (x) {
      const ae = toApiError(x);
      setOpError(ae);
      if (ae.code === "revision_mismatch") setNonce((n) => n + 1);
    } finally {
      setBusy(false);
    }
  };
  const test = async () => {
    setBusy(true);
    setOpError(null);
    setNotice("");
    try {
      const j = await ops.testEmail();
      setTestJob(j.id);
      setNotice("Test email queued to your address.");
      toast({ tone: "good", title: "Test email queued", detail: session.user.email });
    } catch (x) {
      setOpError(toApiError(x));
    } finally {
      setBusy(false);
    }
  };
  const openReview = (what: "heartbeat" | "channels") => (e: FormEvent) => {
    e.preventDefault();
    setOpError(null);
    setReview(what);
  };
  const dialogError = review && opError ? `${opError.message}${opError.code === "revision_mismatch" ? " The latest settings were reloaded; review again." : ""}` : undefined;

  return (
    <>
      <Notice text={notice} />
      <InlineError error={review ? null : opError} />
      <div className="ops-grid">
        <Card title="Heartbeat alerts" titleId="area-thresholds" meta="Threshold">
          <form onSubmit={openReview("heartbeat")} noValidate>
            <fieldset className="ops-knobs ops-knobs-2" disabled={!edit}>
              <legend className="visually-hidden">Heartbeat alert settings</legend>
              <Field label="Delivery" error={opError?.field === "heartbeat.delivery" ? opError.message : undefined}>
                {(p) => (
                  <select {...p} value={hb.delivery} disabled={!hb.enabled} onChange={(e) => setHb({ ...hb, delivery: e.target.value as Delivery })}>
                    {DELIVERIES.map((d) => (
                      <option key={d.value} value={d.value}>
                        {d.label}
                      </option>
                    ))}
                  </select>
                )}
              </Field>
              <Field label="Heartbeat overdue (seconds)" error={overdueOk ? (opError?.field === "heartbeat.overdue_seconds" ? opError.message : undefined) : "From 10 to 3600 seconds."}>
                {(p) => (
                  <input
                    {...p}
                    type="number"
                    inputMode="numeric"
                    min={10}
                    max={3600}
                    step={1}
                    value={Number.isNaN(hb.overdue_seconds) ? "" : hb.overdue_seconds}
                    onChange={(e) => setHb({ ...hb, overdue_seconds: e.target.value === "" ? NaN : Number(e.target.value) })}
                  />
                )}
              </Field>
            </fieldset>
            <fieldset className="ops-knobs ops-knobs-2 ops-check-row" disabled={!edit}>
              <legend className="visually-hidden">Heartbeat alert options</legend>
              <label className="check">
                <input type="checkbox" checked={hb.enabled} onChange={(e) => setHb({ ...hb, enabled: e.target.checked })} />
                Alert on overdue heartbeats
              </label>
              <label className="check">
                <input type="checkbox" checked={hb.include_maintenance} disabled={!hb.enabled} onChange={(e) => setHb({ ...hb, include_maintenance: e.target.checked })} />
                Include servers in maintenance
              </label>
            </fieldset>
            <div className="ops-form-foot">
              {edit ? (
                <button type="submit" className="primary" disabled={busy || !hbChanges.length || !overdueOk}>
                  Update alerts
                </button>
              ) : (
                <span className="muted small">Changing thresholds needs the cluster edit permission.</span>
              )}
              {edit && hbChanges.length ? (
                <button type="button" disabled={busy} onClick={() => setHb(cur.heartbeat)}>
                  Discard
                </button>
              ) : null}
            </div>
          </form>
        </Card>

        <Card title="Channels" titleId="area-channels" meta="Where alerts are delivered">
          <dl className="ops-facts">
            <dt>Console inbox</dt>
            <dd>
              <StatusBadge tone="good">Always on</StatusBadge>
            </dd>
            <dt>Email (SMTP)</dt>
            <dd>{cur.email_configured ? <StatusBadge tone="good">Configured</StatusBadge> : <StatusBadge tone="warn">Not configured</StatusBadge>}</dd>
          </dl>
          {cur.email_configured ? null : (
            <p className="muted small">
              Email is off until an administrator sets the mail server in <Link to="/settings/smtp">Settings &rsaquo; Email (SMTP)</Link>; it applies at once, no restart. A test email can be sent from there. Until then notifications stay in the console inbox.
            </p>
          )}
          <form onSubmit={openReview("channels")} noValidate>
            <div className="ops-form-foot">
              <Field label="Emails per hour" error={emailsOk ? (opError?.field === "max_emails_per_hour" ? opError.message : undefined) : "From 1 to 10000."}>
                {(p) => <input {...p} type="number" inputMode="numeric" min={1} max={10000} step={1} value={emails} disabled={!edit} onChange={(e) => setEmails(e.target.value)} />}
              </Field>
            </div>
            {edit ? (
              <div className="ops-form-foot">
                <button type="submit" className="primary" disabled={busy || !emailsDirty || !emailsOk}>
                  Update limit
                </button>
                <button type="button" disabled={busy || !cur.email_configured} onClick={() => void test()} title={cur.email_configured ? undefined : "SMTP is not configured"}>
                  Send test email
                </button>
                {testJob ? <Link to={jobsHref({ job: testJob })}>View test email job</Link> : null}
              </div>
            ) : null}
          </form>
        </Card>
      </div>

      <ReviewDialog
        open={review === "heartbeat"}
        title="Update alerts"
        changes={hbChanges}
        impact="Applies to every approved server. A server that stops sending heartbeats opens one alert, resolved when heartbeats resume."
        confirmLabel="Update alerts"
        busy={busy}
        error={dialogError}
        onConfirm={() => void save({ ...cur, heartbeat: hb }, "Heartbeat alerts updated.")}
        onClose={() => setReview("")}
      />
      <ReviewDialog
        open={review === "channels"}
        title="Update email limit"
        changes={[{ label: "Emails per hour", before: cur.max_emails_per_hour.toLocaleString(), after: emailsOk ? emailsN.toLocaleString() : emails }]}
        impact="Beyond this many emails in an hour, notifications stay in the console inbox only."
        confirmLabel="Update limit"
        busy={busy}
        error={dialogError}
        onConfirm={() => void save({ ...cur, max_emails_per_hour: emailsN }, "Email limit updated.")}
        onClose={() => setReview("")}
      />
    </>
  );
}

function PreferencesCard({ session }: { session: Session }) {
  const [p, setP] = useState<AlertPreferences | null>(null);
  const [email, setEmail] = useState(false);
  const [min, setMin] = useState<Severity>("warning");
  const [configured, setConfigured] = useState<boolean | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState("");
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    const ctl = new AbortController();
    ops.preferences(ctl.signal).then(
      (x) => {
        if (ctl.signal.aborted) return;
        setP(x);
        setEmail(x.email);
        setMin(x.min_severity);
        setError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    ops.settings(ctl.signal).then(
      (s) => !ctl.signal.aborted && setConfigured(s.email_configured),
      () => undefined,
    );
    return () => ctl.abort();
  }, [nonce]);
  const save = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setOpError(null);
    setNotice("");
    try {
      const x = await ops.setPreferences({ email, min_severity: min });
      setP(x);
      setNotice("Preferences saved.");
    } catch (er) {
      setOpError(toApiError(er));
    } finally {
      setBusy(false);
    }
  };
  if (error) return <ErrorState error={error} onRetry={() => setNonce((n) => n + 1)} />;
  if (!p) return <Loading label="Loading preferences" />;
  const dirty = email !== p.email || min !== p.min_severity;
  return (
    <Card title="Your alert preferences" titleId="area-preferences">
      <p className="muted ops-summary">
        These apply to you ({session.user.email}) only. Every alert reaches your console inbox; email is sent for rules and heartbeat alerts whose delivery includes email.
      </p>
      {configured === false ? <p className="notice">Email is not configured on this controller yet; nothing will be emailed until it is.</p> : null}
      <form onSubmit={save} noValidate>
        <div className="ops-knobs ops-knobs-2">
          <div className="field">
            <span className="label-like">Email</span>
            <label className="check">
              <input type="checkbox" checked={email} onChange={(e) => setEmail(e.target.checked)} />
              Email me alerts
            </label>
          </div>
          <Field label="Lowest severity emailed">
            {(fp) => (
              <select {...fp} value={min} disabled={!email} onChange={(e) => setMin(e.target.value as Severity)}>
                <option value="warning">Warning and critical</option>
                <option value="critical">Critical only</option>
              </select>
            )}
          </Field>
        </div>
        <Notice text={notice} />
        <InlineError error={opError} />
        <div className="ops-form-foot">
          <button type="submit" className="primary" disabled={busy || !dirty}>
            {busy ? "Saving…" : "Save preferences"}
          </button>
          {p.updated_at ? <span className="muted small">Last changed {when(p.updated_at)}</span> : null}
        </div>
      </form>
    </Card>
  );
}

/** The access logs an access_log alert is about: the alert names the server, so each of its services is offered. */
function AccessLogLinks({ nodeId }: { nodeId: string }) {
  const [list, setList] = useState<{ service_id: string; service_name: string }[] | null>(null);
  useEffect(() => {
    const ctl = new AbortController();
    api.nodeServices(nodeId, ctl.signal).then(
      (l) => !ctl.signal.aborted && setList(l),
      () => !ctl.signal.aborted && setList([]),
    );
    return () => ctl.abort();
  }, [nodeId]);
  if (!list?.length) return null;
  return (
    <ul className="eg-files" aria-label="Access logs of the services on this server">
      {list.slice(0, 20).map((s) => (
        <li key={s.service_id}>
          <Link to={serviceLogHref(s.service_id)}>Access log of {s.service_name}</Link>
        </li>
      ))}
    </ul>
  );
}