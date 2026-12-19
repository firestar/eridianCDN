// Alerts section (card 38): the signed-in user's notification inbox, the
// alert list (one open alert per condition and target; repeats raise
// occurrences) with acknowledgement, and the user's own alert preferences.
// Filters live in the URL: ?node= from a server page, ?rule= from a rule,
// ?alert= opens one alert.

import { useEffect, useState, type FormEvent, type MouseEvent, type Ref } from "react";
import { can } from "../access";
import type { ApiError } from "../api/client";
import type { Session } from "../api/types";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import type { Section } from "../nav";
import { useNodeNames, type NodeNames } from "../network/NetworkPage";
import { PageHeading } from "../pages";
import { navigate, useLocation } from "../router";
import { nodePath, usePoll, when } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import { ops, type Alert, type AlertPage, type AlertPreferences, type AutomationRule, type Inbox, type Notification, type Severity } from "./api";
import { ALERTS, alertQueryOf, alertsHref, auditHref, AUTOMATION, conditionLabel, linkHref, subjectHref } from "./model";
import { Badge, Link, MoreButton, Notice, SubjectLink, Tabs, usePaged } from "./ui";

const tabs = [
  { id: "inbox", title: "Inbox" },
  { id: "alerts", title: "Alerts" },
  { id: "preferences", title: "Preferences" },
] as const;

/** Tells the topbar unread counter to refresh after read marks. */
export const INBOX_CHANGED = "meridian:inbox-changed";
const inboxChanged = () => window.dispatchEvent(new Event(INBOX_CHANGED));

export function AlertsPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const names = useNodeNames();
  const tab = tabs.find((t) => t.id === loc.hash)?.id ?? (new URLSearchParams(loc.search).has("alert") ? "alerts" : "inbox");
  return (
    <>
      <PageHeading ref={headingRef} title={section.title} summary={section.summary} />
      <Tabs label="Alerts views" tabs={tabs} current={tab} hrefOf={(id) => `${ALERTS}#${id}`} />
      {tab === "inbox" ? <InboxView names={names} /> : null}
      {tab === "alerts" ? <AlertsView session={session} names={names} search={loc.search} /> : null}
      {tab === "preferences" ? <PreferencesView session={session} /> : null}
    </>
  );
}

const sevTone = (s: Severity) => (s === "critical" ? "bad" : "warn");
const emailText: Record<Notification["email"], string> = {
  none: "",
  queued: "email queued",
  sent: "emailed",
  failed: "email failed",
  suppressed: "email suppressed (hourly limit)",
};

