// Shares section (card 25): the share inventory, and one page per share at
// /shares/{id}. Shares are created, paused and assigned servers in dialogs;
// replication only: nothing here publishes content.

import "./shares.css";
import { useCallback, useEffect, useId, useMemo, useState, type FormEvent, type Ref } from "react";
import type { ApiError } from "../api/client";
import { shares as sharesApi, type PlacementStatus, type ShareDoc } from "../api/shares";
import type { Session } from "../api/types";
import { Empty, ErrorState, Loading } from "../components/States";
import type { Section } from "../nav";
import { linkHandler, navigate, useLocation } from "../router";
import { canEdit, useLabels, usePoll, type Labels } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { Card, Dialog, PageHeader, ReviewDialog, StatusBadge, useToast } from "../ui";
import { AssignDialog, type AssignTarget } from "./Members";
import { copiesSummary, formatBytes, formatCount, matches, pageOf, repairProgress, scheduleSummary, settleLimited, sharePath, transferText, validShareName } from "./model";
import { ShareDetail } from "./ShareDetail";
import { listShares, type ShareStat } from "./stats";

export function SharesPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const labels = useLabels();
  const m = /^\/shares\/([^/]+)$/.exec(loc.path);
  if (m) return <ShareDetail id={decodeURIComponent(m[1]!)} tab={loc.hash} session={session} labels={labels} headingRef={headingRef} onListChanged={labels.reload} />;
  return <ShareList section={section} session={session} labels={labels} headingRef={headingRef} onListChanged={labels.reload} />;
}

interface Health {
  placement?: PlacementStatus;
  conflicts?: number;
  error?: ApiError;
}

const HEALTH_MAX = 200;
const PAGE = 25;

type StateFilter = "" | "active" | "paused" | "unassigned" | "under" | "conflicts";
type ListDialog = { kind: "create" } | { kind: "pause"; paused: boolean } | { kind: "assign" } | null;

