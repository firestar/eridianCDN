// Share members: per-server folder, role and live state; add one server or
// every approved server of a site or group in one all-or-nothing request;
// edit, pause, remove, and change the folders of many selected members at
// once (one revision-checked PUT per member, failures reported per member).
// Membership never changes what a server publishes.

import { useEffect, useMemo, useState, type FormEvent } from "react";
import { api, ApiError } from "../api/client";
import { Limits, shares as sharesApi, type ShareAssignmentItem } from "../api/shares";
import type { FleetNode, ShareMember, ShareRole } from "../api/types";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { linkHandler } from "../router";
import { ago, ConfirmButton, nodePath } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import { allNodes, matches, memberStateText, memberTone, pageOf, pathHint, planPathChanges, roleText, settleLimited } from "./model";
import type { ShareCtx } from "./ShareDetail";

const PAGE = 50;
const roles = Object.keys(roleText) as ShareRole[];

/** Approved servers (paged through the fleet API) for pickers. */
function useApprovedNodes() {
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

export function Members({ ctx }: { ctx: ShareCtx }) {
  const { share, members, placement, edit, busy, run, labels } = ctx;
  const [q, setQ] = useState("");
  const [state, setState] = useState("");
  const [page, setPage] = useState(0);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [editing, setEditing] = useState<string | null>(null);
  const fleet = useApprovedNodes();
  const [bulkOpen, setBulkOpen] = useState(false);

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
          return matches(q, i?.name, i?.site, m.node_id, m.path, m.role, st);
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

  const removeSelected = () =>
    run(`${selected.size} member(s) removed. Their folders and files stay on the servers.`, async () => {
      await sharesApi.assign(share.id, [], [...selected]);
      setSelected(new Set());
    });

  return (
    <div className="stack wide">
      <h2 id="area-members" tabIndex={-1}>
        Members
      </h2>
      <p className="muted">
        Each member keeps the share in a folder on its server. Read-and-write members send and apply changes, receive-only members never send
        theirs, send-only members never apply others'. Membership is replication only and never publishes content.
      </p>
      {edit ? <AddMembers ctx={ctx} fleet={fleet} /> : null}
      <section className="panel stack wide" aria-labelledby="members-list-h">
        <h3 id="members-list-h">
          Current members <span className="muted small">({members.length})</span>
        </h3>
        <div className="form-row">
          <Field label="Find member">{(p) => <input {...p} type="search" value={q} placeholder="Server, site, path or role" onChange={(e) => setQ(e.target.value)} />}</Field>
          <Field label="State">
            {(p) => (
              <select {...p} value={state} onChange={(e) => setState(e.target.value)}>
                <option value="">All states</option>
                {Object.entries(memberStateText).map(([k, v]) => (
                  <option key={k} value={k}>
                    {v}
                  </option>
                ))}
              </select>
            )}
          </Field>
        </div>
        {edit && selected.size ? (
          <div className="bulkbar" role="region" aria-label="Selected members">
            <span>{selected.size} selected</span>
            <button type="button" disabled={busy} aria-expanded={bulkOpen} aria-controls="bulk-paths" onClick={() => setBulkOpen((o) => !o)}>
              Change folders
            </button>
            <ConfirmButton
              label="Remove selected"
              message={`Remove ${selected.size} member(s) from ${share.name}? Files stay on the servers.`}
              disabled={busy}
              onConfirm={() => void removeSelected()}
            />
            <button type="button" onClick={() => setSelected(new Set())}>
              Clear selection
            </button>
          </div>
        ) : null}
        {edit && selected.size && bulkOpen ? (
          <BulkPaths
            ctx={ctx}
            chosen={members.filter((m) => selected.has(m.node_id))}
            info={(id) => ({ name: nameOf(id), site: info.get(id)?.site ?? "" })}
            onClose={() => setBulkOpen(false)}
            onApplied={(failed) => {
              setSelected(new Set(failed));
              if (!failed.length) setBulkOpen(false);
            }}
          />
        ) : null}
        {members.length === 0 ? <Empty title="No members yet">{edit ? "Add servers above to start replicating." : "No server keeps this share."}</Empty> : null}
        {members.length > 0 && shown.length === 0 ? <Empty title="No members match" /> : null}
        {pg.items.length ? (
          <div className="table-wrap">
            <table className="table compact">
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
                  <th scope="col">Role</th>
                  <th scope="col">Folder</th>
                  <th scope="col">State</th>
                  {edit ? <th scope="col">Actions</th> : null}
                </tr>
              </thead>
              <tbody>
                {pg.items.map((m) =>
                  editing === m.node_id ? (
                    <EditRow key={m.node_id} m={m} name={nameOf(m.node_id)} cols={edit ? 7 : 5} ctx={ctx} onDone={() => setEditing(null)} />
                  ) : (
                    <MemberRow
                      key={m.node_id}
                      m={m}
                      name={nameOf(m.node_id)}
                      site={info.get(m.node_id)?.site ?? "—"}
                      lost={info.get(m.node_id)?.lost}
                      ctx={ctx}
                      selected={selected.has(m.node_id)}
                      onSelect={(on) => toggle(m.node_id, on)}
                      onEdit={() => setEditing(m.node_id)}
                    />
                  ),
                )}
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
      </section>
    </div>
  );
}

function MemberRow({
  m,
  name,
  site,
  lost,
  ctx,
  selected,
  onSelect,
  onEdit,
}: {
  m: ShareMember;
  name: string;
  site: string;
  lost: string | undefined;
  ctx: ShareCtx;
  selected: boolean;
  onSelect: (on: boolean) => void;
  onEdit: () => void;
}) {
  const { share, edit, busy, run } = ctx;
  const st = m.status?.state ?? "pending";
  return (
    <tr aria-selected={edit ? selected : undefined}>
      {edit ? (
        <td className="col-check">
          <input type="checkbox" aria-label={`Select ${name}`} checked={selected} onChange={(e) => onSelect(e.target.checked)} />
        </td>
      ) : null}
      <td>
        <a href={nodePath(m.node_id)} onClick={linkHandler(nodePath(m.node_id))}>
          {name}
        </a>
        <div className="muted small">{m.os}</div>
      </td>
      <td className="col-opt">{site}</td>
      <td>{roleText[m.role]}</td>
      <td className="mono small">{m.path}</td>
      <td>
        <span className="badges">
          {m.paused ? <span className="badge badge-warn">Member paused</span> : null}
          <span className={`badge badge-${memberTone(st)}`}>{memberStateText[st]}</span>
          {lost ? <span className="badge badge-bad">Not placing: {lost.replace("_", " ")}</span> : null}
        </span>
        {m.status?.message ? <div className="muted small">{m.status.message}</div> : null}
        {m.status?.reported_at ? <div className="muted small">reported {ago(m.status.reported_at)}</div> : null}
      </td>
      {edit ? (
        <td>
          <div className="actions">
            <button type="button" disabled={busy} onClick={onEdit} aria-label={`Edit ${name}`}>
              Edit
            </button>
            <button
              type="button"
              disabled={busy}
              aria-label={`${m.paused ? "Resume" : "Pause"} ${name}`}
              onClick={() => void run(m.paused ? `${name} resumed.` : `${name} paused.`, () => sharesApi.pauseMember(share.id, m.node_id, m.revision, !m.paused))}
            >
              {m.paused ? "Resume" : "Pause"}
            </button>
            <ConfirmButton
              label="Remove"
              name={`Remove ${name}`}
              message={`Remove ${name}? Its folder and files stay.`}
              disabled={busy}
              onConfirm={() => void run(`${name} removed.`, () => sharesApi.removeMember(share.id, m.node_id, m.revision))}
            />
          </div>
        </td>
      ) : null}
    </tr>
  );
}

function EditRow({ m, name, cols, ctx, onDone }: { m: ShareMember; name: string; cols: number; ctx: ShareCtx; onDone: () => void }) {
  const { share, busy, run } = ctx;
  const [role, setRole] = useState<ShareRole>(m.role);
  const [path, setPath] = useState(m.path);
  const hint = pathHint(m.os, path);
  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (await run(`${name} updated.`, () => sharesApi.putMember(share.id, m.node_id, m.revision, { role, path: path.trim(), paused: m.paused }))) onDone();
  };
  return (
    <tr>
      <td colSpan={cols}>
        <form className="form-row" onSubmit={save} aria-label={`Edit ${name}`}>
          <strong>{name}</strong>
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
          <Field label={`Folder (${m.os})`} error={path !== m.path ? hint : undefined}>
            {(p) => <input {...p} className="mono" value={path} required autoFocus onChange={(e) => setPath(e.target.value)} />}
          </Field>
          <button type="submit" className="primary" disabled={busy || !!hint || (role === m.role && path.trim() === m.path)}>
            Save
          </button>
          <button type="button" onClick={onDone}>
            Cancel
          </button>
        </form>
      </td>
    </tr>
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
  const { share, busy, run, reload } = ctx;
  const win = chosen.filter((m) => m.os === "windows");
  const lin = chosen.filter((m) => m.os !== "windows");
  const [linux, setLinux] = useState(() => commonPath(lin));
  const [windows, setWindows] = useState(() => commonPath(win));
  const [failures, setFailures] = useState<PathFailure[]>([]);
  const changes = useMemo(() => planPathChanges(chosen, { linux: lin.length ? linux : "", windows: win.length ? windows : "" }, info),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [chosen, linux, windows]);
  const invalid = changes.filter((c) => c.hint);
  const unchanged = chosen.length - changes.length;

  const apply = async () => {
    const plan = changes;
    const byId = new Map(chosen.map((m) => [m.node_id, m]));
    let failed: PathFailure[] = [];
    await run(`${plan.length} folder(s) changed in ${share.name}.`, async () => {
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
    setFailures(failed);
    if (failed.length) await reload();
    onApplied(failed.map((f) => f.node_id));
  };

  return (
    <section id="bulk-paths" className="panel stack wide" aria-labelledby="bulk-paths-h">
      <h4 id="bulk-paths-h">Change folders of {chosen.length} selected member(s)</h4>
      <p className="muted small">
        Use {"{server}"} and {"{site}"} for per-server folders. Leave a platform empty to keep its folders. Each member is saved on its own and
        checked against its current revision; files are not moved.
      </p>
      <div className="form-row">
        {lin.length ? (
          <Field label={`Folder on Linux servers (${lin.length})`}>
            {(p) => <input {...p} className="mono" value={linux} placeholder="/srv/meridian/{site}/{server}" onChange={(e) => setLinux(e.target.value)} />}
          </Field>
        ) : null}
        {win.length ? (
          <Field label={`Folder on Windows servers (${win.length})`}>
            {(p) => <input {...p} className="mono" value={windows} placeholder="D:\Meridian\{server}" onChange={(e) => setWindows(e.target.value)} />}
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
      {failures.length ? (
        <div className="stack" role="alert" aria-labelledby="bulk-fail-h">
          <h5 id="bulk-fail-h">Not changed ({failures.length})</h5>
          <ul className="bulk-failures">
            {failures.map((f) => (
              <li key={f.node_id}>
                <strong>{f.name}</strong> → <span className="mono small">{f.to}</span>: {f.message}
              </li>
            ))}
          </ul>
        </div>
      ) : null}
      <div className="actions">
        <ConfirmButton
          label={`Change ${changes.length || ""} folder${changes.length === 1 ? "" : "s"}`}
          message={`Change ${changes.length} member folder(s) in ${share.name}? Servers start syncing into the new folders; old folders and files stay.`}
          className="primary"
          confirmLabel="Apply folder changes"
          disabled={busy || changes.length === 0 || invalid.length > 0}
          onConfirm={() => void apply()}
        />
        <button type="button" onClick={onClose}>
          Close
        </button>
      </div>
    </section>
  );
}

type Scope = "node" | "site" | "group";

function AddMembers({ ctx, fleet }: { ctx: ShareCtx; fleet: { nodes: FleetNode[] | null; error: ApiError | null } }) {
  const { share, members, busy, run, labels } = ctx;
  const [scope, setScope] = useState<Scope>("node");
  const [target, setTarget] = useState("");
  const [role, setRole] = useState<ShareRole>("receive_only");
  const [linux, setLinux] = useState(`/srv/meridian/${share.name}`);
  const [windows, setWindows] = useState(`D:\\Meridian\\${share.name}`);
  const [paused, setPaused] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  useEffect(() => setTarget(""), [scope]);

  const existing = useMemo(() => new Set(members.map((m) => m.node_id)), [members]);
  const candidates = useMemo(() => (fleet.nodes ?? []).filter((n) => !existing.has(n.node.id)), [fleet.nodes, existing]);
  const picked = useMemo(() => {
    if (!target) return [];
    if (scope === "node") return candidates.filter((n) => n.node.id === target);
    if (scope === "site") return candidates.filter((n) => (target === "none" ? !n.node.site_id : n.node.site_id === target));
    return candidates.filter((n) => n.node.group_ids?.includes(target));
  }, [candidates, scope, target]);
  const already = useMemo(() => {
    if (!target || scope === "node" || !fleet.nodes) return 0;
    return fleet.nodes.filter((n) => existing.has(n.node.id) && (scope === "site" ? (target === "none" ? !n.node.site_id : n.node.site_id === target) : n.node.group_ids?.includes(target))).length;
  }, [fleet.nodes, existing, scope, target]);
  const hasWin = picked.some((n) => n.node.platform.os === "windows");
  const hasLinux = picked.some((n) => n.node.platform.os !== "windows");
  const linuxHint = hasLinux ? pathHint("linux", linux) : undefined;
  const winHint = hasWin ? pathHint("windows", windows) : undefined;
  const tooMany = picked.length > Limits.maxBatch;

  const options =
    scope === "node"
      ? candidates.map((n) => ({ value: n.node.id, label: n.node.name, hint: `${labels.siteName(n.node.site_id)} · ${n.node.platform.os} · ${n.node.hostname}` }))
      : scope === "site"
        ? [...labels.sites.map((s) => ({ value: s.id, label: s.name, hint: s.id })), { value: "none", label: "No site", hint: "servers without a site" }]
        : labels.groups.map((g) => ({ value: g.id, label: g.name, hint: g.id }));

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setError(null);
    const items: ShareAssignmentItem[] = picked.map((n) => ({
      node_id: n.node.id,
      role,
      path: (n.node.platform.os === "windows" ? windows : linux).trim(),
      ...(paused ? { paused: true } : {}),
    }));
    const ok = await run(`${items.length} server(s) added to ${share.name}.`, async () => {
      try {
        await sharesApi.assign(share.id, items);
      } catch (x) {
        setError(toApiError(x));
        throw x;
      }
    });
    if (ok) setTarget("");
  };

  return (
    <form className="panel stack wide" onSubmit={submit} aria-labelledby="add-members-h">
      <h3 id="add-members-h">Add servers</h3>
      {fleet.error ? <ErrorState error={fleet.error} /> : null}
      {!fleet.nodes && !fleet.error ? <Loading label="Loading approved servers" /> : null}
      <div className="form-row">
        <Field label="Add">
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
      </div>
      <div className="form-row">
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
        <label className="inline-check">
          <input type="checkbox" checked={paused} onChange={(e) => setPaused(e.target.checked)} /> Start paused
        </label>
      </div>
      <p className="muted small" role="status">
        {target
          ? `${picked.length} server(s) will be added${already ? `; ${already} already member(s), unchanged` : ""}${hasWin && hasLinux ? " (Linux and Windows paths apply by platform)" : ""}.`
          : "Choose a server, site or group."}
        {tooMany ? ` At most ${Limits.maxBatch} per change; narrow the selection.` : ""}
      </p>
      <InlineError error={error} />
      <div className="actions">
        <button type="submit" className="primary" disabled={busy || picked.length === 0 || !!linuxHint || !!winHint || tooMany}>
          Add {picked.length || ""} server{picked.length === 1 ? "" : "s"}
        </button>
      </div>
      <p className="muted small">The controller checks every folder against each server's other shares; one rejected folder rejects the whole change.</p>
    </form>
  );
}
