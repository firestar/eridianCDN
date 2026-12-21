// Replica placement (card 12 status, card 25 view): the policy, storage
// cost against full replication, repair and eviction, per-zone coverage
// and the members of one zone. The policy is edited in a dialog whose
// dry-run plan shows the planned movement before anything changes.

import { useEffect, useMemo, useState } from "react";
import type { ApiError } from "../api/client";
import { Limits, shares as sharesApi, type PlacementStatus, type SharePlacement } from "../api/shares";
import { Combobox } from "../components/Combobox";
import { Empty, Loading } from "../components/States";
import { linkHandler } from "../router";
import { ago, nodePath } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import { Card, Dialog, Meter, StatusBadge } from "../ui";
import {
  allNodes,
  copiesSummary,
  formatBytes,
  formatCount,
  lostText,
  memberStateText,
  normalizePlacement,
  pageOf,
  percent,
  placementSummary,
  planMovement,
  repairProgress,
  roleText,
  samePlacement,
  zoneHealth,
  zoneHealthText,
  type MovementSummary,
} from "./model";
import type { ShareCtx } from "./ShareDetail";
import { LinkWarnings } from "./LinkWarnings";
import { PlacementWhatIf } from "./WhatIf";

const zoneName = (z: { site_id: string; site_name?: string }) => z.site_name || (z.site_id ? z.site_id : "No site");

