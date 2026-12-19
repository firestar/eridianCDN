// Server inventory: server-side filtered and paginated, selection across
// pages, bulk review and per-node results (card 23).

import { useCallback, useEffect, useId, useMemo, useRef, useState, type FormEvent } from "react";
import { api, type ApiError } from "../api/client";
import type { FleetActionKind, FleetActionResult, FleetActionTarget, FleetNode, FleetPage, FleetQuery, Session } from "../api/types";
import { Combobox, type ComboOption } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { linkHandler, navigate } from "../router";
import { Field, InlineError, toApiError } from "../setup";
import { useMedia } from "../hooks";
import {
  actionInfo,
  canEdit,
  ConnLabel,
  DeliveryBadge,
  inventoryLink,
  MembershipBadge,
  nodePath,
  normFingerprint,
  parseQuery,
  queryString,
  SERVERS,
  usePoll,
  type Labels,
  type Sel,
} from "./common";

const PAGE_SIZES = [25, 50, 100, 200];
const POLL_MS = 15_000;

function toSel(f: FleetNode): Sel {
  const n = f.node;
  return {
    id: n.id,
    revision: n.revision,
    fingerprint: n.fingerprint,
    name: n.name,
    hostname: n.hostname,
    membership: n.membership,
    delivery: n.delivery,
    maintenance: n.maintenance,
  };
}

