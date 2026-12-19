// Protocols section (card 36): the cluster's peer transport settings.
// Every change is validated by the controller first (errors block,
// warnings need acknowledging), applied conditionally on the revision the
// operator saw, delivered to every approved node through the control
// stream and tracked per node. Rollback re-applies an earlier version as
// a new revision.

import { useCallback, useEffect, useMemo, useState, type FormEvent, type Ref } from "react";
import type { ApiError } from "../api/client";
import type { Session } from "../api/types";
import { Empty, ErrorState, Loading } from "../components/States";
import type { Section } from "../nav";
import { PageHeading } from "../pages";
import { linkHandler } from "../router";
import { canEdit, ConfirmButton, nodePath, usePoll, useLabels, when } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import { ConnLabel } from "../servers/common";
import {
  KNOBS,
  net,
  NODE_STATES,
  type Transport,
  type TransportKnob,
  type TransportNodeState,
  type TransportSettings,
  type TransportValidation,
} from "./api";

type Draft = Record<TransportKnob, string> & { note: string };

function toDraft(s: TransportSettings): Draft {
  const d = { note: "" } as Draft;
  for (const k of KNOBS) d[k.key] = String(s[k.key]);
  return d;
}

function fromDraft(d: Draft): Pick<TransportSettings, TransportKnob | "note"> {
  const out = { note: d.note.trim() } as Pick<TransportSettings, TransportKnob | "note">;
  for (const k of KNOBS) out[k.key] = d[k.key].trim() === "" ? NaN : Number(d[k.key]);
  return out;
}

const knobLabel = (k: string) => KNOBS.find((x) => x.key === k)?.label ?? k;
const fmtKnob = (k: string, v: number) => `${v}${KNOBS.find((x) => x.key === k)?.unit ?? ""}`;
const stateTone: Record<TransportNodeState, string> = { applied: "good", pending: "warn", offline: "muted", failed: "bad" };

