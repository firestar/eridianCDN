// Placement what-if (PG6): vary copies per zone, the zone filter and
// hypothetical servers per site, and see what the placement engine would
// store. Every figure comes from POST /shares/{id}/placement/whatif (a
// dry run); nothing changes until the proposed policy goes through the
// policy editor's own plan and apply.

import { useEffect, useMemo, useState } from "react";
import type { ApiError } from "../api/client";
import { Limits, shares as sharesApi, type PlacementWhatIf as WhatIfDoc, type SharePlacement } from "../api/shares";
import { Combobox } from "../components/Combobox";
import { Field, InlineError, toApiError } from "../setup";
import { Card, Kpi, KpiBand, Meter, StatusBadge } from "../ui";
import { copiesSummary, formatBytes, percent, samePlacement } from "./model";
import type { ShareCtx } from "./ShareDetail";
import { LinkWarnings } from "./LinkWarnings";
import {
  copiesLabel,
  extraTotal,
  formPlacement,
  planSummary,
  rangeText,
  scenarioSummary,
  setExtra,
  shareText,
  siteDistribution,
  whatIfForm,
  whatIfRequest,
  type SiteTile,
  type WhatIfForm,
  type WhatIfSummary,
} from "./whatIfModel";

/** Squares drawn per site tile; the rest is counted. */
const CELLS_SHOWN = 96;

