// Operations section (card 38): durable job history with timelines,
// failure reasons, retry and cancellation, and the audit log with filters.
// Filters live in the URL so links from other pages (a server's audit
// history, a job named by an approval) land on the right view.

import { useEffect, useMemo, useState, type Ref } from "react";
import { can } from "../access";
import { api, type ApiError } from "../api/client";
import type { MeridianEvent, Page, Session, User } from "../api/types";
import { Combobox, type ComboOption } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import type { Section } from "../nav";
import { useNodeNames } from "../network/NetworkPage";
import { PageHeading } from "../pages";
import { navigate, useLocation } from "../router";
import { ConfirmButton, usePoll, useLabels, when } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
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
  subjectHref,
  subjectKindLabel,
} from "./model";
import { Badge, EventList, Json, Link, MoreButton, Notice, SubjectLink, Tabs, usePaged } from "./ui";

const allTabs = [
  { id: "jobs", title: "Jobs", perm: "cluster.read" },
  { id: "audit", title: "Audit log", perm: "audit.read" },
] as const;

export function OperationsPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const tabs = allTabs.filter((t) => can(session, t.perm));
  const tab = tabs.find((t) => t.id === loc.hash)?.id ?? tabs[0]?.id ?? "jobs";
  return (
    <>
      <PageHeading ref={headingRef} title={section.title} summary={section.summary} />
      <Tabs label="Operations views" tabs={tabs} current={tab} hrefOf={(id) => `${OPERATIONS}#${id}`} />
      {tab === "jobs" ? <JobsView session={session} search={loc.search} /> : null}
      {tab === "audit" ? <AuditView session={session} search={loc.search} /> : null}
    </>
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

  return (
    <div className="stack wide">
      <section className="panel" aria-labelledby="area-jobs">
        <h2 id="area-jobs" tabIndex={-1}>
          Jobs
        </h2>
        <p className="muted">
          Background work the controller runs and retries: automated actions, notification emails, cloud provisioning and remote enrollment.
        </p>
        {counts ? (
          <dl className="stats" aria-label="Jobs by state">
            {JOB_STATES.map((s) => (
              <div key={s.value}>
                <dt>{s.label}</dt>
                <dd>
                  <button
                    type="button"
                    className="link"
                    aria-pressed={q.state === s.value}
                    aria-label={`${counts[s.value]} ${s.label.toLowerCase()} jobs${q.state === s.value ? " (shown)" : ", show only these"}`}
                    onClick={() => set({ state: q.state === s.value ? "" : s.value, job: "" })}
                  >
                    {counts[s.value]}
                  </button>
                </dd>
              </div>
            ))}
          </dl>
        ) : null}
        <div className="filters" role="search" aria-label="Filter jobs">
          <Field label="State">
            {(p) => (
              <select {...p} value={q.state ?? ""} onChange={(e) => set({ state: e.target.value as JobState | "", job: "" })}>
                <option value="">All states</option>
                {JOB_STATES.map((s) => (
                  <option key={s.value} value={s.value}>
                    {s.label}
                  </option>
                ))}
              </select>
            )}
          </Field>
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
        {q.job ? <JobDetail id={q.job} session={session} subjectName={subjectName} onChanged={() => paged.reload(true)} onClose={() => set({ job: "" })} /> : null}
        {paged.error ? <ErrorState error={paged.error} onRetry={() => paged.reload()} /> : null}
        {paged.loading ? <Loading label="Loading jobs" /> : null}
        {!paged.loading && !paged.error && !paged.items.length ? <Empty title="No jobs match these filters" /> : null}
        {paged.items.length ? (
          <div className="table-wrap">
            <table className="table">
              <caption className="visually-hidden">Jobs, newest first</caption>
              <thead>
                <tr>
                  <th scope="col">Job</th>
                  <th scope="col">State</th>
                  <th scope="col">Attempts</th>
                  <th scope="col">Affects</th>
                  <th scope="col">Updated</th>
                  <th scope="col">Failure reason</th>
                </tr>
              </thead>
              <tbody>
                {paged.items.map((j) => (
                  <tr key={j.id} aria-selected={q.job === j.id || undefined}>
                    <td>
                      <Link to={jobsHref({ ...q, job: j.id })} label={`${jobTypeLabel(j.type)} ${j.id}, details`}>
                        {jobTypeLabel(j.type)}
                      </Link>
                      <div className="mono small muted">{j.id}</div>
                    </td>
                    <td>
                      <Badge tone={jobStateTone(j.state)}>{jobStateLabel(j.state)}</Badge>
                    </td>
                    <td className="num">
                      {j.attempts}/{j.max_attempts}
                    </td>
                    <td className="break">
                      <SubjectLink subject={j.subject} name={subjectName(j.subject)} />
                      <JobPeer job={j} subjectName={subjectName} />
                    </td>
                    <td className="nowrap">
                      <time dateTime={j.updated_at}>{when(j.updated_at)}</time>
                    </td>
                    <td className="break">{j.last_error ? <span className={j.state === "failed" ? "bad-text" : "muted"}>{clip(j.last_error)}</span> : "—"}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : null}
        <MoreButton paged={paged} label="jobs" />
      </section>
    </div>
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
  const paged = usePaged<MeridianEvent, Page<MeridianEvent>>((before, signal) => ops.audit(q, before, signal), [q.type, q.subject_kind, q.subject_id, q.user]);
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
    <div className="stack wide">
      <section className="panel" aria-labelledby="area-audit">
        <h2 id="area-audit" tabIndex={-1}>
          Audit log
        </h2>
        <p className="muted">Every change, sign-in, automated action and job transition, newest first. Secrets are never recorded.</p>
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
        {paged.loading ? <Loading label="Loading audit log" /> : null}
        {!paged.loading && !paged.error && !paged.items.length ? <Empty title={filtered ? "No events match these filters" : "No recorded events"} /> : null}
        {paged.items.length ? <EventList events={paged.items} label="Audit events" userName={userName} subjectName={subjectName} /> : null}
        <MoreButton paged={paged} label="events" />
      </section>
    </div>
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