export function Placement({ ctx }: { ctx: ShareCtx }) {
  const { share, placement: st, edit, labels } = ctx;
  const [zone, setZone] = useState<string | null>(null);
  // Open editor and the policy it starts from (undefined = the share's).
  const [editing, setEditing] = useState<{ initial?: SharePlacement | null } | null>(null);
  if (!st)
    return (
      <section aria-labelledby="area-placement">
        <div className="sh-section-head">
          <h2 id="area-placement" tabIndex={-1}>
            Placement
          </h2>
        </div>
        <Loading label="Loading placement" />
      </section>
    );
  const r = repairProgress(st);
  const saved = st.full_bytes > 0 ? 100 - percent(st.planned_bytes, st.full_bytes) : 0;
  const members = st.zones.reduce((n, z) => n + z.members, 0);
  const overCap = allNodes(st).filter((n) => n.over_capacity);
  const zoneObj = st.zones.find((z) => z.site_id === zone) ?? null;
  const pol = share.policy.placement;
  const names = (ids: string[] | undefined, nameOf: (id: string) => string) => (ids?.length ? ids.map(nameOf).join(", ") : "All");

  return (
    <>
      <div className="sh-section-head">
        <div className="sh-section-title">
          <h2 id="area-placement" tabIndex={-1}>
            Placement
          </h2>
          <StatusBadge tone={st.mode === "hashed" ? "good" : "muted"}>{st.mode === "hashed" ? "Hashed" : "Full"}</StatusBadge>
          {share.paused ? <StatusBadge tone="warn">Share paused</StatusBadge> : null}
        </div>
        {edit ? (
          <div className="actions">
            <button type="button" onClick={() => setEditing({})}>
              Edit placement
            </button>
          </div>
        ) : null}
      </div>
      {members === 0 ? <Empty title="No members">Assign servers to this share to place data; placement starts with the first receiving member.</Empty> : null}
      <div className="sh-grid2">
        <Card title="Placement policy" level={3}>
          <div className="sh-lines">
            <p>{pol?.copies ? `${copiesSummary(pol)} · stable hash` : "Full · every eligible member"}</p>
            <p>
              <span className="sh-k">Zones · </span>
              {names(pol?.site_ids, labels.siteName)}
            </p>
            <p>
              <span className="sh-k">Groups · </span>
              {names(pol?.group_ids, labels.groupName)}
            </p>
            <p className="badges">
              {st.under_replicated ? <StatusBadge tone="bad">Under-replicated</StatusBadge> : <StatusBadge tone="good">Fully placed</StatusBadge>}
              {st.insufficient_zones ? <StatusBadge tone="bad">{st.insufficient_zones} zone(s) short of members</StatusBadge> : null}
              {st.over_capacity_nodes ? <StatusBadge tone="warn">{st.over_capacity_nodes} server(s) over capacity</StatusBadge> : null}
            </p>
            <p className="muted small">
              Each zone ranks its share members per file. Losing a server moves only the files it held. Placement decides storage only;
              publishing is separate. Status from member reports · generated {ago(st.generated_at)}.
            </p>
          </div>
        </Card>
        <Card title="Storage cost" level={3} meta={saved > 0 ? <b className="tone-good">{saved}% lower</b> : "Same as full"}>
          <div className="sh-lines">
            <Meter label="Full replication" value={st.full_bytes > 0 ? 100 : 0} max={100} tone="muted" display={formatBytes(st.full_bytes)} />
            <Meter label="Current policy" value={percent(st.planned_bytes, st.full_bytes)} max={100} display={formatBytes(st.planned_bytes)} />
            <p className="muted small">
              {formatBytes(st.logical_bytes)} logical · {formatCount(st.logical_files)} files
            </p>
          </div>
        </Card>
      </div>

      <LinkWarnings st={st} />
      <PlacementWhatIf ctx={ctx} onApply={(p) => setEditing({ initial: p })} />
      <Card title="Repair & eviction" level={3}>
        <div className="sh-lines">
          <p className="sh-repair-state">
            <b className={r.pending ? "tone-warn" : "tone-good"}>{r.pending ? `${formatCount(r.pending)} paths in repair on ${r.repairing} server(s)` : "No repairs"}</b>
            <span>{formatCount(r.surplus)} awaiting eviction</span>
          </p>
          {r.pending ? (
            <Meter label="Planned bytes held on available members" value={r.progress} max={100} display={`${formatBytes(r.held)} / ${formatBytes(r.expected)}`} />
          ) : (
            <p className="muted">
              All target copies verified · {formatBytes(r.held)} of {formatBytes(r.expected)} held.
            </p>
          )}
          <p className="muted small">Surplus copies stay until every target copy in their zone passes verification.</p>
        </div>
      </Card>

      <Card title="Coverage by zone" level={3} flush>
        {st.zones.length === 0 ? (
          <div className="ui-card-body">
            <p className="muted">No receiving members.</p>
          </div>
        ) : (
          <div className="table-wrap">
            <table className="table sh-table">
              <caption className="visually-hidden">Placement coverage by zone</caption>
              <thead>
                <tr>
                  <th scope="col">Zone</th>
                  <th scope="col">State</th>
                  <th scope="col" className="num">
                    Members
                  </th>
                  <th scope="col" className="num">
                    Available
                  </th>
                  <th scope="col" className="num">
                    Copies per file
                  </th>
                  <th scope="col" className="num col-opt">
                    Planned
                  </th>
                  <th scope="col" className="num col-opt">
                    Repairing
                  </th>
                  <th scope="col" className="num col-opt">
                    Surplus
                  </th>
                  <th scope="col">
                    <span className="visually-hidden">Inspect</span>
                  </th>
                </tr>
              </thead>
              <tbody>
                {st.zones.map((z) => {
                  const h = zoneHealthText[zoneHealth(z)];
                  const pending = z.nodes.reduce((n, x) => n + x.pending, 0);
                  const surplus = z.nodes.reduce((n, x) => n + x.surplus, 0);
                  const name = zoneName(z);
                  return (
                    <tr key={z.site_id || "none"} aria-selected={zone === z.site_id}>
                      <th scope="row">{name}</th>
                      <td>
                        <StatusBadge tone={h.tone}>{h.text}</StatusBadge>
                      </td>
                      <td className="num">{z.members}</td>
                      <td className="num">
                        {z.available} / {z.eligible}
                        {z.lost ? <span className="bad-text"> ({z.lost} lost)</span> : null}
                      </td>
                      <td className="num">
                        {z.effective_copies}
                        {st.mode === "hashed" && z.effective_copies !== z.copies ? <span className="bad-text"> of {z.copies}</span> : null}
                      </td>
                      <td className="num col-opt">{formatBytes(z.planned_bytes)}</td>
                      <td className={`num col-opt${pending ? " tone-warn" : ""}`}>{formatCount(pending)}</td>
                      <td className="num col-opt">{formatCount(surplus)}</td>
                      <td>
                        <div className="sh-row-actions">
                          <button type="button" aria-pressed={zone === z.site_id} aria-label={`Inspect ${name}`} onClick={() => setZone(zone === z.site_id ? null : z.site_id)}>
                            {zone === z.site_id ? "Hide" : "Inspect"}
                          </button>
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </Card>
      {overCap.length ? (
        <p className="bad-text small">
          Over capacity: {overCap.slice(0, 5).map((n) => n.name || n.node_id).join(", ")}
          {overCap.length > 5 ? ` and ${overCap.length - 5} more` : ""}. Bytes still to place exceed their free space.
        </p>
      ) : null}
      {zoneObj ? <ZoneNodes st={st} siteId={zoneObj.site_id} /> : null}
      {editing ? <PolicyEditor ctx={ctx} current={st} initial={editing.initial} onClose={() => setEditing(null)} /> : null}
    </>
  );
}

function ZoneNodes({ st, siteId }: { st: PlacementStatus; siteId: string }) {
  const z = st.zones.find((x) => x.site_id === siteId)!;
  const [page, setPage] = useState(0);
  const nodes = [...z.nodes].sort((a, b) => Number(b.eligible) - Number(a.eligible) || (a.name ?? a.node_id).localeCompare(b.name ?? b.node_id));
  const pg = pageOf(nodes, page, 50);
  const name = zoneName(z);
  return (
    <Card title={`Members in ${name}`} level={3} flush>
      <div className="table-wrap">
        <table className="table compact sh-table">
          <caption className="visually-hidden">Placement per member in {name}</caption>
          <thead>
            <tr>
              <th scope="col">Server</th>
              <th scope="col">Placement</th>
              <th scope="col" className="num">
                Planned
              </th>
              <th scope="col" className="num">
                Held
              </th>
              <th scope="col" className="num col-opt">
                Free
              </th>
              <th scope="col" className="num">
                Pending
              </th>
              <th scope="col" className="num col-opt">
                Surplus
              </th>
            </tr>
          </thead>
          <tbody>
            {pg.items.map((n) => (
              <tr key={n.node_id}>
                <td className="sh-name">
                  <a href={nodePath(n.node_id)} onClick={linkHandler(nodePath(n.node_id))}>
                    {n.name || n.node_id}
                  </a>
                  <span className="sh-sub">
                    {roleText[n.role]} · {memberStateText[n.state]}
                  </span>
                </td>
                <td>
                  <span className="badges">
                    {!n.eligible ? (
                      <StatusBadge tone="muted">Not eligible</StatusBadge>
                    ) : n.lost ? (
                      <StatusBadge tone="bad">{lostText[n.lost_reason ?? ""] ?? "Lost"}</StatusBadge>
                    ) : (
                      <StatusBadge tone="good">Holder</StatusBadge>
                    )}
                    {n.over_capacity ? <StatusBadge tone="warn">Over capacity</StatusBadge> : null}
                  </span>
                  <span className="sh-sub">{n.reported_at ? `reported ${ago(n.reported_at)}` : "no report yet"}</span>
                </td>
                <td className="num">{formatBytes(n.expected_bytes)}</td>
                <td className="num">
                  {formatBytes(n.bytes)}
                  <span className="sh-sub">{formatCount(n.files)} files</span>
                </td>
                <td className="num col-opt">{n.free_bytes ? formatBytes(n.free_bytes) : "—"}</td>
                <td className="num">{formatCount(n.pending)}</td>
                <td className="num col-opt">{formatCount(n.surplus)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      {pg.pages > 1 ? (
        <nav className="pager" aria-label="Zone member pages">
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
    </Card>
  );
}

function Chips({ ids, nameOf, onRemove, label }: { ids: string[]; nameOf: (id: string) => string; onRemove: (id: string) => void; label: string }) {
  if (!ids.length) return <p className="muted small">All {label} (no filter).</p>;
  return (
    <ul className="chips chips-edit" aria-label={`Selected ${label}`}>
      {ids.map((id) => (
        <li key={id}>
          <span>{nameOf(id)}</span>
          <button type="button" className="chip-x" aria-label={`Remove ${nameOf(id)}`} onClick={() => onRemove(id)}>
            ×
          </button>
        </li>
      ))}
    </ul>
  );
}

function PolicyEditor({
  ctx,
  current,
  initial,
  onClose,
}: {
  ctx: ShareCtx;
  current: PlacementStatus;
  /** Start from this policy (the what-if's) instead of the share's; null = full replication. */
  initial?: SharePlacement | null | undefined;
  onClose: () => void;
}) {
  const { share, busy, attempt, labels } = ctx;
  const base = (initial === undefined ? share.policy.placement : initial) ?? { copies: 0 };
  const [copies, setCopies] = useState(base.copies);
  const [siteIds, setSiteIds] = useState<string[]>(base.site_ids ?? []);
  const [groupIds, setGroupIds] = useState<string[]>(base.group_ids ?? []);
  const [addSite, setAddSite] = useState("");
  const [addGroup, setAddGroup] = useState("");
  const [plan, setPlan] = useState<PlacementStatus | null>(null);
  const [planning, setPlanning] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [rev, setRev] = useState(share.revision);
  useEffect(() => {
    if (share.revision !== rev) {
      const p = share.policy.placement ?? { copies: 0 };
      setCopies(p.copies);
      setSiteIds(p.site_ids ?? []);
      setGroupIds(p.group_ids ?? []);
      setPlan(null);
      setRev(share.revision);
    }
  }, [share, rev]);

  const next: SharePlacement = { copies, site_ids: siteIds, group_ids: groupIds };
  const normalized = normalizePlacement(next);
  const changed = !samePlacement(normalized, share.policy.placement ?? null);
  // Any edit invalidates a previous plan.
  useEffect(() => setPlan(null), [copies, siteIds, groupIds]);
  const movement: MovementSummary | null = useMemo(() => (plan ? planMovement(current, plan) : null), [plan, current]);
  const tooMany = siteIds.length > Limits.maxFilters || groupIds.length > Limits.maxFilters;

  const preview = async () => {
    setPlanning(true);
    setError(null);
    try {
      setPlan(await sharesApi.plan(share.id, normalized));
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setPlanning(false);
    }
  };
  const apply = async () => {
    const err = await attempt("Placement policy applied; existing copies stay until the new holders verify theirs", async () => {
      const policy = { ...share.policy };
      if (normalized) policy.placement = normalized;
      else delete policy.placement;
      await sharesApi.update(share.id, share.revision, { name: share.name, ...(share.description ? { description: share.description } : {}), policy });
    });
    setError(err);
    if (!err) onClose();
  };

  const siteOpts = labels.sites.filter((s) => !siteIds.includes(s.id)).map((s) => ({ value: s.id, label: s.name }));
  const groupOpts = labels.groups.filter((g) => !groupIds.includes(g.id)).map((g) => ({ value: g.id, label: g.name }));

  return (
    <Dialog
      open
      size="lg"
      title={`Placement policy · ${share.name}`}
      onClose={onClose}
      dismissible={!busy}
      footer={
        <>
          <button type="button" onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <button type="button" disabled={planning || tooMany || busy} onClick={() => void preview()}>
            {planning ? "Planning…" : "Preview plan"}
          </button>
          <button type="button" className="primary" disabled={busy || !changed || !plan || tooMany} onClick={() => void apply()} title={!plan ? "Preview the plan first" : undefined}>
            Apply placement
          </button>
        </>
      }
    >
      <div className="sh-dialog-body">
        <Field label="Copies" hint="Full keeps every file on every eligible receiving member.">
          {(p) => (
            <select {...p} value={copies} onChange={(e) => setCopies(Number(e.target.value))}>
              <option value={0}>Full · every eligible member</option>
              {Array.from({ length: Limits.maxCopies }, (_, i) => i + 1).map((n) => (
                <option key={n} value={n}>
                  {n} {n === 1 ? "copy" : "copies"} per zone · stable hash
                </option>
              ))}
            </select>
          )}
        </Field>
        <div className="sh-dialog-grid">
          <div className="stack">
            <p className="label-like">Only zones</p>
            <Chips ids={siteIds} nameOf={labels.siteName} label="zones" onRemove={(id) => setSiteIds(siteIds.filter((x) => x !== id))} />
            {siteOpts.length ? (
              <div className="form-row">
                <Field label="Add zone">{(p) => <Combobox id={p.id} value={addSite} options={siteOpts} onChange={setAddSite} placeholder="Search zones" />}</Field>
                <button
                  type="button"
                  disabled={!addSite}
                  onClick={() => {
                    setSiteIds([...siteIds, addSite]);
                    setAddSite("");
                  }}
                >
                  Add
                </button>
              </div>
            ) : null}
          </div>
          <div className="stack">
            <p className="label-like">Only groups</p>
            <Chips ids={groupIds} nameOf={labels.groupName} label="groups" onRemove={(id) => setGroupIds(groupIds.filter((x) => x !== id))} />
            {groupOpts.length ? (
              <div className="form-row">
                <Field label="Add group">{(p) => <Combobox id={p.id} value={addGroup} options={groupOpts} onChange={setAddGroup} placeholder="Search groups" />}</Field>
                <button
                  type="button"
                  disabled={!addGroup}
                  onClick={() => {
                    setGroupIds([...groupIds, addGroup]);
                    setAddGroup("");
                  }}
                >
                  Add
                </button>
              </div>
            ) : null}
          </div>
        </div>
        <p className="muted small">
          Proposed: <strong>{[copiesSummary(normalized ?? undefined), ...placementSummary(normalized ?? undefined).split(" · ").slice(1)].join(" · ")}</strong>
          {changed ? "" : " (same as now)"}. Members outside the filters keep what they have but receive nothing new. Preview the plan, then
          apply.
        </p>
        {tooMany ? (
          <p className="field-error">
            At most {Limits.maxFilters} zones and {Limits.maxFilters} groups.
          </p>
        ) : null}
        <InlineError error={error} />
        {movement && plan ? <PlanView m={movement} plan={plan} /> : null}
      </div>
    </Dialog>
  );
}

function PlanView({ m, plan }: { m: MovementSummary; plan: PlacementStatus }) {
  const [all, setAll] = useState(false);
  const rows = all ? m.rows : m.rows.slice(0, 20);
  return (
    <div className="stack wide" aria-live="polite" aria-labelledby="pl-plan-h">
      <h3 id="pl-plan-h">Planned movement (dry run)</h3>
      <dl className="kv">
        <div>
          <dt>Planned storage</dt>
          <dd>
            {formatBytes(m.plannedBefore)} → <strong>{formatBytes(m.plannedAfter)}</strong> of {formatBytes(m.fullBytes)} full
          </dd>
        </div>
        <div>
          <dt>To copy</dt>
          <dd>{formatBytes(m.inbound)} onto new holders</dd>
        </div>
        <div>
          <dt>To free</dt>
          <dd>{formatBytes(m.freed)} after the new copies verify</dd>
        </div>
        <div>
          <dt>Coverage</dt>
          <dd>
            {plan.insufficient_zones ? <span className="bad-text">{plan.insufficient_zones} zone(s) would be under-replicated</span> : "Every zone can hold its copies"}
            {plan.over_capacity_nodes ? <span className="bad-text"> · {plan.over_capacity_nodes} server(s) over capacity</span> : null}
          </dd>
        </div>
      </dl>
      {m.rows.length === 0 ? <p className="muted">No member's planned bytes change.</p> : null}
      {m.rows.length ? (
        <div className="table-wrap">
          <table className="table compact">
            <caption className="visually-hidden">Planned change per member</caption>
            <thead>
              <tr>
                <th scope="col">Server</th>
                <th scope="col" className="col-opt">
                  Zone
                </th>
                <th scope="col" className="num">
                  Now
                </th>
                <th scope="col" className="num">
                  Planned
                </th>
                <th scope="col" className="num">
                  Change
                </th>
              </tr>
            </thead>
            <tbody>
              {rows.map((r) => (
                <tr key={r.node_id}>
                  <td>
                    {r.name}{" "}
                    {r.eligibility !== "same" ? (
                      <StatusBadge tone={r.eligibility === "gains" ? "good" : "muted"}>{r.eligibility === "gains" ? "becomes eligible" : "no longer eligible"}</StatusBadge>
                    ) : null}
                    {r.overCapacity ? <StatusBadge tone="warn">over capacity</StatusBadge> : null}
                  </td>
                  <td className="col-opt">{r.site_name}</td>
                  <td className="num">{formatBytes(r.before)}</td>
                  <td className="num">{formatBytes(r.after)}</td>
                  <td className={`num ${r.delta > 0 ? "" : "ok-text"}`}>
                    {r.delta > 0 ? "+" : r.delta < 0 ? "−" : ""}
                    {formatBytes(Math.abs(r.delta))}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : null}
      {m.rows.length > 20 ? (
        <button type="button" onClick={() => setAll(!all)}>
          {all ? "Show fewer" : `Show all ${m.rows.length} servers`}
        </button>
      ) : null}
      {plan.logical_bytes === 0 ? <p className="muted small">No member has reported content yet, so byte figures are zero until they do.</p> : null}
    </div>
  );
}