/** The inventory list; filters live in the URL so detail links come back to them. */
export function Inventory({ session, labels, search }: { session: Session; labels: Labels; search: string }) {
  const fleetQuery = useMemo(() => parseQuery(search), [search]);
  const edit = canEdit(session);
  const [size, setSize] = useState(50);
  // Page cursors belong to one filter set and page size; new filters start at page one.
  const pageKey = `${queryString(fleetQuery)}|${size}`;
  const [pg, setPg] = useState<{ key: string; cursors: string[] }>({ key: pageKey, cursors: [""] });
  const cursors = pg.key === pageKey ? pg.cursors : [""];
  const setCursors = (f: (cs: string[]) => string[]) => setPg({ key: pageKey, cursors: f(cursors) });
  const [data, setData] = useState<FleetPage | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [loading, setLoading] = useState(true);
  const [nonce, setNonce] = useState(0);
  const [selected, setSelected] = useState<Map<string, Sel>>(new Map());
  const [action, setAction] = useState<FleetActionKind | "">("");
  const [review, setReview] = useState<FleetActionKind | null>(null);
  const [result, setResult] = useState<{ res: FleetActionResult; names: Map<string, string> } | null>(null);
  const [selecting, setSelecting] = useState(false);
  const cursor = cursors[cursors.length - 1] ?? "";
  useEffect(() => {
    const ctl = new AbortController();
    setLoading(true);
    api.fleet(fleetQuery, cursor, size, ctl.signal).then(
      (p) => {
        if (ctl.signal.aborted) return;
        setData(p);
        setError(null);
        setLoading(false);
        // Keep selected rows current (revision, state) as they reload.
        setSelected((prev) => {
          let next: Map<string, Sel> | null = null;
          for (const it of p.items) {
            if (prev.has(it.node.id)) {
              next ??= new Map(prev);
              next.set(it.node.id, toSel(it));
            }
          }
          return next ?? prev;
        });
      },
      (e: unknown) => {
        if (ctl.signal.aborted) return;
        setError(toApiError(e));
        setLoading(false);
      },
    );
    return () => ctl.abort();
  }, [fleetQuery, cursor, size, nonce]);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  usePoll(reload, POLL_MS, review === null);

  const setFilter = (k: keyof FleetQuery, v: string, replace = false) => {
    const next = { ...fleetQuery, [k]: v };
    navigate(`${SERVERS}${queryString(next)}#inventory`, { replace });
  };

  const items = data?.items ?? [];
  const pageIds = items.map((i) => i.node.id);
  const allOnPage = pageIds.length > 0 && pageIds.every((id) => selected.has(id));
  const toggle = (f: FleetNode, on: boolean) =>
    setSelected((prev) => {
      const next = new Map(prev);
      if (on) next.set(f.node.id, toSel(f));
      else next.delete(f.node.id);
      return next;
    });
  const togglePage = (on: boolean) =>
    setSelected((prev) => {
      const next = new Map(prev);
      for (const it of items) {
        if (on) next.set(it.node.id, toSel(it));
        else next.delete(it.node.id);
      }
      return next;
    });
  const selectAllMatching = async () => {
    setSelecting(true);
    try {
      const next = new Map(selected);
      let after: string | undefined;
      do {
        const p = await api.fleet(fleetQuery, after, 1000);
        for (const it of p.items) next.set(it.node.id, toSel(it));
        after = p.next_cursor || undefined;
      } while (after);
      setSelected(next);
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setSelecting(false);
    }
  };

  const siteOptions: ComboOption[] = [
    { value: "", label: "All sites" },
    { value: "none", label: "No site" },
    ...labels.sites.map((s) => ({ value: s.id, label: s.name, hint: s.id })),
  ];
  const groupOptions: ComboOption[] = [{ value: "", label: "All groups" }, ...labels.groups.map((g) => ({ value: g.id, label: g.name, hint: g.id }))];
  const shareOptions: ComboOption[] = [{ value: "", label: "All shares" }, ...labels.shares.map((s) => ({ value: s.id, label: s.name, hint: s.id }))];
  const activeFilters = Object.values(fleetQuery).filter(Boolean).length;
  const anyFilter = activeFilters > 0;
  const mobile = useMedia("(max-width: 760px)");
  const c = data?.counts;
  const quick: [string, number | undefined, FleetQuery][] = [
    ["Awaiting approval", c?.pending, { membership: "pending" }],
    ["Delivery held", c?.held, { delivery: "held" }],
    ["Serving", c?.active, { delivery: "active" }],
    ["Draining", c?.draining, { delivery: "draining" }],
    ["Maintenance", c?.maintenance, { maintenance: "true" }],
    ["Stale", c?.stale, { connectivity: "stale" }],
    ["Offline", c?.offline, { connectivity: "offline" }],
    ["Never connected", c?.unknown, { connectivity: "unknown" }],
  ];
  const pageNo = cursors.length;
  const pages = data ? Math.max(1, Math.ceil(data.matching / size)) : 1;

  return (
    <div className="stack wide">
      <div className="row-between">
        <h2 id="area-inventory" tabIndex={-1}>
          Server inventory
        </h2>
        <p className="muted">
          <span role="status" aria-live="polite">
            {data ? `${data.matching} of ${data.total} servers${anyFilter ? " match" : ""}` : ""}
          </span>
          <span aria-hidden="true">{loading && data ? " · refreshing" : ""}</span>
        </p>
      </div>

      <ul className="quick" aria-label="Quick filters">
        {quick.map(([label, n, q]) => (
          <li key={label}>
            <a href={inventoryLink(q)} onClick={linkHandler(inventoryLink(q))} className={n ? "" : "muted"}>
              {label} <strong>{n ?? "–"}</strong>
            </a>
          </li>
        ))}
      </ul>

      <details className="filters-box" key={mobile ? "m" : "d"} open={!mobile}>
        <summary>
          Filters{activeFilters ? ` · ${activeFilters} active` : ""}
        </summary>
      <form className="filters" role="search" aria-label="Filter servers" onSubmit={(e) => e.preventDefault()}>
        <SearchBox value={fleetQuery.q ?? ""} onChange={(v) => setFilter("q", v, true)} />
        <Field label="Site">
          {(p) => <Combobox id={p.id} value={fleetQuery.site ?? ""} options={siteOptions} onChange={(v) => setFilter("site", v)} placeholder="All sites" />}
        </Field>
        <Field label="Group">
          {(p) => <Combobox id={p.id} value={fleetQuery.group ?? ""} options={groupOptions} onChange={(v) => setFilter("group", v)} placeholder="All groups" />}
        </Field>
        <Field label="Share">
          {(p) => <Combobox id={p.id} value={fleetQuery.share ?? ""} options={shareOptions} onChange={(v) => setFilter("share", v)} placeholder="All shares" />}
        </Field>
        <Select
          label="Membership"
          value={fleetQuery.membership ?? ""}
          onChange={(v) => setFilter("membership", v)}
          options={[
            ["", "Current (not decommissioned)"],
            ["pending", "Awaiting approval"],
            ["approved", "Approved"],
            ["revoked", "Revoked"],
            ["decommissioned", "Decommissioned"],
          ]}
        />
        <Select
          label="Delivery"
          value={fleetQuery.delivery ?? ""}
          onChange={(v) => setFilter("delivery", v)}
          options={[
            ["", "Any"],
            ["held", "Held"],
            ["active", "Serving"],
            ["draining", "Draining"],
          ]}
        />
        <Select
          label="Maintenance"
          value={fleetQuery.maintenance ?? ""}
          onChange={(v) => setFilter("maintenance", v)}
          options={[
            ["", "Any"],
            ["true", "In maintenance"],
            ["false", "Not in maintenance"],
          ]}
        />
        <Select
          label="Connectivity"
          value={fleetQuery.connectivity ?? ""}
          onChange={(v) => setFilter("connectivity", v)}
          options={[
            ["", "Any"],
            ["online", "Online"],
            ["stale", "Stale"],
            ["offline", "Offline"],
            ["unknown", "Never connected"],
          ]}
        />
        <Select
          label="Role"
          value={fleetQuery.role ?? ""}
          onChange={(v) => setFilter("role", v)}
          options={[
            ["", "Any"],
            ["agent", "Agent"],
            ["edge", "Edge"],
            ["lookup", "Lookup"],
          ]}
        />
        <Select
          label="OS"
          value={fleetQuery.os ?? ""}
          onChange={(v) => setFilter("os", v)}
          options={[
            ["", "Any"],
            ["linux", "Linux"],
            ["windows", "Windows"],
          ]}
        />
        <Select
          label="Version"
          value={fleetQuery.version ?? ""}
          onChange={(v) => setFilter("version", v)}
          options={[["", "Any"], ...(data?.versions ?? []).map((v): [string, string] => [v, v])]}
        />
        <div className="filters-end">
          <button type="button" disabled={!anyFilter} onClick={() => navigate(`${SERVERS}#inventory`)}>
            Reset filters
          </button>
        </div>
      </form>
      </details>

      {edit ? (
        <div className="bulkbar" aria-label="Bulk actions" role="region">
          {selected.size ? (
            <>
              <strong>{selected.size} selected</strong>
              {data && selected.size < data.matching ? (
                <button type="button" className="link" disabled={selecting} onClick={selectAllMatching}>
                  {selecting ? "Selecting…" : `Select all ${data.matching} matching`}
                </button>
              ) : null}
              <button type="button" className="link" onClick={() => setSelected(new Map())}>
                Clear selection
              </button>
              <label className="visually-hidden" htmlFor="bulk-action">
                Action for selected servers
              </label>
              <select id="bulk-action" value={action} onChange={(e) => setAction(e.target.value as FleetActionKind | "")}>
                <option value="">Choose an action…</option>
                {Object.entries(actionInfo).map(([k, a]) => (
                  <option key={k} value={k}>
                    {a.label}
                  </option>
                ))}
              </select>
              <button type="button" className="primary" disabled={!action} onClick={() => action && setReview(action)}>
                Review
              </button>
            </>
          ) : (
            <span className="muted">Select servers to approve, release, drain, hold, place in maintenance, move or decommission them.</span>
          )}
        </div>
      ) : null}

      {result ? <ResultPanel result={result} onSelectFailed={(ids) => setSelected((prev) => new Map([...prev].filter(([id]) => ids.has(id))))} onClose={() => setResult(null)} /> : null}

      {error ? <ErrorState error={error} onRetry={reload} /> : null}
      {!data && loading ? <Loading label="Loading servers" /> : null}
      {data && items.length === 0 ? (
        <Empty
          title={data.total === 0 ? "No servers enrolled yet" : "No servers match these filters"}
          action={
            data.total === 0 ? (
              <a className="button" href={`${SERVERS}#enrollment`} onClick={linkHandler(`${SERVERS}#enrollment`)}>
                Add servers
              </a>
            ) : (
              <button type="button" onClick={() => navigate(`${SERVERS}#inventory`)}>
                Reset filters
              </button>
            )
          }
        />
      ) : null}
      {items.length ? (
        <div className="table-wrap">
          <table className="table">
            <caption className="visually-hidden">Servers, page {pageNo}</caption>
            <thead>
              <tr>
                {edit ? (
                  <th scope="col" className="col-check">
                    <input type="checkbox" aria-label="Select all servers on this page" checked={allOnPage} onChange={(e) => togglePage(e.target.checked)} />
                  </th>
                ) : null}
                <th scope="col">Server</th>
                <th scope="col">State</th>
                <th scope="col">Connectivity</th>
                <th scope="col">Site</th>
                <th scope="col" className="col-opt">
                  Groups
                </th>
                <th scope="col" className="col-opt">
                  Platform
                </th>
                <th scope="col" className="col-opt">
                  Version
                </th>
                <th scope="col" className="col-opt num">
                  Shares
                </th>
                <th scope="col" className="col-opt">
                  Config
                </th>
              </tr>
            </thead>
            <tbody>
              {items.map((f) => {
                const n = f.node;
                const h = f.health;
                const groups = n.group_ids ?? [];
                const qs = queryString(fleetQuery);
                const href = nodePath(n.id) + (qs ? `?from=${encodeURIComponent(qs)}` : "");
                return (
                  <tr key={n.id} aria-selected={edit ? selected.has(n.id) : undefined}>
                    {edit ? (
                      <td className="col-check">
                        <input type="checkbox" aria-label={`Select ${n.name}`} checked={selected.has(n.id)} onChange={(e) => toggle(f, e.target.checked)} />
                      </td>
                    ) : null}
                    <td>
                      <a href={href} onClick={linkHandler(href)}>
                        {n.name}
                      </a>
                      {n.hostname !== n.name ? <div className="muted small">{n.hostname}</div> : null}
                    </td>
                    <td>
                      <div className="badges">
                        <MembershipBadge m={n.membership} />
                        <DeliveryBadge d={n.delivery} membership={n.membership} />
                        {n.maintenance ? <span className="badge badge-warn">Maintenance</span> : null}
                        {h.status && h.status !== "ok" ? <span className={`badge badge-${h.status === "failing" ? "bad" : "warn"}`}>{h.status}</span> : null}
                      </div>
                    </td>
                    <td>
                      <ConnLabel c={h.connectivity} at={h.last_heartbeat_at} />
                    </td>
                    <td>{n.site_id ? labels.siteName(n.site_id) : <span className="muted">—</span>}</td>
                    <td className="col-opt">
                      {groups.length ? (
                        <span title={groups.map(labels.groupName).join(", ")}>
                          {groups.slice(0, 2).map(labels.groupName).join(", ")}
                          {groups.length > 2 ? ` +${groups.length - 2}` : ""}
                        </span>
                      ) : (
                        <span className="muted">—</span>
                      )}
                    </td>
                    <td className="col-opt">
                      {n.platform.os}/{n.platform.arch}
                    </td>
                    <td className="col-opt">{n.version || "—"}</td>
                    <td className="col-opt num">{f.shares}</td>
                    <td className="col-opt">
                      {n.membership !== "approved" ? (
                        <span className="muted">—</span>
                      ) : h.in_sync ? (
                        <span className="ok-text">In sync</span>
                      ) : h.apply_error ? (
                        <span className="bad-text" title={h.apply_error}>
                          Rejected
                        </span>
                      ) : (
                        <span className="muted">
                          Pending r{h.desired_revision}
                        </span>
                      )}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      ) : null}
      {data && data.matching > 0 ? (
        <nav className="pager" aria-label="Inventory pages">
          <button type="button" disabled={cursors.length <= 1} onClick={() => setCursors((cs) => cs.slice(0, -1))}>
            Previous
          </button>
          <span>
            Page {pageNo} of {pages}
          </span>
          <button type="button" disabled={!data.next_cursor} onClick={() => data.next_cursor && setCursors((cs) => [...cs, data.next_cursor!])}>
            Next
          </button>
          <label htmlFor="page-size" className="muted">
            Per page
          </label>
          <select id="page-size" value={size} onChange={(e) => setSize(Number(e.target.value))}>
            {PAGE_SIZES.map((s) => (
              <option key={s} value={s}>
                {s}
              </option>
            ))}
          </select>
        </nav>
      ) : null}

      {review ? (
        <ReviewDialog
          action={review}
          nodes={[...selected.values()]}
          labels={labels}
          onClose={() => setReview(null)}
          onDone={(res, names) => {
            setReview(null);
            setAction("");
            setResult({ res, names });
            const failed = new Set(res.items.filter((i) => !i.ok).map((i) => i.id));
            setSelected((prev) => new Map([...prev].filter(([id]) => failed.has(id))));
            reload();
            labels.reload();
          }}
        />
      ) : null}
    </div>
  );
}

function SearchBox({ value, onChange }: { value: string; onChange: (v: string) => void }) {
  const [text, setText] = useState(value);
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  useEffect(() => setText(value), [value]);
  useEffect(() => () => clearTimeout(timer.current), []);
  return (
    <Field label="Search">
      {(p) => (
        <input
          {...p}
          type="search"
          placeholder="Name, host, ID or fingerprint"
          value={text}
          maxLength={128}
          onChange={(e) => {
            const v = e.target.value;
            setText(v);
            clearTimeout(timer.current);
            timer.current = setTimeout(() => onChange(v), 250);
          }}
        />
      )}
    </Field>
  );
}

function Select({ label, value, options, onChange }: { label: string; value: string; options: [string, string][]; onChange: (v: string) => void }) {
  return (
    <Field label={label}>
      {(p) => (
        <select {...p} value={value} onChange={(e) => onChange(e.target.value)}>
          {options.map(([v, l]) => (
            <option key={v} value={v}>
              {l}
            </option>
          ))}
        </select>
      )}
    </Field>
  );
}

function ResultPanel({
  result,
  onSelectFailed,
  onClose,
}: {
  result: { res: FleetActionResult; names: Map<string, string> };
  onSelectFailed: (ids: Set<string>) => void;
  onClose: () => void;
}) {
  const { res, names } = result;
  const failed = res.items.filter((i) => !i.ok);
  const changed = res.items.filter((i) => i.ok && i.changed).length;
  const details = res.items.filter((i) => i.ok && i.detail);
  const info = actionInfo[res.action];
  return (
    <section className={`notice${failed.length ? " notice-bad" : ""}`} aria-label="Bulk action result" role="status">
      <div className="row-between">
        <p className="result-line">
          <strong>{info?.verb ?? res.action}:</strong> {res.succeeded} succeeded ({changed} changed, {res.succeeded - changed} already in that state)
          {failed.length ? `, ${failed.length} failed` : ""}.
        </p>
        <button type="button" className="ghost" onClick={onClose}>
          Dismiss
        </button>
      </div>
      {details.length ? (
        <details>
          <summary>Notes for {details.length} servers</summary>
          <ul className="result-list">
            {details.slice(0, 200).map((i) => (
              <li key={i.id}>
                {names.get(i.id) ?? i.id}: {i.detail}
              </li>
            ))}
          </ul>
        </details>
      ) : null}
      {failed.length ? (
        <>
          <ul className="result-list">
            {failed.slice(0, 200).map((i) => (
              <li key={i.id}>
                <a href={nodePath(i.id)} onClick={linkHandler(nodePath(i.id))}>
                  {names.get(i.id) ?? i.id}
                </a>
                : {i.error?.message} <code className="muted">{i.error?.code}</code>
              </li>
            ))}
            {failed.length > 200 ? <li>…and {failed.length - 200} more</li> : null}
          </ul>
          <p className="muted small">Failed servers stay selected; review them and retry. Their latest state reloads with the list.</p>
          <div className="actions">
            <button type="button" onClick={() => onSelectFailed(new Set(failed.map((i) => i.id)))}>
              Keep only failed selected
            </button>
          </div>
        </>
      ) : null}
    </section>
  );
}

/** Confirms a bulk action: who is affected, who is skipped and why, extra inputs. */
function ReviewDialog({
  action,
  nodes,
  labels,
  onClose,
  onDone,
}: {
  action: FleetActionKind;
  nodes: Sel[];
  labels: Labels;
  onClose: () => void;
  onDone: (res: FleetActionResult, names: Map<string, string>) => void;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  const titleId = useId();
  const info = actionInfo[action]!;
  const [reason, setReason] = useState("");
  const [site, setSite] = useState("");
  const [group, setGroup] = useState("");
  const [fps, setFps] = useState("");
  const [confirm, setConfirm] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);

  useEffect(() => {
    const d = ref.current;
    if (d && !d.open) d.showModal();
  }, []);

  const eligible = nodes.filter(info.eligible);
  const skipped = nodes.length - eligible.length;
  const pasted = useMemo(() => new Set(fps.split(/[\s,;]+/).map(normFingerprint).filter(Boolean)), [fps]);
  const confirmed = action === "approve" ? eligible.filter((n) => pasted.has(normFingerprint(n.fingerprint))) : eligible;
  const unmatched = action === "approve" ? eligible.length - confirmed.length : 0;
  const needsConfirmWord = info.danger && confirmed.length > 0;
  const word = action === "decommission" ? "DECOMMISSION" : "REVOKE";
  const needsGroup = action === "add_group" || action === "remove_group";
  const ready = confirmed.length > 0 && (!needsGroup || group !== "") && (!needsConfirmWord || confirm.trim() === word) && !busy;

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!ready) return;
    setBusy(true);
    setError(null);
    const targets: FleetActionTarget[] = confirmed.map((n) => ({
      id: n.id,
      revision: n.revision,
      ...(action === "approve" ? { fingerprint: n.fingerprint } : {}),
    }));
    try {
      const extra: { reason?: string; site_id?: string; group_id?: string } = {};
      if (reason.trim() && info.reason) extra.reason = reason.trim();
      if (action === "set_site") extra.site_id = site;
      if (needsGroup) extra.group_id = group;
      // Large selections go in chunks the API accepts.
      const items: FleetActionResult["items"] = [];
      let succeeded = 0;
      let failed = 0;
      for (let i = 0; i < targets.length; i += 1000) {
        const r = await api.fleetAction(action, targets.slice(i, i + 1000), extra);
        items.push(...r.items);
        succeeded += r.succeeded;
        failed += r.failed;
      }
      onDone({ schema: "meridian.fleet_action_result/v1", action, succeeded, failed, items }, new Map(nodes.map((n) => [n.id, n.name])));
    } catch (e) {
      setError(toApiError(e));
      setBusy(false);
    }
  };

  const siteOptions: ComboOption[] = [{ value: "", label: "No site (remove from site)" }, ...labels.sites.map((s) => ({ value: s.id, label: s.name, hint: s.id }))];
  const groupOptions: ComboOption[] = labels.groups.map((g) => ({ value: g.id, label: g.name, hint: g.id }));

  return (
    <dialog ref={ref} className="dialog" aria-labelledby={titleId} onClose={onClose} onCancel={(e) => busy && e.preventDefault()}>
      <form onSubmit={submit} className="stack">
        <h2 id={titleId}>
          {info.verb} {confirmed.length} server{confirmed.length === 1 ? "" : "s"}
        </h2>
        <p className="muted">
          {nodes.length} selected · {eligible.length} eligible
          {skipped ? ` · ${skipped} skipped (${info.why})` : ""}. Each server is changed separately with its own revision check; a
          server changed by someone else since it loaded fails and stays selected.
        </p>
        {action === "approve" ? (
          <>
            <p className="notice">
              Approve only identities you confirmed on the servers. Paste the fingerprints printed by <code>meridian enroll</code> or{" "}
              <code>meridian identity</code> (one per line). Only pending servers whose key matches a pasted fingerprint are approved;
              delivery stays held.
            </p>
            <Field label="Confirmed fingerprints" hint={`${confirmed.length} match · ${unmatched} pending servers without a matching fingerprint are skipped`}>
              {(p) => <textarea {...p} className="mono" rows={6} value={fps} onChange={(e) => setFps(e.target.value)} spellCheck={false} autoComplete="off" />}
            </Field>
          </>
        ) : null}
        {action === "set_site" ? (
          <Field label="Site">{(p) => <Combobox id={p.id} value={site} options={siteOptions} onChange={setSite} placeholder="Choose a site" />}</Field>
        ) : null}
        {needsGroup ? (
          <Field label="Group" error={labels.groups.length ? undefined : "No groups exist yet. Create one under Sites and groups."}>
            {(p) => <Combobox id={p.id} value={group} options={groupOptions} onChange={setGroup} placeholder="Choose a group" />}
          </Field>
        ) : null}
        {action === "decommission" ? (
          <p className="notice notice-bad">
            Decommissioning is permanent: certificates are revoked, the server's key can never enroll again and its share memberships are
            deleted (files stay on the server). Only servers with delivery held qualify.
          </p>
        ) : null}
        {action === "revoke" ? (
          <p className="notice notice-bad">
            Revoked servers lose their certificates at once and their keys can never enroll again. Pending servers are rejected.
          </p>
        ) : null}
        {action === "drain" ? <p className="notice">Draining stops new lookups selecting these servers; in-flight requests finish. Shares keep syncing.</p> : null}
        {info.reason ? (
          <Field label="Reason (optional, audited)">{(p) => <input {...p} value={reason} maxLength={256} onChange={(e) => setReason(e.target.value)} />}</Field>
        ) : null}
        {needsConfirmWord ? (
          <Field label={`Type ${word} to confirm`}>
            {(p) => <input {...p} value={confirm} onChange={(e) => setConfirm(e.target.value)} autoComplete="off" spellCheck={false} />}
          </Field>
        ) : null}
        <details>
          <summary>
            Affected servers ({confirmed.length})
          </summary>
          <ul className="result-list">
            {confirmed.slice(0, 300).map((n) => (
              <li key={n.id}>
                {n.name} <span className="muted small">{n.id}</span>
              </li>
            ))}
            {confirmed.length > 300 ? <li>…and {confirmed.length - 300} more</li> : null}
          </ul>
        </details>
        <InlineError error={error} />
        <div className="actions">
          <button type="submit" className={info.danger ? "danger" : "primary"} disabled={!ready}>
            {busy ? "Applying…" : `${info.verb} ${confirmed.length}`}
          </button>
          <button type="button" disabled={busy} onClick={() => ref.current?.close()}>
            Cancel
          </button>
        </div>
      </form>
    </dialog>
  );
}
