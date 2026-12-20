// Conflicts, retained versions and restore (card 24 API): settle a
// concurrent edit on the member that detected it, restore a retained
// version (its hash is verified first; the current file is retained), and
// follow each action until the member reports it done or failed. PG3:
// each conflict and retained version explains the rule that decided it
// with both version vectors, and resolves or restores in place.

import { useCallback, useEffect, useMemo, useState } from "react";
import type { ApiError } from "../api/client";
import {
  shares as sharesApi,
  type ConflictResolution,
  type NodeConflict,
  type NodeVersion,
  type ShareActionRecord,
  type ShareActionRequest,
  type ShareConflicts,
  type ShareVersions,
} from "../api/shares";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { linkHandler, navigate } from "../router";
import { ago, usePoll, when } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import { Card, Dialog, ReviewDialog, StatusBadge } from "../ui";
import { Explain, RuleBadge } from "./Explain";
import { allNodes, formatBytes, formatCount, matches, pageOf, sharePath } from "./model";
import type { ShareCtx } from "./ShareDetail";
import { ruleText } from "./versions";

/** In-place resolution buttons (label, resolution). */
export const quickResolutions: { res: ConflictResolution; label: string }[] = [
  { res: "keep_current", label: "Keep winner" },
  { res: "keep_copy", label: "Keep copy" },
  { res: "keep_both", label: "Keep both" },
];

const resolutionText: Record<ConflictResolution, string> = {
  keep_both: "Keep both (copy becomes a normal file)",
  keep_current: "Keep current (delete the copy; it is retained)",
  keep_copy: "Keep the copy (replace current; current is retained)",
};

const reasonText: Record<NodeVersion["reason"], string> = { replaced: "Replaced", deleted: "Deleted", restored: "Replaced by restore" };

export interface ShareHistory {
  conflicts: ShareConflicts | null;
  versions: ShareVersions | null;
  actions: ShareActionRecord[] | null;
  error: ApiError | null;
  pending: boolean;
  node: string;
  setNode: (id: string) => void;
  path: string;
  setPath: (p: string) => void;
  load: () => Promise<void>;
  nameOf: (id: string) => string;
  /** Sends a restore or resolve action; null on success. */
  act: (what: string, req: ShareActionRequest) => Promise<ApiError | null>;
}

/** Conflicts, retained versions and action history of one share, polled. */
export function useShareHistory(ctx: ShareCtx): ShareHistory {
  const { share, placement, attempt } = ctx;
  const [conflicts, setConflicts] = useState<ShareConflicts | null>(null);
  const [versions, setVersions] = useState<ShareVersions | null>(null);
  const [actions, setActions] = useState<ShareActionRecord[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [node, setNode] = useState("");
  const [path, setPath] = useState("");

  const names = useMemo(() => {
    const m = new Map<string, string>();
    for (const n of placement ? allNodes(placement) : []) m.set(n.node_id, n.name || n.node_id);
    return m;
  }, [placement]);
  const nameOf = useCallback((id: string) => names.get(id) ?? id, [names]);

  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const [c, v, a] = await Promise.all([
          sharesApi.conflicts(share.id, signal),
          sharesApi.versions(share.id, { node_id: node, path: path.trim() }, signal),
          sharesApi.actions(share.id, signal),
        ]);
        if (signal?.aborted) return;
        setConflicts(c);
        setVersions(v);
        setActions(a.items);
        setError(null);
      } catch (e) {
        if (!signal?.aborted) setError(toApiError(e));
      }
    },
    [share.id, node, path],
  );
  useEffect(() => {
    const ctl = new AbortController();
    const t = setTimeout(() => void load(ctl.signal), 250);
    return () => {
      clearTimeout(t);
      ctl.abort();
    };
  }, [load]);
  const pending = actions?.some((a) => a.state === "pending") ?? false;
  usePoll(() => void load(), pending ? 3_000 : 15_000);

  const act = (what: string, req: ShareActionRequest) =>
    attempt(what, async () => {
      await sharesApi.createAction(share.id, req);
      await load();
    });

  return { conflicts, versions, actions, error, pending, node, setNode, path, setPath, load: () => load(), nameOf, act };
}

