// Server inventory: server-side filtered and paginated, selection across
// pages, bulk review and per-node results (card 23). v25 layout: page head
// with Add server, one-row filter bar (the rest under "More filters"), and
// one table card whose head row carries bulk actions and the pager.

import { useCallback, useEffect, useId, useMemo, useRef, useState, type FormEvent, type ReactNode, type Ref } from "react";
import { api, type ApiError } from "../api/client";
import type {
  Connectivity,
  FleetActionKind,
  FleetActionResult,
  FleetActionTarget,
  FleetNode,
  FleetPage,
  FleetQuery,
  MembershipState,
  Session,
} from "../api/types";
import { Combobox, type ComboOption } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { linkHandler, navigate } from "../router";
import { Field, InlineError, toApiError } from "../setup";
import { PageHeader } from "../ui";
import {
  actionInfo,
  ago,
  addServerLink,
  canEdit,
  nodePath,
  NodeStatusBadges,
  normFingerprint,
  parseQuery,
  queryString,
  SERVERS,
  usePoll,
  when,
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
export function Inventory({
  session,
  labels,
  search,
  title,
  headingRef,
}: {
  session: Session;
  labels: Labels;
  search: string;
  title: string;
  headingRef: Ref<HTMLHeadingElement>;
}) {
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
    ...labels.sites.map((s) => ({ value: s.id, label: s.name })),
  ];
  const groupOptions: ComboOption[] = [{ value: "", label: "All groups" }, ...labels.groups.map((g) => ({ value: g.id, label: g.name }))];
  const shareOptions: ComboOption[] = [{ value: "", label: "All shares" }, ...labels.shares.map((s) => ({ value: s.id, label: s.name }))];
  const anyFilter = Object.values(fleetQuery).some(Boolean);
  const c = data?.counts;
  const cnt = (n?: number) => (n === undefined ? "" : ` (${n})`);
  // "Status" is connectivity, or a membership that is not "approved".
  const statusValue =
    fleetQuery.membership && fleetQuery.membership !== "approved"
      ? `m:${fleetQuery.membership}`
      : fleetQuery.connectivity
        ? `c:${fleetQuery.connectivity}`
        : "";
  const setStatus = (v: string) => {
    const next: FleetQuery = { ...fleetQuery };
    if (v.startsWith("m:")) {
      next.membership = v.slice(2) as MembershipState;
      next.connectivity = "";
    } else {
      next.connectivity = v.slice(2) as Connectivity | "";
      if (next.membership && next.membership !== "approved") next.membership = "";
    }
    navigate(`${SERVERS}${queryString(next)}#inventory`);
  };
  const moreActive = [fleetQuery.membership === "approved", fleetQuery.delivery, fleetQuery.maintenance, fleetQuery.role, fleetQuery.os, fleetQuery.reach].filter(Boolean).length;
  const pageNo = cursors.length;
  const pages = data ? Math.max(1, Math.ceil(data.matching / size)) : 1;
  const qs = queryString(fleetQuery);
  const sitesHref = `${SERVERS}#sites`;

  return (
    <>
      <PageHeader
        ref={headingRef}
        title={title}
        summary={
          <span role="status" aria-live="polite">
            {data ? `${data.matching.toLocaleString()} of ${data.total.toLocaleString()} servers${anyFilter ? " match" : ""}` : "Loading servers…"}
          </span>
        }
        actions={
          <>
            <a className="button" href={sitesHref} onClick={linkHandler(sitesHref)}>
              Sites and groups
            </a>
            <a className="button primary" href={addServerLink()} onClick={linkHandler(addServerLink())}>
              Add server
            </a>
          </>
        }
      />
      <div className="sv-page">
        <form className="sv-filterbar" role="search" aria-label="Filter servers" onSubmit={(e) => e.preventDefault()}>
          <SearchBox value={fleetQuery.q ?? ""} onChange={(v) => setFilter("q", v, true)} />
          <Field label="Site">
            {(p) => <Combobox id={p.id} value={fleetQuery.site ?? ""} options={siteOptions} onChange={(v) => setFilter("site", v)} placeholder="All sites" />}
          </Field>
          <Field label="Group">
            {(p) => <Combobox id={p.id} value={fleetQuery.group ?? ""} options={groupOptions} onChange={(v) => setFilter("group", v)} placeholder="All groups" />}
          </Field>
          <Select
            label="Status"
            value={statusValue}
            onChange={setStatus}
            options={[
              ["", "All statuses"],
              ["c:online", `Online${cnt(c?.online)}`],
              ["c:stale", `Stale${cnt(c?.stale)}`],
              ["c:offline", `Offline${cnt(c?.offline)}`],
              ["c:unknown", `Never connected${cnt(c?.unknown)}`],
              ["m:pending", `Awaiting approval${cnt(c?.pending)}`],
              ["m:revoked", `Revoked${cnt(c?.revoked)}`],
              ["m:decommissioned", `Decommissioned${cnt(c?.decommissioned)}`],
            ]}
          />
          <Select
            label="Version"
            value={fleetQuery.version ?? ""}
            onChange={(v) => setFilter("version", v)}
            options={[["", "All versions"], ...(data?.versions ?? []).map((v): [string, string] => [v, v])]}
          />
          <Field label="Share">
            {(p) => <Combobox id={p.id} value={fleetQuery.share ?? ""} options={shareOptions} onChange={(v) => setFilter("share", v)} placeholder="All shares" />}
          </Field>
          <div className="sv-filterbar-end">
            <MoreFilters active={moreActive}>
              <Select
                label="Membership"
                value={fleetQuery.membership === "approved" ? "approved" : ""}
                onChange={(v) => setFilter("membership", v)}
                options={[
                  ["", "Current (not decommissioned)"],
                  ["approved", `Approved only${cnt(c?.approved)}`],
                ]}
              />
              <Select
                label="Delivery"
                value={fleetQuery.delivery ?? ""}
                onChange={(v) => setFilter("delivery", v)}
                options={[
                  ["", "Any"],
                  ["active", `Serving${cnt(c?.active)}`],
                  ["held", `Held${cnt(c?.held)}`],
                  ["draining", `Draining${cnt(c?.draining)}`],
                ]}
              />
              <Select
                label="Maintenance"
                value={fleetQuery.maintenance ?? ""}
                onChange={(v) => setFilter("maintenance", v)}
                options={[
                  ["", "Any"],
                  ["true", `In maintenance${cnt(c?.maintenance)}`],
                  ["false", "Not in maintenance"],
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
                label="Control connection"
                value={fleetQuery.reach ?? ""}
                onChange={(v) => setFilter("reach", v)}
                options={[
                  ["", "Any"],
                  ["node_dials", `Server dials${cnt(c?.node_dials)}`],
                  ["controller_dials", `Controller dials${cnt(c?.controller_dials)}`],
                ]}
              />
            </MoreFilters>
            <button type="button" disabled={!anyFilter} onClick={() => navigate(`${SERVERS}#inventory`)}>
              Reset
            </button>
          </div>
        </form>

        {result ? <ResultPanel result={result} onSelectFailed={(ids) => setSelected((prev) => new Map([...prev].filter(([id]) => ids.has(id))))} onClose={() => setResult(null)} /> : null}
        {error ? <ErrorState error={error} onRetry={reload} /> : null}

        <section className="ui-card sv-tablecard" aria-labelledby="area-inventory">
          <h2 id="area-inventory" tabIndex={-1} className="visually-hidden">
            Server inventory
          </h2>
          <div className="sv-tablehead">
            {edit ? (
              <div className="sv-bulk" aria-label="Bulk actions" role="region">
                {selected.size ? (
                  <>
                    <strong>{selected.size.toLocaleString()} selected</strong>
                    {data && selected.size < data.matching ? (
                      <button type="button" className="link" disabled={selecting} onClick={selectAllMatching}>
                        {selecting ? "Selecting…" : `Select all ${data.matching.toLocaleString()} matching`}
                      </button>
                    ) : null}
                    <button type="button" onClick={() => setSelected(new Map())}>
                      Clear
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
                  <span className="muted small">Select servers to approve, release, drain, hold, move or decommission them</span>
                )}
              </div>
            ) : null}
            {data && data.matching > 0 ? (
              <nav className="sv-pager" aria-label="Inventory pages">
                {pageNo > 1 ? (
                  <button type="button" onClick={() => setCursors((cs) => cs.slice(0, -1))}>
                    Previous
                  </button>
                ) : null}
                <span>
                  Page {pageNo} of {pages}
                </span>
                {data.next_cursor ? (
                  <button type="button" onClick={() => data.next_cursor && setCursors((cs) => [...cs, data.next_cursor!])}>
                    Next
                  </button>
                ) : null}
                <label htmlFor="page-size" className="visually-hidden">
                  Servers per page
                </label>
                <select id="page-size" value={size} onChange={(e) => setSize(Number(e.target.value))}>
                  {PAGE_SIZES.map((s) => (
                    <option key={s} value={s}>
                      {s} per page
                    </option>
                  ))}
                </select>
              </nav>
            ) : null}
          </div>
          {!data && loading ? (
            <div className="sv-foot">
              <Loading label="Loading servers" />
            </div>
          ) : null}
          {data && items.length === 0 ? (
            <div className="sv-foot">
              <Empty
                title={data.total === 0 ? "No servers enrolled yet" : "No servers match. Try clearing filters."}
                action={
                  data.total === 0 ? (
                    <a className="button primary" href={addServerLink()} onClick={linkHandler(addServerLink())}>
                      Add server
                    </a>
                  ) : (
                    <button type="button" onClick={() => navigate(`${SERVERS}#inventory`)}>
                      Reset filters
                    </button>
                  )
                }
              />
            </div>
          ) : null}
          {items.length ? (
            <div className="table-wrap">
              <table className="table sv-table">
                <caption className="visually-hidden">Servers, page {pageNo}</caption>
                <thead>
                  <tr>
                    {edit ? (
                      <th scope="col" className="col-check">
                        <input type="checkbox" aria-label="Select all servers on this page" checked={allOnPage} onChange={(e) => togglePage(e.target.checked)} />
                      </th>
                    ) : null}
                    <th scope="col">Server</th>
                    <th scope="col">Status</th>
                    <th scope="col" className="col-opt">
                      Control
                    </th>
                    <th scope="col">Site</th>
                    <th scope="col" className="col-opt">
                      Group
                    </th>
                    <th scope="col" className="col-opt">
                      OS
                    </th>
                    <th scope="col" className="col-opt">
                      Version
                    </th>
                    <th scope="col" className="col-opt">
                      Config
                    </th>
                    <th scope="col" className="col-opt num">
                      Shares
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {items.map((f) => {
                    const n = f.node;
                    const h = f.health;
                    const groups = n.group_ids ?? [];
                    const href = nodePath(n.id) + (qs ? `?from=${encodeURIComponent(qs)}` : "");
                    return (
                      <tr
                        key={n.id}
                        aria-selected={edit ? selected.has(n.id) : undefined}
                        onClick={(e) => {
                          if (!(e.target as HTMLElement).closest("a, input, button, label, .col-check")) navigate(href);
                        }}
                      >
                        {edit ? (
                          <td className="col-check">
                            <input type="checkbox" aria-label={`Select ${n.name}`} checked={selected.has(n.id)} onChange={(e) => toggle(f, e.target.checked)} />
                          </td>
                        ) : null}
                        <td>
                          <a className="sv-name" href={href} onClick={linkHandler(href)} title={n.hostname !== n.name ? n.hostname : undefined}>
                            {n.name}
                          </a>
                        </td>
                        <td>
                          <NodeStatusBadges n={n} h={h} />
                        </td>
                        <td className="col-opt">
                          <ReachCell h={h} />
                        </td>
                        <td>{n.site_id ? labels.siteName(n.site_id) : <span className="muted">—</span>}</td>
                        <td className="col-opt">
                          {groups.length ? (
                            <span title={groups.map(labels.groupName).join(", ")}>
                              {labels.groupName(groups[0]!)}
                              {groups.length > 1 ? ` +${groups.length - 1}` : ""}
                            </span>
                          ) : (
                            <span className="muted">—</span>
                          )}
                        </td>
                        <td className="col-opt" title={`${n.platform.os}/${n.platform.arch}`}>
                          {osName(n.platform.os)}
                        </td>
                        <td className="col-opt">{n.version || "—"}</td>
                        <td className="col-opt">
                          {n.membership !== "approved" ? (
                            <span className="muted">—</span>
                          ) : h.apply_error ? (
                            <span className="bad-text" title={h.apply_error}>
                              r{h.applied_revision} · Rejected
                            </span>
                          ) : h.in_sync ? (
                            `r${h.applied_revision}`
                          ) : (
                            <span className="muted" title="Applied revision → desired revision">
                              r{h.applied_revision} → r{h.desired_revision}
                            </span>
                          )}
                        </td>
                        <td className="col-opt num">{f.shares}</td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          ) : null}
        </section>
      </div>

      {review ? (
        <BulkReview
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
    </>
  );
}
/** Who opens the control connection, with the last heartbeat over that direction. */
function ReachCell({ h }: { h: FleetNode["health"] }) {
  const ctl = h.reach_mode === "controller_dials";
  const last = ctl ? h.last_controller_dialed_at : h.last_node_dialed_at;
  return (
    <span className="sv-reach">
      <span>{ctl ? "Controller dials" : "Server dials"}</span>
      <span className="muted small" title={last ? `Last heartbeat over this direction: ${when(last)}` : undefined}>
        {last ? `OK ${ago(last)}` : "No connection yet"}
      </span>
    </span>
  );
}


export function osName(os: string): string {
  return os === "linux" ? "Linux" : os === "windows" ? "Windows" : os === "darwin" ? "macOS" : os;
}

/** The less-used filters, in a popover so the bar stays one row. */
function MoreFilters({ active, children }: { active: number; children: ReactNode }) {
  const [open, setOpen] = useState(false);
  const box = useRef<HTMLDivElement>(null);
  const popId = useId();
  useEffect(() => {
    if (!open) return;
    const down = (e: MouseEvent) => {
      if (!box.current?.contains(e.target as Node)) setOpen(false);
    };
    const key = (e: KeyboardEvent) => {
      if (e.key === "Escape") setOpen(false);
    };
    document.addEventListener("mousedown", down);
    document.addEventListener("keydown", key);
    return () => {
      document.removeEventListener("mousedown", down);
      document.removeEventListener("keydown", key);
    };
  }, [open]);
  return (
    <div className="sv-more" ref={box}>
      <button type="button" aria-expanded={open} aria-controls={popId} aria-pressed={active > 0} onClick={() => setOpen((o) => !o)}>
        More filters{active ? ` · ${active}` : ""}
      </button>
      {open ? (
        <div id={popId} className="sv-more-pop" role="group" aria-label="More filters">
          {children}
        </div>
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
          placeholder="Name, host or ID"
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
function BulkReview({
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
      onDone({ schema: "eridian.fleet_action_result/v1", action, succeeded, failed, items }, new Map(nodes.map((n) => [n.id, n.name])));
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
              Approve only identities you confirmed on the servers. Paste the fingerprints printed by <code>eridian enroll</code> or{" "}
              <code>eridian identity</code> (one per line). Only pending servers whose key matches a pasted fingerprint are approved;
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
