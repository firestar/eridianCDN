// Share members: per-server folder, role and live state on the share page.
// Servers are assigned in a dialog (one server, or every approved server of
// a site or group, all-or-nothing per share); a member is edited, paused or
// removed from its row; many selected members can be removed or have their
// folders changed at once (one revision-checked PUT per member, failures
// reported per member). Membership never changes what a server publishes.

import { useEffect, useId, useMemo, useState, type FormEvent } from "react";
import { api, ApiError } from "../api/client";
import { Limits, shares as sharesApi, type ShareAssignmentItem, type ShareDoc } from "../api/shares";
import type { FleetNode, ShareMember, ShareRole } from "../api/types";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { linkHandler } from "../router";
import { ago, inventoryLink, nodePath, type Labels } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import { Card, Dialog, ReviewDialog, StatusBadge } from "../ui";
import {
  allNodes,
  matches,
  memberStateText,
  memberTone,
  pageOf,
  pathHint,
  planPathChanges,
  roleText,
  settleLimited,
  shareFolder,
  transferText,
} from "./model";
import type { ShareCtx } from "./ShareDetail";

const PAGE = 50;
const roles = Object.keys(roleText) as ShareRole[];

interface Fleet {
  nodes: FleetNode[] | null;
  error: ApiError | null;
}