function ShareList({
  section,
  session,
  labels,
  headingRef,
  onListChanged,
}: {
  section: Section;
  session: Session;
  labels: Labels;
  headingRef: Ref<HTMLHeadingElement>;
  onListChanged: () => void;
}) {
  const edit = canEdit(session);
  const toast = useToast();
  const [list, setList] = useState<ShareDoc[] | null>(null);
  const [stats, setStats] = useState<Record<string, ShareStat> | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [health, setHealth] = useState<Record<string, Health>>({});
  const [q, setQ] = useState("");
  const [state, setState] = useState<StateFilter>("");
  const [page, setPage] = useState(0);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [dialog, setDialog] = useState<ListDialog>(null);

  const load = useCallback(async (signal?: AbortSignal) => {
    try {
      const res = await listShares(signal);
      if (signal?.aborted) return;
      const items = res.items.sort((a, b) => a.name.localeCompare(b.name));
      setList(items);
      setStats(res.stats);
      setError(null);
      // Placement for every share (bounded), a few requests at a time; the
      // conflict count too when the list did not carry it.
      const next: Record<string, Health> = {};
      const queue = items.slice(0, HEALTH_MAX);
      const worker = async () => {
        for (let s = queue.shift(); s; s = queue.shift()) {
          const id = s.id;
          try {
            const known = res.stats?.[id]?.conflicts;
            const [placement, conflicts] = await Promise.all([sharesApi.placement(id, signal), known === undefined ? sharesApi.conflicts(id, signal).then((c) => c.total) : known]);
            next[id] = { placement, conflicts };
          } catch (e) {
            next[id] = { error: toApiError(e) };
          }
        }
      };
      await Promise.all(Array.from({ length: 6 }, worker));
      if (!signal?.aborted) setHealth(next);
    } catch (e) {
      if (!signal?.aborted) setError(toApiError(e));
    }
  }, []);
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  usePoll(() => void load(), 30_000, dialog === null);

  const membersOf = (id: string) => health[id]?.placement?.zones.reduce((n, z) => n + z.members, 0);
  const conflictsOf = (id: string) => stats?.[id]?.conflicts ?? health[id]?.conflicts;

  const shown = useMemo(() => {
    if (!list) return [];
    return list.filter((s) => {
      if (!matches(q, s.name, s.description)) return false;
      const h = health[s.id];
      const members = membersOf(s.id) ?? 0;
      switch (state) {
        case "active":
          return !s.paused && members > 0;
        case "paused":
          return s.paused;
        case "unassigned":
          return !!h?.placement && members === 0;
        case "under":
          return !!h?.placement?.under_replicated;
        case "conflicts":
          return (conflictsOf(s.id) ?? 0) > 0;
      }
      return true;
    });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [list, health, stats, q, state]);
  useEffect(() => setPage(0), [q, state]);
  // Drop selections that left the list.
  useEffect(() => {
    if (list) setSelected((s) => new Set([...s].filter((id) => list.some((x) => x.id === id))));
  }, [list]);
  const pg = pageOf(shown, page, PAGE);
  const pageIds = pg.items.map((s) => s.id);
  const allOnPage = pageIds.length > 0 && pageIds.every((id) => selected.has(id));
  const chosen = useMemo(() => (list ?? []).filter((s) => selected.has(s.id)), [list, selected]);
  const toggle = (id: string, on: boolean) =>
    setSelected((s) => {
      const n = new Set(s);
      if (on) n.add(id);
      else n.delete(id);
      return n;
    });
  const changed = (message: string) => {
    toast({ tone: "good", title: message });
    setDialog(null);
    onListChanged();
    void load();
  };

  return (
    <>
      <PageHeader ref={headingRef} title={section.title} summary={section.summary} />
      <div className="sh-page">
        <Card
          title={list ? `Share inventory · ${formatCount(list.length)}` : "Share inventory"}
          titleId="area-list"
          actions={
            <>
              <a className="button" href="/zones#placement" onClick={linkHandler("/zones#placement")}>
                File placement
              </a>
              {edit ? (
                <button type="button" className="primary" onClick={() => setDialog({ kind: "create" })}>
                  Create share
                </button>
              ) : null}
            </>
          }
        >
          <div className="sh-tools">
            <input type="search" aria-label="Search shares" value={q} placeholder="Find share by name" onChange={(e) => setQ(e.target.value)} />
            <select aria-label="Share state" value={state} onChange={(e) => setState(e.target.value as StateFilter)}>
              <option value="">All states</option>
              <option value="active">Active</option>
              <option value="paused">Paused</option>
              <option value="unassigned">Unassigned</option>
              <option value="under">Under-replicated</option>
              <option value="conflicts">Conflict</option>
            </select>
          </div>
          {edit && chosen.length ? (
            <div className="bulkbar" role="region" aria-label="Selected shares">
              <span>{chosen.length} selected</span>
              <button type="button" onClick={() => setDialog({ kind: "assign" })}>
                Assign servers
              </button>
              <button type="button" disabled={chosen.every((s) => s.paused)} onClick={() => setDialog({ kind: "pause", paused: true })}>
                Pause
              </button>
              <button type="button" disabled={chosen.every((s) => !s.paused)} onClick={() => setDialog({ kind: "pause", paused: false })}>
                Resume
              </button>
              <button type="button" onClick={() => setSelected(new Set())}>
                Clear selection
              </button>
            </div>
          ) : null}
          {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
          {!list && !error ? <Loading label="Loading shares" /> : null}
          {list && list.length === 0 ? (
            <Empty title="No shares yet">{edit ? "Create a share to start assigning servers." : "An operator creates shares and assigns servers."}</Empty>
          ) : null}
          {list && list.length > 0 && shown.length === 0 ? <Empty title="No matching shares" /> : null}
          {pg.items.length ? (
            <div className="table-wrap">
              <table className="table sh-table">
                <caption className="visually-hidden">Shares</caption>
                <thead>
                  <tr>
                    {edit ? (
                      <th scope="col" className="col-check">
                        <input
                          type="checkbox"
                          aria-label="Select all shares on this page"
                          checked={allOnPage}
                          onChange={(e) => setSelected((s) => new Set(e.target.checked ? [...s, ...pageIds] : [...s].filter((id) => !pageIds.includes(id))))}
                        />
                      </th>
                    ) : null}
                    <th scope="col">Share</th>
                    <th scope="col">Status</th>
                    <th scope="col" className="num">
                      Members
                    </th>
                    <th scope="col" className="num col-opt">
                      Size
                    </th>
                    <th scope="col" className="num">
                      Now
                    </th>
                    <th scope="col" className="num">
                      Conflicts
                    </th>
                    <th scope="col" className="col-opt">
                      Policy
                    </th>
                    <th scope="col">
                      <span className="visually-hidden">Manage</span>
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {pg.items.map((s) => (
                    <ShareRow
                      key={s.id}
                      s={s}
                      h={health[s.id]}
                      stat={stats?.[s.id]}
                      conflicts={conflictsOf(s.id)}
                      select={edit ? { on: selected.has(s.id), set: (on) => toggle(s.id, on) } : undefined}
                    />
                  ))}
                </tbody>
              </table>
            </div>
          ) : null}
          {pg.pages > 1 ? (
            <nav className="pager" aria-label="Share pages">
              <button type="button" disabled={pg.page === 0} onClick={() => setPage(pg.page - 1)}>
                Previous
              </button>
              <span>
                Page {pg.page + 1} of {pg.pages}
              </span>
              <button type="button" disabled={pg.page >= pg.pages - 1} onClick={() => setPage(pg.page + 1)}>
                Next
              </button>
            </nav>
          ) : null}
          {list && list.length > HEALTH_MAX ? <p className="muted small">Members, size and placement are shown for the first {HEALTH_MAX} shares by name.</p> : null}
        </Card>
      </div>
      {dialog?.kind === "create" ? (
        <CreateShare
          onClose={() => setDialog(null)}
          onCreated={(s) => {
            toast({ tone: "good", title: `Created share ${s.name}` });
            onListChanged();
            navigate(sharePath(s.id, "members"));
          }}
        />
      ) : null}
      {dialog?.kind === "pause" ? (
        <PauseShares
          shares={chosen.filter((s) => s.paused !== dialog.paused)}
          paused={dialog.paused}
          membersOf={membersOf}
          onClose={() => setDialog(null)}
          onDone={(message, failed) => {
            setSelected(new Set(failed));
            changed(message);
          }}
          onPartial={() => void load()}
        />
      ) : null}
      {dialog?.kind === "assign" ? <BulkAssign shares={chosen} labels={labels} onClose={() => setDialog(null)} onDone={changed} /> : null}
    </>
  );
}

function ShareRow({
  s,
  h,
  stat,
  conflicts,
  select,
}: {
  s: ShareDoc;
  h: Health | undefined;
  stat: ShareStat | undefined;
  conflicts: number | undefined;
  select: { on: boolean; set: (on: boolean) => void } | undefined;
}) {
  const st = h?.placement;
  const members = st ? st.zones.reduce((n, z) => n + z.members, 0) : undefined;
  const r = st ? repairProgress(st) : undefined;
  const rate = transferText(stat?.transfer_bps);
  const to = sharePath(s.id);
  const toConflicts = sharePath(s.id, "conflicts");
  const badges = (
    <span className="badges">
      {s.paused ? <StatusBadge tone="warn">Paused</StatusBadge> : members === 0 ? <StatusBadge>Unassigned</StatusBadge> : <StatusBadge tone="good">Active</StatusBadge>}
      {conflicts ? <StatusBadge tone="bad">Conflict</StatusBadge> : null}
      {st?.under_replicated ? <StatusBadge tone="bad">Under-replicated</StatusBadge> : null}
    </span>
  );
  return (
    <tr aria-selected={select ? select.on : undefined}>
      {select ? (
        <td className="col-check">
          <input type="checkbox" aria-label={`Select ${s.name}`} checked={select.on} onChange={(e) => select.set(e.target.checked)} />
        </td>
      ) : null}
      <th scope="row" className="sh-name">
        <a href={to} onClick={linkHandler(to)}>
          {s.name}
        </a>
        {s.description ? <span className="sh-sub">{s.description}</span> : null}
        {/* Phones: the pinned actions cover the Status column, so the state also sits under the name. */}
        <span className="sh-phone-status">{badges}</span>
      </th>
      <td className="sh-status-col">
        {badges}
        {h?.error ? <span className="sh-sub bad-text">{h.error.message}</span> : r?.pending ? <span className="sh-sub">{formatCount(r.pending)} paths in repair</span> : null}
      </td>
      <td className="num">{members === undefined ? "…" : formatCount(members)}</td>
      <td className="num col-opt">
        {st ? formatBytes(st.logical_bytes) : "…"}
        {st ? <span className="sh-sub">{formatCount(st.logical_files)} files</span> : null}
      </td>
      <td className="num">{rate ?? <span className="muted">—</span>}</td>
      <td className="num">
        {conflicts === undefined ? (
          "…"
        ) : conflicts > 0 ? (
          <a className="bad-text" href={toConflicts} onClick={linkHandler(toConflicts)} aria-label={`${formatCount(conflicts)} open conflicts in ${s.name}`}>
            {formatCount(conflicts)}
          </a>
        ) : (
          "0"
        )}
      </td>
      <td className="col-opt">
        {scheduleSummary(s.policy)}
        <span className="sh-sub">{copiesSummary(s.policy.placement)}</span>
      </td>
      <td>
        <div className="sh-row-actions">
          <a className="button" href={to} onClick={linkHandler(to)} aria-label={`Manage ${s.name}`}>
            Manage
          </a>
        </div>
      </td>
    </tr>
  );
}

function CreateShare({ onClose, onCreated }: { onClose: () => void; onCreated: (s: ShareDoc) => void }) {
  const formId = useId();
  const [name, setName] = useState("");
  const [desc, setDesc] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const bad = name !== "" && !validShareName(name);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      onCreated(await sharesApi.create({ name: name.trim(), ...(desc.trim() ? { description: desc.trim() } : {}) }));
    } catch (err) {
      setError(toApiError(err));
      setBusy(false);
    }
  };
  return (
    <Dialog
      open
      title="Create share"
      onClose={onClose}
      dismissible={!busy}
      footer={
        <>
          <button type="button" onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <button type="submit" form={formId} className="primary" disabled={busy || !name || bad}>
            Create share
          </button>
        </>
      }
    >
      <form id={formId} className="sh-dialog-body" onSubmit={submit}>
        <Field label="Name" hint="Start with a letter. Use letters, numbers, underscores or hyphens." error={bad ? "Not a valid share name." : fieldError(error, "name")}>
          {(p) => <input {...p} value={name} maxLength={64} required autoComplete="off" data-autofocus onChange={(e) => setName(e.target.value)} />}
        </Field>
        <Field label="Description (optional)" error={fieldError(error, "description")}>
          {(p) => <input {...p} value={desc} maxLength={1024} onChange={(e) => setDesc(e.target.value)} />}
        </Field>
        <p className="muted small">
          New shares start unassigned. They replicate continuously, keep 10 versions for 14 days and place a full copy on every receiving member;
          change this afterwards.
        </p>
        {error && !error.field ? <InlineError error={error} /> : null}
      </form>
    </Dialog>
  );
}

