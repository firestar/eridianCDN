// Files across servers (PG3): the share's contested and recently changed
// files as each member reports them, and for one file which server holds
// which version: equal, an ancestor, newer or concurrent, compared by
// version vector against a chosen server. Open conflicts at the file are
// resolved and its retained versions restored in place (card 24 actions).

import { Fragment, useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { ApiError } from "../api/client";
import {
  shares as sharesApi,
  type ConflictResolution,
  type FileSyncState,
  type NodeConflict,
  type NodeFileVersion,
  type NodeVersion,
  type ShareFiles,
  type ShareVersions,
} from "../api/shares";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { ago, usePoll } from "../servers/common";
import { Field, toApiError } from "../setup";
import { Card, StatusBadge, type Tone } from "../ui";
import { ConflictRow, ResolveDialog, RestoreDialog, type ShareHistory } from "./Conflicts";
import { Explain, RuleBadge, Vector } from "./Explain";
import { formatBytes, formatCount, matches, pageOf } from "./model";
import type { ShareCtx } from "./ShareDetail";
import { DeleteFileDialog, Uploader } from "./Upload";
import { referenceIndex, relationTo, relationText, ruleText, shortHash, stateText, utcTime, type CopyRelation } from "./versions";

const stateTone: Record<FileSyncState, Tone> = { in_sync: "good", behind: "warn", concurrent: "bad" };
const relationTone: Record<CopyRelation, Tone> = { same: "good", ancestor: "warn", newer: "accent", concurrent: "bad" };

export function Files({ ctx, h }: { ctx: ShareCtx; h: ShareHistory }) {
  const { share } = ctx;
  const [files, setFiles] = useState<ShareFiles | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [q, setQ] = useState("");
  const [state, setState] = useState<"" | FileSyncState>("");
  const [page, setPage] = useState(0);
  const [sel, setSel] = useState("");
  const [deleting, setDeleting] = useState("");

  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const f = await sharesApi.files(share.id, undefined, signal);
        if (signal?.aborted) return;
        setFiles(f);
        setError(null);
      } catch (e) {
        if (!signal?.aborted) setError(toApiError(e));
      }
    },
    [share.id],
  );
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  usePoll(() => void load(), 15_000);
  useEffect(() => setPage(0), [q, state]);

  const shown = (files?.items ?? []).filter((f) => matches(q, f.path) && (!state || f.state === state));
  const pg = pageOf(shown, page, 50);
  const silent = files?.silent ?? [];

  return (
    <Card title="Files across servers" titleId="area-files" meta={files ? `${formatCount(files.total)} files · ${formatCount(files.reporting)} servers reporting` : undefined}>
      <div className="sh-lines">
        <p className="muted small">
          Each server reports its version vector for the share's contested and most recently changed files (up to 100 each). Open a file to see which
          server holds which version and whether they are equal, ancestors or concurrent.
        </p>
        {silent.length ? (
          <p className="muted small">
            Not reporting file versions: {silent.map(h.nameOf).join(", ")} (offline, an older agent, or nothing indexed yet).
          </p>
        ) : null}
      </div>
      {ctx.edit ? <Uploader ctx={ctx} paths={(files?.items ?? []).filter((f) => !f.deleted).map((f) => f.path)} nameOf={h.nameOf} onChanged={() => void load()} /> : null}
      <div className="sh-filters">
        <Field label="Find a file">{(p) => <input {...p} type="search" value={q} placeholder="Path" onChange={(e) => setQ(e.target.value)} />}</Field>
        <Field label="State">
          {(p) => (
            <select {...p} value={state} onChange={(e) => setState(e.target.value as "" | FileSyncState)}>
              <option value="">All states</option>
              {(Object.keys(stateText) as FileSyncState[]).map((s) => (
                <option key={s} value={s}>
                  {stateText[s]}
                </option>
              ))}
            </select>
          )}
        </Field>
      </div>
      {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
      {!files && !error ? <Loading label="Loading files" /> : null}
      {files && shown.length === 0 ? <Empty title="No files reported">Servers report files once they have indexed the share folder.</Empty> : null}
      {pg.items.length ? (
        <div className="table-wrap">
          <table className="table compact sh-table">
            <caption className="visually-hidden">Files and their versions across servers</caption>
            <thead>
              <tr>
                <th scope="col">File</th>
                <th scope="col">State</th>
                <th scope="col" className="num col-opt">
                  Servers
                </th>
                <th scope="col" className="num col-opt">
                  Versions
                </th>
                <th scope="col" className="col-opt">
                  Changed
                </th>
                {ctx.edit ? (
                  <th scope="col">
                    <span className="sh-sr">Actions</span>
                  </th>
                ) : null}
              </tr>
            </thead>
            <tbody>
              {pg.items.map((f) => (
                <tr key={f.path} aria-current={f.path === sel ? "true" : undefined}>
                  <td className="sh-path">
                    <button type="button" className="link mono" aria-label={`Versions across servers: ${f.path}`} onClick={() => setSel(f.path)}>
                      {f.path}
                    </button>
                    {f.deleted ? <span className="sh-sub">deleted</span> : null}
                    {/* Phones: the optional columns stack under the path. */}
                    <span className="sh-sub sh-mobile">
                      {formatCount(f.members)} {f.members === 1 ? "server" : "servers"} · {formatCount(f.versions)} {f.versions === 1 ? "version" : "versions"}
                      {f.latest_mtime ? ` · changed ${ago(f.latest_mtime)}` : ""}
                    </span>
                  </td>
                  <td>
                    <StatusBadge tone={stateTone[f.state]}>{stateText[f.state]}</StatusBadge>
                  </td>
                  <td className="num col-opt">{formatCount(f.members)}</td>
                  <td className="num col-opt">{formatCount(f.versions)}</td>
                  <td className="col-opt small">{f.latest_mtime ? ago(f.latest_mtime) : "—"}</td>
                  {ctx.edit ? (
                    <td>
                      {f.deleted ? null : (
                        <div className="sh-row-actions">
                          <button type="button" className="danger" aria-label={`Delete ${f.path}`} onClick={() => setDeleting(f.path)}>
                            Delete
                          </button>
                        </div>
                      )}
                    </td>
                  ) : null}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : null}
      {pg.pages > 1 ? (
        <nav className="pager" aria-label="File pages">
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
      {sel ? <VersionsAcross key={sel} ctx={ctx} h={h} path={sel} onClose={() => setSel("")} /> : null}
      {deleting ? <DeleteFileDialog key={deleting} ctx={ctx} path={deleting} nameOf={h.nameOf} onClose={() => setDeleting("")} onDeleted={() => void load()} /> : null}
    </Card>
  );
}

/** One file on every server that reported it. */
function VersionsAcross({ ctx, h, path, onClose }: { ctx: ShareCtx; h: ShareHistory; path: string; onClose: () => void }) {
  const { share, edit } = ctx;
  const [copies, setCopies] = useState<NodeFileVersion[] | null>(null);
  const [retained, setRetained] = useState<ShareVersions | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [refNode, setRefNode] = useState("");
  const [open, setOpen] = useState<string>("");
  const [resolving, setResolving] = useState<{ c: NodeConflict; res: ConflictResolution } | null>(null);
  const [restoring, setRestoring] = useState<NodeVersion | null>(null);
  const head = useRef<HTMLHeadingElement>(null);

  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const [f, v] = await Promise.all([sharesApi.files(share.id, path, signal), sharesApi.versions(share.id, { path }, signal)]);
        if (signal?.aborted) return;
        setCopies(f.items[0]?.copies ?? []);
        setRetained(v);
        setError(null);
      } catch (e) {
        if (!signal?.aborted) setError(toApiError(e));
      }
    },
    [share.id, path],
  );
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    head.current?.focus();
    return () => ctl.abort();
  }, [load]);
  usePoll(() => void load(), 5_000);

  const list = copies ?? [];
  const ref = list.find((c) => c.node_id === refNode) ?? list[referenceIndex(list)];
  const refOpts = useMemo(() => list.map((c) => ({ value: c.node_id, label: h.nameOf(c.node_id), hint: c.deleted ? "deleted" : shortHash(c.hash) })), [list, h]);
  const conflicts = (h.conflicts?.items ?? []).filter((c) => c.path === path || c.copy_path === path);
  const versions = retained?.items ?? [];

  return (
    <section className="sh-across" aria-labelledby="sh-across-title">
      <div className="sh-section-head">
        <h3 id="sh-across-title" ref={head} tabIndex={-1}>
          Versions across servers · <span className="mono">{path}</span>
        </h3>
        <button type="button" onClick={onClose}>
          Close
        </button>
      </div>
      {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
      {!copies && !error ? <Loading label="Loading versions across servers" /> : null}
      {copies && list.length === 0 ? <Empty title="No server reports this file now">It may have dropped out of the servers' recent files.</Empty> : null}
      {ref && list.length ? (
        <>
          <div className="sh-filters">
            <Field label="Compare with" hint="Relations below are to this server's version.">
              {(p) => <Combobox id={p.id} value={ref.node_id} options={refOpts} onChange={setRefNode} placeholder="Server" />}
            </Field>
          </div>
          <div className="table-wrap">
            <table className="table compact sh-table">
              <caption className="visually-hidden">Each server's version of {path}</caption>
              <thead>
                <tr>
                  <th scope="col">Server</th>
                  <th scope="col">Content</th>
                  <th scope="col">Version vector</th>
                  <th scope="col">vs {h.nameOf(ref.node_id)}</th>
                  <th scope="col">Last rule</th>
                </tr>
              </thead>
              <tbody>
                {list.map((c) => {
                  const rel = c.node_id === ref.node_id ? null : relationTo(c, ref);
                  const rowId = `across-why-${c.node_id}`;
                  return (
                    <Fragment key={c.node_id}>
                      <tr>
                        <td>{h.nameOf(c.node_id)}</td>
                        <td className="small">
                          {c.deleted ? (
                            <StatusBadge tone="muted">Deleted</StatusBadge>
                          ) : (
                            <>
                              <span className="mono">{shortHash(c.hash)}</span> · {formatBytes(c.size ?? 0)}
                              <span className="sh-sub">saved {utcTime(c.mtime)}</span>
                            </>
                          )}
                        </td>
                        <td>
                          <Vector v={c.version} nameOf={h.nameOf} label={`${h.nameOf(c.node_id)} version vector`} />
                        </td>
                        <td>{rel ? <StatusBadge tone={relationTone[rel]}>{relationText[rel]}</StatusBadge> : <span className="muted small">Reference</span>}</td>
                        <td>
                          {c.decision ? (
                            <button
                              type="button"
                              className="sh-why"
                              aria-expanded={open === c.node_id}
                              aria-controls={rowId}
                              aria-label={`Why ${h.nameOf(c.node_id)} holds this version: ${ruleText[c.decision.rule]}`}
                              onClick={() => setOpen((o) => (o === c.node_id ? "" : c.node_id))}
                            >
                              <RuleBadge rule={c.decision.rule} />
                            </button>
                          ) : (
                            <span className="muted small">Own edit or not recorded</span>
                          )}
                        </td>
                      </tr>
                      {open === c.node_id && c.decision ? (
                        <tr id={rowId} className="sh-why-row">
                          <td colSpan={5}>
                            <Explain d={c.decision} self={c.node_id} nameOf={h.nameOf} />
                          </td>
                        </tr>
                      ) : null}
                    </Fragment>
                  );
                })}
              </tbody>
            </table>
          </div>
        </>
      ) : null}

      {conflicts.length ? (
        <div className="sh-across-part">
          <h4>Open conflicts at this file</h4>
          <ul className="sh-conflicts" aria-label={`Open conflicts at ${path}`}>
            {conflicts.map((c) => (
              <ConflictRow key={`${c.node_id}/${c.id}`} c={c} h={h} edit={edit} onResolve={(res) => setResolving({ c, res })} />
            ))}
          </ul>
        </div>
      ) : null}

      {versions.length ? (
        <div className="sh-across-part">
          <h4>Retained versions of this file</h4>
          <ul className="sh-conflicts" aria-label={`Retained versions of ${path}`}>
            {versions.map((v) => (
              <li key={`${v.node_id}/${v.id}`}>
                <div>
                  <strong>{h.nameOf(v.node_id)}</strong> · <span className="mono">{shortHash(v.hash)}</span> · {formatBytes(v.size)}
                  <div className="muted small">
                    {v.decision ? ruleText[v.decision.rule] : v.reason} · retained {ago(v.retained_at)} · saved {utcTime(v.mtime)}
                  </div>
                </div>
                {edit ? (
                  <div className="sh-row-actions">
                    <button type="button" aria-label={`Restore ${path} from ${ago(v.retained_at)} on ${h.nameOf(v.node_id)}`} onClick={() => setRestoring(v)}>
                      Restore
                    </button>
                  </div>
                ) : null}
              </li>
            ))}
          </ul>
        </div>
      ) : null}

      {resolving ? <ResolveDialog c={resolving.c} initial={resolving.res} h={h} onClose={() => setResolving(null)} /> : null}
      {restoring ? <RestoreDialog v={restoring} h={h} busy={ctx.busy} onClose={() => setRestoring(null)} /> : null}
    </section>
  );
}
