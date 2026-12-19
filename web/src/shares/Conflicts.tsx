// Conflicts, retained versions and restore (card 24 API): settle a
// concurrent edit on the member that detected it, restore a retained
// version (its hash is verified first; the current file is retained), and
// follow each action until the member reports it done or failed.

import { useCallback, useEffect, useMemo, useState } from "react";
import type { ApiError } from "../api/client";
import {
  shares as sharesApi,
  type ConflictResolution,
  type NodeConflict,
  type NodeVersion,
  type ShareActionRecord,
  type ShareConflicts,
  type ShareVersions,
} from "../api/shares";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { ago, ConfirmButton, usePoll, when } from "../servers/common";
import { Field, toApiError } from "../setup";
import { allNodes, formatBytes, formatCount, matches, pageOf } from "./model";
import type { ShareCtx } from "./ShareDetail";

const resolutionText: Record<ConflictResolution, string> = {
  keep_both: "Keep both (copy becomes a normal file)",
  keep_current: "Keep current (delete the copy; it is retained)",
  keep_copy: "Keep the copy (replace current; current is retained)",
};

const reasonText: Record<NodeVersion["reason"], string> = { replaced: "Replaced", deleted: "Deleted", restored: "Replaced by restore" };

export function Conflicts({ ctx }: { ctx: ShareCtx }) {
  const { share, placement, members, edit, run } = ctx;
  const [conflicts, setConflicts] = useState<ShareConflicts | null>(null);
  const [versions, setVersions] = useState<ShareVersions | null>(null);
  const [actions, setActions] = useState<ShareActionRecord[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [node, setNode] = useState("");
  const [path, setPath] = useState("");
  const [vq, setVq] = useState("");
  const [vpage, setVpage] = useState(0);

  const names = useMemo(() => {
    const m = new Map<string, string>();
    for (const n of placement ? allNodes(placement) : []) m.set(n.node_id, n.name || n.node_id);
    return m;
  }, [placement]);
  const nameOf = (id: string) => names.get(id) ?? id;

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
  useEffect(() => setVpage(0), [vq, node, path]);

  const act = (what: string, req: Parameters<typeof sharesApi.createAction>[1]) =>
    run(what, async () => {
      await sharesApi.createAction(share.id, req);
      await load();
    });

  const shownVersions = (versions?.items ?? []).filter((v) => matches(vq, v.path, nameOf(v.node_id), v.reason));
  const vpg = pageOf(shownVersions, vpage, 50);
  const nodeOpts = [{ value: "", label: "All members" }, ...members.map((m) => ({ value: m.node_id, label: nameOf(m.node_id), hint: m.path }))];

  return (
    <div className="stack wide">
      <h2 id="area-conflicts" tabIndex={-1}>
        Conflicts and restore
      </h2>
      <p className="muted">
        Version history decides which edit wins, never clocks. When two members edit the same file concurrently, the winner stays in place and
        the other version is kept as a conflict copy until you settle it. Every action runs on the member that holds the file and replicates
        like any other change.
      </p>
      {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
      {!conflicts && !error ? <Loading label="Loading conflicts" /> : null}

      {conflicts ? (
        <section className="panel stack wide" aria-labelledby="cf-h">
          <h3 id="cf-h">
            Open conflicts <span className="muted small">({formatCount(conflicts.total)})</span>
          </h3>
          {conflicts.items.length === 0 ? <Empty title="No open conflicts" /> : null}
          {conflicts.total > conflicts.items.length ? (
            <p className="muted small">Showing the newest {conflicts.items.length}; members report at most 100 each.</p>
          ) : null}
          {conflicts.items.length ? (
            <ul className="label-list">
              {conflicts.items.map((c) => (
                <ConflictItem key={`${c.node_id}/${c.id}`} c={c} name={nameOf(c.node_id)} edit={edit} onResolve={act} />
              ))}
            </ul>
          ) : null}
        </section>
      ) : null}

      {versions ? (
        <section className="panel stack wide" aria-labelledby="ver-h">
          <h3 id="ver-h">
            Retained versions <span className="muted small">({formatCount(versions.total)} · {formatBytes(versions.bytes)})</span>
          </h3>
          <div className="form-row">
            <Field label="Member">{(p) => <Combobox id={p.id} value={node} options={nodeOpts} onChange={setNode} placeholder="All members" />}</Field>
            <Field label="Exact path" hint="Share-relative, e.g. site/index.html.">
              {(p) => <input {...p} className="mono" value={path} onChange={(e) => setPath(e.target.value)} />}
            </Field>
            <Field label="Filter list">{(p) => <input {...p} type="search" value={vq} onChange={(e) => setVq(e.target.value)} />}</Field>
          </div>
          {shownVersions.length === 0 ? <Empty title="No retained versions">Retention follows the share's settings; replaced and deleted files appear here.</Empty> : null}
          {vpg.items.length ? (
            <div className="table-wrap">
              <table className="table compact">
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
                    {edit ? <th scope="col">Restore</th> : null}
                  </tr>
                </thead>
                <tbody>
                  {vpg.items.map((v) => (
                    <tr key={`${v.node_id}/${v.id}`}>
                      <td className="mono small">{v.path}</td>
                      <td>{nameOf(v.node_id)}</td>
                      <td className="num col-opt">{formatBytes(v.size)}</td>
                      <td className="col-opt small">{when(v.mtime)}</td>
                      <td className="small">
                        {reasonText[v.reason]} · {ago(v.retained_at)}
                      </td>
                      {edit ? (
                        <td>
                          <ConfirmButton
                            label="Restore"
                            className=""
                            name={`Restore ${v.path} from ${ago(v.retained_at)} on ${nameOf(v.node_id)}`}
                            confirmLabel="Restore this version"
                            message={`Put this version back at ${v.path}? The current file is retained first.`}
                            onConfirm={() =>
                              void act(`Restore of ${v.path} sent to ${nameOf(v.node_id)}.`, { node_id: v.node_id, kind: "restore", path: v.path, version_id: v.id })
                            }
                          />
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
        </section>
      ) : null}

      {actions ? (
        <section className="panel stack wide" aria-labelledby="act-h">
          <h3 id="act-h">Restore and resolve history</h3>
          {actions.length === 0 ? <p className="muted">No actions yet.</p> : null}
          {actions.length ? (
            <ul className="activity" aria-live="polite">
              {actions.slice(0, 50).map((a) => (
                <li key={a.action.id}>
                  <span className={`badge badge-${a.state === "done" ? "good" : a.state === "failed" ? "bad" : "warn"}`}>{a.state}</span>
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
          ) : null}
          {pending ? <p className="muted small">Pending actions run when the member receives its next snapshot.</p> : null}
        </section>
      ) : null}
    </div>
  );
}

function ConflictItem({
  c,
  name,
  edit,
  onResolve,
}: {
  c: NodeConflict;
  name: string;
  edit: boolean;
  onResolve: (what: string, req: Parameters<typeof sharesApi.createAction>[1]) => Promise<boolean>;
}) {
  const [res, setRes] = useState<ConflictResolution>("keep_both");
  return (
    <li>
      <div>
        <strong className="mono">{c.path}</strong>
        <div className="muted small">
          on {name} · detected {ago(c.detected_at)} · copy <span className="mono">{c.copy_path}</span> ({formatBytes(c.copy_size)})
        </div>
      </div>
      {edit ? (
        <div className="form-row">
          <Field label="Resolution">
            {(p) => (
              <select {...p} value={res} onChange={(e) => setRes(e.target.value as ConflictResolution)}>
                {(Object.keys(resolutionText) as ConflictResolution[]).map((r) => (
                  <option key={r} value={r}>
                    {resolutionText[r]}
                  </option>
                ))}
              </select>
            )}
          </Field>
          <button
            type="button"
            aria-label={`Resolve ${c.path} on ${name}`}
            onClick={() => void onResolve(`Resolution for ${c.path} sent to ${name}.`, { node_id: c.node_id, kind: "resolve", path: c.path, conflict_id: c.id, resolution: res })}
          >
            Resolve
          </button>
        </div>
      ) : null}
    </li>
  );
}
