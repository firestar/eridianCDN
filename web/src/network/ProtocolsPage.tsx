// Protocols section (card 36, v25 design): the cluster's peer transport
// settings (replication over HTTP with mutual TLS). Every change is
// validated by the controller first (errors block, warnings need
// acknowledging), reviewed in a dialog, applied conditionally on the
// revision the operator saw, delivered to every approved node through the
// control stream and tracked per node. Rollback re-applies an earlier
// version as a new revision.

import { useCallback, useEffect, useMemo, useState, type FormEvent, type Ref } from "react";
import type { ApiError } from "../api/client";
import type { Session } from "../api/types";
import { Empty, ErrorState, Loading } from "../components/States";
import type { Section } from "../nav";
import { linkHandler, navigate } from "../router";
import { canEdit, ConnLabel, nodePath, usePoll, useLabels, when } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import { Card, DataTable, Kpi, KpiBand, PageHeader, ReviewDialog, Segmented, StatusBadge, useToast, type Column, type Tone } from "../ui";
import "../ops/ops.css";
import {
  KNOBS,
  net,
  NODE_STATES,
  type Transport,
  type TransportKnob,
  type TransportNode,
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
const stateTone: Record<TransportNodeState, Tone> = { applied: "good", pending: "warn", offline: "muted", failed: "bad" };
const plural = (n: number, one: string) => `${n.toLocaleString()} ${one}${n === 1 ? "" : "s"}`;

/**
 * The knobs as design cards. How a change takes effect on a server follows
 * internal/transfer (Replicator.applyTransport): transfer pacing switches
 * at once, connection settings hold for connections opened afterwards.
 * No setting needs a restart.
 */
const GROUPS: { id: string; title: string; effect: string; tone: Tone; note: string; advanced: boolean; keys: TransportKnob[] }[] = [
  {
    id: "transfers",
    title: "Transfers",
    effect: "Live",
    tone: "good",
    note: "Takes effect at once on every connected server.",
    advanced: false,
    keys: ["concurrency", "poll_interval_seconds"],
  },
  {
    id: "connections",
    title: "Peer connections · HTTP over mutual TLS",
    effect: "New connections",
    tone: "accent",
    note: "Holds for peer connections opened after the change; idle ones close. No restart needed.",
    advanced: true,
    keys: ["handshake_timeout_seconds", "response_timeout_seconds", "idle_timeout_seconds", "max_idle_per_peer"],
  },
];
const ADVANCED_KEYS = new Set<string>(GROUPS.filter((g) => g.advanced).flatMap((g) => g.keys));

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
      <PageHeader
        ref={headingRef}
        title={section.title}
        summary={section.summary}
        actions={
          <button type="button" onClick={() => navigate("/operations#pending")}>
            Rollout history
          </button>
        }
      />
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
  const toast = useToast();
  const [draft, setDraft] = useState<Draft>(() => toDraft(cur));
  const [base, setBase] = useState(cur.revision);
  const [mode, setMode] = useState<"simple" | "advanced">("simple");
  const [val, setVal] = useState<TransportValidation | null>(null);
  const [checked, setChecked] = useState(""); // JSON of the draft that val answers
  const [review, setReview] = useState(false);
  const [ack, setAck] = useState(false);
  const [needAck, setNeedAck] = useState(false);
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
  const loose = val && !stale ? val.errors.filter((e) => !e.field || (e.field !== "note" && !KNOBS.some((k) => k.key === e.field))) : [];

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
      setNeedAck(false);
      // The diff and warnings answer the revision the controller has now;
      // applying them is conditional on that revision, not the one the
      // form was opened at (else a change by someone else blocks forever).
      setBase(v.base_revision);
      if (v.errors.some((x) => x.field && ADVANCED_KEYS.has(x.field))) setMode("advanced");
      setReview(v.valid && v.errors.length === 0 && v.changes.length > 0);
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const apply = async () => {
    if (!val) return;
    if (val.warnings.length && !ack) {
      setNeedAck(true);
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const next = await net.apply(base, fromDraft(draft));
      onApplied(next);
      setDraft(toDraft(next.current));
      setBase(next.current.revision);
      setVal(null);
      setReview(false);
      const msg = `Revision ${next.current.revision} applied; delivering to ${plural(next.nodes.length, "server")}.`;
      setDone(msg);
      toast({ tone: "good", title: `Deployed as r${next.current.revision}`, detail: `Delivering to ${plural(next.nodes.length, "server")}` });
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
  const next = Math.max(cur.revision, base) + 1;
  const hiddenDirty = mode === "simple" && KNOBS.some((k) => ADVANCED_KEYS.has(k.key) && draft[k.key] !== String(cur[k.key]));

  return (
    <Card
      title={`Peer transport · r${cur.revision}`}
      titleId="area-transport"
      meta={cur.revision === 0 ? "built-in defaults" : cur.updated_at ? `changed ${when(cur.updated_at)}` : undefined}
      actions={
        <Segmented
          label="Settings shown"
          options={[
            { value: "simple", label: "Simple" },
            { value: "advanced", label: "Advanced" },
          ]}
          value={mode}
          onChange={setMode}
        />
      }
    >
      <form onSubmit={validate} noValidate>
        <p className="muted ops-summary">
          Server-to-server replication over mutual TLS. Settings reach every approved server; servers that are offline get them when they reconnect.
          {edit ? "" : " Your role can view these settings but not change them."}
        </p>
        {changedUnder && dirty ? (
          <p className="notice" role="status">
            Someone applied r{cur.revision} while you were editing (you started from r{base}). Reset to review it, or review again to deploy over it.
          </p>
        ) : null}
        {GROUPS.filter((g) => mode === "advanced" || !g.advanced).map((g) => (
          <section key={g.id} className="ops-knob-group" aria-labelledby={`tp-${g.id}`}>
            <div className="ops-group">
              <h3 id={`tp-${g.id}`}>{g.title}</h3>
              <StatusBadge tone={g.tone}>{g.effect}</StatusBadge>
              <span className="muted small">{g.note}</span>
            </div>
            <fieldset className="ops-knobs" disabled={!edit}>
              <legend className="visually-hidden">{g.title}</legend>
              {g.keys.map((id) => {
                const k = KNOBS.find((x) => x.key === id);
                if (!k) return null;
                const range = `${k.min}–${k.max}; default ${t.defaults[k.key]}`;
                return (
                  <Field key={k.key} label={`${k.label}${k.unit ? ` (${k.unit})` : ""}`} hint={mode === "advanced" ? `${k.hint} ${range}.` : undefined} error={errFor(k.key)}>
                    {(p) => (
                      <input
                        {...p}
                        type="number"
                        inputMode="numeric"
                        min={k.min}
                        max={k.max}
                        step={1}
                        title={`${k.hint} ${range}.`}
                        value={draft[k.key]}
                        onChange={(e) => setDraft({ ...draft, [k.key]: e.target.value })}
                      />
                    )}
                  </Field>
                );
              })}
            </fieldset>
          </section>
        ))}
        {hiddenDirty ? <p className="muted small">Advanced settings have unsaved changes too; they are part of the review.</p> : null}
        {loose.length ? (
          <div className="notice notice-bad" role="alert">
            {loose.map((e, i) => (
              <p key={i}>
                {e.field ? <strong>{knobLabel(e.field)}: </strong> : null}
                {e.message}
              </p>
            ))}
          </div>
        ) : null}
        {val && !stale && !val.errors.length && val.changes.length === 0 ? <p className="muted small">No value changes compared with r{val.base_revision}.</p> : null}
        <InlineError error={review ? null : error} />
        {done ? (
          <p className="ok-line" role="status">
            {done}
          </p>
        ) : null}
        {edit ? (
          <div className="ops-form-foot">
            <Field label="Reason (optional)" error={errFor("note")}>
              {(p) => <input {...p} type="text" maxLength={256} placeholder="Recorded in the history and audit log" value={draft.note} onChange={(e) => setDraft({ ...draft, note: e.target.value })} />}
            </Field>
            <button type="button" onClick={reset} disabled={busy || (!dirty && !val)}>
              Reset
            </button>
            <button type="submit" className="primary" disabled={busy || !dirty}>
              {busy && !review ? "Checking…" : "Review rollout"}
            </button>
          </div>
        ) : null}
      </form>
      {val ? (
        <ReviewDialog
          open={review}
          title={`Deploy as r${next}`}
          changes={val.changes.map((c) => ({ label: knobLabel(c.field), before: fmtKnob(c.field, c.from), after: fmtKnob(c.field, c.to) }))}
          impact={
            <>
              <p>
                Delivered to {plural(val.targets, "approved server")}
                {val.offline ? ` · ${val.offline.toLocaleString()} not connected now; they apply on reconnect` : ""}.
                {draft.note.trim() ? ` Reason: “${draft.note.trim()}”.` : ""}
              </p>
              {val.warnings.length ? (
                <div className="ops-warnings">
                  <StatusBadge tone="warn">Warnings</StatusBadge>
                  <ul>
                    {val.warnings.map((w, i) => (
                      <li key={i}>
                        {w.field ? <strong>{knobLabel(w.field)}: </strong> : null}
                        {w.message}
                      </li>
                    ))}
                  </ul>
                  <label className="check">
                    <input
                      type="checkbox"
                      checked={ack}
                      onChange={(e) => {
                        setAck(e.target.checked);
                        setNeedAck(false);
                      }}
                    />{" "}
                    Deploy despite these warnings
                  </label>
                </div>
              ) : null}
            </>
          }
          confirmLabel={`Deploy as r${next}`}
          busy={busy}
          error={needAck ? "Tick “Deploy despite these warnings” to continue." : error ? error.message : undefined}
          onConfirm={() => void apply()}
          onClose={() => {
            setReview(false);
            setError(null);
          }}
        />
      ) : null}
    </Card>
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
  const columns: Column<TransportNode>[] = [
    {
      id: "server",
      header: "Server",
      rowHeader: true,
      cell: (n) => (
        <a href={nodePath(n.node_id)} onClick={linkHandler(nodePath(n.node_id))}>
          {n.hostname || n.node_id}
        </a>
      ),
    },
    { id: "site", header: "Site", optional: true, cell: (n) => siteName(n.site_id) },
    { id: "conn", header: "Connection", optional: true, cell: (n) => <ConnLabel c={n.conn} /> },
    {
      id: "state",
      header: "Settings",
      cell: (n) => (
        <>
          <StatusBadge tone={stateTone[n.state]}>{NODE_STATES.find((s) => s.value === n.state)?.label}</StatusBadge>
          {n.error ? <div className="muted small">{n.error}</div> : null}
        </>
      ),
    },
    {
      id: "ack",
      header: "Acknowledged",
      cell: (n) => (n.applied_known ? `r${n.applied_revision}` : <span className="muted">{n.conn === "unknown" ? "never connected" : "not known (controller restarted)"}</span>),
    },
  ];
  return (
    <Card title={`Delivery of r${t.current.revision}`} meta={plural(t.nodes.length, "approved server")} flush>
      <div className="ops-pad">
        <KpiBand label="Servers by settings state">
          {NODE_STATES.map((s) => (
            <Kpi key={s.value} label={s.label} value={(c[s.value] ?? 0).toLocaleString()} {...(c[s.value] && s.value !== "offline" ? { tone: stateTone[s.value] } : {})} />
          ))}
        </KpiBand>
      </div>
      <div className="ops-pad ops-filters" role="group" aria-label="Server filters">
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
          <DataTable caption={`Delivery of r${t.current.revision} per server`} columns={columns} rows={rows.slice(offset, offset + PAGE)} rowKey={(n) => n.node_id} compact />
          <div className="ops-pad ops-more pager">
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
    </Card>
  );
}

function History({ t, edit, onApplied }: { t: Transport; edit: boolean; onApplied: (t: Transport) => void }) {
  const toast = useToast();
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const [target, setTarget] = useState<TransportSettings | null>(null);
  const cur = t.current;
  const versions = [cur, ...t.history].map((v, i) => ({ v, i }));
  const rollback = async () => {
    if (!target) return;
    setBusy(true);
    setError(null);
    try {
      const next = await net.rollback(cur.revision, target.revision);
      onApplied(next);
      toast({ tone: "good", title: `Rolled back as r${next.current.revision}`, detail: `Delivering the values of r${target.revision}` });
      setTarget(null);
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const showDefaults = cur.revision > 0 && !t.history.some((h) => h.revision === 0) && KNOBS.some((k) => t.defaults[k.key] !== cur[k.key]);
  const columns: Column<{ v: TransportSettings; i: number }>[] = [
    {
      id: "rev",
      header: "Revision",
      rowHeader: true,
      cell: ({ v, i }) => (
        <>
          r{v.revision} {i === 0 ? <StatusBadge tone="good">Current</StatusBadge> : null}
          {v.revision === 0 ? <span className="muted small"> defaults</span> : null}
        </>
      ),
    },
    ...KNOBS.map(
      (k): Column<{ v: TransportSettings; i: number }> => ({
        id: k.key,
        header: k.label,
        num: true,
        optional: ADVANCED_KEYS.has(k.key),
        cell: ({ v, i }) => <span className={i > 0 && v[k.key] !== cur[k.key] ? "changed" : undefined}>{fmtKnob(k.key, v[k.key])}</span>,
      }),
    ),
    {
      id: "changed",
      header: "Changed",
      cell: ({ v }) => (
        <>
          {v.updated_at ? when(v.updated_at) : "—"}
          {v.note ? <div className="muted small">{v.note}</div> : null}
        </>
      ),
    },
    {
      id: "actions",
      header: <span className="visually-hidden">Actions</span>,
      cell: ({ v, i }) =>
        edit && i > 0 && KNOBS.some((k) => v[k.key] !== cur[k.key]) ? (
          <button type="button" className="danger" disabled={busy} aria-label={`Roll back to r${v.revision}`} onClick={() => setTarget(v)}>
            Roll back
          </button>
        ) : null,
    },
  ];
  return (
    <Card
      title="History and rollback"
      flush
      actions={
        edit && showDefaults ? (
          <button type="button" disabled={busy} onClick={() => setTarget({ ...t.defaults, revision: 0 })}>
            Restore built-in defaults
          </button>
        ) : undefined
      }
    >
      <p className="ops-note">Rolling back stores the earlier values again as a new revision; nothing is rewritten.</p>
      <DataTable caption="Transport revisions, newest first" columns={columns} rows={versions} rowKey={({ v, i }) => `${v.revision}-${i}`} compact />
      {target ? (
        <ReviewDialog
          open
          title={`Roll back as r${cur.revision + 1}`}
          changes={KNOBS.filter((k) => target[k.key] !== cur[k.key]).map((k) => ({ label: k.label, before: fmtKnob(k.key, cur[k.key]), after: fmtKnob(k.key, target[k.key]) }))}
          impact={`The values of ${target.revision === 0 ? "the built-in defaults" : `r${target.revision}`} are stored again as r${cur.revision + 1} and delivered to ${plural(t.nodes.length, "approved server")}. Nothing is rewritten.`}
          confirmLabel="Roll back"
          danger
          busy={busy}
          error={error ? error.message : undefined}
          onConfirm={() => void rollback()}
          onClose={() => {
            setTarget(null);
            setError(null);
          }}
        />
      ) : null}
    </Card>
  );
}
