// Shares section (card 25): the share list with health, and share detail
// pages at /shares/{id} with settings, members, placement and conflicts as
// hash-addressed tabs. Replication only: nothing here publishes content.

import { useCallback, useEffect, useMemo, useState, type FormEvent, type Ref } from "react";
import type { ApiError } from "../api/client";
import { shares as sharesApi, type PlacementStatus, type ShareDoc } from "../api/shares";
import type { Session } from "../api/types";
import { Empty, ErrorState, Loading } from "../components/States";
import type { Section } from "../nav";
import { PageHeading } from "../pages";
import { linkHandler, navigate, useLocation } from "../router";
import { canEdit, useLabels, usePoll } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";
import { formatBytes, formatCount, matches, pageOf, placementSummary, repairProgress, scheduleSummary, sharePath, validShareName } from "./model";
import { ShareDetail } from "./ShareDetail";

export function SharesPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const loc = useLocation();
  const labels = useLabels();
  const m = /^\/shares\/([^/]+)$/.exec(loc.path);
  if (m) return <ShareDetail id={decodeURIComponent(m[1]!)} tab={loc.hash} session={session} labels={labels} headingRef={headingRef} onListChanged={labels.reload} />;
  return <ShareList section={section} session={session} headingRef={headingRef} onListChanged={labels.reload} />;
}

interface Health {
  placement?: PlacementStatus;
  conflicts?: number;
  error?: ApiError;
}

const HEALTH_MAX = 200;
const PAGE = 25;

type StateFilter = "" | "active" | "paused" | "unassigned" | "under" | "conflicts";

