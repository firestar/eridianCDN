// One share: header with pause/resume and delete, and hash-addressed tabs
// for settings (sync policy), members, placement and conflicts/restore.

import { useCallback, useEffect, useMemo, useState, type FormEvent, type Ref } from "react";
import type { ApiError } from "../api/client";
import { shares as sharesApi, WEEKDAYS, type PlacementStatus, type ShareDoc, type Weekday } from "../api/shares";
import type { Session, ShareMember } from "../api/types";
import { Empty, ErrorState, Loading } from "../components/States";
import { can } from "../access";
import { delivery } from "../delivery/api";
import { serviceHref, servicesOfShare } from "../delivery/serviceModel";
import { useApi } from "../hooks";
import { auditHref } from "../ops/model";
import { PageHeading } from "../pages";
import { linkHandler, navigate } from "../router";
import { canEdit, ConfirmButton, inventoryLink, usePoll, type Labels } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { Conflicts } from "./Conflicts";
import { Members } from "./Members";
import {
  formatRate,
  formToPolicy,
  placementSummary,
  policyToForm,
  scheduleSummary,
  scheduleText,
  SHARES,
  sharePath,
  type PolicyForm,
} from "./model";
import { Placement } from "./Placement";

const tabs = [
  { id: "settings", title: "Settings" },
  { id: "members", title: "Members" },
  { id: "placement", title: "Placement" },
  { id: "conflicts", title: "Conflicts and restore" },
] as const;
type Tab = (typeof tabs)[number]["id"];

export type Run = (what: string, fn: () => Promise<unknown>) => Promise<boolean>;

export interface ShareCtx {
  share: ShareDoc;
  members: ShareMember[];
  placement: PlacementStatus | null;
  edit: boolean;
  busy: boolean;
  run: Run;
  reload: () => Promise<void>;
  labels: Labels;
}