/** Summary card beside the sync policy: open conflicts and retained versions. */
export function VersionsSummary({ ctx, h }: { ctx: ShareCtx; h: ShareHistory }) {
  const { share, edit } = ctx;
  const [resolving, setResolving] = useState<NodeConflict | null>(null);
  const total = h.conflicts?.total ?? 0;
  const first = h.conflicts?.items[0];
  const toConflicts = sharePath(share.id, "conflicts");
  const toVersions = sharePath(share.id, "versions");
  return (
    <Card
      title="Versions"
      level={3}
      actions={
        total > 0 ? (
          edit && total === 1 && first ? (
            <button type="button" className="danger" onClick={() => setResolving(first)}>
              Resolve conflict
            </button>
          ) : (
            <button type="button" className={edit ? "danger" : undefined} onClick={() => navigate(toConflicts)}>
              {edit ? "Resolve conflicts" : "View conflicts"}
            </button>
          )
        ) : (
          <a className="button" href={toVersions} onClick={linkHandler(toVersions)}>
            {edit ? "Restore version" : "View versions"}
          </a>
        )
      }
    >
      <div className="sh-lines">
        {!h.conflicts && !h.error ? <Loading label="Loading versions" /> : null}
        {h.error && !h.conflicts ? <p className="bad-text">{h.error.message}</p> : null}
        {h.conflicts ? (
          <>
            <p>
              {first ? (
                <>
                  <span className="mono">{first.path}</span> · {h.nameOf(first.node_id)}
                  {total > 1 ? ` and ${formatCount(total - 1)} more` : ""}
                </>
              ) : h.versions ? (
                `${formatCount(h.versions.total)} retained version${h.versions.total === 1 ? "" : "s"} · ${formatBytes(h.versions.bytes)}`
              ) : (
                "—"
              )}
            </p>
            <p className="muted">{total > 0 ? `${formatCount(total)} concurrent edit${total === 1 ? "" : "s"} need review` : "No open conflicts"}</p>
          </>
        ) : null}
      </div>
      {resolving ? <ResolveDialog c={resolving} h={h} onClose={() => setResolving(null)} /> : null}
    </Card>
  );
}

