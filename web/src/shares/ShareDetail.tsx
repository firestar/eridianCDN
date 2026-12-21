// One share on one page: header with state and actions, headline figures,
// published paths, sync policy and versions summary, members, catch-up
// per server (PG7), placement, files across servers (PG3), conflicts and
// retained versions. Sections are hash-addressed (#members, #catchup,
// #placement, #files, #conflicts, #versions, #settings) so older deep
// links keep working.

import { useCallback, useEffect, useId, useMemo, useState, type FormEvent, type Ref } from "react";
import type { ApiError } from "../api/client";
import { shares as sharesApi, WEEKDAYS, type PlacementStatus, type ShareDoc, type Weekday } from "../api/shares";
import type { Session, ShareMember } from "../api/types";
import { ErrorState, Loading } from "../components/States";
import { can } from "../access";
import { delivery } from "../delivery/api";
import { servicesCachingToShare } from "../delivery/cacheShare";
import { serviceHref, servicesOfShare } from "../delivery/serviceModel";
import { useApi } from "../hooks";
import { auditHref } from "../ops/model";
import { linkHandler, navigate } from "../router";
import { canEdit, usePoll, type Labels } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { Card, Dialog, Kpi, KpiBand, PageHeader, ReviewDialog, StatusBadge, useToast, type ReviewChange } from "../ui";
import { ShareCatchup } from "./Catchup";
import { Conflicts, useShareHistory, VersionsSummary } from "./Conflicts";
import { Files } from "./Files";
import { Members } from "./Members";
import {
  bandwidthSummary,
  copiesSummary,
  formatBytes,
  formatCount,
  formToPolicy,
  placementSummary,
  policyToForm,
  repairProgress,
  retentionSummary,
  scheduleSummary,
  scheduleText,
  SHARES,
  sharePath,
  transferText,
  type PolicyForm,
} from "./model";
import { Placement } from "./Placement";
import { shareRate } from "./stats";

export type Run = (what: string, fn: () => Promise<unknown>) => Promise<boolean>;
export type Attempt = (what: string, fn: () => Promise<unknown>) => Promise<ApiError | null>;

export interface ShareCtx {
  share: ShareDoc;
  members: ShareMember[];
  placement: PlacementStatus | null;
  /** Measured transfer rate in bytes per second; absent when not reported. */
  rate?: number;
  edit: boolean;
  busy: boolean;
  /** Runs a change from the page: confirms or reports the failure in a toast. */
  run: Run;
  /** Runs a change from a dialog: confirms in a toast, returns the failure for the dialog to show. */
  attempt: Attempt;
  notify: (message: string) => void;
  reload: () => Promise<void>;
  labels: Labels;
}

const sections = [
  { id: "members", title: "Members" },
  { id: "catchup", title: "Catch-up" },
  { id: "placement", title: "Placement" },
  { id: "files", title: "Files" },
  { id: "conflicts", title: "Conflicts" },
  { id: "versions", title: "Versions" },
] as const;

