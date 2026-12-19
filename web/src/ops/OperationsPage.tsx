// Operations section (card 38, v25 design): the desired configuration with
// its delivery counts, Retry reachable and Roll back; the servers still
// behind and the rollout history; durable jobs with timelines, failure
// reasons, retry and cancellation; and the audit log with filters.
// Filters live in the URL so links from other pages (a server's audit
// history, a job named by an approval) land on the right view.

import { useCallback, useEffect, useMemo, useState, type Ref } from "react";
import { can } from "../access";
import { api, type ApiError } from "../api/client";
import type { EridianEvent, Page, Session, User } from "../api/types";
import { Combobox, type ComboOption } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import type { Section } from "../nav";
import { KNOBS, net, NODE_STATES, type Transport, type TransportNodeState } from "../network/api";
import { useNodeNames } from "../network/NetworkPage";
import { navigate, useLocation } from "../router";
import { ConfirmButton, nodePath, usePoll, useLabels, when } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import { Card, DataTable, EntryList, EntryRow, Kpi, KpiBand, PageHeader, ReviewDialog, Segmented, StatusBadge, useToast, type Column } from "../ui";
import { ops, type AutomationRule, type Job, type JobPage, type JobState, type Subject } from "./api";
import {
  actionJobOf,
  actionText,
  AUDIT_SUBJECT_KINDS,
  AUDIT_TYPES,
  auditHref,
  auditListHref,
  auditQueryOf,
  JOB_STATES,
  JOB_TYPES,
  jobQueryOf,
  jobsHref,
  jobStateLabel,
  jobStateTone,
  jobTypeLabel,
  OPERATIONS,
  pendingSplit,
  subjectHref,
  subjectKindLabel,
} from "./model";
import { Badge, EventList, Json, Link, MoreButton, Notice, SubjectLink, Tabs, usePaged } from "./ui";

const allTabs = [
  { id: "pending", title: "Pending", perm: "cluster.read" },
  { id: "jobs", title: "Jobs", perm: "cluster.read" },
  { id: "audit", title: "Audit log", perm: "audit.read" },
] as const;

const plural = (n: number, one: string) => `${n.toLocaleString()} ${one}${n === 1 ? "" : "s"}`;
const stateLabel = (s: TransportNodeState) => NODE_STATES.find((x) => x.value === s)?.label ?? s;
const stateTone: Record<TransportNodeState, "good" | "warn" | "bad" | "muted"> = { applied: "good", pending: "warn", offline: "muted", failed: "bad" };

