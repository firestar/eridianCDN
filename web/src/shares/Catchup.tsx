// Catch-up (PG7): per server, how far it is behind the share's sources and
// what it still fetches — files, bytes and chunks, chunks kept in staging
// across a cut, transfers in progress, and the intermediate versions it
// skips because peers offer only the current version. Offline servers show
// what they will fetch on reconnect. Polls every 3 s while a server syncs.
// Used on the share page (#catchup) and on the server page.

import { useCallback, useEffect, useRef, useState } from "react";
import type { ApiError } from "../api/client";
import { shares as sharesApi, type CatchupMember, type CatchupStatus, type CatchupTransfer, type NodeCatchupStatus, type ShareCatchupStatus } from "../api/shares";
import { Empty, ErrorState, Loading } from "../components/States";
import { linkHandler } from "../router";
import { ago, nodePath, usePoll } from "../servers/common";
import { Field, toApiError } from "../setup";
import { Card, StatusBadge } from "../ui";
import {
  behindText,
  CATCHUP_STATUSES,
  catchupPercent,
  catchupPollMs,
  catchupStatusText,
  catchupStatusTone,
  catchupSummary,
  filterCatchup,
  reconnectText,
  remainingText,
  stagedText,
  statusCounts,
  transferPercent,
  versionsText,
} from "./catchup";
import "./catchup.css";
import { formatBytes, formatCount, pageOf, roleText, sharePath } from "./model";
import type { ShareCtx } from "./ShareDetail";

const PAGE = 50;
/** Non-breaking hyphen: the title never wraps as "Catch / -up" beside a long summary. */
const TITLE = "Catch‑up";

/** Compact labelled progress bar with its percent in words. */
export function CatchupBar({ percent, label, tone }: { percent: number; label: string; tone?: "accent" | "good" | "warn" | "bad" | "muted" }) {
  return (
    <span className="cu-bar">
      <span
        className="cu-track"
        role="progressbar"
        aria-label={label}
        aria-valuemin={0}
        aria-valuemax={100}
        aria-valuenow={percent}
        aria-valuetext={`${percent}%`}
      >
        <span className={`cu-fill${tone ? ` cu-${tone}` : ""}`} style={{ width: `${percent}%` }} />
      </span>
      <span className="cu-pct" aria-hidden="true">
        {percent}%
      </span>
    </span>
  );
}

function rowTone(r: CatchupMember) {
  return r.status === "caught_up" ? "good" : r.status === "offline" ? "bad" : r.status === "behind" ? "warn" : r.status === "syncing" ? "accent" : "muted";
}

function seenText(r: CatchupMember): string {
  if (r.connectivity === "online") return "Connected";
  if (!r.last_seen_at) return "Never connected";
  return `Last seen ${ago(r.last_seen_at)}`;
}

function Transfer({ t, nameOf }: { t: CatchupTransfer; nameOf: (id: string) => string }) {
  const pct = transferPercent(t);
  return (
    <li className="cu-xfer">
      <div className="cu-xfer-head">
        <span className="mono cu-path">{t.path}</span>
        <span className="small muted">{formatBytes(t.size)}</span>
      </div>
      <CatchupBar percent={pct} label={`Transfer of ${t.path}`} tone="accent" />
      <p className="small muted">
        {formatCount(t.chunks_done)} of {plural(t.chunks, "chunk")}
        {t.resumed_chunks ? ` · ${formatCount(t.resumed_chunks)} resumed from staging` : ""}
        {t.from ? ` · from ${nameOf(t.from)}` : ""} · started {ago(t.started_at)}
      </p>
    </li>
  );
}

const plural = (n: number, one: string) => `${formatCount(n)} ${n === 1 ? one : `${one}s`}`;

/** What is left, as the button opening the details (visible text first in its name). */
function Remaining({ r, who, onOpen }: { r: CatchupMember; who: string; onOpen: () => void }) {
  return (
    <>
      <button type="button" className="link" onClick={onOpen}>
        {remainingText(r)}
        <span className="visually-hidden"> — catch-up details for {who}</span>
      </button>
      {r.status === "offline" && reconnectText(r) ? <span className="cu-sub">{reconnectText(r)}</span> : null}
    </>
  );
}