// ---- inbox ----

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
    <div className="stack wide">
      <section className="panel" aria-labelledby="area-inbox">
        <div className="row-between">
          <h2 id="area-inbox" tabIndex={-1}>
            Notification inbox
          </h2>
          <div className="toolbar">
            <label className="check">
              <input type="checkbox" checked={unread} onChange={(e) => setUnread(e.target.checked)} />
              Unread only
            </label>
            <button type="button" disabled={busy || count === 0} onClick={() => void mark("all")}>
              Mark all read
            </button>
          </div>
        </div>
        <p className="muted" role="status">
          {paged.first ? (count ? `${count} unread` : "No unread notifications.") : null}
        </p>
        <Notice text={notice} />
        <InlineError error={opError} />
        {paged.error ? <ErrorState error={paged.error} onRetry={() => paged.reload()} /> : null}
        {paged.loading ? <Loading label="Loading notifications" /> : null}
        {!paged.loading && !paged.error && !paged.items.length ? <Empty title={unread ? "Nothing unread" : "No notifications yet"}>Alerts, failed actions and approval requests appear here.</Empty> : null}
        {paged.items.length ? (
          <ul className="jobs inbox" aria-label="Notifications">
            {paged.items.map((n) => {
              const alertHref = n.alert_id ? alertsHref({ alert: n.alert_id, state: "" }) : "";
              const subHref = n.kind === "approval_pending" ? `${AUTOMATION}#approvals` : subjectHref(n.subject);
              return (
                <li key={n.id} className={`job${n.read ? "" : " unread"}`}>
                  <div className="row-between">
                    <p>
                      {n.read ? null : <span className="visually-hidden">Unread: </span>}
                      <strong>{n.title}</strong> <Badge tone={sevTone(n.severity)}>{n.severity}</Badge>
                    </p>
                    <time className="muted small" dateTime={n.created_at}>
                      {when(n.created_at)}
                    </time>
                  </div>
                  {n.body ? <p className="small break">{n.body}</p> : null}
                  <div className="actions small">
                    {alertHref ? (
                      <a href={alertHref} onClick={(e) => clickThrough(e, () => open(n, alertHref))}>
                        Open alert
                      </a>
                    ) : null}
                    {subHref && n.subject?.kind !== "alert" ? (
                      <a href={subHref} onClick={(e) => clickThrough(e, () => open(n, subHref))}>
                        {n.kind === "approval_pending" ? "Review approval" : n.subject?.kind === "node" ? `Open ${names.name(n.subject.id)}` : "Open affected resource"}
                      </a>
                    ) : null}
                    {emailText[n.email] ? <span className={n.email === "failed" ? "bad-text" : "muted"}>{emailText[n.email]}</span> : null}
                    {n.read ? null : (
                      <button type="button" className="small-btn" disabled={busy} onClick={() => void mark([n.id])} aria-label={`Mark “${n.title}” read`}>
                        Mark read
                      </button>
                    )}
                  </div>
                </li>
              );
            })}
          </ul>
        ) : null}
        <MoreButton paged={paged} label="notifications" />
      </section>
    </div>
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
  const q = alertQueryOf(search);
  const paged = usePaged<Alert, AlertPage>((before, signal) => ops.alerts(q, before, signal), [q.state, q.node, q.rule, q.source]);
  usePoll(() => paged.reload(true), 30_000, !paged.cursor);
  const [rules, setRules] = useState<AutomationRule[]>([]);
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

  return (
    <div className="stack wide">
      <section className="panel" aria-labelledby="area-alerts">
        <h2 id="area-alerts" tabIndex={-1}>
          Alerts
        </h2>
        <p className="muted">One alert per condition and target; repeated detections count as occurrences instead of new alerts.</p>
        {counts ? (
          <dl className="stats" aria-label="Alerts by state">
            <div>
              <dt>Open</dt>
              <dd>
                <button type="button" className="link" aria-pressed={q.state === "open"} onClick={() => set({ state: "open", alert: "" })} aria-label={`${counts.open} open alerts, show`}>
                  {counts.open}
                </button>
              </dd>
            </div>
            <div>
              <dt>Resolved</dt>
              <dd>
                <button type="button" className="link" aria-pressed={q.state === "resolved"} onClick={() => set({ state: "resolved", alert: "" })} aria-label={`${counts.resolved} resolved alerts, show`}>
                  {counts.resolved}
                </button>
              </dd>
            </div>
          </dl>
        ) : null}
        <div className="filters" role="search" aria-label="Filter alerts">
          <Field label="State">
            {(p) => (
              <select {...p} value={q.state ?? ""} onChange={(e) => set({ state: e.target.value as typeof q.state, alert: "" })}>
                <option value="open">Open</option>
                <option value="resolved">Resolved</option>
                <option value="">All</option>
              </select>
            )}
          </Field>
          <Field label="Source">
            {(p) => (
              <select {...p} value={q.source ?? ""} onChange={(e) => set({ source: e.target.value as typeof q.source, alert: "" })}>
                <option value="">Any source</option>
                <option value="heartbeat">Heartbeat overdue (built-in)</option>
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
        {q.alert ? <AlertDetail id={q.alert} session={session} names={names} ruleName={ruleName} onChanged={() => paged.reload(true)} onClose={() => set({ alert: "" })} /> : null}
        {paged.error ? <ErrorState error={paged.error} onRetry={() => paged.reload()} /> : null}
        {paged.loading ? <Loading label="Loading alerts" /> : null}
        {!paged.loading && !paged.error && !paged.items.length ? <Empty title={q.state === "open" ? "No open alerts" : "No alerts match these filters"} /> : null}
        {paged.items.length ? (
          <div className="table-wrap">
            <table className="table">
              <caption className="visually-hidden">Alerts, newest first</caption>
              <thead>
                <tr>
                  <th scope="col">Alert</th>
                  <th scope="col">Affects</th>
                  <th scope="col">Source</th>
                  <th scope="col">State</th>
                  <th scope="col">Last seen</th>
                </tr>
              </thead>
              <tbody>
                {paged.items.map((a) => (
                  <tr key={a.id} aria-selected={q.alert === a.id || undefined}>
                    <td className="break">
                      <Badge tone={sevTone(a.severity)}>{a.severity}</Badge>{" "}
                      <Link to={alertsHref({ ...q, alert: a.id })} label={`${a.message}, details`}>
                        {a.message}
                      </Link>
                      {a.dry_run ? (
                        <>
                          {" "}
                          <Badge tone="muted">dry run</Badge>
                        </>
                      ) : null}
                    </td>
                    <td>
                      <Affects a={a} names={names} />
                    </td>
                    <td className="small">{a.source === "rule" && a.rule_id ? <Link to={`${AUTOMATION}?rule=${encodeURIComponent(a.rule_id)}#rules`}>{ruleName(a.rule_id)}</Link> : "Heartbeat"}</td>
                    <td>
                      <Badge tone={a.state === "open" ? "bad" : "good"}>{a.state}</Badge>
                      {a.acknowledged_at ? <span className="muted small"> · acknowledged</span> : null}
                    </td>
                    <td className="nowrap small">
                      {when(a.last_seen_at)}
                      {a.occurrences > 1 ? <div className="muted">{a.occurrences} occurrences</div> : null}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : null}
        <MoreButton paged={paged} label="alerts" />
      </section>
    </div>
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
    <section className="panel" aria-labelledby="alert-detail-h">
      <div className="row-between">
        <h3 id="alert-detail-h">{a ? `${conditionLabel(a.condition)}: ${a.message}` : `Alert ${id}`}</h3>
        <button type="button" className="ghost" onClick={onClose}>
          Close details
        </button>
      </div>
      {error ? <ErrorState error={error} onRetry={() => setNonce((n) => n + 1)} /> : null}
      {!a && !error ? <Loading label="Loading alert" /> : null}
      {a ? (
        <div className="stack">
          <div className="badges">
            <Badge tone={sevTone(a.severity)}>{a.severity}</Badge>
            <Badge tone={a.state === "open" ? "bad" : "good"}>{a.state}</Badge>
            {a.dry_run ? <Badge tone="muted">dry run: no action taken</Badge> : null}
            {a.acknowledged_at ? (
              <span className="muted small">
                acknowledged by {a.acknowledged_by === session.user.id ? "you" : a.acknowledged_by} {when(a.acknowledged_at)}
              </span>
            ) : null}
          </div>
          <dl className="kv">
            <div>
              <dt>Condition</dt>
              <dd>{conditionLabel(a.condition)}</dd>
            </div>
            <div>
              <dt>Affects</dt>
              <dd>
                <Affects a={a} names={names} />
              </dd>
            </div>
            <div>
              <dt>Source</dt>
              <dd>{a.source === "rule" && a.rule_id ? <Link to={`${AUTOMATION}?rule=${encodeURIComponent(a.rule_id)}#rules`}>{ruleName(a.rule_id)}</Link> : "Built-in heartbeat alert"}</dd>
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
            {edit && a.state === "open" && !a.acknowledged_at ? (
              <button type="button" className="primary" disabled={busy} onClick={() => void ack()}>
                Acknowledge
              </button>
            ) : null}
            {nodeId ? <Link to={nodePath(nodeId)}>Open server</Link> : null}
            {a.from_node_id && a.to_node_id ? <Link to={linkHref(a.from_node_id, a.to_node_id)}>Open link in Network</Link> : null}
            {audit ? <Link to={auditHref("alert", a.id)}>Alert history</Link> : null}
          </div>
        </div>
      ) : null}
    </section>
  );
}

// ---- preferences ----

function PreferencesView({ session }: { session: Session }) {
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
    <div className="stack wide">
      <section className="panel" aria-labelledby="area-preferences">
        <h2 id="area-preferences" tabIndex={-1}>
          Your alert preferences
        </h2>
        <p className="muted">
          These apply to you ({session.user.email}) only. Every alert reaches your console inbox; email is sent for rules and heartbeat alerts whose notification is set to
          email.
        </p>
        {configured === false ? <p className="badge badge-warn">Email is not configured on this controller yet; nothing will be emailed until it is.</p> : null}
        <form className="form-grid" onSubmit={save} noValidate>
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
          <Notice text={notice} />
          <InlineError error={opError} />
          <div className="form-actions">
            <button type="submit" className="primary" disabled={busy || !dirty}>
              {busy ? "Saving…" : "Save preferences"}
            </button>
            {p.updated_at ? <span className="muted small">Last changed {when(p.updated_at)}</span> : null}
          </div>
        </form>
      </section>
    </div>
  );
}