export function Conflicts({ ctx, h }: { ctx: ShareCtx; h: ShareHistory }) {
  const { members, edit } = ctx;
  const { conflicts, versions, actions, error, pending, nameOf } = h;
  const [vq, setVq] = useState("");
  const [vpage, setVpage] = useState(0);
  const [resolving, setResolving] = useState<{ c: NodeConflict; res: ConflictResolution } | null>(null);
  const [restoring, setRestoring] = useState<NodeVersion | null>(null);
  const [why, setWhy] = useState<NodeVersion | null>(null);
  useEffect(() => setVpage(0), [vq, h.node, h.path]);

  const shownVersions = (versions?.items ?? []).filter((v) => matches(vq, v.path, nameOf(v.node_id), v.reason));
  const vpg = pageOf(shownVersions, vpage, 50);
  const nodeOpts = [{ value: "", label: "All members" }, ...members.map((m) => ({ value: m.node_id, label: nameOf(m.node_id), hint: m.path }))];

  return (
    <>
      <Card title={conflicts ? `Conflicts · ${formatCount(conflicts.total)}` : "Conflicts"} titleId="area-conflicts">
        <div className="sh-lines">
          <p className="muted small">
            Version history decides which edit wins, never clocks. When two members edit the same file concurrently, the winner stays in place and
            the other version is kept as a conflict copy until you settle it on the member that holds it.
          </p>
          {error ? <ErrorState error={error} onRetry={() => void h.load()} /> : null}
          {!conflicts && !error ? <Loading label="Loading conflicts" /> : null}
          {conflicts && conflicts.items.length === 0 ? <p className="ok-line">No open conflicts.</p> : null}
          {conflicts && conflicts.total > conflicts.items.length ? (
            <p className="muted small">Showing the newest {conflicts.items.length}; members report at most 100 each.</p>
          ) : null}
          {conflicts?.items.length ? (
            <ul className="sh-conflicts" aria-label="Open conflicts">
              {conflicts.items.map((c) => (
                <ConflictRow key={`${c.node_id}/${c.id}`} c={c} h={h} edit={edit} onResolve={(res) => setResolving({ c, res })} />
              ))}
            </ul>
          ) : null}
        </div>
      </Card>

      <Card
        title="Versions and restore"
        titleId="area-versions"
        meta={versions ? `${formatCount(versions.total)} retained · ${formatBytes(versions.bytes)}` : undefined}
      >
        <div className="sh-filters">
          <Field label="Member">{(p) => <Combobox id={p.id} value={h.node} options={nodeOpts} onChange={h.setNode} placeholder="All members" />}</Field>
          <Field label="Exact path">
            {(p) => <input {...p} className="mono" value={h.path} placeholder="Share-relative, e.g. site/index.html" onChange={(e) => h.setPath(e.target.value)} />}
          </Field>
          <Field label="Filter list">{(p) => <input {...p} type="search" value={vq} placeholder="Path, member or reason" onChange={(e) => setVq(e.target.value)} />}</Field>
        </div>
        {!versions && !error ? <Loading label="Loading versions" /> : null}
        {versions && shownVersions.length === 0 ? (
          <Empty title="No retained versions">Retention follows the share's sync policy; replaced and deleted files appear here.</Empty>
        ) : null}
        {vpg.items.length ? (
          <div className="table-wrap">
            <table className="table compact sh-table">
              <caption className="visually-hidden">Retained versions</caption>
              <thead>
                <tr>
                  <th scope="col">Path</th>
                  <th scope="col">Member</th>
                  <th scope="col" className="num col-opt">
                    Size
                  </th>
                  <th scope="col" className="col-opt">
                    Modified
                  </th>
                  <th scope="col">Retained</th>
                  <th scope="col">Why</th>
                  {edit ? (
                    <th scope="col">
                      <span className="visually-hidden">Restore</span>
                    </th>
                  ) : null}
                </tr>
              </thead>
              <tbody>
                {vpg.items.map((v) => (
                  <tr key={`${v.node_id}/${v.id}`}>
                    <td className="sh-path">{v.path}</td>
                    <td>{nameOf(v.node_id)}</td>
                    <td className="num col-opt">{formatBytes(v.size)}</td>
                    <td className="col-opt small">{when(v.mtime)}</td>
                    <td className="small">
                      {reasonText[v.reason]} · {ago(v.retained_at)}
                    </td>
                    <td>
                      {v.decision ? (
                        <button
                          type="button"
                          className="sh-why"
                          aria-label={`Why ${v.path} was retained on ${nameOf(v.node_id)}: ${ruleText[v.decision.rule]}`}
                          onClick={() => setWhy(v)}
                        >
                          <RuleBadge rule={v.decision.rule} />
                        </button>
                      ) : (
                        <span className="muted small">Not recorded</span>
                      )}
                    </td>
                    {edit ? (
                      <td>
                        <div className="sh-row-actions">
                          <button type="button" aria-label={`Restore ${v.path} from ${ago(v.retained_at)} on ${nameOf(v.node_id)}`} onClick={() => setRestoring(v)}>
                            Restore
                          </button>
                        </div>
                      </td>
                    ) : null}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : null}
        {vpg.pages > 1 ? (
          <nav className="pager" aria-label="Version pages">
            <button type="button" disabled={vpg.page === 0} onClick={() => setVpage(vpg.page - 1)}>
              Previous
            </button>
            <span>
              Page {vpg.page + 1} of {vpg.pages}
            </span>
            <button type="button" disabled={vpg.page >= vpg.pages - 1} onClick={() => setVpage(vpg.page + 1)}>
              Next
            </button>
          </nav>
        ) : null}
      </Card>

      {actions?.length ? (
        <Card title="Restore and resolve history" level={3}>
          <ul className="activity" aria-live="polite">
            {actions.slice(0, 50).map((a) => (
              <li key={a.action.id}>
                <StatusBadge tone={a.state === "done" ? "good" : a.state === "failed" ? "bad" : "warn"}>{a.state}</StatusBadge>
                <span>
                  {a.action.kind === "restore" ? "Restore" : `Resolve (${(a.action.resolution ?? "").replace("_", " ")})`} <span className="mono">{a.action.path}</span> on{" "}
                  {nameOf(a.node_id)}
                </span>
                {a.message ? <span className="muted small">{a.message}</span> : null}
                <time className="muted small" dateTime={a.created_at}>
                  {ago(a.created_at)}
                </time>
              </li>
            ))}
          </ul>
          {pending ? <p className="muted small">Pending actions run when the member receives its next snapshot.</p> : null}
        </Card>
      ) : null}

      {resolving ? <ResolveDialog c={resolving.c} initial={resolving.res} h={h} onClose={() => setResolving(null)} /> : null}
      {restoring ? <RestoreDialog v={restoring} h={h} busy={ctx.busy} onClose={() => setRestoring(null)} /> : null}
      {why ? (
        <WhyDialog
          v={why}
          h={h}
          edit={edit}
          onRestore={() => {
            setRestoring(why);
            setWhy(null);
          }}
          onClose={() => setWhy(null)}
        />
      ) : null}
    </>
  );
}

/** One open conflict: what happened, the rule (disclosed) and in-place resolutions. */
export function ConflictRow({ c, h, edit, onResolve }: { c: NodeConflict; h: ShareHistory; edit: boolean; onResolve: (res: ConflictResolution) => void }) {
  const [open, setOpen] = useState(false);
  const name = h.nameOf(c.node_id);
  const panel = `why-${c.node_id}-${c.id}`;
  return (
    <li className="sh-conflict">
      <div>
        <strong className="mono">{c.path}</strong>
        <div className="muted small">
          on {name} · detected {ago(c.detected_at)} · copy <span className="mono">{c.copy_path}</span> ({formatBytes(c.copy_size)})
        </div>
      </div>
      <div className="sh-row-actions sh-wrap">
        <button type="button" aria-expanded={open} aria-controls={panel} onClick={() => setOpen((o) => !o)}>
          {open ? "Hide why" : "Why?"}
        </button>
        {edit
          ? quickResolutions.map((q) => (
              <button key={q.res} type="button" className={q.res === "keep_both" ? undefined : "danger"} aria-label={`${q.label}: ${c.path} on ${name}`} onClick={() => onResolve(q.res)}>
                {q.label}
              </button>
            ))
          : null}
      </div>
      {open ? (
        <div id={panel} className="sh-conflict-why">
          {c.decision ? (
            <Explain d={c.decision} self={c.node_id} nameOf={h.nameOf} copyPath={c.copy_path} />
          ) : (
            <p className="muted small">
              {name} detected this conflict before it recorded version vectors (or runs an older agent): the winner kept the name by the later save
              time, then the larger hash.
            </p>
          )}
        </div>
      ) : null}
    </li>
  );
}

export function ResolveDialog({ c, h, initial = "keep_both", onClose }: { c: NodeConflict; h: ShareHistory; initial?: ConflictResolution; onClose: () => void }) {
  const [res, setRes] = useState<ConflictResolution>(initial);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const name = h.nameOf(c.node_id);
  const resolve = async () => {
    setBusy(true);
    const err = await h.act(`Resolution for ${c.path} sent to ${name}`, { node_id: c.node_id, kind: "resolve", path: c.path, conflict_id: c.id, resolution: res });
    setBusy(false);
    setError(err);
    if (!err) onClose();
  };
  return (
    <Dialog
      open
      title={`Resolve conflict · ${c.path}`}
      onClose={onClose}
      dismissible={!busy}
      footer={
        <>
          <button type="button" onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <button type="button" className="primary" disabled={busy} onClick={() => void resolve()}>
            Resolve
          </button>
        </>
      }
    >
      <div className="sh-dialog-body">
        <p className="muted">
          On {name} · detected {ago(c.detected_at)} · copy <span className="mono">{c.copy_path}</span> ({formatBytes(c.copy_size)})
        </p>
        <Field label="Concurrent edits" hint="Runs on the member that holds the file and replicates like any other change.">
          {(p) => (
            <select {...p} value={res} data-autofocus onChange={(e) => setRes(e.target.value as ConflictResolution)}>
              {(Object.keys(resolutionText) as ConflictResolution[]).map((r) => (
                <option key={r} value={r}>
                  {resolutionText[r]}
                </option>
              ))}
            </select>
          )}
        </Field>
        {c.decision ? <Explain d={c.decision} self={c.node_id} nameOf={h.nameOf} copyPath={c.copy_path} /> : null}
        <InlineError error={error} />
      </div>
    </Dialog>
  );
}

/** Why a version was retained, with a way to restore it. */
function WhyDialog({ v, h, edit, onRestore, onClose }: { v: NodeVersion; h: ShareHistory; edit: boolean; onRestore: () => void; onClose: () => void }) {
  return (
    <Dialog
      open
      title={`Why it was retained · ${v.path}`}
      onClose={onClose}
      footer={
        <>
          <button type="button" onClick={onClose}>
            Close
          </button>
          {edit ? (
            <button type="button" className="primary" onClick={onRestore}>
              Restore this version
            </button>
          ) : null}
        </>
      }
    >
      <div className="sh-dialog-body">
        <p className="muted">
          On {h.nameOf(v.node_id)} · {reasonText[v.reason]} {ago(v.retained_at)} · {formatBytes(v.size)} · saved {when(v.mtime)}
        </p>
        {v.decision ? <Explain d={v.decision} self={v.node_id} nameOf={h.nameOf} /> : null}
      </div>
    </Dialog>
  );
}

export function RestoreDialog({ v, h, busy, onClose }: { v: NodeVersion; h: ShareHistory; busy: boolean; onClose: () => void }) {
  const [error, setError] = useState<ApiError | null>(null);
  const name = h.nameOf(v.node_id);
  const restore = async () => {
    const err = await h.act(`Restore of ${v.path} sent to ${name}`, { node_id: v.node_id, kind: "restore", path: v.path, version_id: v.id });
    setError(err);
    if (!err) onClose();
  };
  return (
    <ReviewDialog
      open
      title={`Restore version · ${v.path}`}
      changes={[
        {
          label: "File",
          before: "Current copy",
          after: `${reasonText[v.reason]} ${ago(v.retained_at)} · ${formatBytes(v.size)}`,
        },
      ]}
      impact={`Runs on ${name}: the version's hash is verified, the current file is retained first, then the restored file replicates to the other members.`}
      confirmLabel="Restore this version"
      busy={busy}
      error={error?.message}
      onConfirm={() => void restore()}
      onClose={onClose}
    />
  );
}