function PauseShares({
  shares,
  paused,
  membersOf,
  onClose,
  onDone,
  onPartial,
}: {
  /** Selected shares whose state actually changes. */
  shares: ShareDoc[];
  paused: boolean;
  membersOf: (id: string) => number | undefined;
  onClose: () => void;
  onDone: (message: string, failed: string[]) => void;
  onPartial: () => void;
}) {
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const verb = paused ? "Pause" : "Resume";
  const members = shares.reduce((n, s) => n + (membersOf(s.id) ?? 0), 0);
  const one = shares.length === 1 ? shares[0] : undefined;
  const confirm = async () => {
    setBusy(true);
    setError("");
    const res = await settleLimited(shares, 4, (s) => sharesApi.pause(s.id, s.revision, paused, paused ? reason.trim() || undefined : undefined));
    const failed = shares.filter((_, i) => res[i]!.status === "rejected");
    setBusy(false);
    const done = shares.length - failed.length;
    if (failed.length === 0) {
      onDone(one ? `${one.name} ${paused ? "paused" : "resumed"}` : `${done} shares ${paused ? "paused" : "resumed"}`, []);
      return;
    }
    const why = toApiError((res.find((r) => r.status === "rejected") as PromiseRejectedResult).reason).message;
    setError(`${done} of ${shares.length} ${paused ? "paused" : "resumed"}. Failed: ${failed.map((s) => s.name).join(", ")} — ${why}`);
    onPartial();
  };
  return (
    <ReviewDialog
      open
      title={one ? `${verb} ${one.name}` : `${verb} ${shares.length} shares`}
      changes={[{ label: "Transfers", before: paused ? "Running" : "Paused", after: paused ? "Paused" : "Running" }]}
      impact={
        <>
          Affects transfers for all {formatCount(members)} members of {one ? "this share" : "these shares"}.
          {paused ? " Indexing continues; nothing is sent or received until resumed." : ""}
          {one ? null : (
            <ul className="sh-names">
              {shares.map((s) => (
                <li key={s.id}>{s.name}</li>
              ))}
            </ul>
          )}
          {paused ? (
            <Field label="Reason (optional, shown with the paused state)">
              {(p) => <input {...p} value={reason} maxLength={256} onChange={(e) => setReason(e.target.value)} />}
            </Field>
          ) : null}
        </>
      }
      confirmLabel={one ? `${verb} share` : `${verb} ${shares.length} shares`}
      busy={busy}
      error={error || undefined}
      onConfirm={() => void confirm()}
      onClose={onClose}
    />
  );
}

/** Loads the selected shares' members, then opens the assign dialog for all of them. */
function BulkAssign({ shares, labels, onClose, onDone }: { shares: ShareDoc[]; labels: Labels; onClose: () => void; onDone: (message: string) => void }) {
  const [targets, setTargets] = useState<AssignTarget[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const ids = shares.map((s) => s.id).join(",");
  useEffect(() => {
    const ctl = new AbortController();
    Promise.all(shares.map(async (share) => ({ share, members: await sharesApi.members(share.id, ctl.signal) }))).then(
      (t) => !ctl.signal.aborted && setTargets(t),
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [ids]);
  if (targets) return <AssignDialog targets={targets} labels={labels} onClose={onClose} onDone={onDone} />;
  return (
    <Dialog open title={`Assign servers · ${shares.length} share${shares.length === 1 ? "" : "s"}`} onClose={onClose}>
      {error ? <ErrorState error={error} /> : <Loading label="Loading members" />}
    </Dialog>
  );
}