/** Everything one server reported for one share. */
export function CatchupDetail({ shareId, nodeId, nameOf, onClose, showShare }: { shareId: string; nodeId: string; nameOf: (id: string) => string; onClose: () => void; showShare?: boolean }) {
  const [doc, setDoc] = useState<ShareCatchupStatus | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const head = useRef<HTMLHeadingElement>(null);
  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const d = await sharesApi.catchup(shareId, nodeId, signal);
        if (signal?.aborted) return;
        setDoc(d);
        setError(null);
      } catch (e) {
        if (!signal?.aborted) setError(toApiError(e));
      }
    },
    [shareId, nodeId],
  );
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    head.current?.focus();
    return () => ctl.abort();
  }, [load]);
  usePoll(() => void load(), catchupPollMs(doc?.items));
  const r = doc?.items[0];
  const c = r?.catchup;
  const title = showShare ? (r?.share_name ?? doc?.share_name ?? shareId) : (r?.name ?? nameOf(nodeId));
  return (
    <section className="cu-detail" aria-labelledby="cu-detail-title">
      <div className="cu-detail-head">
        <h3 id="cu-detail-title" ref={head} tabIndex={-1}>
          Catch-up · {title}
        </h3>
        <button type="button" onClick={onClose}>
          Close
        </button>
      </div>
      {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
      {!doc && !error ? <Loading label="Loading catch-up" /> : null}
      {r ? (
        <div className="cu-detail-body">
          <p className="cu-line">
            <StatusBadge tone={catchupStatusTone[r.status]}>{catchupStatusText[r.status]}</StatusBadge> <span>{seenText(r)}</span>
            {r.reported_at ? <span className="muted small"> · figures from {ago(r.reported_at)}</span> : null}
          </p>
          <CatchupBar percent={catchupPercent(r)} label={`Catch-up progress of ${title}`} tone={rowTone(r)} />
          <p>{remainingText(r)}</p>
          {reconnectText(r) ? <p className="cu-reconnect">{reconnectText(r)}</p> : null}
          {stagedText(r) ? <p className="small">{stagedText(r)}</p> : null}
          {versionsText(r) ? <p className="small">{versionsText(r)}</p> : null}
          {c ? (
            <p className="small muted">
              {formatCount(c.received_chunks)} chunks received{c.resumed_chunks ? ` · ${formatCount(c.resumed_chunks)} resumed from staging` : ""} since the agent started
              {c.partial ? ` · first ${formatCount(c.scanned ?? 0)} waiting paths examined` : ""}
            </p>
          ) : null}
          {c?.active?.length ? (
            <>
              <h4>In progress</h4>
              <ul className="cu-xfers">
                {c.active.map((t) => (
                  <Transfer key={t.path} t={t} nameOf={nameOf} />
                ))}
              </ul>
            </>
          ) : null}
          {c?.top?.length ? (
            <>
              <h4>Largest remaining files</h4>
              <div className="table-wrap">
                <table className="table compact">
                  <caption className="visually-hidden">Largest files still to fetch</caption>
                  <thead>
                    <tr>
                      <th scope="col">File</th>
                      <th scope="col" className="num">
                        To fetch
                      </th>
                      <th scope="col" className="num col-opt">
                        Chunks
                      </th>
                      <th scope="col" className="num col-opt">
                        Staged
                      </th>
                    </tr>
                  </thead>
                  <tbody>
                    {c.top.map((f) => (
                      <tr key={f.path}>
                        <td className="mono cu-path">{f.path}</td>
                        <td className="num">
                          {formatBytes(f.bytes)} <span className="muted small">of {formatBytes(f.size)}</span>
                        </td>
                        <td className="num col-opt">{formatCount(f.chunks)}</td>
                        <td className="num col-opt">{formatCount(f.staged_chunks ?? 0)}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </>
          ) : null}
          {r.changed_since_seen?.paths?.length ? (
            <>
              <h4>Changed on the sources since it was last seen</h4>
              <ul className="cu-paths">
                {r.changed_since_seen.paths.map((p) => (
                  <li key={p} className="mono cu-path">
                    {p}
                  </li>
                ))}
              </ul>
            </>
          ) : null}
        </div>
      ) : null}
    </section>
  );
}

/** The share page's catch-up card: one row per member server. */
export function ShareCatchup({ ctx }: { ctx: ShareCtx }) {
  const { share, members } = ctx;
  const [doc, setDoc] = useState<ShareCatchupStatus | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [q, setQ] = useState("");
  const [status, setStatus] = useState<"" | CatchupStatus>("");
  const [page, setPage] = useState(0);
  const [sel, setSel] = useState("");
  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const d = await sharesApi.catchup(share.id, undefined, signal);
        if (signal?.aborted) return;
        setDoc(d);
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
  }, [load, members.length]);
  usePoll(() => void load(), catchupPollMs(doc?.items));
  useEffect(() => setPage(0), [q, status]);

  const rows = doc?.items ?? [];
  const counts = statusCounts(rows);
  const shown = filterCatchup(rows, q, status);
  const pg = pageOf(shown, page, PAGE);
  const names = new Map(rows.map((r) => [r.node_id, r.name ?? r.node_id]));
  const nameOf = (id: string) => names.get(id) ?? id;

  return (
    <Card title={TITLE} titleId="area-catchup" meta={doc ? catchupSummary(doc) : undefined}>
      <div className="sh-lines">
        <p className="muted small">
          What each server still fetches to match its sources. A server that was disconnected catches up chunk by chunk: chunks staged before a cut are kept
          and resumed, and only the current version of each file is fetched, so versions the source replaced meanwhile are skipped.
        </p>
      </div>
      <div className="sh-filters">
        <Field label="Find a server">{(p) => <input {...p} type="search" value={q} placeholder="Name or ID" onChange={(e) => setQ(e.target.value)} />}</Field>
        <Field label="Status">
          {(p) => (
            <select {...p} value={status} onChange={(e) => setStatus(e.target.value as "" | CatchupStatus)}>
              <option value="">All servers ({formatCount(rows.length)})</option>
              {CATCHUP_STATUSES.map((s) => (
                <option key={s} value={s}>
                  {catchupStatusText[s]} ({formatCount(counts[s])})
                </option>
              ))}
            </select>
          )}
        </Field>
      </div>
      {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
      {!doc && !error ? <Loading label="Loading catch-up" /> : null}
      {doc && shown.length === 0 ? <Empty title={rows.length ? "No servers match" : "No servers assigned"}>{rows.length ? "Change the filters." : "Assign servers to the share first."}</Empty> : null}
      {pg.items.length ? (
        <div className="table-wrap">
          <table className="table compact cu-table">
            <caption className="visually-hidden">Catch-up of each server</caption>
            <thead>
              <tr>
                <th scope="col">Server</th>
                <th scope="col">Status</th>
                <th scope="col">Progress</th>
                <th scope="col" className="col-opt">
                  Still to fetch
                </th>
                <th scope="col" className="num col-opt">
                  Behind
                </th>
                <th scope="col" className="col-opt">
                  Connection
                </th>
              </tr>
            </thead>
            <tbody>
              {pg.items.map((r) => {
                const href = nodePath(r.node_id);
                const active = r.catchup?.active?.[0];
                return (
                  <tr key={r.node_id} aria-current={r.node_id === sel ? "true" : undefined}>
                    <th scope="row">
                      <a href={href} onClick={linkHandler(href)}>
                        {r.name || r.node_id}
                      </a>
                      <span className="cu-sub">{roleText[r.role]}</span>
                    </th>
                    <td>
                      <StatusBadge tone={catchupStatusTone[r.status]}>{catchupStatusText[r.status]}</StatusBadge>
                    </td>
                    <td className="cu-progress">
                      {r.status === "sending" ? (
                        <span className="muted small">—</span>
                      ) : (
                        <CatchupBar percent={catchupPercent(r)} label={`Catch-up progress of ${r.name || r.node_id}`} tone={rowTone(r)} />
                      )}
                      {active ? <span className="cu-sub mono">{active.path}</span> : null}
                      <div className="cu-mobile">
                        <Remaining r={r} who={r.name || r.node_id} onOpen={() => setSel(r.node_id)} />
                        <span className="cu-sub">{[behindText(r), seenText(r)].filter(Boolean).join(" · ")}</span>
                      </div>
                    </td>
                    <td className="col-opt">
                      <Remaining r={r} who={r.name || r.node_id} onOpen={() => setSel(r.node_id)} />
                    </td>
                    <td className="num col-opt">
                      {r.versions_behind ? formatCount(r.versions_behind) : "—"}
                      {r.will_skip ? <span className="cu-sub">{formatCount(r.will_skip)} to skip</span> : null}
                    </td>
                    <td className="col-opt small">{seenText(r)}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      ) : null}
      {pg.pages > 1 ? (
        <nav className="pager" aria-label="Catch-up pages">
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
      {doc && doc.total > rows.length ? <p className="muted small">Showing the {formatCount(rows.length)} most behind of {formatCount(doc.total)} servers.</p> : null}
      {sel ? <CatchupDetail key={sel} shareId={share.id} nodeId={sel} nameOf={nameOf} onClose={() => setSel("")} /> : null}
    </Card>
  );
}

/** The server page's catch-up card: one row per share of the server. */
export function NodeCatchup({ nodeId }: { nodeId: string }) {
  const [doc, setDoc] = useState<NodeCatchupStatus | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [sel, setSel] = useState("");
  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const d = await sharesApi.nodeCatchup(nodeId, signal);
        if (signal?.aborted) return;
        setDoc(d);
        setError(null);
      } catch (e) {
        if (!signal?.aborted) setError(toApiError(e));
      }
    },
    [nodeId],
  );
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  usePoll(() => void load(), catchupPollMs(doc?.items));
  const rows = doc?.items ?? [];
  const syncing = rows.filter((r) => r.status === "syncing").length;
  const behind = rows.filter((r) => r.status !== "caught_up" && r.status !== "sending" && r.status !== "unknown").length;
  const meta = doc ? (behind ? `${formatCount(behind)} of ${plural(rows.length, "share")} catching up${syncing ? ` · ${formatCount(syncing)} syncing` : ""}` : rows.length ? "Caught up" : undefined) : undefined;
  return (
    <Card title={TITLE} titleId="area-catchup" meta={meta}>
      {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
      {!doc && !error ? <Loading label="Loading catch-up" /> : null}
      {doc && rows.length === 0 ? <p className="muted">No shares assigned.</p> : null}
      {doc && rows.length && doc.connectivity !== "online" ? (
        <p className="cu-reconnect">
          This server is {doc.connectivity === "unknown" ? "not connected yet" : doc.connectivity}
          {doc.last_seen_at ? ` (last seen ${ago(doc.last_seen_at)})` : ""}. Figures are what it reported last; it catches up when it reconnects.
        </p>
      ) : null}
      {rows.length ? (
        <div className="table-wrap">
          <table className="table compact cu-table">
            <caption className="visually-hidden">Catch-up of this server per share</caption>
            <thead>
              <tr>
                <th scope="col">Share</th>
                <th scope="col">Status</th>
                <th scope="col">Progress</th>
                <th scope="col" className="col-opt">
                  Still to fetch
                </th>
                <th scope="col" className="num col-opt">
                  Behind
                </th>
              </tr>
            </thead>
            <tbody>
              {rows.map((r) => {
                const href = sharePath(r.share_id, "catchup");
                return (
                  <tr key={r.share_id} aria-current={r.share_id === sel ? "true" : undefined}>
                    <th scope="row">
                      <a href={href} onClick={linkHandler(href)}>
                        {r.share_name || r.share_id}
                      </a>
                      <span className="cu-sub">{roleText[r.role]}</span>
                    </th>
                    <td>
                      <StatusBadge tone={catchupStatusTone[r.status]}>{catchupStatusText[r.status]}</StatusBadge>
                    </td>
                    <td className="cu-progress">
                      {r.status === "sending" ? (
                        <span className="muted small">—</span>
                      ) : (
                        <CatchupBar percent={catchupPercent(r)} label={`Catch-up progress of share ${r.share_name || r.share_id}`} tone={rowTone(r)} />
                      )}
                      <div className="cu-mobile">
                        <Remaining r={r} who={r.share_name || r.share_id} onOpen={() => setSel(r.share_id)} />
                        {behindText(r) ? <span className="cu-sub">{behindText(r)}</span> : null}
                      </div>
                    </td>
                    <td className="col-opt">
                      <Remaining r={r} who={r.share_name || r.share_id} onOpen={() => setSel(r.share_id)} />
                    </td>
                    <td className="num col-opt">{r.versions_behind ? formatCount(r.versions_behind) : "—"}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      ) : null}
      {sel ? <CatchupDetail key={sel} shareId={sel} nodeId={nodeId} nameOf={(id) => id} showShare onClose={() => setSel("")} /> : null}
    </Card>
  );
}
