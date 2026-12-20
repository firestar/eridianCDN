// Agent settings editor (card 42b) for one group's defaults or one
// server's overrides: empty fields inherit; "Review changes" validates on
// the controller (errors, warnings, changes, servers affected) and
// "Apply" writes conditionally on the revision reviewed.

import { useCallback, useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from "react";
import type { ApiError } from "../api/client";
import { Combobox } from "../components/Combobox";
import { ErrorState, Loading } from "../components/States";
import { Field, InlineError, toApiError } from "../setup";
import {
  AGENT_KNOBS,
  agentApi,
  defaultsGroup,
  draftErrors,
  emptyDraft,
  fmtAgent,
  inherited,
  knobLabel,
  sameDraft,
  sourceText,
  stateText,
  toDraft,
  type AgentDraft,
  type AgentValidation,
  type GroupAgentSettings,
  type NodeAgentSettings,
} from "./agentSettings";
import { when } from "./common";
import { Pairs } from "./parts";

type View = { kind: "nodes"; v: NodeAgentSettings } | { kind: "groups"; v: GroupAgentSettings };

/** version: reload when it changes (the server's revision, its applied snapshot or connectivity). */
export function AgentSettingsPanel({ kind, id, edit, name, version }: { kind: "nodes" | "groups"; id: string; edit: boolean; name: string; version?: string }) {
  const [view, setView] = useState<View | null>(null);
  const [loadErr, setLoadErr] = useState<ApiError | null>(null);
  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const v: View = kind === "nodes" ? { kind, v: await agentApi.node(id, signal) } : { kind, v: await agentApi.group(id, signal) };
        if (signal?.aborted) return;
        setView(v);
        setLoadErr(null);
      } catch (e) {
        if (!signal?.aborted) setLoadErr(toApiError(e));
      }
    },
    [kind, id],
  );
  useEffect(() => {
    const ctl = new AbortController();
    setView(null);
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  const headId = useId();
  const first = useRef(true);
  useEffect(() => {
    if (first.current) {
      first.current = false;
      return;
    }
    void load();
  }, [version, load]);
  return (
    <section className="panel stack" aria-labelledby={headId}>
      <h2 id={headId}>{kind === "nodes" ? "Agent settings" : `Agent defaults · ${name}`}</h2>
      {loadErr && !view ? <ErrorState error={loadErr} onRetry={() => void load()} /> : null}
      {!view && !loadErr ? <Loading label="Loading agent settings" /> : null}
      {view ? <Editor key={`${view.kind}:${id}`} view={view} id={id} edit={edit} reload={() => load()} /> : null}
    </section>
  );
}

function Editor({ view, id, edit, reload }: { view: View; id: string; edit: boolean; reload: () => Promise<void> }) {
  const rec = view.kind === "nodes" ? view.v.override : view.v.settings;
  const [draft, setDraft] = useState<AgentDraft>(() => toDraft(rec));
  const [origin, setOrigin] = useState<AgentDraft>(() => toDraft(rec)); // what the form started from
  const [base, setBase] = useState(rec.revision);
  const [val, setVal] = useState<AgentValidation | null>(null);
  const [checked, setChecked] = useState<AgentDraft | null>(null);
  const [ack, setAck] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [done, setDone] = useState("");
  // A server shows its values in use first; the override form opens on demand.
  const [editing, setEditing] = useState(view.kind === "groups");
  const dirty = !sameDraft(draft, origin);
  const stale = val !== null && (checked === null || !sameDraft(checked, draft));
  const local = draftErrors(draft);
  const hb = view.v.heartbeat_limit_seconds;

  // Follow changes by others (and our own applied write) while the form
  // is untouched.
  useEffect(() => {
    if (!dirty && base !== rec.revision) {
      const s = toDraft(rec);
      setDraft(s);
      setOrigin(s);
      setBase(rec.revision);
    }
  }, [dirty, base, rec]);

  const node = view.kind === "nodes" ? view.v : null;
  const group = node ? defaultsGroup(draft.defaults_group_id, node.groups) : undefined;
  const errFor = (k: string) => (val && !stale ? val.errors.find((e) => e.field === k)?.message : undefined);
  const warnFor = (k: string) => (val && !stale ? val.warnings.find((e) => e.field === k)?.message : undefined);
  const set = (k: keyof AgentDraft, v: string) => {
    setDraft({ ...draft, [k]: v });
    setDone("");
  };

  const review = async (e?: FormEvent) => {
    e?.preventDefault();
    if (Object.keys(local).length) return;
    setBusy(true);
    setError(null);
    setDone("");
    try {
      const v = await agentApi.validate(view.kind, id, draft, rec.values);
      setVal(v);
      setChecked(draft);
      setAck(false);
      setBase(v.base_revision);
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const apply = async () => {
    setBusy(true);
    setError(null);
    try {
      await agentApi.apply(view.kind, id, base, draft, rec.values);
      setVal(null);
      setOrigin(draft);
      setDone(node ? "Applied. The server picks up the new values with its next snapshot." : `Applied to ${val?.affected ?? 0} server(s).`);
      await reload();
    } catch (err) {
      const e = toApiError(err);
      setError(e);
      if (e.code === "revision_mismatch") await reload();
    } finally {
      setBusy(false);
    }
  };
  const reset = () => {
    const s = toDraft(rec);
    setDraft(s);
    setOrigin(s);
    setBase(rec.revision);
    setVal(null);
    setError(null);
  };
  const canApply = edit && val !== null && !stale && val.valid && val.changes.length > 0 && (val.warnings.length === 0 || ack) && !busy;
  const groupOptions = node
    ? [{ value: "", label: "Automatic (first group by name with defaults)" }, ...node.groups.map((g) => ({ value: g.group_id, label: g.name, hint: g.group_id }))]
    : [];

  return (
    <form className="stack" onSubmit={review} noValidate>
      {node ? (
        <>
          <div className="row-between">
            <span className="muted small">
              {node.groups.length === 0
                ? "In no group: the agent's own defaults apply."
                : `Defaults from ${node.defaults_group_id ? (node.groups.find((g) => g.group_id === node.defaults_group_id)?.name ?? "its group") : "its groups"}`}
            </span>
            <span className="badge badge-muted">{AGENT_KNOBS.some((k) => node.sources[k.key] === "node") ? "Custom" : "Inherited"}</span>
          </div>
          <Pairs
            label="Values in use"
            rows={[
              ...AGENT_KNOBS.map((k): [string, ReactNode] => [
                `${k.label} · ${k.unit}`,
                <>
                  {node.effective[k.key] === undefined ? fmtAgent(k.key, undefined) : node.effective[k.key]}
                  {node.sources[k.key] === "node"
                    ? " · Override"
                    : node.sources[k.key] === "group"
                      ? ""
                      : node.sources[k.key] === "cluster"
                        ? ` · ${sourceText.cluster}`
                        : node.effective[k.key] === undefined
                          ? ""
                          : ` · ${sourceText.default}`}
                  {k.key === "report_interval_seconds" && (node.effective[k.key] ?? 0) > hb ? ` · reports every ${hb} s` : ""}
                </>,
              ]),
              [
                "Delivery to the server",
                <>
                  <span className={`badge ${node.state === "applied" ? "badge-good" : node.state === "failed" ? "badge-bad" : "badge-warn"}`}>{stateText[node.state]}</span>
                  {node.error ? <span className="bad-text"> · {node.error}</span> : null}
                </>,
              ],
            ]}
          />
          {editing ? <p className="muted small">Leave fields empty to inherit.</p> : null}
        </>
      ) : (
        <p className="muted small">
          {view.kind === "groups"
            ? `${view.v.members} server(s) in this group · ${view.v.inheriting} use these defaults · ${view.v.overrides} of them override some values. Server overrides stay in effect. Empty fields use the agent's own defaults.`
            : null}
        </p>
      )}
      {editing ? (
      <fieldset className="grid tight" disabled={!edit || busy}>
        <legend className="visually-hidden">{node ? "Server overrides" : "Group defaults"}</legend>
        {node && node.groups.length ? (
          <Field label="Defaults group" hint="Which of this server's groups supplies its defaults." error={errFor("defaults_group_id")}>
            {(p) =>
              groupOptions.length > 8 ? (
                <Combobox id={p.id} value={draft.defaults_group_id} options={groupOptions} onChange={(v) => set("defaults_group_id", v)} disabled={!edit || busy} />
              ) : (
                <select {...p} value={draft.defaults_group_id} onChange={(e) => set("defaults_group_id", e.target.value)}>
                  {groupOptions.map((o) => (
                    <option key={o.value} value={o.value}>
                      {o.label}
                    </option>
                  ))}
                </select>
              )
            }
          </Field>
        ) : null}
        {AGENT_KNOBS.map((k) => (
          <Field
            key={k.key}
            label={`${k.label} (${k.unit})`}
            hint={`${k.hint} ${k.min}–${k.max}.${warnFor(k.key) ? ` ⚠ ${warnFor(k.key)}` : ""}`}
            error={local[k.key] ?? errFor(k.key)}
          >
            {(p) => (
              <input
                {...p}
                type="number"
                inputMode="numeric"
                min={k.min}
                max={k.max}
                step={1}
                placeholder={`Inherit · ${inherited(k, group, hb)}`}
                value={draft[k.key]}
                onChange={(e) => set(k.key, e.target.value)}
              />
            )}
          </Field>
        ))}
      </fieldset>
      ) : null}
      {!editing ? (
        edit ? (
          <div className="actions">
            <button type="button" className="primary" onClick={() => setEditing(true)}>
              Edit settings
            </button>
          </div>
        ) : null
      ) : edit ? (
        <div className="actions">
          <button type="submit" className="primary" disabled={busy || !dirty || Object.keys(local).length > 0}>
            Review changes
          </button>
          {node ? (
            <button type="button" className="link" disabled={busy} onClick={() => setDraft({ ...emptyDraft() })}>
              Inherit all defaults
            </button>
          ) : null}
          <button type="button" onClick={reset} disabled={busy || (!dirty && !val)}>
            Reset
          </button>
        </div>
      ) : (
        <p className="muted small">Your role can view these settings but not change them.</p>
      )}
      {rec.updated_at ? (
        <p className="muted small">
          r{rec.revision} · changed {when(rec.updated_at)}
        </p>
      ) : null}
      <InlineError error={error} />
      {done ? (
        <p className="ok-line" role="status">
          {done}
        </p>
      ) : null}
      {val ? (
        <div className="review stack" aria-live="polite">
          <h3>Review{stale ? " (out of date — review again)" : ""}</h3>
          {val.errors.length ? (
            <div role="alert">
              <p className="badge badge-bad">Not valid</p>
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
            <p className="muted">No changes.</p>
          ) : (
            <>
              <ul aria-label="Changes">
                {val.changes.map((c) => (
                  <li key={c.field}>
                    <strong>{knobLabel(c.field)}</strong> · {c.from === "inherit" ? "Inherit" : c.from} → {c.to === "inherit" ? "Inherit" : c.to}
                  </li>
                ))}
              </ul>
              <p>Servers affected · {val.affected}</p>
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
              <button type="button" className="primary" disabled={!canApply} onClick={() => void apply()}>
                Apply
              </button>
            </div>
          ) : null}
        </div>
      ) : null}
    </form>
  );
}