function useTransport() {
  const [data, setData] = useState<Transport | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [nonce, setNonce] = useState(0);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  useEffect(() => {
    const ctl = new AbortController();
    net.transport(ctl.signal).then(
      (t) => {
        if (ctl.signal.aborted) return;
        setData(t);
        setError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [nonce]);
  usePoll(reload, 10_000);
  return { data, error, reload, set: setData };
}

export function ProtocolsPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const t = useTransport();
  const labels = useLabels();
  const edit = canEdit(session);
  return (
    <>
      <PageHeading ref={headingRef} title={section.title} summary={section.summary} />
      {t.error && !t.data ? <ErrorState error={t.error} onRetry={t.reload} /> : null}
      {!t.data && !t.error ? <Loading label="Loading transport settings" /> : null}
      {t.data ? (
        <div className="stack wide">
          <SettingsForm t={t.data} edit={edit} onApplied={(v) => t.set(v)} />
          <Progress t={t.data} siteName={labels.siteName} />
          <History t={t.data} edit={edit} onApplied={(v) => t.set(v)} />
        </div>
      ) : null}
    </>
  );
}

function SettingsForm({ t, edit, onApplied }: { t: Transport; edit: boolean; onApplied: (t: Transport) => void }) {
  const cur = t.current;
  const [draft, setDraft] = useState<Draft>(() => toDraft(cur));
  const [base, setBase] = useState(cur.revision);
  const [val, setVal] = useState<TransportValidation | null>(null);
  const [checked, setChecked] = useState(""); // JSON of the draft that val answers
  const [ack, setAck] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [done, setDone] = useState("");
  const dirty = KNOBS.some((k) => draft[k.key] !== String(cur[k.key])) || draft.note.trim() !== "";
  const key = JSON.stringify(draft);
  const stale = val !== null && checked !== key;
  const changedUnder = base !== cur.revision;

  // A change by someone else while the form is untouched: follow it.
  useEffect(() => {
    if (!dirty && base !== cur.revision) {
      setDraft(toDraft(cur));
      setBase(cur.revision);
    }
  }, [cur, dirty, base]);

  const errFor = (k: string) => (val && !stale ? val.errors.find((e) => e.field === k)?.message : undefined);
  const warnFor = (k: string) => (val && !stale ? val.warnings.find((e) => e.field === k)?.message : undefined);

  const validate = async (e?: FormEvent) => {
    e?.preventDefault();
    setBusy(true);
    setError(null);
    setDone("");
    try {
      const v = await net.validate(fromDraft(draft));
      setVal(v);
      setChecked(key);
      setAck(false);
      // The diff and warnings answer the revision the controller has now;
      // applying them is conditional on that revision, not the one the
      // form was opened at (else a change by someone else blocks forever).
      setBase(v.base_revision);
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const apply = async () => {
    if (!val) return;
    setBusy(true);
    setError(null);
    try {
      const next = await net.apply(base, fromDraft(draft));
      onApplied(next);
      setDraft(toDraft(next.current));
      setBase(next.current.revision);
      setVal(null);
      setDone(`Revision ${next.current.revision} applied; delivering to ${next.nodes.length} nodes.`);
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const reset = () => {
    setDraft(toDraft(cur));
    setBase(cur.revision);
    setVal(null);
    setError(null);
  };
  const canApply = edit && val !== null && !stale && val.valid && val.changes.length > 0 && (val.warnings.length === 0 || ack) && !busy;

  return (
    <form className="panel stack wide" aria-labelledby="area-transport" onSubmit={validate} noValidate>
      <div className="row-between">
        <h2 id="area-transport" tabIndex={-1}>
          Peer transport · r{cur.revision}
          {cur.revision === 0 ? <span className="muted small"> (built-in defaults)</span> : null}
        </h2>
        <span className="muted small">
          {cur.updated_at ? `Changed ${when(cur.updated_at)}${cur.note ? ` · “${cur.note}”` : ""}` : "Never changed"}
        </span>
      </div>
      <p className="muted small">
        Node-to-node replication over mutual TLS. Settings apply to every approved node; nodes that are offline get them when they reconnect.
        {edit ? null : " Your role can view these settings but not change them."}
      </p>
      {changedUnder && dirty ? (
        <p className="badge badge-warn" role="status">
          Someone applied r{cur.revision} while you were editing (you started from r{base}). Reset to review it, or validate again to apply over it.
        </p>
      ) : null}
      <fieldset className="grid tight" disabled={!edit}>
        <legend className="visually-hidden">Transport settings</legend>
        {KNOBS.map((k) => (
          <Field
            key={k.key}
            label={`${k.label}${k.unit ? ` (${k.unit})` : ""}`}
            hint={`${k.hint} ${k.min}–${k.max}; default ${t.defaults[k.key]}.${warnFor(k.key) ? ` ⚠ ${warnFor(k.key)}` : ""}`}
            error={errFor(k.key)}
          >
            {(p) => (
              <input
                {...p}
                type="number"
                inputMode="numeric"
                min={k.min}
                max={k.max}
                step={1}
                value={draft[k.key]}
                onChange={(e) => setDraft({ ...draft, [k.key]: e.target.value })}
              />
            )}
          </Field>
        ))}
        <Field label="Reason (optional)" hint="Recorded in the history and audit log." error={errFor("note")}>
          {(p) => <input {...p} type="text" maxLength={256} value={draft.note} onChange={(e) => setDraft({ ...draft, note: e.target.value })} />}
        </Field>
      </fieldset>
      {edit ? (
        <div className="actions">
          <button type="submit" className="primary" disabled={busy || !dirty}>
            Validate change
          </button>
          <button type="button" onClick={reset} disabled={busy || (!dirty && !val)}>
            Reset
          </button>
        </div>
      ) : null}
      <InlineError error={error} />
      {done ? (
        <p className="badge badge-good" role="status">
          {done}
        </p>
      ) : null}
      {val ? (
        <section className="review stack" aria-labelledby="review-h" aria-live="polite">
          <h3 id="review-h">Review{stale ? " (out of date — validate again)" : ""}</h3>
          {val.errors.length ? (
            <div role="alert">
              <p className="badge badge-bad">Not valid · {val.errors.length} problem{val.errors.length === 1 ? "" : "s"}</p>
              <ul>
                {val.errors.map((e, i) => (
                  <li key={i}>
                    {e.field ? <strong>{knobLabel(e.field)}: </strong> : null}
                    {e.message}
                  </li>
                ))}
              </ul>
            </div>
          ) : val.changes.length === 0 ? (
            <p className="muted">No value changes compared with r{val.base_revision}.</p>
          ) : (
            <>
              <table className="table compact">
                <caption className="visually-hidden">Changes</caption>
                <thead>
                  <tr>
                    <th scope="col">Setting</th>
                    <th scope="col" className="num">
                      r{val.base_revision}
                    </th>
                    <th scope="col" className="num">
                      New
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {val.changes.map((c) => (
                    <tr key={c.field}>
                      <th scope="row">{knobLabel(c.field)}</th>
                      <td className="num">{fmtKnob(c.field, c.from)}</td>
                      <td className="num">{fmtKnob(c.field, c.to)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
              <p>
                Delivered to {val.targets} approved node{val.targets === 1 ? "" : "s"}
                {val.offline ? ` · ${val.offline} not connected now; they apply on reconnect` : ""}.
              </p>
            </>
          )}
          {val.warnings.length ? (
            <div>
              <p className="badge badge-warn">Warnings</p>
              <ul>
                {val.warnings.map((w, i) => (
                  <li key={i}>
                    {w.field ? <strong>{knobLabel(w.field)}: </strong> : null}
                    {w.message}
                  </li>
                ))}
              </ul>
              {val.valid && val.changes.length ? (
                <label className="check">
                  <input type="checkbox" checked={ack} onChange={(e) => setAck(e.target.checked)} /> Apply despite these warnings
                </label>
              ) : null}
            </div>
          ) : null}
          {edit ? (
            <div className="actions">
              <button type="button" className="primary" disabled={!canApply} onClick={apply}>
                Apply as r{Math.max(cur.revision, base) + 1}
              </button>
            </div>
          ) : null}
        </section>
      ) : null}
    </form>
  );
}

const PAGE = 50;

function Progress({ t, siteName }: { t: Transport; siteName: (id?: string) => string }) {
  const [state, setState] = useState<TransportNodeState | "">("");
  const [q, setQ] = useState("");
  const [offset, setOffset] = useState(0);
  const rows = useMemo(() => {
    const needle = q.trim().toLowerCase();
    const order: Record<TransportNodeState, number> = { failed: 0, pending: 1, offline: 2, applied: 3 };
    return t.nodes
      .filter((n) => (!state || n.state === state) && (!needle || `${n.hostname ?? ""} ${n.node_id}`.toLowerCase().includes(needle)))
      .sort((a, b) => order[a.state] - order[b.state] || (a.hostname ?? a.node_id).localeCompare(b.hostname ?? b.node_id));
  }, [t.nodes, state, q]);
  useEffect(() => setOffset(0), [state, q]);
  const c = t.counts;
  return (
    <section className="panel stack wide" aria-labelledby="progress-h">
      <h2 id="progress-h">Delivery of r{t.current.revision}</h2>
      <dl className="stats">
        {NODE_STATES.map((s) => (
          <div key={s.value}>
            <dt>{s.label}</dt>
            <dd>
              <button type="button" className="link" aria-pressed={state === s.value} onClick={() => setState(state === s.value ? "" : s.value)}>
                {c[s.value] ?? 0}
              </button>
            </dd>
          </div>
        ))}
      </dl>
      <div className="filters" role="group" aria-label="Node filters">
        <div className="field">
          <label htmlFor="tp-state">State</label>
          <select id="tp-state" value={state} onChange={(e) => setState(e.target.value as TransportNodeState | "")}>
            <option value="">All states</option>
            {NODE_STATES.map((s) => (
              <option key={s.value} value={s.value}>
                {s.label}
              </option>
            ))}
          </select>
        </div>
        <div className="field">
          <label htmlFor="tp-q">Find server</label>
          <input id="tp-q" type="search" value={q} onChange={(e) => setQ(e.target.value)} placeholder="Hostname or ID" />
        </div>
      </div>
      {t.nodes.length === 0 ? (
        <Empty title="No approved servers">Settings reach servers once they are approved.</Empty>
      ) : (
        <>
          <div className="table-wrap">
            <table className="table compact">
              <thead>
                <tr>
                  <th scope="col">Server</th>
                  <th scope="col">Site</th>
                  <th scope="col">Connection</th>
                  <th scope="col">Settings</th>
                  <th scope="col">Acknowledged</th>
                </tr>
              </thead>
              <tbody>
                {rows.slice(offset, offset + PAGE).map((n) => (
                  <tr key={n.node_id}>
                    <th scope="row">
                      <a href={nodePath(n.node_id)} onClick={linkHandler(nodePath(n.node_id))}>
                        {n.hostname || n.node_id}
                      </a>
                    </th>
                    <td>{siteName(n.site_id)}</td>
                    <td>
                      <ConnLabel c={n.conn} />
                    </td>
                    <td>
                      <span className={`badge badge-${stateTone[n.state]}`}>{NODE_STATES.find((s) => s.value === n.state)?.label}</span>
                      {n.error ? <div className="muted small">{n.error}</div> : null}
                    </td>
                    <td>
                      {n.applied_known ? (
                        `r${n.applied_revision}`
                      ) : (
                        <span className="muted">{n.conn === "unknown" ? "never connected" : "not known (controller restarted)"}</span>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          <div className="pager">
            <span>
              {rows.length ? `${offset + 1}–${Math.min(offset + PAGE, rows.length)}` : "0"} of {rows.length}
            </span>
            <button type="button" disabled={offset === 0} onClick={() => setOffset(Math.max(0, offset - PAGE))}>
              Previous
            </button>
            <button type="button" disabled={offset + PAGE >= rows.length} onClick={() => setOffset(offset + PAGE)}>
              Next
            </button>
          </div>
        </>
      )}
    </section>
  );
}

function History({ t, edit, onApplied }: { t: Transport; edit: boolean; onApplied: (t: Transport) => void }) {
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const versions = [t.current, ...t.history];
  const rollback = async (rev: number) => {
    setBusy(true);
    setError(null);
    try {
      onApplied(await net.rollback(t.current.revision, rev));
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const showDefaults = t.current.revision > 0 && !t.history.some((h) => h.revision === 0);
  return (
    <section className="panel stack wide" aria-labelledby="history-h">
      <h2 id="history-h">History and rollback</h2>
      <p className="muted small">Rolling back stores the earlier values again as a new revision; nothing is rewritten.</p>
      <InlineError error={error} />
      <div className="table-wrap">
        <table className="table compact">
          <thead>
            <tr>
              <th scope="col">Revision</th>
              {KNOBS.map((k) => (
                <th key={k.key} scope="col" className="num">
                  {k.label}
                </th>
              ))}
              <th scope="col">Changed</th>
              <th scope="col">
                <span className="visually-hidden">Actions</span>
              </th>
            </tr>
          </thead>
          <tbody>
            {versions.map((v, i) => {
              const same = i > 0 && KNOBS.every((k) => v[k.key] === t.current[k.key]);
              return (
                <tr key={`${v.revision}-${i}`}>
                  <th scope="row">
                    r{v.revision}
                    {i === 0 ? <span className="badge badge-good"> current</span> : null}
                    {v.revision === 0 ? <span className="muted small"> defaults</span> : null}
                  </th>
                  {KNOBS.map((k) => (
                    <td key={k.key} className={`num${i > 0 && v[k.key] !== t.current[k.key] ? " changed" : ""}`}>
                      {fmtKnob(k.key, v[k.key])}
                    </td>
                  ))}
                  <td>
                    {v.updated_at ? when(v.updated_at) : "—"}
                    {v.note ? <div className="muted small">{v.note}</div> : null}
                  </td>
                  <td className="actions">
                    {edit && i > 0 && !same ? (
                      <ConfirmButton
                        label="Roll back"
                        name={`Roll back to r${v.revision}`}
                        message={`Apply the values of r${v.revision} as r${t.current.revision + 1} on every approved node?`}
                        disabled={busy}
                        onConfirm={() => rollback(v.revision)}
                      />
                    ) : null}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
      {edit && showDefaults ? (
        <div className="actions">
          <ConfirmButton
            label="Restore built-in defaults"
            name="Restore built-in transport defaults"
            message={`Apply the built-in defaults as r${t.current.revision + 1}?`}
            disabled={busy}
            onConfirm={() => rollback(0)}
          />
        </div>
      ) : null}
    </section>
  );
}