/** Approved servers (paged through the fleet API) for pickers. */
function useApprovedNodes(): Fleet {
  const [nodes, setNodes] = useState<FleetNode[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  useEffect(() => {
    const ctl = new AbortController();
    (async () => {
      const out: FleetNode[] = [];
      let after: string | undefined;
      do {
        const p = await api.fleet({ membership: "approved" }, after, 1000, ctl.signal);
        out.push(...p.items);
        after = p.next_cursor || undefined;
      } while (after && out.length < 10_000);
      return out;
    })().then(
      (n) => !ctl.signal.aborted && setNodes(n),
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, []);
  return { nodes, error };
}

type MemberDialog = { kind: "assign" } | { kind: "edit"; id: string } | { kind: "remove"; ids: string[] } | { kind: "folders" } | null;

export function Members({ ctx }: { ctx: ShareCtx }) {
  const { share, members, placement, edit, busy, run, labels } = ctx;
  const [q, setQ] = useState("");
  const [state, setState] = useState("");
  const [page, setPage] = useState(0);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [dialog, setDialog] = useState<MemberDialog>(null);
  const fleet = useApprovedNodes();

  const info = useMemo(() => {
    const m = new Map<string, { name: string; site: string; lost?: string }>();
    for (const n of placement ? allNodes(placement) : []) m.set(n.node_id, { name: n.name || n.node_id, site: n.site_name, ...(n.lost ? { lost: n.lost_reason ?? "lost" } : {}) });
    for (const f of fleet.nodes ?? []) if (!m.has(f.node.id)) m.set(f.node.id, { name: f.node.name, site: labels.siteName(f.node.site_id) });
    return m;
  }, [placement, fleet.nodes, labels]);
  const nameOf = (id: string) => info.get(id)?.name ?? id;

  const shown = useMemo(
    () =>
      members
        .filter((m) => {
          const st = m.paused ? "paused" : (m.status?.state ?? "pending");
          if (state && st !== state) return false;
          const i = info.get(m.node_id);
          return matches(q, i?.name, i?.site, m.node_id, m.path, m.role, roleText[m.role], st);
        })
        .sort((a, b) => nameOf(a.node_id).localeCompare(nameOf(b.node_id))),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [members, info, q, state],
  );
  useEffect(() => setPage(0), [q, state]);
  // Drop selections that left the list.
  useEffect(() => setSelected((s) => new Set([...s].filter((id) => members.some((m) => m.node_id === id)))), [members]);
  const pg = pageOf(shown, page, PAGE);
  const pageIds = pg.items.map((m) => m.node_id);
  const allOnPage = pageIds.length > 0 && pageIds.every((id) => selected.has(id));
  const toggle = (id: string, on: boolean) =>
    setSelected((s) => {
      const n = new Set(s);
      if (on) n.add(id);
      else n.delete(id);
      return n;
    });
  const rate = transferText(ctx.rate);
  const serversHref = inventoryLink({ share: share.id });
  const editing = dialog?.kind === "edit" ? members.find((m) => m.node_id === dialog.id) : undefined;

  return (
    <>
      <Card
        title={`Members · ${members.length}`}
        titleId="area-members"
        actions={
          <>
            <a className="button" href={serversHref} onClick={linkHandler(serversHref)}>
              View servers
            </a>
            {edit ? (
              <button type="button" className="primary" onClick={() => setDialog({ kind: "assign" })}>
                Assign servers
              </button>
            ) : null}
          </>
        }
      >
        <div className="sh-tools">
          <input type="search" aria-label="Search members" value={q} placeholder="Server, site, role or path" onChange={(e) => setQ(e.target.value)} />
          <select aria-label="Member state" value={state} onChange={(e) => setState(e.target.value)}>
            <option value="">All states</option>
            {Object.entries(memberStateText).map(([k, v]) => (
              <option key={k} value={k}>
                {v}
              </option>
            ))}
          </select>
          {rate ? <span className="sh-now">{rate} now</span> : null}
        </div>
        {edit && selected.size ? (
          <div className="bulkbar" role="region" aria-label="Selected members">
            <span>{selected.size} selected</span>
            <button type="button" disabled={busy} onClick={() => setDialog({ kind: "folders" })}>
              Change folders
            </button>
            <button type="button" className="danger" disabled={busy} onClick={() => setDialog({ kind: "remove", ids: [...selected] })}>
              Remove selected
            </button>
            <button type="button" onClick={() => setSelected(new Set())}>
              Clear selection
            </button>
          </div>
        ) : null}
        {members.length === 0 ? <Empty title="No members yet">{edit ? "Assign servers to start syncing." : "No server keeps this share."}</Empty> : null}
        {members.length > 0 && shown.length === 0 ? <Empty title="No matching members" /> : null}
        {pg.items.length ? (
          <div className="table-wrap sh-scroll">
            <table className="table sh-table">
              <caption className="visually-hidden">Members of {share.name}</caption>
              <thead>
                <tr>
                  {edit ? (
                    <th scope="col" className="col-check">
                      <input
                        type="checkbox"
                        aria-label="Select all members on this page"
                        checked={allOnPage}
                        onChange={(e) => setSelected((s) => new Set(e.target.checked ? [...s, ...pageIds] : [...s].filter((id) => !pageIds.includes(id))))}
                      />
                    </th>
                  ) : null}
                  <th scope="col">Server</th>
                  <th scope="col" className="col-opt">
                    Site
                  </th>
                  <th scope="col">Status</th>
                  <th scope="col">Role</th>
                  <th scope="col">Local folder</th>
                  {edit ? (
                    <th scope="col">
                      <span className="visually-hidden">Actions</span>
                    </th>
                  ) : null}
                </tr>
              </thead>
              <tbody>
                {pg.items.map((m) => {
                  const name = nameOf(m.node_id);
                  const st = m.status?.state ?? "pending";
                  const lost = info.get(m.node_id)?.lost;
                  const on = selected.has(m.node_id);
                  const badges = (
                    <span className="badges">
                      {m.paused ? <StatusBadge tone="warn">Member paused</StatusBadge> : null}
                      <StatusBadge tone={memberTone(st)}>{memberStateText[st]}</StatusBadge>
                      {lost ? <StatusBadge tone="bad">Not placing: {lost.replace("_", " ")}</StatusBadge> : null}
                      {m.status?.writable === false ? <StatusBadge tone="bad">Not writable for the service</StatusBadge> : null}
                    </span>
                  );
                  return (
                    <tr key={m.node_id} aria-selected={edit ? on : undefined}>
                      {edit ? (
                        <td className="col-check">
                          <input type="checkbox" aria-label={`Select ${name}`} checked={on} onChange={(e) => toggle(m.node_id, e.target.checked)} />
                        </td>
                      ) : null}
                      <td className="sh-name">
                        <a href={nodePath(m.node_id)} onClick={linkHandler(nodePath(m.node_id))}>
                          {name}
                        </a>
                        <span className="sh-sub">{m.os}</span>
                        {/* Phones: the pinned actions cover the Status column, so the state also sits under the name. */}
                        <span className="sh-phone-status">{badges}</span>
                      </td>
                      <td className="col-opt">{info.get(m.node_id)?.site ?? "—"}</td>
                      <td className="sh-status-col">
                        {badges}
                        {m.status?.message ? <span className="sh-sub">{m.status.message}</span> : null}
                        {m.status?.writable === false ? (
                          <span className="sh-sub" role="note">
                            {m.path} is on {m.status.writable_root ? <code>{m.status.writable_root}</code> : "a mount"}, which is read-only for the Eridian service; writes fail
                            with &ldquo;read-only file system&rdquo;. Choose a folder under /srv/eridian, or on the server run <code>sudo systemctl edit eridian</code>, add{" "}
                            <code>[Service]</code> <code>ReadWritePaths={m.path}</code> and restart the service.
                          </span>
                        ) : null}
                        {m.status?.reported_at ? <span className="sh-sub">reported {ago(m.status.reported_at)}</span> : null}
                      </td>
                      <td className="sh-nowrap">{roleText[m.role]}</td>
                      <td className="sh-path">{m.path}</td>
                      {edit ? (
                        <td>
                          <div className="sh-row-actions">
                            <button type="button" disabled={busy} onClick={() => setDialog({ kind: "edit", id: m.node_id })} aria-label={`Edit ${name}`}>
                              Edit
                            </button>
                            <button
                              type="button"
                              disabled={busy}
                              aria-label={`${m.paused ? "Resume" : "Pause"} ${name}`}
                              onClick={() => void run(m.paused ? `${name} resumed` : `${name} paused`, () => sharesApi.pauseMember(share.id, m.node_id, m.revision, !m.paused))}
                            >
                              {m.paused ? "Resume" : "Pause"}
                            </button>
                            <button type="button" className="danger" disabled={busy} aria-label={`Remove ${name}`} onClick={() => setDialog({ kind: "remove", ids: [m.node_id] })}>
                              Remove
                            </button>
                          </div>
                        </td>
                      ) : null}
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        ) : null}
        {pg.pages > 1 ? (
          <nav className="pager" aria-label="Member pages">
            <button type="button" disabled={pg.page === 0} onClick={() => setPage(pg.page - 1)}>
              Previous
            </button>
            <span>
              Page {pg.page + 1} of {pg.pages} · {shown.length} members
            </span>
            <button type="button" disabled={pg.page >= pg.pages - 1} onClick={() => setPage(pg.page + 1)}>
              Next
            </button>
          </nav>
        ) : null}
      </Card>

      {dialog?.kind === "assign" ? (
        <AssignDialog
          targets={[{ share, members }]}
          labels={labels}
          fleet={fleet}
          onClose={() => setDialog(null)}
          onDone={(message) => {
            setDialog(null);
            ctx.notify(message);
            void ctx.reload();
          }}
        />
      ) : null}
      {editing ? <EditMember m={editing} name={nameOf(editing.node_id)} ctx={ctx} onClose={() => setDialog(null)} /> : null}
      {dialog?.kind === "remove" ? (
        <RemoveMembers
          ctx={ctx}
          chosen={members.filter((m) => dialog.ids.includes(m.node_id))}
          nameOf={nameOf}
          onClose={() => setDialog(null)}
          onRemoved={(ids) => setSelected((s) => new Set([...s].filter((id) => !ids.includes(id))))}
        />
      ) : null}
      {dialog?.kind === "folders" ? (
        <BulkPaths
          ctx={ctx}
          chosen={members.filter((m) => selected.has(m.node_id))}
          info={(id) => ({ name: nameOf(id), site: info.get(id)?.site ?? "" })}
          onClose={() => setDialog(null)}
          onApplied={(failed) => {
            setSelected(new Set(failed));
            if (!failed.length) setDialog(null);
          }}
        />
      ) : null}
    </>
  );
}

function RemoveMembers({
  ctx,
  chosen,
  nameOf,
  onClose,
  onRemoved,
}: {
  ctx: ShareCtx;
  chosen: ShareMember[];
  nameOf: (id: string) => string;
  onClose: () => void;
  onRemoved: (ids: string[]) => void;
}) {
  const { share, busy, attempt } = ctx;
  const [error, setError] = useState<ApiError | null>(null);
  const one = chosen.length === 1 ? chosen[0] : undefined;
  const title = one ? `Remove ${nameOf(one.node_id)} from ${share.name}` : `Remove ${chosen.length} members from ${share.name}`;
  const confirm = async () => {
    const ids = chosen.map((m) => m.node_id);
    const err = await attempt(one ? `${nameOf(one.node_id)} removed from ${share.name}` : `${ids.length} members removed from ${share.name}`, () =>
      one ? sharesApi.removeMember(share.id, one.node_id, one.revision) : sharesApi.assign(share.id, [], ids),
    );
    setError(err);
    if (!err) {
      onRemoved(ids);
      onClose();
    }
  };
  return (
    <ReviewDialog
      open
      danger
      title={title}
      changes={
        one
          ? [{ label: "Local folder", before: <span className="mono">{one.path}</span>, after: "No longer synced" }]
          : [{ label: "Members", before: `${chosen.length} syncing`, after: "Removed" }]
      }
      impact={
        <>
          Syncing stops on {one ? "this server" : "these servers"}. Folders and files stay where they are.
          {one ? null : (
            <ul className="sh-names">
              {chosen.slice(0, 200).map((m) => (
                <li key={m.node_id}>{nameOf(m.node_id)}</li>
              ))}
              {chosen.length > 200 ? <li>and {chosen.length - 200} more</li> : null}
            </ul>
          )}
        </>
      }
      confirmLabel={one ? "Remove member" : `Remove ${chosen.length} members`}
      busy={busy}
      error={error?.message}
      onConfirm={() => void confirm()}
      onClose={onClose}
    />
  );
}

function EditMember({ m, name, ctx, onClose }: { m: ShareMember; name: string; ctx: ShareCtx; onClose: () => void }) {
  const { share, busy, attempt } = ctx;
  const formId = useId();
  const [role, setRole] = useState<ShareRole>(m.role);
  const [path, setPath] = useState(m.path);
  const [error, setError] = useState<ApiError | null>(null);
  const hint = pathHint(m.os, path);
  const save = async (e: FormEvent) => {
    e.preventDefault();
    const err = await attempt(`${name} updated`, () => sharesApi.putMember(share.id, m.node_id, m.revision, { role, path: path.trim(), paused: m.paused }));
    setError(err);
    if (!err) onClose();
  };
  return (
    <Dialog
      open
      title={`${share.name} · ${name}`}
      onClose={onClose}
      dismissible={!busy}
      footer={
        <>
          <button type="button" onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <button type="submit" form={formId} className="primary" disabled={busy || !!hint || (role === m.role && path.trim() === m.path)}>
            Save changes
          </button>
        </>
      }
    >
      <form id={formId} className="sh-dialog-body" onSubmit={save}>
        <Field label="Role">
          {(p) => (
            <select {...p} value={role} onChange={(e) => setRole(e.target.value as ShareRole)}>
              {roles.map((r) => (
                <option key={r} value={r}>
                  {roleText[r]}
                </option>
              ))}
            </select>
          )}
        </Field>
        <Field label={`Local folder (${m.os})`} hint="Files are not moved; the server starts syncing into the new folder." error={path !== m.path ? hint : undefined}>
          {(p) => <input {...p} className="mono" value={path} required data-autofocus onChange={(e) => setPath(e.target.value)} />}
        </Field>
        <InlineError error={error} />
      </form>
    </Dialog>
  );
}

/** The folder every given member shares, or "" when they differ. */
function commonPath(ms: ShareMember[]): string {
  const first = ms[0]?.path ?? "";
  return ms.every((m) => m.path === first) ? first : "";
}

interface PathFailure {
  node_id: string;
  name: string;
  to: string;
  message: string;
}

const SHOWN_CHANGES = 200;

function BulkPaths({
  ctx,
  chosen,
  info,
  onClose,
  onApplied,
}: {
  ctx: ShareCtx;
  chosen: ShareMember[];
  info: (id: string) => { name: string; site: string };
  onClose: () => void;
  onApplied: (failed: string[]) => void;
}) {
  const { share, busy, attempt, reload } = ctx;
  const win = chosen.filter((m) => m.os === "windows");
  const lin = chosen.filter((m) => m.os !== "windows");
  const [linux, setLinux] = useState(() => commonPath(lin));
  const [windows, setWindows] = useState(() => commonPath(win));
  const [failures, setFailures] = useState<PathFailure[]>([]);
  const [error, setError] = useState<ApiError | null>(null);
  const changes = useMemo(
    () => planPathChanges(chosen, { linux: lin.length ? linux : "", windows: win.length ? windows : "" }, info),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [chosen, linux, windows],
  );
  const invalid = changes.filter((c) => c.hint);
  const unchanged = chosen.length - changes.length;

  const apply = async () => {
    const plan = changes;
    const byId = new Map(chosen.map((m) => [m.node_id, m]));
    let failed: PathFailure[] = [];
    const err = await attempt(`${plan.length} folder(s) changed in ${share.name}`, async () => {
      const res = await settleLimited(plan, 4, (c) => {
        const m = byId.get(c.node_id)!;
        return sharesApi.putMember(share.id, c.node_id, c.revision, { role: m.role, path: c.to, paused: m.paused });
      });
      failed = res.flatMap((r, i) => {
        if (r.status === "fulfilled") return [];
        const c = plan[i]!;
        const e = toApiError(r.reason);
        const message = e.code === "revision_mismatch" ? "Changed by someone else since it was loaded; review and retry." : e.message;
        return [{ node_id: c.node_id, name: c.name, to: c.to, message }];
      });
      if (failed.length) {
        throw new ApiError(
          "partial_failure",
          `${plan.length - failed.length} of ${plan.length} folder(s) changed; ${failed.length} failed and stay selected. See the list below.`,
          0,
        );
      }
    });
    setError(err);
    setFailures(failed);
    if (failed.length) await reload();
    onApplied(failed.map((f) => f.node_id));
  };

  return (
    <Dialog
      open
      size="lg"
      title={`Change folders · ${chosen.length} selected member${chosen.length === 1 ? "" : "s"}`}
      onClose={onClose}
      dismissible={!busy}
      footer={
        <>
          <button type="button" onClick={onClose} disabled={busy}>
            Close
          </button>
          <button type="button" className="primary" disabled={busy || changes.length === 0 || invalid.length > 0} onClick={() => void apply()}>
            Change {changes.length || ""} folder{changes.length === 1 ? "" : "s"}
          </button>
        </>
      }
    >
      <div className="sh-dialog-body">
        <p className="muted small">
          Use {"{server}"} and {"{site}"} for per-server folders. Leave a platform empty to keep its folders. Each member is saved on its own and
          checked against its current revision. Servers start syncing into the new folders; old folders and files stay.
        </p>
        <div className="sh-dialog-grid">
          {lin.length ? (
            <Field label={`Folder on Linux servers (${lin.length})`}>
              {(p) => <input {...p} className="mono" value={linux} placeholder="/srv/eridian/{site}/{server}" onChange={(e) => setLinux(e.target.value)} />}
            </Field>
          ) : null}
          {win.length ? (
            <Field label={`Folder on Windows servers (${win.length})`}>
              {(p) => <input {...p} className="mono" value={windows} placeholder="D:\Eridian\{server}" onChange={(e) => setWindows(e.target.value)} />}
            </Field>
          ) : null}
        </div>
        <p className="muted small" role="status">
          {changes.length ? `${changes.length} folder(s) will change` : "No folder changes yet"}
          {unchanged ? `; ${unchanged} unchanged` : ""}
          {invalid.length ? `; ${invalid.length} invalid, fix before applying` : ""}.
        </p>
        {changes.length ? (
          <div className="table-wrap bulk-preview">
            <table className="table compact">
              <caption className="visually-hidden">Planned folder changes</caption>
              <thead>
                <tr>
                  <th scope="col">Server</th>
                  <th scope="col">Current folder</th>
                  <th scope="col">New folder</th>
                </tr>
              </thead>
              <tbody>
                {changes.slice(0, SHOWN_CHANGES).map((c) => (
                  <tr key={c.node_id}>
                    <td>
                      {c.name}
                      <div className="muted small">{c.os}</div>
                    </td>
                    <td className="mono small">{c.from}</td>
                    <td className="mono small">
                      {c.to}
                      {c.hint ? <div className="field-error">{c.hint}</div> : null}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
            {changes.length > SHOWN_CHANGES ? <p className="muted small">And {changes.length - SHOWN_CHANGES} more.</p> : null}
          </div>
        ) : null}
        <InlineError error={error} />
        {failures.length ? (
          <div role="alert" aria-labelledby="bulk-fail-h">
            <h3 id="bulk-fail-h">Not changed ({failures.length})</h3>
            <ul className="bulk-failures">
              {failures.map((f) => (
                <li key={f.node_id}>
                  <strong>{f.name}</strong> → <span className="mono small">{f.to}</span>: {f.message}
                </li>
              ))}
            </ul>
          </div>
        ) : null}
      </div>
    </Dialog>
  );
}

type Scope = "node" | "site" | "group";

export interface AssignTarget {
  share: ShareDoc;
  members: ShareMember[];
}

/**
 * Assign servers to one share, or to several at once from the share list:
 * one server, or every approved server of a site or group. Each share is
 * one all-or-nothing request; a share that fails is reported and the rest
 * still apply.
 */
export function AssignDialog({
  targets,
  labels,
  fleet: given,
  onClose,
  onDone,
}: {
  targets: AssignTarget[];
  labels: Labels;
  /** Approved servers when the caller already loaded them. */
  fleet?: Fleet;
  onClose: () => void;
  onDone: (message: string) => void;
}) {
  const own = useApprovedNodes();
  const fleet = given ?? own;
  const formId = useId();
  const many = targets.length > 1;
  const first = targets[0]?.share.name ?? "";
  const [scope, setScope] = useState<Scope>("node");
  const [target, setTarget] = useState("");
  const [role, setRole] = useState<ShareRole>("receive_only");
  const [linux, setLinux] = useState(many ? "/srv/eridian/{share}" : `/srv/eridian/${first}`);
  const [windows, setWindows] = useState(many ? "D:\\Eridian\\{share}" : `D:\\Eridian\\${first}`);
  const [paused, setPaused] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [failed, setFailed] = useState<string[]>([]);
  useEffect(() => setTarget(""), [scope]);

  const memberSets = useMemo(() => targets.map((t) => new Set(t.members.map((m) => m.node_id))), [targets]);
  // Servers missing from at least one of the shares.
  const candidates = useMemo(() => (fleet.nodes ?? []).filter((n) => memberSets.some((s) => !s.has(n.node.id))), [fleet.nodes, memberSets]);
  const inScope = (n: FleetNode) =>
    scope === "node" ? n.node.id === target : scope === "site" ? (target === "none" ? !n.node.site_id : n.node.site_id === target) : !!n.node.group_ids?.includes(target);
  const picked = useMemo(
    () => (target ? candidates.filter(inScope) : []),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [candidates, scope, target],
  );
  // Per share: the picked servers it does not have yet.
  const plan = useMemo(
    () => targets.map((t, i) => ({ share: t.share, nodes: picked.filter((n) => !memberSets[i]!.has(n.node.id)) })).filter((p) => p.nodes.length > 0),
    [targets, picked, memberSets],
  );
  const additions = plan.reduce((n, p) => n + p.nodes.length, 0);
  const already = useMemo(() => {
    if (!target || many || scope === "node" || !fleet.nodes) return 0;
    return fleet.nodes.filter((n) => memberSets[0]?.has(n.node.id) && inScope(n)).length;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [fleet.nodes, memberSets, scope, target, many]);
  const hasWin = picked.some((n) => n.node.platform.os === "windows");
  const hasLinux = picked.some((n) => n.node.platform.os !== "windows");
  const linuxHint = hasLinux ? pathHint("linux", linux) : undefined;
  const winHint = hasWin ? pathHint("windows", windows) : undefined;
  const tooMany = plan.some((p) => p.nodes.length > Limits.maxBatch);

  const options =
    scope === "node"
      ? candidates.map((n) => ({ value: n.node.id, label: n.node.name, hint: `${labels.siteName(n.node.site_id)} · ${n.node.platform.os} · ${n.node.hostname}` }))
      : scope === "site"
        ? [...labels.sites.map((s) => ({ value: s.id, label: s.name })), { value: "none", label: "No site", hint: "servers without a site" }]
        : labels.groups.map((g) => ({ value: g.id, label: g.name }));

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    setFailed([]);
    const bad: string[] = [];
    let lastErr: ApiError | null = null;
    let added = 0;
    for (const p of plan) {
      const items: ShareAssignmentItem[] = p.nodes.map((n) => ({
        node_id: n.node.id,
        role,
        path: shareFolder(n.node.platform.os === "windows" ? windows : linux, p.share.name),
        ...(paused ? { paused: true } : {}),
      }));
      try {
        await sharesApi.assign(p.share.id, items);
        added += items.length;
      } catch (x) {
        lastErr = toApiError(x);
        bad.push(`${p.share.name}: ${lastErr.message}`);
      }
    }
    setBusy(false);
    if (bad.length === 0) {
      onDone(many ? `${added} assignment(s) made across ${plan.length} shares` : `${added} server(s) assigned to ${first}`);
      return;
    }
    // Some shares took the change: report both and let the caller refresh.
    if (added > 0) onDone(`${added} assignment(s) made. Not assigned — ${bad.join("; ")}`);
    else if (many) setFailed(bad);
    else setError(lastErr);
  };

  return (
    <Dialog
      open
      title={many ? `Assign servers · ${targets.length} shares` : `Assign servers · ${first}`}
      onClose={onClose}
      dismissible={!busy}
      footer={
        <>
          <button type="button" onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <button type="submit" form={formId} className="primary" disabled={busy || additions === 0 || !!linuxHint || !!winHint || tooMany}>
            {busy ? "Assigning…" : `Assign ${picked.length || ""} server${picked.length === 1 ? "" : "s"}`}
          </button>
        </>
      }
    >
      <form id={formId} className="sh-dialog-body" onSubmit={submit}>
        {fleet.error ? <ErrorState error={fleet.error} /> : null}
        {!fleet.nodes && !fleet.error ? <Loading label="Loading approved servers" /> : null}
        <div className="sh-dialog-grid">
          <Field label="Assign">
            {(p) => (
              <select {...p} value={scope} onChange={(e) => setScope(e.target.value as Scope)}>
                <option value="node">One server</option>
                <option value="site">Every server in a site</option>
                <option value="group">Every server in a group</option>
              </select>
            )}
          </Field>
          <Field label={scope === "node" ? "Server" : scope === "site" ? "Site" : "Group"}>
            {(p) => (
              <Combobox
                id={p.id}
                value={target}
                options={options}
                onChange={setTarget}
                placeholder={scope === "node" ? `Search ${candidates.length} approved servers` : `Search ${scope}s`}
                disabled={!fleet.nodes}
                {...(p["aria-describedby"] ? { describedBy: p["aria-describedby"] } : {})}
              />
            )}
          </Field>
          <Field label="Role">
            {(p) => (
              <select {...p} value={role} onChange={(e) => setRole(e.target.value as ShareRole)}>
                {roles.map((r) => (
                  <option key={r} value={r}>
                    {roleText[r]}
                  </option>
                ))}
              </select>
            )}
          </Field>
          <label className="inline-check">
            <input type="checkbox" checked={paused} onChange={(e) => setPaused(e.target.checked)} /> Start paused
          </label>
          {!target || hasLinux ? (
            <Field label="Folder on Linux servers" error={linuxHint}>
              {(p) => <input {...p} className="mono" value={linux} onChange={(e) => setLinux(e.target.value)} />}
            </Field>
          ) : null}
          {!target || hasWin ? (
            <Field label="Folder on Windows servers" error={winHint}>
              {(p) => <input {...p} className="mono" value={windows} onChange={(e) => setWindows(e.target.value)} />}
            </Field>
          ) : null}
        </div>
        <p className="muted small" role="status">
          {target
            ? many
              ? `${additions} assignment(s) across ${plan.length} of ${targets.length} shares; servers already in a share are left as they are.`
              : `${picked.length} server(s) will be assigned${already ? `; ${already} already member(s), unchanged` : ""}${hasWin && hasLinux ? " (Linux and Windows folders apply by platform)" : ""}.`
            : "Choose a server, site or group."}
          {tooMany ? ` At most ${Limits.maxBatch} per share and change; narrow the selection.` : ""}
        </p>
        <p className="muted small">
          {many ? "{share} in a folder becomes each share's name. " : ""}
          The controller checks every folder against each server's other shares; one rejected folder rejects the whole change for that share.
          Membership is replication only and never publishes content.
        </p>
        <InlineError error={error} />
        {failed.length ? (
          <div role="alert">
            <p className="form-error">Not assigned:</p>
            <ul className="bulk-failures">
              {failed.map((f) => (
                <li key={f}>{f}</li>
              ))}
            </ul>
          </div>
        ) : null}
      </form>
    </Dialog>
  );
}