export function ShareDetail({
  id,
  tab: rawTab,
  session,
  labels,
  headingRef,
  onListChanged,
}: {
  id: string;
  tab: string;
  session: Session;
  labels: Labels;
  headingRef: Ref<HTMLHeadingElement>;
  onListChanged: () => void;
}) {
  const edit = canEdit(session);
  const tab: Tab = tabs.find((t) => t.id === rawTab)?.id ?? "settings";
  const [share, setShare] = useState<ShareDoc | null>(null);
  const [members, setMembers] = useState<ShareMember[]>([]);
  const [placement, setPlacement] = useState<PlacementStatus | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [opError, setOpError] = useState<ApiError | null>(null);
  const [notice, setNotice] = useState("");
  const [busy, setBusy] = useState(false);

  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const [s, m, p] = await Promise.all([sharesApi.get(id, signal), sharesApi.members(id, signal), sharesApi.placement(id, signal)]);
        if (signal?.aborted) return;
        setShare(s);
        setMembers(m);
        setPlacement(p);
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

  const run: Run = useCallback(
    async (what, fn) => {
      setBusy(true);
      setOpError(null);
      setNotice("");
      try {
        await fn();
        setNotice(what);
        await load();
        return true;
      } catch (e) {
        const err = toApiError(e);
        setOpError(err);
        if (err.code === "revision_mismatch") await load();
        return false;
      } finally {
        setBusy(false);
      }
    },
    [load],
  );

  const ctx: ShareCtx | null = share ? { share, members, placement, edit, busy, run, reload: () => load(), labels } : null;
  const back = SHARES;
  return (
    <>
      <p className="crumbs">
        <a href={back} onClick={linkHandler(back)}>
          ← All shares
        </a>
      </p>
      <PageHeading ref={headingRef} title={share?.name ?? "Share"} summary={share ? (share.description || share.id) : undefined} />
      {error && !share ? <ErrorState error={error} onRetry={() => void load()} /> : null}
      {!share && !error ? <Loading label="Loading share" /> : null}
      {ctx ? (
        <div className="stack wide">
          <Header ctx={ctx} onDeleted={onListChanged} />
          {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
          <Publication shareId={ctx.share.id} session={session} />
          {notice ? (
            <p className="ok-line" role="status">
              {notice}
            </p>
          ) : null}
          <InlineError error={opError} />
          <nav className="tabs" aria-label="Share views">
            {tabs.map((t) => (
              <a key={t.id} href={sharePath(id, t.id)} aria-current={tab === t.id ? "page" : undefined} onClick={linkHandler(sharePath(id, t.id))}>
                {t.title}
                {t.id === "members" ? ` (${members.length})` : ""}
              </a>
            ))}
          </nav>
          {tab === "settings" ? <Settings ctx={ctx} onSaved={onListChanged} /> : null}
          {tab === "members" ? <Members ctx={ctx} /> : null}
          {tab === "placement" ? <Placement ctx={ctx} /> : null}
          {tab === "conflicts" ? <Conflicts ctx={ctx} /> : null}
        </div>
      ) : null}
    </>
  );
}

function Header({ ctx, onDeleted }: { ctx: ShareCtx; onDeleted: () => void }) {
  const { share, members, placement, edit, busy, run } = ctx;
  const [reason, setReason] = useState("");
  const pause = () =>
    run(share.paused ? "Share resumed." : "Share paused. Indexing continues; transfers stop on every member.", () =>
      sharesApi.pause(share.id, share.revision, !share.paused, share.paused ? undefined : reason.trim() || undefined),
    ).then((ok) => ok && setReason(""));
  const del = async () => {
    if (await run("Share deleted.", () => sharesApi.remove(share.id, share.revision))) {
      onDeleted();
      navigate(SHARES);
    }
  };
  return (
    <section className="panel stack wide" aria-label="Share status">
      <div className="badges big">
        {share.paused ? <span className="badge badge-warn">Paused{share.pause_reason ? ` · ${share.pause_reason}` : ""}</span> : <span className="badge badge-good">Replicating</span>}
        {placement?.under_replicated ? <span className="badge badge-bad">Under-replicated</span> : null}
        <span className="badge badge-muted">{placementSummary(share.policy.placement)}</span>
      </div>
      <div className="actions">
        <a className="button" href={inventoryLink({ share: share.id })} onClick={linkHandler(inventoryLink({ share: share.id }))}>
          Servers with this share
        </a>
        {/* Preview go('Network',{share}) (card 42c): links between two members. */}
        <a className="button" href={`/network?share=${encodeURIComponent(share.id)}#links`} onClick={linkHandler(`/network?share=${encodeURIComponent(share.id)}#links`)}>
          Network links
        </a>
        {edit ? (
          <>
            {!share.paused ? (
              <Field label="Pause reason (optional)">
                {(p) => <input {...p} value={reason} maxLength={256} onChange={(e) => setReason(e.target.value)} />}
              </Field>
            ) : null}
            <button type="button" disabled={busy} onClick={() => void pause()}>
              {share.paused ? "Resume share" : "Pause share"}
            </button>
            <ConfirmButton
              label="Delete share"
              message={members.length ? `Remove its ${members.length} members first; the controller refuses to delete a share in use.` : `Delete ${share.name}? Files on servers are kept.`}
              disabled={busy}
              onConfirm={() => void del()}
            />
          </>
        ) : null}
      </div>
    </section>
  );
}

// ---- publication: services that serve this share (preview "Published paths") ----

function Publication({ shareId, session }: { shareId: string; session: Session }) {
  const reads = can(session, "service.read");
  const [list] = useApi((signal) => (reads ? delivery.services(signal) : Promise.resolve([])), [reads, shareId]);
  const audit = can(session, "audit.read");
  if (!reads && !audit) return null;
  const published = list.state === "ready" ? servicesOfShare(list.data, shareId) : [];
  const publishHref = "/delivery#services";
  return (
    <section className="panel stack wide" aria-labelledby="share-published-h">
      <h2 id="share-published-h">Published paths</h2>
      <p className="muted">Membership alone never publishes files. Only the services below serve this share from edges.</p>
      {reads && list.state === "loading" ? <Loading label="Loading services" /> : null}
      {reads && list.state === "error" ? <InlineError error={list.error} /> : null}
      {reads && list.state === "ready" && published.length === 0 ? <Empty title="No service publishes this share" /> : null}
      {published.length ? (
        <ul className="link-list" aria-label="Services publishing this share">
          {published.map((s) => (
            <li key={s.id}>
              <a href={serviceHref(s.id)} onClick={linkHandler(serviceHref(s.id))}>
                {s.name}
              </a>{" "}
              <span className="mono small">
                {s.domains[0] ?? ""}
                {s.path_prefix}
              </span>
            </li>
          ))}
        </ul>
      ) : null}
      <div className="actions">
        {can(session, "service.edit") ? (
          <a className="button" href={publishHref} onClick={linkHandler(publishHref)}>
            Publish in Delivery
          </a>
        ) : null}
        {audit ? (
          <a className="button" href={auditHref("share", shareId)} onClick={linkHandler(auditHref("share", shareId))}>
            Audit history
          </a>
        ) : null}
      </div>
    </section>
  );
}
// ---- settings: name, description and sync policy ----

function Settings({ ctx, onSaved }: { ctx: ShareCtx; onSaved: () => void }) {
  const { share, edit, busy, run } = ctx;
  const [name, setName] = useState(share.name);
  const [desc, setDesc] = useState(share.description ?? "");
  const [form, setForm] = useState<PolicyForm>(() => policyToForm(share.policy));
  const [err, setErr] = useState<ApiError | null>(null);
  const [baseRev, setBaseRev] = useState(share.revision);
  // A newer revision from someone else resets the form.
  useEffect(() => {
    if (share.revision !== baseRev) {
      setName(share.name);
      setDesc(share.description ?? "");
      setForm(policyToForm(share.policy));
      setBaseRev(share.revision);
    }
  }, [share, baseRev]);

  const { policy, errors } = useMemo(() => formToPolicy(form, share.policy), [form, share.policy]);
  const changes = useMemo(() => {
    const out: string[] = [];
    if (name.trim() !== share.name) out.push(`Name: ${share.name} → ${name.trim()}`);
    if (desc.trim() !== (share.description ?? "")) out.push("Description changed");
    if (scheduleSummary(policy) !== scheduleSummary(share.policy)) out.push(`Schedule: ${scheduleSummary(share.policy)} → ${scheduleSummary(policy)}`);
    const bw = (p: typeof policy) => `${formatRate(p.bandwidth.per_transfer_bytes_per_second)} per transfer, ${formatRate(p.bandwidth.per_node_bytes_per_second)} per server`;
    if (bw(policy) !== bw(share.policy)) out.push(`Bandwidth: ${bw(share.policy)} → ${bw(policy)}`);
    const rt = (p: typeof policy) => `${p.retention.versions} versions, ${p.retention.days} days`;
    if (rt(policy) !== rt(share.policy)) out.push(`Retention: ${rt(share.policy)} → ${rt(policy)}`);
    if ((policy.exclusions ?? []).join("\n") !== (share.policy.exclusions ?? []).join("\n"))
      out.push(`Exclusions: ${(share.policy.exclusions ?? []).length} → ${(policy.exclusions ?? []).length} patterns`);
    return out;
  }, [name, desc, policy, share]);
  const invalid = Object.keys(errors).length > 0;
  const set = <K extends keyof PolicyForm>(k: K, v: PolicyForm[K]) => setForm((f) => ({ ...f, [k]: v }));

  const save = async (e: FormEvent) => {
    e.preventDefault();
    setErr(null);
    const ok = await run("Settings saved. Members apply them with their next snapshot.", async () => {
      try {
        await sharesApi.update(share.id, share.revision, { name: name.trim(), ...(desc.trim() ? { description: desc.trim() } : {}), policy });
      } catch (x) {
        setErr(toApiError(x));
        throw x;
      }
    });
    if (ok) onSaved();
  };
  const fe = (f: string) => fieldError(err, f);

  return (
    <form className="stack wide" onSubmit={save} aria-labelledby="area-settings">
      <h2 id="area-settings" tabIndex={-1}>
        Settings
      </h2>
      <fieldset className="plain" disabled={!edit || busy}>
        <div className="grid">
          <section className="panel stack" aria-labelledby="share-id-h">
            <h3 id="share-id-h">Share</h3>
            <Field label="Name" error={fe("name")}>
              {(p) => <input {...p} value={name} maxLength={64} required onChange={(e) => setName(e.target.value)} />}
            </Field>
            <Field label="Description" error={fe("description")}>
              {(p) => <input {...p} value={desc} maxLength={1024} onChange={(e) => setDesc(e.target.value)} />}
            </Field>
            <p className="muted small mono">{share.id} · revision {share.revision}</p>
          </section>
          <section className="panel stack" aria-labelledby="share-sched-h">
            <h3 id="share-sched-h">Schedule</h3>
            <Field label="When transfers run" error={fe("policy.schedule.mode")}>
              {(p) => (
                <select {...p} value={form.mode} onChange={(e) => set("mode", e.target.value as PolicyForm["mode"])}>
                  {(Object.keys(scheduleText) as PolicyForm["mode"][]).map((m) => (
                    <option key={m} value={m}>
                      {scheduleText[m]}
                    </option>
                  ))}
                </select>
              )}
            </Field>
            {form.mode === "windows" ? <Windows form={form} set={set} error={errors.windows ?? fe("policy.schedule.windows")} /> : null}
            {form.mode === "manual" ? <p className="muted small">Members index changes but transfer only when an operator starts a sync.</p> : null}
          </section>
          <section className="panel stack" aria-labelledby="share-bw-h">
            <h3 id="share-bw-h">Bandwidth</h3>
            <Field label="Per transfer (MiB/s)" hint="Empty = unlimited." error={errors.perTransfer ?? fe("policy.bandwidth.per_transfer_bytes_per_second")}>
              {(p) => <input {...p} inputMode="decimal" value={form.perTransfer} onChange={(e) => set("perTransfer", e.target.value)} />}
            </Field>
            <Field label="Per server (MiB/s)" hint="All of this share's transfers into or out of one server." error={errors.perNode ?? fe("policy.bandwidth.per_node_bytes_per_second")}>
              {(p) => <input {...p} inputMode="decimal" value={form.perNode} onChange={(e) => set("perNode", e.target.value)} />}
            </Field>
          </section>
          <section className="panel stack" aria-labelledby="share-ret-h">
            <h3 id="share-ret-h">Retention</h3>
            <p className="muted small">Replaced and deleted versions kept on each member for restore.</p>
            <Field label="Versions per file" error={errors.retentionVersions ?? fe("policy.retention.versions")}>
              {(p) => <input {...p} type="number" min={0} max={1000} value={form.retentionVersions} onChange={(e) => set("retentionVersions", e.target.value)} />}
            </Field>
            <Field label="Days" error={errors.retentionDays ?? fe("policy.retention.days")}>
              {(p) => <input {...p} type="number" min={0} max={3650} value={form.retentionDays} onChange={(e) => set("retentionDays", e.target.value)} />}
            </Field>
          </section>
          <section className="panel stack" aria-labelledby="share-ex-h">
            <h3 id="share-ex-h">Exclusions</h3>
            <Field
              label="Patterns, one per line"
              hint={
                <>
                  Share-relative; <code>*.tmp</code>, <code>/build/</code>, <code>logs/**/*.gz</code>. Never indexed or replicated.
                </>
              }
              error={errors.exclusions ?? (err?.field?.startsWith("policy.exclusions") ? err.message : undefined)}
            >
              {(p) => <textarea {...p} rows={5} spellCheck={false} className="mono" value={form.exclusions} onChange={(e) => set("exclusions", e.target.value)} />}
            </Field>
          </section>
        </div>
      </fieldset>
      {edit ? (
        <div className="panel stack" aria-live="polite">
          {changes.length ? (
            <>
              <p className="label-like">Pending changes</p>
              <ul className="link-list small">
                {changes.map((c) => (
                  <li key={c}>{c}</li>
                ))}
              </ul>
            </>
          ) : (
            <p className="muted small">No changes.</p>
          )}
          <div className="actions">
            <button type="submit" className="primary" disabled={busy || invalid || changes.length === 0}>
              Save settings
            </button>
            <button
              type="button"
              disabled={busy || changes.length === 0}
              onClick={() => {
                setName(share.name);
                setDesc(share.description ?? "");
                setForm(policyToForm(share.policy));
                setErr(null);
              }}
            >
              Discard
            </button>
          </div>
        </div>
      ) : (
        <p className="muted">You can view this share's settings; changing them needs cluster edit access.</p>
      )}
    </form>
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