export function PlacementWhatIf({ ctx, onApply }: { ctx: ShareCtx; onApply: (p: SharePlacement | null) => void }) {
  const { share, labels, edit } = ctx;
  const policy = share.policy.placement ?? null;
  const groupIds = useMemo(() => policy?.group_ids ?? [], [policy]);
  const [form, setForm] = useState<WhatIfForm>(() => whatIfForm(policy));
  const [res, setRes] = useState<WhatIfDoc | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [addSite, setAddSite] = useState("");
  const [addZone, setAddZone] = useState("");
  const [addCount, setAddCount] = useState("1");

  const req = useMemo(() => whatIfRequest(form, groupIds), [form, groupIds]);
  const key = JSON.stringify(req);
  // Figures follow the controls: one dry run per change, stale ones cancelled.
  useEffect(() => {
    const ac = new AbortController();
    setLoading(true);
    const t = window.setTimeout(() => {
      sharesApi
        .whatIf(share.id, req, ac.signal)
        .then((r) => {
          setRes(r);
          setError(null);
        })
        .catch((e) => {
          if (!ac.signal.aborted) setError(toApiError(e));
        })
        .finally(() => {
          if (!ac.signal.aborted) setLoading(false);
        });
    }, 200);
    return () => {
      ac.abort();
      window.clearTimeout(t);
    };
    // key captures req; share.revision refreshes after a policy change.
  }, [key, share.id, share.revision]);

  const proposed = formPlacement(form, groupIds);
  const same = samePlacement(proposed, policy);
  const extra = extraTotal(form);
  const sum = res ? planSummary(res.plan) : null;
  const rows = res ? res.scenarios.map(scenarioSummary) : [];
  const tiles = res ? siteDistribution(res.plan) : [];
  const siteOf = (id: string) => labels.siteName(id);
  const zoneOpts = labels.sites.filter((s) => !form.siteIds.includes(s.id)).map((s) => ({ value: s.id, label: s.name }));
  const siteOpts = labels.sites.map((s) => ({ value: s.id, label: s.name, hint: form.extra[s.id] ? `+${form.extra[s.id]} planned` : undefined }));
  const count = Number(addCount);
  const countOk = Number.isInteger(count) && count >= 1 && count <= Limits.maxWhatIfServers - extra;
  const resetDisabled = same && extra === 0;

  return (
    <Card
      title="What-if: storage"
      titleId="placement-whatif-h"
      level={3}
      meta={loading ? "Planning…" : "Dry run · nothing changes"}
      actions={
        <>
          <button type="button" onClick={() => setForm(whatIfForm(policy))} disabled={resetDisabled}>
            Reset
          </button>
          {edit ? (
            <button
              type="button"
              className="primary"
              disabled={same}
              title={same ? "Same as the current policy" : undefined}
              onClick={() => onApply(proposed)}
            >
              Review &amp; apply…
            </button>
          ) : null}
        </>
      }
    >
      <div className="sh-wi">
        <div className="sh-wi-controls">
          <Field label="Copies per zone" hint="Full keeps every file on every eligible server.">
            {(p) => (
              <select {...p} value={form.copies} onChange={(e) => setForm({ ...form, copies: Number(e.target.value) })}>
                <option value={0}>Full · every eligible server</option>
                {Array.from({ length: Limits.maxCopies }, (_, i) => i + 1).map((n) => (
                  <option key={n} value={n}>
                    {n} {n === 1 ? "copy" : "copies"} per zone
                  </option>
                ))}
              </select>
            )}
          </Field>
          <div className="stack">
            <p className="label-like">Only zones</p>
            {form.siteIds.length ? (
              <ul className="chips chips-edit" aria-label="Zones in the what-if">
                {form.siteIds.map((id) => (
                  <li key={id}>
                    <span>{siteOf(id)}</span>
                    <button type="button" className="chip-x" aria-label={`Remove zone ${siteOf(id)}`} onClick={() => setForm({ ...form, siteIds: form.siteIds.filter((x) => x !== id) })}>
                      ×
                    </button>
                  </li>
                ))}
              </ul>
            ) : (
              <p className="muted small">All zones (no filter).</p>
            )}
            {zoneOpts.length ? (
              <div className="form-row">
                <Field label="Add zone">{(p) => <Combobox id={p.id} value={addZone} options={zoneOpts} onChange={setAddZone} placeholder="Search zones" />}</Field>
                <button
                  type="button"
                  disabled={!addZone || form.siteIds.length >= Limits.maxFilters}
                  onClick={() => {
                    setForm({ ...form, siteIds: [...form.siteIds, addZone] });
                    setAddZone("");
                  }}
                >
                  Add
                </button>
              </div>
            ) : null}
          </div>
          <div className="stack">
            <p className="label-like">Hypothetical servers</p>
            {extra ? (
              <ul className="chips chips-edit" aria-label="Hypothetical servers per site">
                {Object.entries(form.extra).map(([id, n]) => (
                  <li key={id}>
                    <span>
                      {siteOf(id)} +{n}
                    </span>
                    <button type="button" className="chip-x" aria-label={`Remove hypothetical servers in ${siteOf(id)}`} onClick={() => setForm(setExtra(form, id, 0))}>
                      ×
                    </button>
                  </li>
                ))}
              </ul>
            ) : (
              <p className="muted small">None. Add servers a site would get to see the effect before buying them.</p>
            )}
            {labels.sites.length ? (
              <div className="form-row sh-wi-add">
                <Field label="Site">{(p) => <Combobox id={p.id} value={addSite} options={siteOpts} onChange={setAddSite} placeholder="Search sites" />}</Field>
                <Field label="Servers">
                  {(p) => (
                    <input {...p} type="number" inputMode="numeric" min={1} max={Limits.maxWhatIfServers} value={addCount} onChange={(e) => setAddCount(e.target.value)} />
                  )}
                </Field>
                <button
                  type="button"
                  disabled={!addSite || !countOk}
                  onClick={() => {
                    setForm(setExtra(form, addSite, (form.extra[addSite] ?? 0) + count));
                    setAddSite("");
                  }}
                >
                  Add
                </button>
              </div>
            ) : null}
            {groupIds.length ? <p className="muted small">New servers are assumed to join the policy's groups.</p> : null}
          </div>
        </div>

        <InlineError error={error} />
        {sum && res ? <Figures sum={sum} logical={res.plan.logical_bytes} hypothetical={res.hypothetical_servers} /> : null}
        {res ? <LinkWarnings st={res.plan} title="Members in this plan that cannot connect" /> : null}
        {res && res.plan.logical_bytes === 0 ? (
          <p className="muted small">No member has reported content yet, so byte figures are zero until one does. Copy counts still apply.</p>
        ) : null}

        {rows.length ? <Compare rows={rows} current={form.copies} onPick={(c) => setForm({ ...form, copies: c })} /> : null}

        {tiles.length ? (
          <SiteMap
            tiles={tiles}
            extra={form.extra}
            canAdd={extra < Limits.maxWhatIfServers}
            onAdd={(id) => setForm(setExtra(form, id, (form.extra[id] ?? 0) + 1))}
            onRemove={(id) => setForm(setExtra(form, id, (form.extra[id] ?? 0) - 1))}
          />
        ) : res ? (
          <p className="muted">No receiving members yet. Add hypothetical servers to a site to plan one.</p>
        ) : null}

        <p className="muted small">
          {same ? "Same policy as now" : <>Proposed: <strong>{copiesSummary(proposed ?? undefined)}</strong></>}
          {form.siteIds.length ? ` · ${form.siteIds.length} zone(s)` : ""}
          {groupIds.length ? ` · ${groupIds.length} group(s)` : ""}. Review &amp; apply opens the policy editor with these settings; it plans the
          movement again before anything changes. Hypothetical servers are not applied.
        </p>
      </div>
    </Card>
  );
}

function Figures({ sum, logical, hypothetical }: { sum: WhatIfSummary; logical: number; hypothetical: number }) {
  const text =
    sum.servers === 0
      ? "No available server can hold copies yet. Add hypothetical servers to a site to see what it would store."
      : sum.copies === 0
      ? `Full replication: all ${sum.servers} available ${sum.servers === 1 ? "server keeps" : "servers keep"} every file, ${formatBytes(sum.plannedBytes)} in total.`
      : `${copiesLabel(sum.copies)} per zone keeps ${sum.holders} ${sum.holders === 1 ? "copy" : "copies"} of every file across ${sum.sites} ${sum.sites === 1 ? "site" : "sites"} and needs ${formatBytes(sum.plannedBytes)}` +
        (sum.saved > 0 ? `, ${sum.saved}% less than full replication (${formatBytes(sum.fullBytes)}).` : ", the same as full replication.") +
        (sum.short ? ` ${sum.short} ${sum.short === 1 ? "site has" : "sites have"} fewer servers than copies: every server there keeps everything and the site is flagged.` : "");
  return (
    <div className="stack wide">
      <KpiBand label="What-if storage">
        <Kpi label="Full replication" value={formatBytes(sum.fullBytes)} sub={`${formatBytes(logical)} logical`} />
        <Kpi label="This plan" value={formatBytes(sum.plannedBytes)} sub={`${sum.holders} ${sum.holders === 1 ? "copy" : "copies"} of each file`} />
        <Kpi label="Saved" value={`${sum.saved}%`} sub={sum.savedBytes ? `${formatBytes(sum.savedBytes)} less disk` : "no saving"} tone={sum.saved > 0 ? "good" : undefined} />
        <Kpi
          label="Sites short"
          value={String(sum.short)}
          sub={hypothetical ? `${hypothetical} hypothetical server(s)` : `${sum.servers} servers · ${sum.sites} sites`}
          tone={sum.short ? "bad" : undefined}
        />
      </KpiBand>
      <Meter label="Planned against full replication" value={percent(sum.plannedBytes, sum.fullBytes)} max={100} display={`${formatBytes(sum.plannedBytes)} / ${formatBytes(sum.fullBytes)}`} />
      <p className="sh-wi-each">
        <span className="sh-k">Each server holds </span>
        {rangeText(sum.fracLo, sum.fracHi, shareText)} of the share · {rangeText(sum.bytesLo, sum.bytesHi, formatBytes)}
      </p>
      <p className="sh-wi-result" role="status">
        {text}
      </p>
    </div>
  );
}

function Compare({ rows, current, onPick }: { rows: WhatIfSummary[]; current: number; onPick: (copies: number) => void }) {
  return (
    <div className="table-wrap">
      <table className="table compact sh-table">
        <caption className="sh-wi-caption">Copies side by side (same zones and servers)</caption>
        <thead>
          <tr>
            <th scope="col">Copies per zone</th>
            <th scope="col" className="num">
              Planned
            </th>
            <th scope="col" className="num">
              Saved
            </th>
            <th scope="col" className="num col-opt">
              Copies of each file
            </th>
            <th scope="col" className="num">
              Sites short
            </th>
            <th scope="col" className="col-opt">
              Each server holds
            </th>
            <th scope="col">
              <span className="visually-hidden">Choose</span>
            </th>
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => (
            <tr key={r.copies} aria-current={r.copies === current ? "true" : undefined} className={r.copies === current ? "sh-wi-cur" : undefined}>
              <th scope="row">{copiesLabel(r.copies)}</th>
              <td className="num">{formatBytes(r.plannedBytes)}</td>
              <td className={`num${r.saved > 0 ? " tone-good" : ""}`}>{r.saved}%</td>
              <td className="num col-opt">{r.holders}</td>
              <td className={`num${r.short ? " bad-text" : ""}`}>{r.short}</td>
              <td className="col-opt">
                {rangeText(r.fracLo, r.fracHi, shareText)} · {rangeText(r.bytesLo, r.bytesHi, formatBytes)}
              </td>
              <td>
                <div className="sh-row-actions">
                  {r.copies === current ? (
                    <StatusBadge tone="muted">Shown</StatusBadge>
                  ) : (
                    <button type="button" aria-label={`Show ${copiesLabel(r.copies)}`} onClick={() => onPick(r.copies)}>
                      Show
                    </button>
                  )}
                </div>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

const kindText = { holder: "holds copies", hypothetical: "hypothetical, holds copies", lost: "lost, holds nothing new", ineligible: "not eligible" } as const;

function SiteMap({
  tiles,
  extra,
  canAdd,
  onAdd,
  onRemove,
}: {
  tiles: SiteTile[];
  extra: Record<string, number>;
  canAdd: boolean;
  onAdd: (site: string) => void;
  onRemove: (site: string) => void;
}) {
  return (
    <div className="stack wide">
      <h4 className="sh-wi-h">Site distribution</h4>
      <ul className="sh-wi-legend" aria-label="Legend">
        <li>
          <i className="sh-wi-cell" aria-hidden="true">
            <b style={{ height: "100%" }} />
          </i>
          Holds copies (fill = share kept)
        </li>
        <li>
          <i className="sh-wi-cell hypothetical" aria-hidden="true">
            <b style={{ height: "100%" }} />
          </i>
          Hypothetical
        </li>
        <li>
          <i className="sh-wi-cell lost" aria-hidden="true" />
          Lost
        </li>
        <li>
          <i className="sh-wi-cell ineligible" aria-hidden="true" />
          Not eligible
        </li>
      </ul>
      <ul className="sh-wi-map" aria-label="Servers per site">
        {tiles.map((t) => {
          const shown = t.cells.slice(0, CELLS_SHOWN);
          const more = t.cells.length - shown.length;
          const state = t.notPlaced ? "not placed (outside the zone filter)" : t.insufficient ? `short: ${t.available} of ${t.copies} servers` : `${copiesLabel(t.effective)} of each file`;
          return (
            <li key={t.siteId || "none"} className={`sh-wi-tile${t.insufficient ? " short" : ""}${t.notPlaced ? " off" : ""}`}>
              <div className="sh-wi-tile-head">
                <strong>{t.name}</strong>
                <span className={t.insufficient ? "bad-text" : "muted"}>
                  {t.members}×{t.available ? shareText(t.fraction) : "0%"}
                </span>
              </div>
              <p className="sh-wi-tile-sub">
                {t.notPlaced ? (
                  <StatusBadge tone="muted">Not placed</StatusBadge>
                ) : t.insufficient ? (
                  <StatusBadge tone="bad">Short</StatusBadge>
                ) : (
                  <StatusBadge tone="good">{copiesLabel(t.effective)}</StatusBadge>
                )}
                {t.hypothetical ? <StatusBadge tone="warn">+{t.hypothetical} hypothetical</StatusBadge> : null}
              </p>
              <div
                className="sh-wi-cells"
                role="img"
                aria-label={`${t.name}: ${t.members} servers, ${t.available} available, ${state}; each available server keeps ${shareText(t.fraction)} of the share, ${formatBytes(t.serverBytes)}.`}
              >
                {shown.map((c) => (
                  <i key={c.id} className={`sh-wi-cell ${c.kind}`} title={`${c.name}: ${kindText[c.kind]}${c.bytes ? ` · ${formatBytes(c.bytes)}` : ""}`}>
                    {c.fraction > 0 ? <b style={{ height: `${Math.max(12, c.fraction * 100)}%` }} /> : null}
                  </i>
                ))}
                {more > 0 ? <span className="sh-wi-more">+{more}</span> : null}
              </div>
              <p className="sh-wi-tile-sub muted small">{t.serverBytes ? `${formatBytes(t.serverBytes)} per server` : "No copies planned"}</p>
              {t.siteId ? (
                <div className="sh-wi-tile-actions">
                  <button type="button" aria-label={`Remove a hypothetical server from ${t.name}`} disabled={!extra[t.siteId]} onClick={() => onRemove(t.siteId)}>
                    −
                  </button>
                  <button type="button" aria-label={`Add a hypothetical server to ${t.name}`} disabled={!canAdd} onClick={() => onAdd(t.siteId)}>
                    +
                  </button>
                </div>
              ) : null}
            </li>
          );
        })}
      </ul>
    </div>
  );
}
