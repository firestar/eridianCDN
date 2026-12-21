// Node settings panel (card ST3): the configuration-file node keys for the
// cluster default (Settings), a group (Sites and groups) or one server
// (server detail). A server also shows the values it runs with and where
// each comes from, what its configuration file still sets (imported once,
// a seed only afterwards), and when it uses local certificate files as an
// emergency fallback.

import { useCallback, useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from "react";
import type { ApiError } from "../api/client";
import type { SettingKey } from "../settings/api";
import { ErrorState, Loading } from "../components/States";
import { Field, InlineError, toApiError } from "../setup";
import { agentApi, type AgentSettings, type AgentValidation, type NodeAgentSettings } from "./agentSettings";
import {
  draftValues,
  fmtValue,
  nodeSettingsApi,
  sameValueDraft,
  toValueDraft,
  valueErrors,
  valueSourceText,
  type NodeDefaults,
  type NodeTarget,
  type ValueDraft,
} from "./nodeSettings";
import { when } from "./common";
import { Pairs } from "./parts";

interface Loaded {
  keys: SettingKey[];
  rec: AgentSettings;
  node?: NodeAgentSettings;
  defaults?: NodeDefaults;
}

/** sections: show only these catalog sections (values of the others are kept and sent unchanged). */
export function NodeSettingsPanel({ target, edit, title, version, sections }: { target: NodeTarget; edit: boolean; title: string; version?: string; sections?: string[] }) {
  const [data, setData] = useState<Loaded | null>(null);
  const [loadErr, setLoadErr] = useState<ApiError | null>(null);
  const tkey = target.kind === "cluster" ? "cluster" : `${target.kind}:${target.id}`;
  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const keys = await nodeSettingsApi.catalog(signal);
        let out: Loaded;
        if (target.kind === "nodes") {
          const node = await agentApi.node(target.id, signal);
          out = { keys, rec: node.override, node };
        } else if (target.kind === "groups") {
          out = { keys, rec: (await agentApi.group(target.id, signal)).settings };
        } else {
          const defaults = await nodeSettingsApi.defaults(signal);
          out = { keys, rec: defaults.settings, defaults };
        }
        if (signal?.aborted) return;
        setData(out);
        setLoadErr(null);
      } catch (e) {
        if (!signal?.aborted) setLoadErr(toApiError(e));
      }
    },
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [tkey],
  );
  useEffect(() => {
    const ctl = new AbortController();
    setData(null);
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  const first = useRef(true);
  useEffect(() => {
    if (first.current) {
      first.current = false;
      return;
    }
    void load();
  }, [version, load]);
  const headId = useId();
  return (
    <section className="panel stack" aria-labelledby={headId}>
      <h2 id={headId}>{title}</h2>
      {loadErr && !data ? <ErrorState error={loadErr} onRetry={() => void load()} /> : null}
      {!data && !loadErr ? <Loading label="Loading node settings" /> : null}
      {data ? <Editor key={tkey} data={data} target={target} edit={edit} reload={() => load()} only={sections} /> : null}
    </section>
  );
}

function Editor({ data, target, edit, reload, only }: { data: Loaded; target: NodeTarget; edit: boolean; reload: () => Promise<void>; only?: string[] }) {
  const { keys, rec, node, defaults } = data;
  const [draft, setDraft] = useState<ValueDraft>(() => toValueDraft(keys, rec.values));
  const [origin, setOrigin] = useState<ValueDraft>(() => toValueDraft(keys, rec.values));
  const [base, setBase] = useState(rec.revision);
  const [val, setVal] = useState<AgentValidation | null>(null);
  const [checked, setChecked] = useState<ValueDraft | null>(null);
  const [ack, setAck] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [done, setDone] = useState("");
  const [editing, setEditing] = useState(target.kind !== "nodes");
  const dirty = !sameValueDraft(draft, origin);
  const stale = val !== null && (checked === null || !sameValueDraft(checked, draft));
  const local = valueErrors(keys, draft);
  const byKey = Object.fromEntries(keys.map((k) => [k.key, k]));

  useEffect(() => {
    if (!dirty && base !== rec.revision) {
      const d = toValueDraft(keys, rec.values);
      setDraft(d);
      setOrigin(d);
      setBase(rec.revision);
    }
  }, [dirty, base, rec, keys]);

  const errFor = (k: string) => (val && !stale ? val.errors.find((e) => e.field === `values.${k}`)?.message : undefined);
  const warnFor = (k: string) => (val && !stale ? val.warnings.find((e) => e.field === `values.${k}`)?.message : undefined);
  const set = (k: string, v: string) => {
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
      const v = await nodeSettingsApi.validate(target, { ...rec, revision: base }, draftValues(keys, draft));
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
      await nodeSettingsApi.apply(target, { ...rec, revision: base }, draftValues(keys, draft));
      setVal(null);
      setOrigin(draft);
      setDone(target.kind === "nodes" ? "Applied. The server applies the new values live with its next snapshot." : `Applied to ${val?.affected ?? 0} server(s).`);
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
    const d = toValueDraft(keys, rec.values);
    setDraft(d);
    setOrigin(d);
    setBase(rec.revision);
    setVal(null);
    setError(null);
  };
  const canApply = edit && val !== null && !stale && val.valid && val.changes.length > 0 && (val.warnings.length === 0 || ack) && !busy;
  const file = node?.file;
  const sections = [...new Set(keys.map((k) => k.section))].filter((s) => !only || only.includes(s));

  return (
    <form className="stack" onSubmit={review} noValidate>
      {defaults ? (
        <p className="muted small">
          Cluster-wide defaults for every server: {defaults.servers} approved server(s), {defaults.inheriting} use at least one of these values. Groups and
          servers override them; empty fields use each server's configuration file, else the built-in value.
        </p>
      ) : null}
      {target.kind === "groups" ? (
        <p className="muted small">Defaults for this group's servers, over the cluster default. Empty fields inherit.</p>
      ) : null}
      {node ? (
        <>
          {file?.certificate_files ? (
            <p className="badge badge-warn" role="note">
              Uses {file.certificate_files} local certificate file(s) as emergency fallback
              {file.certificate_names?.length ? ` (${file.certificate_names.join(", ")})` : ""}. Prefer managed certificates.
            </p>
          ) : null}
          {file?.roots?.length ? (
            <p className="muted small" role="note">
              Deprecated agent.roots in its configuration file: {file.roots.map((r) => `${r.share_id} → ${r.path}`).join("; ")}. Imported as share
              memberships; remove them from the file.
            </p>
          ) : null}
          {file?.origin_credential_names?.length ? (
            <p className="muted small" role="note">
              Holds origin credential files: {file.origin_credential_names.join(", ")}. Import them under Delivery → Origins.
            </p>
          ) : null}
          <Pairs
            label="Node settings in use"
            rows={keys.map((k): [string, ReactNode] => {
              const v = node.values?.[k.key];
              const src = node.value_sources?.[k.key];
              const fv = file?.values?.[k.key];
              const shadowed = file?.shadowed?.includes(k.key);
              const shown = v !== undefined ? fmtValue(k, v) : fv !== undefined ? fmtValue(k, fv) : k.default === null ? "Default" : fmtValue(k, k.default);
              const from = v !== undefined && src ? valueSourceText[src] : fv !== undefined ? valueSourceText.file : valueSourceText.default;
              return [
                k.title,
                <>
                  {shown} <span className="muted">· {from}</span>
                  {shadowed ? <span className="muted"> · file says {fmtValue(k, fv)} (seed only)</span> : null}
                </>,
              ];
            })}
          />
          {node.override.imported?.length ? (
            <p className="muted small">Imported once from its configuration file: {node.override.imported.join(", ")}.</p>
          ) : null}
        </>
      ) : null}
      {editing ? (
        <fieldset className="stack" disabled={!edit || busy}>
          <legend className="visually-hidden">{target.kind === "nodes" ? "Server overrides" : target.kind === "groups" ? "Group defaults" : "Cluster defaults"}</legend>
          {sections.map((s) => (
            <div key={s} className="grid tight">
              {keys
                .filter((k) => k.section === s)
                .map((k) => (
                  <Field
                    key={k.key}
                    label={k.title}
                    hint={`${k.help ?? ""}${k.file_key ? ` File key: ${k.file_key}.` : ""}${warnFor(k.key) ? ` ⚠ ${warnFor(k.key)}` : ""}`}
                    error={local[k.key] ?? errFor(k.key)}
                  >
                    {(p) =>
                      k.type === "enum" ? (
                        <select {...p} value={draft[k.key] ?? ""} onChange={(e) => set(k.key, e.target.value)}>
                          <option value="">Inherit</option>
                          {k.options?.map((o) => (
                            <option key={o} value={o}>
                              {o}
                            </option>
                          ))}
                        </select>
                      ) : k.type === "cidr_list" ? (
                        <textarea {...p} rows={2} placeholder="Inherit · one CIDR per line, e.g. 10.0.0.0/8" value={draft[k.key] ?? ""} onChange={(e) => set(k.key, e.target.value)} />
                      ) : k.type === "int" ? (
                        <input
                          {...p}
                          type="number"
                          inputMode="numeric"
                          min={k.min}
                          max={k.max}
                          step={1}
                          placeholder={`Inherit${k.default !== null ? ` · ${fmtValue(byKey[k.key], k.default)}` : ""}`}
                          value={draft[k.key] ?? ""}
                          onChange={(e) => set(k.key, e.target.value)}
                        />
                      ) : (
                        <input {...p} type="text" placeholder="Inherit" value={draft[k.key] ?? ""} onChange={(e) => set(k.key, e.target.value)} />
                      )
                    }
                  </Field>
                ))}
            </div>
          ))}
        </fieldset>
      ) : null}
      {!editing ? (
        edit ? (
          <div className="actions">
            <button type="button" className="primary" onClick={() => setEditing(true)}>
              Edit node settings
            </button>
          </div>
        ) : null
      ) : edit ? (
        <div className="actions">
          <button type="submit" className="primary" disabled={busy || !dirty || Object.keys(local).length > 0}>
            Review changes
          </button>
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
          {rec.updated_by === "system:import" ? " · imported from the configuration file" : ""}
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
                    {e.field ? <strong>{byKey[(e.field ?? "").replace(/^values\./, "")]?.title ?? e.field}: </strong> : null}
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
                    <strong>{byKey[c.field]?.title ?? c.field}</strong> · {c.from === "inherit" ? "Inherit" : c.from} → {c.to === "inherit" ? "Inherit" : c.to}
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
                  <li key={i}>{w.message}</li>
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
