// Replica placement (card 12 status, card 25 view): storage cost against
// full replication, per-site coverage, under-replication, repair progress
// and surplus awaiting eviction, plus a policy editor whose dry-run plan
// shows the planned movement before anything changes.

import { useEffect, useMemo, useState } from "react";
import type { ApiError } from "../api/client";
import { Limits, shares as sharesApi, type PlacementStatus, type SharePlacement } from "../api/shares";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { linkHandler } from "../router";
import { ago, nodePath } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import {
  allNodes,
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

function Meter({ value, label }: { value: number; label: string }) {
  return (
    <div className="meter" role="meter" aria-valuemin={0} aria-valuemax={100} aria-valuenow={value} aria-label={label}>
      <span style={{ width: `${value}%` }} />
    </div>
  );
}

export function Placement({ ctx }: { ctx: ShareCtx }) {
  const { share, placement: st, edit } = ctx;
  const [zone, setZone] = useState<string | null>(null);
  if (!st) return <Loading label="Loading placement" />;
  const r = repairProgress(st);
  const saved = st.full_bytes > 0 ? 100 - percent(st.planned_bytes, st.full_bytes) : 0;
  const members = st.zones.reduce((n, z) => n + z.members, 0);
  const overCap = allNodes(st).filter((n) => n.over_capacity);
  const zoneObj = st.zones.find((z) => z.site_id === zone) ?? null;

  return (
    <div className="stack wide">
      <h2 id="area-placement" tabIndex={-1}>
        Placement and repair
      </h2>
      <p className="muted">
        Each site places its copies independently. With a copy count, every file is kept on that many available receiving members per site,
        chosen by stable hashing, so losing a server moves only the files it held. Placement decides storage only; publishing is separate.
      </p>
      {members === 0 ? <Empty title="No members">Add servers on the Members tab; placement starts with the first receiving member.</Empty> : null}
      <div className="grid">
        <section className="panel stack" aria-labelledby="pl-policy-h">
          <h3 id="pl-policy-h">Policy</h3>
          <p>
            <strong>{placementSummary(share.policy.placement)}</strong>
          </p>
          <p className="badges">
            {st.under_replicated ? <span className="badge badge-bad">Under-replicated</span> : <span className="badge badge-good">Fully placed</span>}
            {st.insufficient_zones ? <span className="badge badge-bad">{st.insufficient_zones} site(s) short of members</span> : null}
            {st.over_capacity_nodes ? <span className="badge badge-warn">{st.over_capacity_nodes} server(s) over capacity</span> : null}
          </p>
          <p className="muted small">Status from member reports · generated {ago(st.generated_at)}</p>
        </section>
        <section className="panel stack" aria-labelledby="pl-cost-h">
          <h3 id="pl-cost-h">Storage cost</h3>
          <dl className="kv">
            <div>
              <dt>Logical size</dt>
              <dd>
                {formatBytes(st.logical_bytes)} · {formatCount(st.logical_files)} files
              </dd>
            </div>
            <div>
              <dt>Full replication</dt>
              <dd>{formatBytes(st.full_bytes)}</dd>
            </div>
            <div>
              <dt>This policy</dt>
              <dd>
                {formatBytes(st.planned_bytes)}
                {saved > 0 ? <span className="ok-text"> · {saved}% less</span> : null}
              </dd>
            </div>
          </dl>
          <Meter value={percent(st.planned_bytes, st.full_bytes)} label="Planned storage as a share of full replication" />
        </section>
        <section className="panel stack" aria-labelledby="pl-repair-h">
          <h3 id="pl-repair-h">Repair progress</h3>
          <p>
            <strong>{r.progress}%</strong> of planned bytes held on available members
          </p>
          <Meter value={r.progress} label="Repair progress" />
          <dl className="kv">
            <div>
              <dt>Pending paths</dt>
              <dd>
                {formatCount(r.pending)} on {r.repairing} server(s)
              </dd>
            </div>
            <div>
              <dt>Held / planned</dt>
              <dd>
                {formatBytes(r.held)} / {formatBytes(r.expected)}
              </dd>
            </div>
            <div>
              <dt>Surplus copies</dt>
              <dd>{formatCount(r.surplus)} awaiting eviction</dd>
            </div>
          </dl>
          <p className="muted small">Surplus copies are removed only after every designated holder in their site has verified its copy.</p>
        </section>
      </div>

      <section className="panel stack wide" aria-labelledby="pl-zones-h">
        <h3 id="pl-zones-h">Coverage by site</h3>
        {st.zones.length === 0 ? <p className="muted">No receiving members.</p> : null}
        {st.zones.length ? (
          <div className="table-wrap">
            <table className="table compact">
              <caption className="visually-hidden">Placement coverage by site</caption>
              <thead>
                <tr>
                  <th scope="col">Site</th>
                  <th scope="col">State</th>
                  <th scope="col" className="num">
                    Members
                  </th>
                  <th scope="col" className="num">
                    Available / eligible
                  </th>
                  <th scope="col" className="num">
                    Copies (target)
                  </th>
                  <th scope="col" className="num col-opt">
                    Planned
                  </th>
                  <th scope="col" className="num col-opt">
                    Pending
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
                  const name = z.site_name || (z.site_id ? z.site_id : "No site");
                  return (
                    <tr key={z.site_id || "none"} aria-selected={zone === z.site_id}>
                      <td>{name}</td>
                      <td>
                        <span className={`badge badge-${h.tone}`}>{h.text}</span>
                      </td>
                      <td className="num">{z.members}</td>
                      <td className="num">
                        {z.available} / {z.eligible}
                        {z.lost ? <span className="bad-text"> ({z.lost} lost)</span> : null}
                      </td>
                      <td className="num">
                        {z.effective_copies} ({st.mode === "full" ? "all" : z.copies})
                      </td>
                      <td className="num col-opt">{formatBytes(z.planned_bytes)}</td>
                      <td className="num col-opt">{formatCount(pending)}</td>
                      <td>
                        <button type="button" aria-pressed={zone === z.site_id} aria-label={`Inspect ${name}`} onClick={() => setZone(zone === z.site_id ? null : z.site_id)}>
                          {zone === z.site_id ? "Hide" : "Inspect"}
                        </button>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        ) : null}
        {overCap.length ? (
          <p className="bad-text small">
            Over capacity: {overCap.slice(0, 5).map((n) => n.name || n.node_id).join(", ")}
            {overCap.length > 5 ? ` and ${overCap.length - 5} more` : ""}. Bytes still to place exceed their free space.
          </p>
        ) : null}
      </section>
      {zoneObj ? <ZoneNodes st={st} siteId={zoneObj.site_id} /> : null}
      {edit ? <PolicyEditor ctx={ctx} current={st} /> : <p className="muted">Changing placement needs cluster edit access.</p>}
    </div>
  );
}

function ZoneNodes({ st, siteId }: { st: PlacementStatus; siteId: string }) {
  const z = st.zones.find((x) => x.site_id === siteId)!;
  const [page, setPage] = useState(0);
  const nodes = [...z.nodes].sort((a, b) => Number(b.eligible) - Number(a.eligible) || (a.name ?? a.node_id).localeCompare(b.name ?? b.node_id));
  const pg = pageOf(nodes, page, 50);
  const name = z.site_name || (z.site_id ? z.site_id : "No site");
  return (
    <section className="panel stack wide" aria-labelledby="pl-nodes-h">
      <h3 id="pl-nodes-h">Members in {name}</h3>
      <div className="table-wrap">
        <table className="table compact">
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
                <td>
                  <a href={nodePath(n.node_id)} onClick={linkHandler(nodePath(n.node_id))}>
                    {n.name || n.node_id}
                  </a>
                  <div className="muted small">
                    {roleText[n.role]} · {memberStateText[n.state]}
                  </div>
                </td>
                <td>
                  <span className="badges">
                    {!n.eligible ? <span className="badge badge-muted">Not eligible</span> : n.lost ? <span className="badge badge-bad">{lostText[n.lost_reason ?? ""] ?? "Lost"}</span> : <span className="badge badge-good">Holder</span>}
                    {n.over_capacity ? <span className="badge badge-warn">Over capacity</span> : null}
                  </span>
                  {n.reported_at ? <div className="muted small">reported {ago(n.reported_at)}</div> : <div className="muted small">no report yet</div>}
                </td>
                <td className="num">{formatBytes(n.expected_bytes)}</td>
                <td className="num">
                  {formatBytes(n.bytes)}
                  <div className="muted small">{formatCount(n.files)} files</div>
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
        <nav className="pager" aria-label="Site member pages">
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
    </section>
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

function PolicyEditor({ ctx, current }: { ctx: ShareCtx; current: PlacementStatus }) {
  const { share, busy, run, labels } = ctx;
  const base = share.policy.placement ?? { copies: 0 };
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
  const apply = () =>
    run("Placement policy applied. Existing copies stay until the new holders verify theirs.", async () => {
      const policy = { ...share.policy };
      if (normalized) policy.placement = normalized;
      else delete policy.placement;
      await sharesApi.update(share.id, share.revision, { name: share.name, ...(share.description ? { description: share.description } : {}), policy });
    }).then((ok) => ok && setPlan(null));

  const siteOpts = labels.sites.filter((s) => !siteIds.includes(s.id)).map((s) => ({ value: s.id, label: s.name, hint: s.id }));
  const groupOpts = labels.groups.filter((g) => !groupIds.includes(g.id)).map((g) => ({ value: g.id, label: g.name, hint: g.id }));

  return (
    <section className="panel stack wide" aria-labelledby="pl-edit-h">
      <h3 id="pl-edit-h">Change placement</h3>
      <div className="grid">
        <div className="stack">
          <Field label="Copies per site" hint="Full keeps every file on every eligible receiving member.">
            {(p) => (
              <select {...p} value={copies} onChange={(e) => setCopies(Number(e.target.value))}>
                <option value={0}>Full replication</option>
                {Array.from({ length: Limits.maxCopies }, (_, i) => i + 1).map((n) => (
                  <option key={n} value={n}>
                    {n} {n === 1 ? "copy" : "copies"} per site
                  </option>
                ))}
              </select>
            )}
          </Field>
        </div>
        <div className="stack">
          <p className="label-like">Only sites</p>
          <Chips ids={siteIds} nameOf={labels.siteName} label="sites" onRemove={(id) => setSiteIds(siteIds.filter((x) => x !== id))} />
          {siteOpts.length ? (
            <div className="form-row">
              <Field label="Add site">{(p) => <Combobox id={p.id} value={addSite} options={siteOpts} onChange={setAddSite} placeholder="Search sites" />}</Field>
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
        Proposed: <strong>{placementSummary(normalized ?? undefined)}</strong>
        {changed ? "" : " (same as now)"}. Members outside the filters keep what they have but receive nothing new.
      </p>
      {tooMany ? <p className="field-error">At most {Limits.maxFilters} sites and {Limits.maxFilters} groups.</p> : null}
      <InlineError error={error} />
      <div className="actions">
        <button type="button" disabled={planning || tooMany} onClick={() => void preview()}>
          {planning ? "Planning…" : "Preview plan"}
        </button>
        <button type="button" className="primary" disabled={busy || !changed || !plan || tooMany} onClick={() => void apply()} title={!plan ? "Preview the plan first" : undefined}>
          Apply placement
        </button>
      </div>
      {movement && plan ? <PlanView m={movement} plan={plan} /> : null}
    </section>
  );
}

function PlanView({ m, plan }: { m: MovementSummary; plan: PlacementStatus }) {
  const [all, setAll] = useState(false);
  const rows = all ? m.rows : m.rows.slice(0, 20);
  return (
    <div className="stack wide" aria-live="polite" aria-labelledby="pl-plan-h">
      <h4 id="pl-plan-h">Planned movement (dry run)</h4>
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
            {plan.insufficient_zones ? <span className="bad-text">{plan.insufficient_zones} site(s) would be under-replicated</span> : "Every site can hold its copies"}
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
                  Site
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
                    {r.name}
                    {r.eligibility !== "same" ? <span className={`badge badge-${r.eligibility === "gains" ? "good" : "muted"}`}>{r.eligibility === "gains" ? "becomes eligible" : "no longer eligible"}</span> : null}
                    {r.overCapacity ? <span className="badge badge-warn">over capacity</span> : null}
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