function ShareList({
  section,
  session,
  headingRef,
  onListChanged,
}: {
  section: Section;
  session: Session;
  headingRef: Ref<HTMLHeadingElement>;
  onListChanged: () => void;
}) {
  const edit = canEdit(session);
  const [list, setList] = useState<ShareDoc[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [health, setHealth] = useState<Record<string, Health>>({});
  const [q, setQ] = useState("");
  const [state, setState] = useState<StateFilter>("");
  const [page, setPage] = useState(0);

  const load = useCallback(async (signal?: AbortSignal) => {
    try {
      const items = await sharesApi.list(signal);
      if (signal?.aborted) return;
      items.sort((a, b) => a.name.localeCompare(b.name));
      setList(items);
      setError(null);
      // Health for every share (bounded), a few requests at a time.
      const next: Record<string, Health> = {};
      const queue = items.slice(0, HEALTH_MAX);
      const worker = async () => {
        for (let s = queue.shift(); s; s = queue.shift()) {
          const id = s.id;
          try {
            const [placement, conflicts] = await Promise.all([sharesApi.placement(id, signal), sharesApi.conflicts(id, signal)]);
            next[id] = { placement, conflicts: conflicts.total };
          } catch (e) {
            next[id] = { error: toApiError(e) };
          }
        }
      };
      await Promise.all(Array.from({ length: 6 }, worker));
      if (!signal?.aborted) setHealth(next);
    } catch (e) {
      if (!signal?.aborted) setError(toApiError(e));
    }
  }, []);
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  usePoll(() => void load(), 30_000);

  const shown = useMemo(() => {
    if (!list) return [];
    return list.filter((s) => {
      if (!matches(q, s.name, s.description, s.id)) return false;
      const h = health[s.id];
      const members = h?.placement?.zones.reduce((n, z) => n + z.members, 0) ?? 0;
      switch (state) {
        case "active":
          return !s.paused && members > 0;
        case "paused":
          return s.paused;
        case "unassigned":
          return !!h?.placement && members === 0;
        case "under":
          return !!h?.placement?.under_replicated;
        case "conflicts":
          return (h?.conflicts ?? 0) > 0;
      }
      return true;
    });
  }, [list, health, q, state]);
  useEffect(() => setPage(0), [q, state]);
  const pg = pageOf(shown, page, PAGE);
  const under = list?.filter((s) => health[s.id]?.placement?.under_replicated) ?? [];
  const conflicted = list?.filter((s) => (health[s.id]?.conflicts ?? 0) > 0) ?? [];

  return (
    <>
      <PageHeading ref={headingRef} title={section.title} summary={section.summary} />
      <div className="stack wide">
        <p className="muted">
          Shares replicate folders between servers. They never publish content: a service in Delivery must explicitly select a share before
          anything is served.
        </p>
        {edit ? <CreateShare onCreated={onListChanged} /> : null}
        <section className="panel stack wide" aria-labelledby="area-list">
          <h2 id="area-list" tabIndex={-1}>
            Share list {list ? <span className="muted small">({formatCount(list.length)})</span> : null}
          </h2>
          <div className="form-row">
            <Field label="Find share">{(p) => <input {...p} type="search" value={q} placeholder="Name, description or ID" onChange={(e) => setQ(e.target.value)} />}</Field>
            <Field label="State">
              {(p) => (
                <select {...p} value={state} onChange={(e) => setState(e.target.value as StateFilter)}>
                  <option value="">All shares</option>
                  <option value="active">Active</option>
                  <option value="paused">Paused</option>
                  <option value="unassigned">No members</option>
                  <option value="under">Under-replicated</option>
                  <option value="conflicts">Open conflicts</option>
                </select>
              )}
            </Field>
          </div>
          {error ? <ErrorState error={error} onRetry={() => void load()} /> : null}
          {!list && !error ? <Loading label="Loading shares" /> : null}
          {list && list.length === 0 ? (
            <Empty title="No shares yet">{edit ? "Create a share, then assign servers and folders to it." : "An operator creates shares and assigns servers."}</Empty>
          ) : null}
          {list && list.length > 0 && shown.length === 0 ? <Empty title="No shares match these filters" /> : null}
          {pg.items.length ? (
            <div className="table-wrap">
              <table className="table">
                <caption className="visually-hidden">Shares</caption>
                <thead>
                  <tr>
                    <th scope="col">Share</th>
                    <th scope="col">State</th>
                    <th scope="col">Placement</th>
                    <th scope="col" className="num">
                      Members
                    </th>
                    <th scope="col" className="num col-opt">
                      Size
                    </th>
                    <th scope="col">Repair</th>
                    <th scope="col" className="col-opt">
                      Schedule
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {pg.items.map((s) => (
                    <ShareRow key={s.id} s={s} h={health[s.id]} />
                  ))}
                </tbody>
              </table>
            </div>
          ) : null}
          {pg.pages > 1 ? (
            <nav className="pager" aria-label="Share pages">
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
          {list && list.length > HEALTH_MAX ? <p className="muted small">Health is shown for the first {HEALTH_MAX} shares by name.</p> : null}
        </section>
        <div className="grid">
          <section className="panel stack" aria-labelledby="area-placement">
            <h2 id="area-placement" tabIndex={-1}>
              Placement and repair
            </h2>
            {list && Object.keys(health).length === 0 && list.length > 0 ? <Loading label="Checking placement" /> : null}
            {under.length === 0 && Object.keys(health).length > 0 ? <p className="ok-line">Every share has its planned copies.</p> : null}
            {under.length ? (
              <ul className="link-list">
                {under.map((s) => {
                  const st = health[s.id]!.placement!;
                  const r = repairProgress(st);
                  return (
                    <li key={s.id}>
                      <a href={sharePath(s.id, "placement")} onClick={linkHandler(sharePath(s.id, "placement"))}>
                        {s.name}
                      </a>{" "}
                      <span className="badge badge-bad">Under-replicated</span>
                      <div className="muted small">
                        {st.insufficient_zones ? `${st.insufficient_zones} site(s) short of members · ` : ""}
                        {formatCount(r.pending)} paths pending · {r.progress}% of planned bytes held
                      </div>
                    </li>
                  );
                })}
              </ul>
            ) : null}
          </section>
          <section className="panel stack" aria-labelledby="area-conflicts">
            <h2 id="area-conflicts" tabIndex={-1}>
              Conflicts and restore
            </h2>
            {conflicted.length === 0 && Object.keys(health).length > 0 ? <p className="ok-line">No open conflicts.</p> : null}
            {conflicted.length ? (
              <ul className="link-list">
                {conflicted.map((s) => (
                  <li key={s.id}>
                    <a href={sharePath(s.id, "conflicts")} onClick={linkHandler(sharePath(s.id, "conflicts"))}>
                      {s.name}
                    </a>{" "}
                    <span className="badge badge-warn">{formatCount(health[s.id]!.conflicts!)} open</span>
                  </li>
                ))}
              </ul>
            ) : null}
            <p className="muted small">Retained versions are restored from each share's Conflicts and restore tab.</p>
          </section>
        </div>
      </div>
    </>
  );
}

function ShareRow({ s, h }: { s: ShareDoc; h: Health | undefined }) {
  const st = h?.placement;
  const members = st ? st.zones.reduce((n, z) => n + z.members, 0) : undefined;
  const r = st ? repairProgress(st) : undefined;
  return (
    <tr>
      <td>
        <a href={sharePath(s.id)} onClick={linkHandler(sharePath(s.id))}>
          {s.name}
        </a>
        {s.description ? <div className="muted small">{s.description}</div> : null}
      </td>
      <td>
        <span className="badges">
          {s.paused ? <span className="badge badge-warn">Paused</span> : members === 0 ? <span className="badge badge-muted">No members</span> : <span className="badge badge-good">Active</span>}
          {st?.under_replicated ? <span className="badge badge-bad">Under-replicated</span> : null}
          {h?.conflicts ? <span className="badge badge-warn">{h.conflicts} conflicts</span> : null}
        </span>
      </td>
      <td className="small">{placementSummary(s.policy.placement)}</td>
      <td className="num">{members === undefined ? "…" : formatCount(members)}</td>
      <td className="num col-opt">{st ? formatBytes(st.logical_bytes) : "…"}</td>
      <td className="small">{h?.error ? <span className="bad-text">{h.error.code}</span> : r ? (r.pending ? `${formatCount(r.pending)} pending · ${r.progress}%` : "Up to date") : "…"}</td>
      <td className="small col-opt">{scheduleSummary(s.policy)}</td>
    </tr>
  );
}

function CreateShare({ onCreated }: { onCreated: () => void }) {
  const [name, setName] = useState("");
  const [desc, setDesc] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const bad = name !== "" && !validShareName(name);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      const s = await sharesApi.create({ name: name.trim(), ...(desc.trim() ? { description: desc.trim() } : {}) });
      onCreated();
      navigate(sharePath(s.id, "members"));
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <form className="panel stack" onSubmit={submit} aria-labelledby="area-create">
      <h2 id="area-create" tabIndex={-1}>
        Create share
      </h2>
      <div className="form-row">
        <Field label="Name" hint="Starts with a letter; letters, digits, _ or -." error={bad ? "Not a valid share name." : fieldError(error, "name")}>
          {(p) => <input {...p} value={name} maxLength={64} required autoComplete="off" onChange={(e) => setName(e.target.value)} />}
        </Field>
        <Field label="Description" error={fieldError(error, "description")}>
          {(p) => <input {...p} value={desc} maxLength={1024} onChange={(e) => setDesc(e.target.value)} />}
        </Field>
        <button type="submit" className="primary" disabled={busy || !name || bad}>
          Create share
        </button>
      </div>
      <p className="muted small">New shares replicate continuously, keep 10 versions for 14 days and place a full copy on every receiving member. Change this afterwards.</p>
      <InlineError error={error} />
    </form>
  );
}