/** The desired configuration and its delivery per server (GET /api/v1/transport), refreshed while open. */
function useDesired(enabled: boolean) {
  const [data, setData] = useState<Transport | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [nonce, setNonce] = useState(0);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  useEffect(() => {
    if (!enabled) return;
    const ctl = new AbortController();
    net.transport(ctl.signal).then(
      (t) => {
        if (ctl.signal.aborted) return;
        setData(t);
        setError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [nonce, enabled]);
  usePoll(reload, 10_000, enabled);
  return { data, error, reload, set: setData };
}

export function OperationsPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const read = can(session, "cluster.read");
  const d = useDesired(read);
  const allowed = allTabs.filter((t) => can(session, t.perm));
  const p = new URLSearchParams(loc.search);
  // Links without a hash still land where their query belongs.
  const implied = p.has("job") ? "jobs" : p.has("subject_kind") || p.has("user") ? "audit" : "";
  const tab = allowed.find((t) => t.id === loc.hash)?.id ?? allowed.find((t) => t.id === implied)?.id ?? allowed[0]?.id ?? "pending";
  const behind = d.data ? d.data.nodes.filter((n) => n.state !== "applied").length : null;
  const tabs = allowed.map((t) => (t.id === "pending" && behind !== null ? { id: t.id, title: `Pending (${behind.toLocaleString()})` } : t));
  return (
    <>
      <PageHeader ref={headingRef} title={section.title} summary={section.summary} />
      <div className="stack wide">
        {d.data ? <DesiredCard t={d.data} session={session} onApplied={d.set} onRetried={d.reload} /> : null}
        {read && d.error && !d.data ? <ErrorState error={d.error} onRetry={d.reload} /> : null}
        <Tabs label="Operations views" tabs={tabs} current={tab} hrefOf={(id) => `${OPERATIONS}#${id}`} />
      </div>
      {tab === "pending" ? d.data ? <PendingView t={d.data} /> : d.error ? null : <Loading label="Loading configuration state" /> : null}
      {tab === "jobs" ? <JobsView session={session} search={loc.search} /> : null}
      {tab === "audit" ? <AuditView session={session} search={loc.search} /> : null}
    </>
  );
}

// ---- desired configuration ----

const fmtKnob = (k: (typeof KNOBS)[number], v: number) => `${v}${k.unit}`;

function DesiredCard({ t, session, onApplied, onRetried }: { t: Transport; session: Session; onApplied: (t: Transport) => void; onRetried: () => void }) {
  const edit = can(session, "cluster.edit");
  const toast = useToast();
  const cur = t.current;
  const c = t.counts;
  const split = pendingSplit(t.nodes);
  // The newest earlier revision whose values differ: what "Roll back" restores.
  const prev = t.history.find((h) => KNOBS.some((k) => h[k.key] !== cur[k.key]));
  const [ask, setAsk] = useState<"" | "retry" | "rollback">("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [notice, setNotice] = useState("");

  const open = (what: "retry" | "rollback") => {
    setError(null);
    setNotice("");
    setAsk(what);
  };
  const done = (title: string, detail: string) => {
    setNotice(`${title}. ${detail}.`);
    toast({ tone: "good", title, detail });
    setAsk("");
  };
  const run = async (fn: () => Promise<void>) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const retry = () =>
    run(async () => {
      const r = await ops.retryReachable();
      const skipped = r.skipped.filter((s) => s.reason !== "in_sync").length;
      done(`Retry sent to ${plural(r.retried.length, "server")}`, skipped ? `${plural(skipped, "unreachable server")} skipped` : "No server was skipped");
      onRetried();
    });
  const rollback = () =>
    run(async () => {
      if (!prev) return;
      const next = await net.rollback(cur.revision, prev.revision);
      onApplied(next);
      done(`Rolled back as r${next.current.revision}`, `Delivering the values of r${prev.revision} to ${plural(next.nodes.length, "server")}`);
    });
  const errorText = error ? (error.status === 404 && ask === "retry" ? "This controller does not offer Retry reachable yet. Upgrade the controller, or retry from each server's page." : error.message) : undefined;

  return (
    <Card
      title={`Desired configuration · r${cur.revision}`}
      meta={cur.updated_at ? `changed ${when(cur.updated_at)}` : "built-in defaults"}
      actions={
        <>
          <button type="button" onClick={() => navigate("/protocols")}>
            Protocols
          </button>
          {edit ? (
            <button type="button" className="primary" disabled={split.ready === 0} title={split.ready === 0 ? "No reachable server is behind" : undefined} onClick={() => open("retry")}>
              Retry reachable
            </button>
          ) : null}
          {edit && prev ? (
            <button type="button" className="danger" onClick={() => open("rollback")}>
              Roll back
            </button>
          ) : null}
        </>
      }
    >
      <p className="ops-summary" role="status">
        {split.ready.toLocaleString()} ready to retry · {split.unreachable.toLocaleString()} unreachable
      </p>
      <KpiBand label={`Delivery of r${cur.revision} by server`}>
        <Kpi label="Applied" value={(c.applied ?? 0).toLocaleString()} sub={`of ${plural(t.nodes.length, "approved server")}`} tone="good" />
        <Kpi label="Pending" value={(c.pending ?? 0).toLocaleString()} sub="connected, not acknowledged yet" {...(c.pending ? { tone: "warn" as const } : {})} />
        <Kpi label="Failed" value={(c.failed ?? 0).toLocaleString()} sub="rejected by the server" {...(c.failed ? { tone: "bad" as const } : {})} />
        <Kpi
          label="Unknown"
          value={(c.offline ?? 0).toLocaleString()}
          sub={split.unknown ? `not connected · ${split.unknown.toLocaleString()} never reported` : "not connected; apply on reconnect"}
        />
      </KpiBand>
      <Notice text={notice} />
      <ReviewDialog
        open={ask === "retry"}
        title={`Retry r${cur.revision}`}
        changes={[
          { label: "Connected servers behind", after: `${plural(split.ready, "server")} fetch the configuration now` },
          { label: "Unreachable", after: `${plural(split.unreachable, "server")} skipped` },
        ]}
        impact="No setting changes. Servers that are not connected apply the configuration when they reconnect."
        confirmLabel="Retry reachable"
        busy={busy}
        error={errorText}
        onConfirm={() => void retry()}
        onClose={() => setAsk("")}
      />
      {prev ? (
        <ReviewDialog
          open={ask === "rollback"}
          title={`Roll back as r${cur.revision + 1}`}
          changes={KNOBS.filter((k) => prev[k.key] !== cur[k.key]).map((k) => ({ label: k.label, before: fmtKnob(k, cur[k.key]), after: fmtKnob(k, prev[k.key]) }))}
          impact={`The values of r${prev.revision} are stored again as a new revision and delivered to ${plural(t.nodes.length, "approved server")}${c.offline ? `; ${c.offline.toLocaleString()} not connected apply on reconnect` : ""}. Nothing is rewritten.`}
          confirmLabel="Roll back"
          danger
          busy={busy}
          error={errorText}
          onConfirm={() => void rollback()}
          onClose={() => setAsk("")}
        />
      ) : null}
    </Card>
  );
}

const PENDING_PAGE = 50;

function PendingView({ t }: { t: Transport }) {
  const [shown, setShown] = useState(PENDING_PAGE);
  const behind = useMemo(() => {
    const order: Record<TransportNodeState, number> = { failed: 0, pending: 1, offline: 2, applied: 3 };
    return t.nodes.filter((n) => n.state !== "applied").sort((a, b) => order[a.state] - order[b.state] || (a.hostname ?? a.node_id).localeCompare(b.hostname ?? b.node_id));
  }, [t.nodes]);
  const c = t.counts;
  return (
    <div className="ops-grid">
      <Card title="Pending servers" meta={behind.length ? behind.length.toLocaleString() : undefined} flush>
        {behind.length ? (
          <EntryList label="Servers behind the desired configuration">
            {behind.slice(0, shown).map((n) => (
              <EntryRow
                key={n.node_id}
                tone={stateTone[n.state]}
                primary={n.hostname || n.node_id}
                to={nodePath(n.node_id)}
                secondary={`${n.applied_known ? `r${n.applied_revision}` : n.conn === "unknown" ? "never connected" : "revision not known"}${n.error ? ` · ${n.error}` : ""}`}
                meta={<StatusBadge tone={stateTone[n.state]}>{stateLabel(n.state)}</StatusBadge>}
              />
            ))}
          </EntryList>
        ) : (
          <p className="ops-pad muted">All servers current.</p>
        )}
        {behind.length > shown ? (
          <div className="ops-pad ops-more">
            <button type="button" onClick={() => setShown(shown + PENDING_PAGE)}>
              Show {Math.min(PENDING_PAGE, behind.length - shown)} more
            </button>
            <span className="muted small">
              {shown} of {behind.length.toLocaleString()}
            </span>
          </div>
        ) : null}
      </Card>
      <Card title="Rollout history" actions={<Link to="/delivery#rollouts">Service rollouts</Link>} flush>
        <EntryList label="Configuration revisions, newest first">
          {[t.current, ...t.history].map((v, i) => (
            <EntryRow
              key={`${v.revision}-${i}`}
              tone={i === 0 ? (c.failed ? "bad" : c.pending || c.offline ? "warn" : "good") : "muted"}
              primary={`Revision ${v.revision}`}
              to="/protocols"
              secondary={
                i === 0
                  ? `${(c.applied ?? 0).toLocaleString()} applied · ${(c.failed ?? 0).toLocaleString()} failed · ${((c.pending ?? 0) + (c.offline ?? 0)).toLocaleString()} pending`
                  : `${v.revision === 0 ? "Built-in defaults" : v.updated_at ? when(v.updated_at) : "Earlier revision"}${v.note ? ` · “${v.note}”` : ""}`
              }
              meta={i === 0 ? <StatusBadge tone="good">Current</StatusBadge> : undefined}
            />
          ))}
        </EntryList>
      </Card>
    </div>
  );
}

// ---- jobs ----

function JobsView({ session, search }: { session: Session; search: string }) {
  const q = jobQueryOf(search);
  const names = useNodeNames();
  const subjectName = (s?: Subject) => (s?.kind === "node" ? names.name(s.id) : undefined);
  const paged = usePaged<Job, JobPage>((before, signal) => ops.jobs({ state: q.state, type: q.type }, before, signal), [q.state, q.type]);
  const active = paged.items.some((j) => j.state === "queued" || j.state === "running");
  usePoll(() => paged.reload(true), 10_000, active && !paged.cursor);
  const counts = paged.first?.counts;
  const set = (patch: Partial<typeof q>) => navigate(jobsHref({ ...q, ...patch }), { replace: true });
  const typeOptions = JOB_TYPES.some((t) => t.value === q.type) ? JOB_TYPES : [...JOB_TYPES, { value: q.type ?? "", label: q.type ?? "" }];
  const stateOptions: { value: JobState | "all"; label: string }[] = [
    { value: "all", label: "All" },
    ...JOB_STATES.map((s) => ({ value: s.value, label: counts ? `${s.label} ${counts[s.value].toLocaleString()}` : s.label })),
  ];
  const columns: Column<Job>[] = [
    {
      id: "job",
      header: "Job",
      cell: (j) => (
        <>
          <Link to={jobsHref({ ...q, job: j.id })} label={`${jobTypeLabel(j.type)} ${j.id}, details`}>
            {jobTypeLabel(j.type)}
          </Link>
          <div className="mono small muted">{j.id}</div>
        </>
      ),
    },
    { id: "state", header: "State", cell: (j) => <Badge tone={jobStateTone(j.state)}>{jobStateLabel(j.state)}</Badge> },
    { id: "attempts", header: "Attempts", num: true, optional: true, cell: (j) => `${j.attempts}/${j.max_attempts}` },
    {
      id: "affects",
      header: "Affects",
      cell: (j) => (
        <>
          <SubjectLink subject={j.subject} name={subjectName(j.subject)} />
          <JobPeer job={j} subjectName={subjectName} />
        </>
      ),
    },
    { id: "updated", header: "Updated", optional: true, cell: (j) => <time dateTime={j.updated_at}>{when(j.updated_at)}</time> },
    { id: "error", header: "Failure reason", cell: (j) => (j.last_error ? <span className={j.state === "failed" ? "bad-text" : "muted"}>{clip(j.last_error)}</span> : "—") },
  ];

  return (
    <Card title="Jobs" titleId="area-jobs" flush>
      <p className="ops-note">Background work the controller runs and retries: automated actions, notification emails, cloud provisioning and remote enrollment.</p>
      <div className="ops-pad ops-filters" role="search" aria-label="Filter jobs">
        <div className="ops-scroll">
          <Segmented label="Job state" options={stateOptions} value={q.state || "all"} onChange={(v) => set({ state: v === "all" ? "" : v, job: "" })} />
        </div>
        <Field label="Type">
          {(p) => (
            <select {...p} value={q.type ?? ""} onChange={(e) => set({ type: e.target.value, job: "" })}>
              {typeOptions.map((t) => (
                <option key={t.value} value={t.value}>
                  {t.label}
                </option>
              ))}
            </select>
          )}
        </Field>
      </div>
      {q.job ? (
        <div className="ops-pad">
          <JobDetail id={q.job} session={session} subjectName={subjectName} onChanged={() => paged.reload(true)} onClose={() => set({ job: "" })} />
        </div>
      ) : null}
      {paged.error ? (
        <div className="ops-pad">
          <ErrorState error={paged.error} onRetry={() => paged.reload()} />
        </div>
      ) : null}
      {paged.loading ? <Loading label="Loading jobs" /> : null}
      {!paged.loading && !paged.error && !paged.items.length ? <Empty title="No jobs match these filters" /> : null}
      {paged.items.length ? <DataTable caption="Jobs, newest first" columns={columns} rows={paged.items} rowKey={(j) => j.id} selectedKey={q.job || undefined} /> : null}
      {paged.cursor ? (
        <div className="ops-pad ops-more">
          <MoreButton paged={paged} label="jobs" />
        </div>
      ) : null}
    </Card>
  );
}

function clip(s: string, n = 140): string {
  return s.length > n ? `${s.slice(0, n - 1)}…` : s;
}

/** " · link from <peer>" for link actions (card 37b). */
function JobPeer({ job, subjectName }: { job: Job; subjectName: (s?: Subject) => string | undefined }) {
  const peer = actionJobOf(job)?.peer_node_id;
  if (!peer) return null;
  const s = { kind: "node", id: peer };
  return (
    <div className="small muted">
      link from <SubjectLink subject={s} name={subjectName(s)} />
    </div>
  );

}
function JobDetail({
  id,
  session,
  subjectName,
  onChanged,
  onClose,
}: {
  id: string;
  session: Session;
  subjectName: (s?: Subject) => string | undefined;
  onChanged: () => void;
  onClose: () => void;
}) {
  const edit = can(session, "cluster.edit");
  const audit = can(session, "audit.read");
  const [job, setJob] = useState<Job | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState("");
  const [nonce, setNonce] = useState(0);

  useEffect(() => {
    const ctl = new AbortController();
    ops.job(id, ctl.signal).then(
      (j) => {
        if (ctl.signal.aborted) return;
        setJob(j);
        setError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [id, nonce]);
  useEffect(() => {
    setJob(null);
    setNotice("");
    setOpError(null);
  }, [id]);
  usePoll(() => setNonce((n) => n + 1), 5_000, !!job && (job.state === "queued" || job.state === "running") && !busy);

  const run = async (what: string, fn: () => Promise<Job>) => {
    setBusy(true);
    setOpError(null);
    setNotice("");
    try {
      await fn();
      setNotice(what);
      setNonce((n) => n + 1);
      onChanged();
    } catch (e) {
      setOpError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };

  const ownerHref = job?.subject ? subjectHref(job.subject) : "";
  const act = job ? actionJobOf(job) : null;
  return (
    <section className="panel job-detail" aria-labelledby="job-detail-title">
      <div className="row-between">
        <h3 id="job-detail-title">{job ? `${jobTypeLabel(job.type)} · ${job.id}` : `Job ${id}`}</h3>
        <button type="button" className="ghost" onClick={onClose}>
          Close details
        </button>
      </div>
      {error ? <ErrorState error={error} onRetry={() => setNonce((n) => n + 1)} /> : null}
      {!job && !error ? <Loading label="Loading job" /> : null}
      {job ? (
        <div className="stack">
          <div className="badges">
            <Badge tone={jobStateTone(job.state)}>{jobStateLabel(job.state)}</Badge>
            <span className="muted small">
              attempt {job.attempts} of {job.max_attempts}
            </span>
          </div>
          {job.last_error ? (
            <div className={job.state === "failed" ? "notice notice-bad" : "notice"} role={job.state === "failed" ? "alert" : undefined}>
              <strong>{job.state === "failed" ? "Failure reason" : "Last error"}:</strong> {job.last_error}
            </div>
          ) : null}
          <dl className="kv">
            <div>
              <dt>Type</dt>
              <dd>
                {jobTypeLabel(job.type)} <code className="small">{job.type}</code>
              </dd>
            </div>
            <div>
              <dt>Affects</dt>
              <dd>
                <SubjectLink subject={job.subject} name={subjectName(job.subject)} />
                {job.subject && audit ? (
                  <>
                    {" · "}
                    <Link to={auditHref(job.subject.kind, job.subject.id)}>audit history</Link>
                  </>
                ) : null}
              </dd>
            </div>
            {act ? (
              <div>
                <dt>Action</dt>
                <dd>
                  {actionText(
                    act.action,
                    subjectName({ kind: "node", id: act.node_id }) ?? act.node_id,
                    act.peer_node_id ? (subjectName({ kind: "node", id: act.peer_node_id }) ?? act.peer_node_id) : undefined,
                    act.rate_bytes_per_second,
                    act.duration_seconds,
                  )}
                </dd>
              </div>
            ) : null}
            <div>
              <dt>Created</dt>
              <dd>{when(job.created_at)}</dd>
            </div>
            <div>
              <dt>{job.state === "queued" ? "Runs after" : "Updated"}</dt>
              <dd>{when(job.state === "queued" ? job.run_after : job.updated_at)}</dd>
            </div>
          </dl>
          <Notice text={notice} />
          <InlineError error={opError} />
          {edit && (job.retryable || job.cancelable) ? (
            <div className="actions">
              {job.retryable ? (
                <button type="button" disabled={busy} onClick={() => void run("Job queued again.", () => ops.retryJob(job.id))}>
                  Retry job
                </button>
              ) : null}
              {job.cancelable ? (
                <ConfirmButton
                  label="Cancel job"
                  confirmLabel="Cancel this job"
                  message="It stops after the current attempt; it can be retried later."
                  disabled={busy}
                  onConfirm={() => void run("Job canceled.", () => ops.cancelJob(job.id))}
                />
              ) : null}
            </div>
          ) : null}
          {!job.retryable && !job.cancelable && (job.state === "failed" || job.state === "queued" || job.state === "running") && ownerHref ? (
            <p className="muted small">
              {subjectKindLabel(job.subject?.kind ?? "")} jobs are retried and canceled from <Link to={ownerHref}>that page</Link>, so its own state stays consistent.
            </p>
          ) : null}
          {!edit && (job.retryable || job.cancelable) ? <p className="muted small">Retrying and canceling jobs needs the cluster edit permission.</p> : null}
          <Json value={job.payload} label="Payload (secrets redacted)" />
          <Json value={job.result} label="Result" />
          <h4>Timeline</h4>
          {job.timeline?.length ? <EventList events={job.timeline} label={`Timeline of job ${job.id}`} hideSubject /> : <p className="muted">No recorded events.</p>}
        </div>
      ) : null}
    </section>
  );
}

// ---- audit log ----

function useUsers(enabled: boolean): User[] {
  const [users, setUsers] = useState<User[]>([]);
  useEffect(() => {
    if (!enabled) return;
    const ctl = new AbortController();
    api.users(ctl.signal).then(
      (u) => !ctl.signal.aborted && setUsers(u.sort((a, b) => a.display_name.localeCompare(b.display_name))),
      () => undefined, // without team.read the filter takes a typed ID
    );
    return () => ctl.abort();
  }, [enabled]);
  return users;
}

function AuditView({ session, search }: { session: Session; search: string }) {
  const q = auditQueryOf(search);
  const labels = useLabels();
  const names = useNodeNames();
  const users = useUsers(can(session, "team.read"));
  const [rules, setRules] = useState<AutomationRule[]>([]);
  useEffect(() => {
    if (rules.length) return; // names for rule subjects and the rule filter
    const ctl = new AbortController();
    ops.rules(ctl.signal).then((r) => !ctl.signal.aborted && setRules(r), () => undefined);
    return () => ctl.abort();
  }, [q.subject_kind, rules.length]);
  const userName = (id: string) => users.find((u) => u.id === id)?.display_name;
  const subjectName = (s: Subject): string | undefined => {
    if (s.kind === "node") return names.name(s.id);
    if (s.kind === "user") return userName(s.id);
    if (s.kind === "automation_rule") return rules.find((r) => r.id === s.id)?.name;
    if (s.kind === "site" || s.kind === "group" || s.kind === "share") {
      const n = s.kind === "site" ? labels.siteName(s.id) : s.kind === "group" ? labels.groupName(s.id) : labels.shareName(s.id);
      return n === s.id ? undefined : n;
    }
    return undefined;
  };
  const paged = usePaged<EridianEvent, Page<EridianEvent>>((before, signal) => ops.audit(q, before, signal), [q.type, q.subject_kind, q.subject_id, q.user]);
  const set = (patch: Partial<typeof q>) => navigate(auditListHref({ ...q, ...patch }), { replace: true });
  const typeOptions = AUDIT_TYPES.some((t) => t.value === q.type) ? AUDIT_TYPES : [...AUDIT_TYPES, { value: q.type ?? "", label: q.type ?? "" }];
  const kinds: string[] = AUDIT_SUBJECT_KINDS.includes(q.subject_kind as never) || !q.subject_kind ? [...AUDIT_SUBJECT_KINDS] : [...AUDIT_SUBJECT_KINDS, q.subject_kind ?? ""];

  const idOptions = useMemo((): ComboOption[] | null => {
    switch (q.subject_kind) {
      case "node":
        return names.options;
      case "site":
        return labels.sites.map((s) => ({ value: s.id, label: s.name, hint: s.id }));
      case "group":
        return labels.groups.map((g) => ({ value: g.id, label: g.name, hint: g.id }));
      case "share":
        return labels.shares.map((s) => ({ value: s.id, label: s.name, hint: s.id }));
      case "automation_rule":
        return rules.map((r) => ({ value: r.id, label: r.name, hint: r.id }));
      case "user":
        return users.length ? users.map((u) => ({ value: u.id, label: u.display_name, hint: `${u.email} · ${u.id}` })) : null;
      default:
        return null;
    }
  }, [q.subject_kind, names.options, labels.sites, labels.groups, labels.shares, users, rules]);
  const withCurrent = (opts: ComboOption[], v: string) => (v && !opts.some((o) => o.value === v) ? [{ value: v, label: v }, ...opts] : opts);
  const filtered = !!(q.type || q.subject_kind || q.subject_id || q.user);

  return (
    <Card title="Audit log" titleId="area-audit" flush>
      <p className="ops-note">Every change, sign-in, automated action and job transition, newest first. Secrets are never recorded.</p>
      <div className="ops-pad">
        <div className="filters" role="search" aria-label="Filter audit log">
          <Field label="Event">
            {(p) => (
              <select {...p} value={q.type ?? ""} onChange={(e) => set({ type: e.target.value })}>
                {typeOptions.map((t) => (
                  <option key={t.value} value={t.value}>
                    {t.label}
                  </option>
                ))}
              </select>
            )}
          </Field>
          <Field label="Resource kind">
            {(p) => (
              <select {...p} value={q.subject_kind ?? ""} onChange={(e) => set({ subject_kind: e.target.value, subject_id: "" })}>
                <option value="">Any resource</option>
                {kinds.map((k) => (
                  <option key={k} value={k}>
                    {subjectKindLabel(k)}
                  </option>
                ))}
              </select>
            )}
          </Field>
          {q.subject_kind ? (
            <Field label={subjectKindLabel(q.subject_kind)}>
              {(p) =>
                idOptions ? (
                  <Combobox
                    id={p.id}
                    value={q.subject_id ?? ""}
                    options={[{ value: "", label: `Any ${subjectKindLabel(q.subject_kind ?? "").toLowerCase()}` }, ...withCurrent(idOptions, q.subject_id ?? "")]}
                    placeholder="Search by name or ID"
                    onChange={(v) => set({ subject_id: v })}
                  />
                ) : (
                  <IdInput {...p} value={q.subject_id ?? ""} onCommit={(v) => set({ subject_id: v })} placeholder="Resource ID" />
                )
              }
            </Field>
          ) : null}
          <Field label="Person">
            {(p) =>
              users.length ? (
                <Combobox
                  id={p.id}
                  value={q.user ?? ""}
                  options={[{ value: "", label: "Anyone" }, ...withCurrent(users.map((u) => ({ value: u.id, label: u.display_name, hint: `${u.email} · ${u.id}` })), q.user ?? "")]}
                  placeholder="Search team members"
                  onChange={(v) => set({ user: v })}
                />
              ) : (
                <IdInput {...p} value={q.user ?? ""} onCommit={(v) => set({ user: v })} placeholder="usr_…" />
              )
            }
          </Field>
          {filtered ? (
            <div className="filters-end">
              <button type="button" onClick={() => navigate(auditListHref({}), { replace: true })}>
                Clear filters
              </button>
            </div>
          ) : null}
        </div>
        {q.subject_kind && q.subject_id && subjectHref({ kind: q.subject_kind, id: q.subject_id }) ? (
          <p className="small">
            Showing history of <SubjectLink subject={{ kind: q.subject_kind, id: q.subject_id }} name={q.subject_kind === "node" ? names.name(q.subject_id) : undefined} />.
          </p>
        ) : null}
        {paged.error ? <ErrorState error={paged.error} onRetry={() => paged.reload()} /> : null}
      </div>
      {paged.loading ? <Loading label="Loading audit log" /> : null}
      {!paged.loading && !paged.error && !paged.items.length ? <Empty title={filtered ? "No events match these filters" : "No recorded events"} /> : null}
      {paged.items.length ? <EventList events={paged.items} label="Audit events" userName={userName} subjectName={subjectName} /> : null}
      {paged.cursor ? (
        <div className="ops-pad ops-more">
          <MoreButton paged={paged} label="events" />
        </div>
      ) : null}
    </Card>
  );
}

/** Free-form ID filter, applied on Enter or blur (not on every key). */
function IdInput({
  value,
  onCommit,
  ...rest
}: {
  id: string;
  value: string;
  placeholder: string;
  onCommit: (v: string) => void;
  "aria-describedby"?: string;
  "aria-invalid"?: boolean;
}) {
  const [v, setV] = useState(value);
  useEffect(() => setV(value), [value]);
  const commit = () => v.trim() !== value && onCommit(v.trim());
  return (
    <input
      {...rest}
      type="search"
      spellCheck={false}
      autoComplete="off"
      value={v}
      onChange={(e) => setV(e.target.value)}
      onBlur={commit}
      onKeyDown={(e) => {
        if (e.key === "Enter") commit();
      }}
    />
  );
}