export function ShareDetail({
  id,
  tab,
  session,
  labels,
  headingRef,
  onListChanged,
}: {
  id: string;
  /** Section from the URL hash. */
  tab: string;
  session: Session;
  labels: Labels;
  headingRef: Ref<HTMLHeadingElement>;
  onListChanged: () => void;
}) {
  const edit = canEdit(session);
  const toast = useToast();
  const [share, setShare] = useState<ShareDoc | null>(null);
  const [members, setMembers] = useState<ShareMember[]>([]);
  const [placement, setPlacement] = useState<PlacementStatus | null>(null);
  const [rate, setRate] = useState<number | undefined>(undefined);
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);

  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const [s, m, p, r] = await Promise.all([sharesApi.get(id, signal), sharesApi.members(id, signal), sharesApi.placement(id, signal), shareRate(id, signal)]);
        if (signal?.aborted) return;
        setShare(s);
        setMembers(m);
        setPlacement(p);
        setRate(r);
        setError(null);
      } catch (e) {
        if (!signal?.aborted) setError(toApiError(e));
      }
    },
    [id],
  );
  useEffect(() => {
    const ctl = new AbortController();
    setShare(null);
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  usePoll(() => void load(), 10_000, !busy);

  const notify = useCallback((message: string) => toast({ tone: "good", title: message }), [toast]);
  const attempt: Attempt = useCallback(
    async (what, fn) => {
      setBusy(true);
      try {
        await fn();
        notify(what);
        await load();
        return null;
      } catch (e) {
        const err = toApiError(e);
        if (err.code === "revision_mismatch") await load();
        return err;
      } finally {
        setBusy(false);
      }
    },
    [load, notify],
  );
  const run: Run = useCallback(
    async (what, fn) => {
      const err = await attempt(what, fn);
      if (err) toast({ tone: "bad", title: "Change not applied", detail: err.message });
      return !err;
    },
    [attempt, toast],
  );

  // The page loads after the route change, so the requested section is
  // brought into view once it exists.
  const ready = !!share;
  useEffect(() => {
    if (!ready || !tab) return;
    const el = document.getElementById(`area-${tab}`);
    el?.focus({ preventScroll: true });
    el?.scrollIntoView({ block: "start" });
  }, [ready, tab, id]);

  const ctx: ShareCtx | null = share
    ? { share, members, placement, ...(rate === undefined ? {} : { rate }), edit, busy, run, attempt, notify, reload: () => load(), labels }
    : null;
  return (
    <>
      {ctx ? (
        <Loaded ctx={ctx} session={session} headingRef={headingRef} error={error} onRetry={() => void load()} onListChanged={onListChanged} />
      ) : (
        <>
          <PageHeader ref={headingRef} title="Share" back={{ to: SHARES, label: "All shares" }} />
          {error ? <ErrorState error={error} onRetry={() => void load()} /> : <Loading label="Loading share" />}
        </>
      )}
    </>
  );
}

function Loaded({
  ctx,
  session,
  headingRef,
  error,
  onRetry,
  onListChanged,
}: {
  ctx: ShareCtx;
  session: Session;
  headingRef: Ref<HTMLHeadingElement>;
  error: ApiError | null;
  onRetry: () => void;
  onListChanged: () => void;
}) {
  const { share, members, placement, edit, busy } = ctx;
  const history = useShareHistory(ctx);
  const [dialog, setDialog] = useState<"pause" | "delete" | "policy" | null>(null);
  const networkHref = `/network?share=${encodeURIComponent(share.id)}#links`;
  const placementHref = sharePath(share.id, "placement");
  const zones = placement?.zones.length ?? 0;
  const conflicts = history.conflicts?.total;
  const rate = transferText(ctx.rate);

  return (
    <>
      <PageHeader
        ref={headingRef}
        title={share.name}
        back={{ to: SHARES, label: "All shares" }}
        summary={
          <>
            <span className="sh-head-state">
              {share.paused ? (
                <StatusBadge tone="warn">Paused{share.pause_reason ? ` · ${share.pause_reason}` : ""}</StatusBadge>
              ) : members.length ? (
                <StatusBadge tone="good">Active</StatusBadge>
              ) : (
                <StatusBadge>Unassigned</StatusBadge>
              )}
              {conflicts ? <StatusBadge tone="bad">Conflict</StatusBadge> : null}
              {placement?.under_replicated ? <StatusBadge tone="bad">Under-replicated</StatusBadge> : null}
            </span>
            {share.description}
          </>
        }
        actions={
          <>
            <a className="button" href={placementHref} onClick={linkHandler(placementHref)}>
              File placement
            </a>
            <a className="button" href={networkHref} onClick={linkHandler(networkHref)}>
              Network
            </a>
            {edit ? (
              <>
                <button type="button" disabled={busy} onClick={() => setDialog("pause")}>
                  {share.paused ? "Resume share" : "Pause share"}
                </button>
                <button type="button" className="danger" disabled={busy} onClick={() => setDialog("delete")}>
                  Delete share
                </button>
              </>
            ) : null}
          </>
        }
      />
      <div className="sh-page">
        {error ? <ErrorState error={error} onRetry={onRetry} /> : null}
        <KpiBand label="Share figures">
          <Kpi label="Members" value={formatCount(members.length)} sub={zones ? `in ${zones} ${zones === 1 ? "zone" : "zones"}` : "No servers assigned"} to={sharePath(share.id, "members")} />
          <Kpi
            label="Size"
            value={placement ? formatBytes(placement.logical_bytes) : "…"}
            sub={placement ? `${formatCount(placement.logical_files)} files · ${formatBytes(placement.planned_bytes)} stored` : undefined}
          />
          {rate ? (
            <Kpi label="Transfer now" value={rate} sub={share.paused ? "Share paused" : "Received by members"} />
          ) : (
            <Kpi
              label="Placement"
              value={placement ? `${repairProgress(placement).progress}%` : "…"}
              tone={placement ? (placement.under_replicated ? "bad" : "good") : undefined}
              sub={`${placement?.under_replicated ? "Under-replicated" : "Planned copies held"} · ${copiesSummary(share.policy.placement)}`}
              to={placementHref}
            />
          )}
          <Kpi
            label="Open conflicts"
            value={conflicts === undefined ? "…" : formatCount(conflicts)}
            tone={conflicts ? "bad" : undefined}
            sub={conflicts ? "Concurrent edits need review" : "None to review"}
            to={sharePath(share.id, "conflicts")}
          />
        </KpiBand>
        <nav className="tabs sh-jump" aria-label="Share sections">
          {sections.map((s) => (
            <a key={s.id} href={sharePath(share.id, s.id)} onClick={linkHandler(sharePath(share.id, s.id))}>
              {s.title}
              {s.id === "members" ? ` (${members.length})` : ""}
            </a>
          ))}
        </nav>
        <Publication shareId={share.id} session={session} />
        <div className="sh-grid2">
          <PolicyCard ctx={ctx} onEdit={() => setDialog("policy")} />
          <VersionsSummary ctx={ctx} h={history} />
        </div>
        <Members ctx={ctx} />
        <ShareCatchup ctx={ctx} />
        <Placement ctx={ctx} />
        <Files ctx={ctx} h={history} />
        <Conflicts ctx={ctx} h={history} />
      </div>
      {dialog === "pause" ? <PauseDialog ctx={ctx} onClose={() => setDialog(null)} /> : null}
      {dialog === "delete" ? <DeleteDialog ctx={ctx} onClose={() => setDialog(null)} onDeleted={onListChanged} /> : null}
      {dialog === "policy" ? <PolicyDialog ctx={ctx} onClose={() => setDialog(null)} onSaved={onListChanged} /> : null}
    </>
  );
}

function PauseDialog({ ctx, onClose }: { ctx: ShareCtx; onClose: () => void }) {
  const { share, members, busy, attempt } = ctx;
  const [reason, setReason] = useState("");
  const [error, setError] = useState<ApiError | null>(null);
  const pausing = !share.paused;
  const confirm = async () => {
    const err = await attempt(pausing ? `${share.name} paused` : `${share.name} resumed`, () =>
      sharesApi.pause(share.id, share.revision, pausing, pausing ? reason.trim() || undefined : undefined),
    );
    setError(err);
    if (!err) onClose();
  };
  return (
    <ReviewDialog
      open
      title={`${pausing ? "Pause" : "Resume"} ${share.name}`}
      changes={[{ label: "Transfers", before: pausing ? "Running" : "Paused", after: pausing ? "Paused" : "Running" }]}
      impact={
        <>
          Affects transfers for all {formatCount(members.length)} members of this share.
          {pausing ? " Indexing continues; nothing is sent or received until the share is resumed." : ""}
          {pausing ? (
            <Field label="Reason (optional, shown with the paused state)">
              {(p) => <input {...p} value={reason} maxLength={256} onChange={(e) => setReason(e.target.value)} />}
            </Field>
          ) : null}
        </>
      }
      confirmLabel={pausing ? "Pause share" : "Resume share"}
      busy={busy}
      error={error?.message}
      onConfirm={() => void confirm()}
      onClose={onClose}
    />
  );
}

function DeleteDialog({ ctx, onClose, onDeleted }: { ctx: ShareCtx; onClose: () => void; onDeleted: () => void }) {
  const { share, members, notify } = ctx;
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const confirm = async () => {
    setBusy(true);
    try {
      await sharesApi.remove(share.id, share.revision);
      notify(`${share.name} deleted`);
      onDeleted();
      navigate(SHARES);
    } catch (e) {
      setError(toApiError(e));
      setBusy(false);
    }
  };
  return (
    <ReviewDialog
      open
      danger
      title={`Delete ${share.name}`}
      changes={[{ label: "Share", before: share.name, after: "Deleted" }]}
      impact={
        members.length
          ? `This share still has ${formatCount(members.length)} members. Remove them first; the controller refuses to delete a share in use.`
          : "The share and its policy are removed. Files on servers are kept."
      }
      confirmLabel="Delete share"
      busy={busy}
      error={error?.message}
      onConfirm={() => void confirm()}
      onClose={onClose}
    />
  );
}

// ---- publication: services that serve this share (design "Published paths") ----

function Publication({ shareId, session }: { shareId: string; session: Session }) {
  const reads = can(session, "service.read");
  const [list] = useApi((signal) => (reads ? delivery.services(signal) : Promise.resolve([])), [reads, shareId]);
  const audit = can(session, "audit.read");
  if (!reads && !audit) return null;
  const published = list.state === "ready" ? servicesOfShare(list.data, shareId) : [];
  // Proxy services that save their edge cache into this share (cache to share, v43).
  const fillers = list.state === "ready" ? servicesCachingToShare(list.data, shareId) : [];
  const publishHref = "/delivery#services";
  return (
    <Card
      title="Published paths"
      actions={
        <>
          {audit ? (
            <a className="button" href={auditHref("share", shareId)} onClick={linkHandler(auditHref("share", shareId))}>
              Audit history
            </a>
          ) : null}
          {reads ? (
            <a className="button" href={publishHref} onClick={linkHandler(publishHref)}>
              Delivery
            </a>
          ) : null}
        </>
      }
    >
      <div className="sh-lines">
        <p className="muted">Share membership alone does not publish files. Only the services below serve this share from edges.</p>
        {reads && list.state === "loading" ? <Loading label="Loading services" /> : null}
        {reads && list.state === "error" ? <InlineError error={list.error} /> : null}
        {reads && list.state === "ready" && published.length === 0 ? <p>No service publishes this share.</p> : null}
        {published.length ? (
          <ul className="link-list" aria-label="Services publishing this share">
            {published.map((s) => (
              <li key={s.id}>
                <a href={serviceHref(s.id)} onClick={linkHandler(serviceHref(s.id))}>
                  {s.domains[0] ?? s.name}
                  {s.domains[0] ? s.path_prefix : ""}
                </a>{" "}
                {s.domains[0] ? <span className="muted small">{s.name}</span> : null}
              </li>
            ))}
          </ul>
        ) : null}
        {fillers.length ? (
          <ul className="link-list" aria-label="Services saving their cache to this share">
            {fillers.map((s) => (
              <li key={s.id}>
                Filled by cache of service{" "}
                <a href={serviceHref(s.id)} onClick={linkHandler(serviceHref(s.id))}>
                  {s.name}
                </a>{" "}
                <span className="muted small">Edges write origin fills here; they are not published from this share.</span>
              </li>
            ))}
          </ul>
        ) : null}
      </div>
    </Card>
  );
}

// ---- sync policy: summary card and the edit dialog with its review step ----

function PolicyCard({ ctx, onEdit }: { ctx: ShareCtx; onEdit: () => void }) {
  const { share, edit, busy } = ctx;
  const p = share.policy;
  const ex = p.exclusions ?? [];
  return (
    <Card
      title="Sync policy"
      titleId="area-settings"
      level={3}
      actions={
        edit ? (
          <button type="button" disabled={busy} onClick={onEdit}>
            Edit policy
          </button>
        ) : undefined
      }
    >
      <div className="sh-lines">
        <p>
          {scheduleSummary(p)} · {bandwidthSummary(p)} · {retentionSummary(p)}
        </p>
        <p>
          <span className="sh-k">Placement · </span>
          {[copiesSummary(p.placement), ...placementSummary(p.placement).split(" · ").slice(1)].join(" · ")}
        </p>
        <p className="muted">
          Exclusions · {ex.length ? <span className="mono">{ex.slice(0, 6).join("  ")}</span> : "None"}
          {ex.length > 6 ? ` and ${ex.length - 6} more` : ""}
        </p>
      </div>
    </Card>
  );
}

function PolicyDialog({ ctx, onClose, onSaved }: { ctx: ShareCtx; onClose: () => void; onSaved: () => void }) {
  const { share, busy, attempt } = ctx;
  const formId = useId();
  const [name, setName] = useState(share.name);
  const [desc, setDesc] = useState(share.description ?? "");
  const [form, setForm] = useState<PolicyForm>(() => policyToForm(share.policy));
  const [err, setErr] = useState<ApiError | null>(null);
  const [reviewing, setReviewing] = useState(false);
  const [baseRev, setBaseRev] = useState(share.revision);
  // A newer revision from someone else resets the form.
  useEffect(() => {
    if (share.revision !== baseRev) {
      setName(share.name);
      setDesc(share.description ?? "");
      setForm(policyToForm(share.policy));
      setBaseRev(share.revision);
      setReviewing(false);
    }
  }, [share, baseRev]);

  const { policy, errors } = useMemo(() => formToPolicy(form, share.policy), [form, share.policy]);
  const changes = useMemo(() => {
    const out: ReviewChange[] = [];
    if (name.trim() !== share.name) out.push({ label: "Name", before: share.name, after: name.trim() });
    if (desc.trim() !== (share.description ?? "")) out.push({ label: "Description", before: share.description || "None", after: desc.trim() || "None" });
    if (scheduleSummary(policy) !== scheduleSummary(share.policy)) out.push({ label: "Schedule", before: scheduleSummary(share.policy), after: scheduleSummary(policy) });
    if (bandwidthSummary(policy) !== bandwidthSummary(share.policy)) out.push({ label: "Bandwidth", before: bandwidthSummary(share.policy), after: bandwidthSummary(policy) });
    const rt = (p: typeof policy) => `${p.retention.versions} versions, ${p.retention.days} days`;
    if (rt(policy) !== rt(share.policy)) out.push({ label: "Retention", before: rt(share.policy), after: rt(policy) });
    const ex = (p: typeof policy) => (p.exclusions ?? []).join("\n");
    if (ex(policy) !== ex(share.policy))
      out.push({ label: "Exclusions", before: `${(share.policy.exclusions ?? []).length} patterns`, after: `${(policy.exclusions ?? []).length} patterns` });
    return out;
  }, [name, desc, policy, share]);
  const invalid = Object.keys(errors).length > 0 || !name.trim();
  const set = <K extends keyof PolicyForm>(k: K, v: PolicyForm[K]) => setForm((f) => ({ ...f, [k]: v }));
  const fe = (f: string) => fieldError(err, f);

  const save = async () => {
    const e = await attempt("Policy saved; members apply it with their next snapshot", () =>
      sharesApi.update(share.id, share.revision, { name: name.trim(), ...(desc.trim() ? { description: desc.trim() } : {}), policy }),
    );
    setErr(e);
    if (e) {
      // A field error is fixed in the form; anything else stays on the review.
      if (e.field) setReviewing(false);
      return;
    }
    onSaved();
    onClose();
  };

  if (reviewing)
    return (
      <ReviewDialog
        open
        title={`Update policy · ${share.name}`}
        changes={changes}
        impact="Members apply the new policy with their next snapshot. Transfers in flight finish under the old limits."
        confirmLabel="Confirm"
        busy={busy}
        error={err?.message}
        onConfirm={() => void save()}
        onClose={() => setReviewing(false)}
      />
    );

  return (
    <Dialog
      open
      size="lg"
      title={`Sync policy · ${share.name}`}
      onClose={onClose}
      footer={
        <>
          <button type="button" onClick={onClose}>
            Cancel
          </button>
          <button type="submit" form={formId} className="primary" disabled={invalid || changes.length === 0}>
            Review changes
          </button>
        </>
      }
    >
      <form
        id={formId}
        className="sh-dialog-body"
        onSubmit={(e: FormEvent) => {
          e.preventDefault();
          setErr(null);
          setReviewing(true);
        }}
      >
        <div className="sh-dialog-grid">
          <Field label="Name" error={fe("name")}>
            {(p) => <input {...p} value={name} maxLength={64} required onChange={(e) => setName(e.target.value)} />}
          </Field>
          <Field label="Description" error={fe("description")}>
            {(p) => <input {...p} value={desc} maxLength={1024} onChange={(e) => setDesc(e.target.value)} />}
          </Field>
          <div className="sh-span">
            <Field label="Schedule" error={fe("policy.schedule.mode")} hint={form.mode === "manual" ? "Members index changes but transfer only when an operator starts a sync." : undefined}>
              {(p) => (
                <select {...p} value={form.mode} data-autofocus onChange={(e) => set("mode", e.target.value as PolicyForm["mode"])}>
                  {(Object.keys(scheduleText) as PolicyForm["mode"][]).map((m) => (
                    <option key={m} value={m}>
                      {scheduleText[m]}
                    </option>
                  ))}
                </select>
              )}
            </Field>
          </div>
          {form.mode === "windows" ? (
            <div className="sh-span">
              <Windows form={form} set={set} error={errors.windows ?? fe("policy.schedule.windows")} />
            </div>
          ) : null}
          <Field label="Per transfer · MiB/s" hint="Empty = unlimited." error={errors.perTransfer ?? fe("policy.bandwidth.per_transfer_bytes_per_second")}>
            {(p) => <input {...p} inputMode="decimal" value={form.perTransfer} onChange={(e) => set("perTransfer", e.target.value)} />}
          </Field>
          <Field label="Per server · MiB/s" hint="All of this share's transfers into or out of one server." error={errors.perNode ?? fe("policy.bandwidth.per_node_bytes_per_second")}>
            {(p) => <input {...p} inputMode="decimal" value={form.perNode} onChange={(e) => set("perNode", e.target.value)} />}
          </Field>
          <Field label="Retention · versions per file" error={errors.retentionVersions ?? fe("policy.retention.versions")}>
            {(p) => <input {...p} type="number" min={0} max={1000} value={form.retentionVersions} onChange={(e) => set("retentionVersions", e.target.value)} />}
          </Field>
          <Field label="Retention · days" hint="Replaced and deleted versions kept on each member for restore." error={errors.retentionDays ?? fe("policy.retention.days")}>
            {(p) => <input {...p} type="number" min={0} max={3650} value={form.retentionDays} onChange={(e) => set("retentionDays", e.target.value)} />}
          </Field>
          <div className="sh-span">
            <Field
              label="Exclusions · one pattern per line"
              hint={
                <>
                  Share-relative; <code>*.tmp</code>, <code>/build/</code>, <code>logs/**/*.gz</code>. Never indexed or replicated.
                </>
              }
              error={errors.exclusions ?? (err?.field?.startsWith("policy.exclusions") ? err.message : undefined)}
            >
              {(p) => <textarea {...p} rows={4} spellCheck={false} className="mono" value={form.exclusions} onChange={(e) => set("exclusions", e.target.value)} />}
            </Field>
          </div>
        </div>
        <p className="muted small">Copies per zone are set under Placement, where the plan can be previewed first.</p>
        {err && !err.field ? <InlineError error={err} /> : null}
      </form>
    </Dialog>
  );
}

function Windows({
  form,
  set,
  error,
}: {
  form: PolicyForm;
  set: <K extends keyof PolicyForm>(k: K, v: PolicyForm[K]) => void;
  error: string | undefined;
}) {
  const update = (i: number, w: PolicyForm["windows"][number]) => set("windows", form.windows.map((x, j) => (j === i ? w : x)));
  return (
    <div className="stack">
      {form.windows.map((w, i) => (
        <fieldset key={i} className="panel stack">
          <legend>Window {i + 1}</legend>
          <div className="form-row">
            <Field label="Start (UTC)">{(p) => <input {...p} type="time" value={w.start} required onChange={(e) => update(i, { ...w, start: e.target.value })} />}</Field>
            <Field label="End (UTC)" hint="Before start wraps past midnight.">
              {(p) => <input {...p} type="text" inputMode="numeric" pattern="([01][0-9]|2[0-4]):[0-5][0-9]" value={w.end} required onChange={(e) => update(i, { ...w, end: e.target.value })} />}
            </Field>
          </div>
          <div className="badges" role="group" aria-label={`Window ${i + 1} days (none = every day)`}>
            {WEEKDAYS.map((d: Weekday) => (
              <label key={d} className="inline-check">
                <input
                  type="checkbox"
                  checked={w.days.includes(d)}
                  onChange={(e) => update(i, { ...w, days: e.target.checked ? [...w.days, d] : w.days.filter((x) => x !== d) })}
                />
                {d}
              </label>
            ))}
          </div>
          <button type="button" onClick={() => set("windows", form.windows.filter((_, j) => j !== i))} aria-label={`Remove window ${i + 1}`}>
            Remove window
          </button>
        </fieldset>
      ))}
      <button type="button" onClick={() => set("windows", [...form.windows, { days: [], start: "22:00", end: "06:00" }])} disabled={form.windows.length >= 32}>
        Add window
      </button>
      {error ? (
        <p className="field-error" role="alert">
          {error}
        </p>
      ) : null}
    </div>
  );
}
