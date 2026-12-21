// Settings section (card ST1): the shell for "no file-only configuration".
// One section per catalog section; every key shows where its value comes
// from (default, file seed, cluster, group, server). Cluster keys are one
// versioned document: edit → controller validation → review → apply
// (If-Match on the revision reviewed) → per-server delivery; history keeps
// 20 versions and rollback stores an earlier one as a new revision.
// Per-server keys reuse the agent settings editor (group defaults here,
// server overrides on the server page).

import { useCallback, useEffect, useMemo, useState, type FormEvent, type Ref } from "react";
import type { ApiError } from "../api/client";
import { api } from "../api/client";
import type { Group, Session } from "../api/types";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import type { Section } from "../nav";
import { linkHandler } from "../router";
import { AgentSettingsPanel } from "../servers/AgentSettings";
import { NodeSettingsPanel } from "../servers/NodeSettings";
import { canEdit, ConnLabel, nodePath, usePoll, useLabels, when } from "../servers/common";
import { Field, InlineError, toApiError } from "../setup";
import { Card, DataTable, Kpi, KpiBand, PageHeader, ReviewDialog, StatusBadge, useToast, type Column, type Tone } from "../ui";
import {
  draftDirty,
  draftOf,
  fmtValue,
  NODE_STATES,
  problemKey,
  problemPrefix,
  reauthKeys,
  settingsApi,
  SOURCE_LABEL,
  toText,
  valuesOf,
  type FileCredential,
  type Draft,
  type NodeState,
  type SettingKey,
  type Settings,
  type SettingsCatalog,
  type SettingsDocument,
  type SettingsNode,
  type SettingSource,
  type SettingsValidation,
} from "./api";
import { ObjectListEditor } from "./editors";
import { ListenSettingsCard } from "./ListenSettings";
import "../ops/ops.css";
import "./settings.css";

const sourceTone: Record<SettingSource, Tone> = { default: "muted", file: "warn", cluster: "accent", group: "good", server: "good" };
const stateTone: Record<NodeState, Tone> = { applied: "good", pending: "warn", offline: "muted", failed: "bad" };
const plural = (n: number, one: string) => `${n.toLocaleString()} ${one}${n === 1 ? "" : "s"}`;

export function SourceBadge({ source }: { source: SettingSource }) {
  return (
    <span className="set-source">
      <span className="visually-hidden">Source: </span>
      <StatusBadge tone={sourceTone[source]}>{SOURCE_LABEL[source]}</StatusBadge>
    </span>
  );
}

function useSettings() {
  const [data, setData] = useState<Settings | null>(null);
  const [catalog, setCatalog] = useState<SettingsCatalog | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [nonce, setNonce] = useState(0);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  useEffect(() => {
    const ctl = new AbortController();
    Promise.all([settingsApi.cluster(ctl.signal), catalog ? Promise.resolve(catalog) : settingsApi.catalog(ctl.signal)]).then(
      ([s, c]) => {
        if (ctl.signal.aborted) return;
        setData(s);
        setCatalog(c);
        setError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setError(toApiError(e)),
    );
    return () => ctl.abort();
    // catalog is static; loaded once.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [nonce]);
  usePoll(reload, 10_000);
  return { data, catalog, error, reload, set: setData };
}

export function SettingsPage({ section, session, headingRef }: { section: Section; session: Session; headingRef: Ref<HTMLHeadingElement> }) {
  const s = useSettings();
  const labels = useLabels();
  // A rollback from History starts the form over from the new revision.
  const [formKey, setFormKey] = useState(0);
  const edit = canEdit(session);
  const toc = [
    ...(s.catalog?.sections ?? []).map((x) => ({ id: x.id, title: x.title })),
    { id: "listen", title: "Listen addresses" },
    { id: "file-credentials", title: "File credentials" },
    { id: "delivery", title: "Delivery" },
    { id: "history", title: "History" },
  ];
  return (
    <>
      <PageHeader ref={headingRef} title={section.title} summary={section.summary} />
      {s.error && !s.data ? <ErrorState error={s.error} onRetry={s.reload} /> : null}
      {!s.data && !s.error ? <Loading label="Loading settings" /> : null}
      {s.data && s.catalog ? (
        <div className="set-layout">
          <nav className="set-toc" aria-label="Settings sections">
            <ul>
              {toc.map((x) => (
                <li key={x.id}>
                  <a href={`/settings#${x.id}`} onClick={linkHandler(`/settings#${x.id}`)}>
                    {x.title}
                  </a>
                </li>
              ))}
            </ul>
          </nav>
          <div className="stack wide set-main">
            <ClusterForm key={formKey} s={s.data} catalog={s.catalog} edit={edit} onApplied={s.set} />
            <ListenSettingsCard edit={edit} />
            <FileCredentials edit={edit} />
            {s.catalog.sections
              .filter((sec) => s.catalog?.keys.some((k) => k.section === sec.id && k.scope === "node"))
              .map((sec) => (
                <NodeSection key={sec.id} id={sec.id} title={sec.title} description={sec.description} keys={s.catalog!.keys.filter((k) => k.section === sec.id)} edit={edit} />
              ))}
            <Delivery s={s.data} siteName={labels.siteName} />
            <History
              s={s.data}
              catalog={s.catalog}
              edit={edit}
              onApplied={(v) => {
                s.set(v);
                setFormKey((k) => k + 1);
              }}
            />
          </div>
        </div>
      ) : null}
    </>
  );
}

function ClusterForm({ s, catalog, edit, onApplied }: { s: Settings; catalog: SettingsCatalog; edit: boolean; onApplied: (v: Settings) => void }) {
  const cur = s.current;
  const keys = useMemo(() => catalog.keys.filter((k) => k.scope === "cluster"), [catalog]);
  const toast = useToast();
  const [draft, setDraft] = useState<Draft>(() => draftOf(keys, cur.values));
  const [note, setNote] = useState("");
  const [base, setBase] = useState(cur.revision);
  const [val, setVal] = useState<SettingsValidation | null>(null);
  const [review, setReview] = useState(false);
  const [ack, setAck] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [local, setLocal] = useState<Record<string, string>>({});
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const dirty = draftDirty(keys, draft, cur.values) || note.trim() !== "";
  const changedUnder = base !== cur.revision;
  const byKey = useMemo(() => new Map(keys.map((k) => [k.key, k])), [keys]);
  const eff = useMemo(() => new Map(s.effective.map((e) => [e.key, e])), [s.effective]);
  const needReauth = val ? reauthKeys(keys, val.changes) : [];

  useEffect(() => {
    if (!dirty && base !== cur.revision) {
      setDraft(draftOf(keys, cur.values));
      setBase(cur.revision);
    }
  }, [cur, dirty, base, keys]);

  // Messages on the key itself; entry/field messages for lists by "[i].f".
  const errFor = (key: string) => {
    if (local[key]) return local[key];
    const own = (val?.errors ?? []).filter((e) => problemKey(e.field) === key && (byKey.get(key)?.type !== "object_list" || !e.field?.includes("[")));
    return own.length ? own.map((e) => problemPrefix(e.field) + e.message).join(" ") : undefined;
  };
  const nestedFor = (key: string) => {
    const out: Record<string, string> = {};
    for (const e of val?.errors ?? []) {
      if (problemKey(e.field) !== key || !e.field) continue;
      const rest = e.field.slice(e.field.indexOf("["));
      if (rest.startsWith("[")) out[rest] = e.message;
    }
    return out;
  };

  const validate = async (e?: FormEvent) => {
    e?.preventDefault();
    const { values, errors } = valuesOf(keys, draft);
    setLocal(errors);
    if (Object.keys(errors).length) return;
    setBusy(true);
    setError(null);
    try {
      const v = await settingsApi.validate(values, note.trim());
      setVal(v);
      setAck(false);
      setPassword("");
      setCode("");
      setBase(v.base_revision);
      setReview(v.valid && v.changes.length > 0);
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const apply = async () => {
    if (!val || (val.warnings.length && !ack) || (needReauth.length && !password)) return;
    setBusy(true);
    setError(null);
    try {
      const next = await settingsApi.apply(base, valuesOf(keys, draft).values, note.trim(), needReauth.length ? { password, ...(code ? { code } : {}) } : undefined);
      onApplied(next);
      setDraft(draftOf(keys, next.current.values));
      setBase(next.current.revision);
      setNote("");
      setVal(null);
      setReview(false);
      setPassword("");
      setCode("");
      toast({ tone: "good", title: `Saved as r${next.current.revision}`, detail: `Applied on the controller at once; delivering to ${plural(next.nodes.length, "server")}` });
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const reset = () => {
    setDraft(draftOf(keys, cur.values));
    setBase(cur.revision);
    setNote("");
    setVal(null);
    setLocal({});
    setError(null);
  };
  const setKey = (key: string, v: Partial<Draft[string]>) => {
    setDraft((d) => ({ ...d, [key]: { set: d[key]?.set ?? false, text: d[key]?.text ?? "", ...v } }));
    setVal(null);
  };
  const next = Math.max(cur.revision, base) + 1;
  const sections = catalog.sections.filter((sec) => keys.some((k) => k.section === sec.id));

  return (
    <form onSubmit={validate} noValidate className="stack wide">
      {changedUnder && dirty ? (
        <p className="notice" role="status">
          Someone saved r{cur.revision} while you were editing (you started from r{base}). Reset to see it, or review again to save over it.
        </p>
      ) : null}
      {sections.map((sec) => (
        <Card key={sec.id} title={sec.title} titleId={`area-${sec.id}`} meta={`r${cur.revision}`}>
          <p className="muted set-desc" id={sec.id}>
            {sec.description ? `${sec.description} ` : ""}
            {cur.revision === 0 ? "Never changed: defaults and file seeds apply." : cur.updated_at ? `Cluster document changed ${when(cur.updated_at)}.` : ""}
          </p>
          <fieldset className="set-keys" disabled={!edit || busy}>
            <legend className="visually-hidden">{sec.title}</legend>
            {keys
              .filter((k) => k.section === sec.id)
              .map((k) => {
                const e = eff.get(k.key);
                const d = draft[k.key] ?? { set: false, text: "" };
                const err = errFor(k.key);
                const suggested = s.suggested?.[k.key];
                return (
                  <div key={k.key} className="set-key">
                    <div className="set-key-head">
                      <strong>{k.title}</strong>
                      {e ? <SourceBadge source={e.source} /> : null}
                      {k.reauth ? <StatusBadge tone="warn">Needs password</StatusBadge> : null}
                      <code className="muted small">{k.key}</code>
                    </div>
                    {k.help ? <p className="muted small set-help">{k.help}</p> : null}
                    {d.set ? (
                      k.type === "object_list" ? (
                        <>
                          {err ? (
                            <p className="field-error" role="alert">
                              {err}
                            </p>
                          ) : null}
                          <ObjectListEditor k={k} text={d.text} errors={nestedFor(k.key)} onChange={(text) => setKey(k.key, { text })} />
                        </>
                      ) : (
                        <ValueEditor k={k} text={d.text} error={err} onChange={(text) => setKey(k.key, { text })} />
                      )
                    ) : (
                      <>
                        <p className="set-default">
                          {e && e.source !== "default" ? "Effective: " : "Using the default: "}
                          <span className="mono">{fmtValue(k, e && e.source !== "default" ? e.value : k.default)}</span>
                        </p>
                        {err ? (
                          <p className="field-error" role="alert">
                            {err}
                          </p>
                        ) : null}
                      </>
                    )}
                    {e?.file_value !== undefined ? (
                      <p className={`small ${e.file_shadowed ? "set-shadow" : "muted"}`}>
                        File seed <code>{k.file_key}</code>: <span className="mono">{fmtValue(k, e.file_value)}</span>
                        {e.file_shadowed ? " — shadowed: the cluster value wins; the file is kept only as a seed for downgrades." : " — imported."}
                      </p>
                    ) : null}
                    {edit ? (
                      <div className="set-key-actions">
                        {d.set ? (
                          <button type="button" onClick={() => setKey(k.key, { set: false })}>
                            Use default
                          </button>
                        ) : (
                          <button type="button" onClick={() => setKey(k.key, { set: true, text: e && e.source !== "default" ? toText(k, e.value) : d.text })}>
                            Override
                          </button>
                        )}
                        {suggested !== undefined && (!d.set || d.text.trim() === "") ? (
                          <button type="button" onClick={() => setKey(k.key, { set: true, text: toText(k, suggested) })}>
                            Use suggested {fmtValue(k, suggested)}
                          </button>
                        ) : null}
                      </div>
                    ) : null}
                  </div>
                );
              })}
          </fieldset>
          {sec.id === "smtp" ? <TestEmail edit={edit} enabled={eff.get("smtp.host")?.value !== "" && eff.get("smtp.host")?.value !== undefined} dirty={dirty} /> : null}
        </Card>
      ))}
      {val && !val.valid ? (
        <div className="notice notice-bad" role="alert">
          {val.errors
            .filter((x) => !byKey.has(problemKey(x.field)))
            .map((x, i) => (
              <p key={i}>{x.field ? `${x.field}: ${x.message}` : x.message}</p>
            ))}
          {val.errors.some((x) => byKey.has(problemKey(x.field))) ? <p>Fix the fields marked above.</p> : null}
        </div>
      ) : null}
      {val && val.valid && val.changes.length === 0 ? <p className="muted small">No value changes compared with r{val.base_revision}.</p> : null}
      <InlineError error={review ? null : error} />
      {edit ? (
        <div className="ops-form-foot set-foot">
          <Field label="Reason (optional)">
            {(p) => <input {...p} type="text" maxLength={256} placeholder="Recorded in the history and audit log" value={note} onChange={(e) => setNote(e.target.value)} />}
          </Field>
          <button type="button" onClick={reset} disabled={busy || (!dirty && !val)}>
            Reset
          </button>
          <button type="submit" className="primary" disabled={busy || !dirty}>
            {busy && !review ? "Checking…" : "Review changes"}
          </button>
        </div>
      ) : (
        <p className="muted small">Your role can view these settings but not change them.</p>
      )}
      {val ? (
        <ReviewDialog
          open={review}
          title={`Save as r${next}`}
          changes={val.changes.map((c) => ({ label: byKey.get(c.key)?.title ?? c.key, before: fmtValue(byKey.get(c.key), c.from), after: fmtValue(byKey.get(c.key), c.to) }))}
          impact={
            <>
              <p>
                Stored as cluster revision r{next} and delivered to {plural(val.targets, "approved server")}
                {val.offline ? ` (${val.offline.toLocaleString()} not connected now; they apply on reconnect)` : ""}. Controller services use the new values at once; no restart.
              </p>
              {val.changes.some((c) => c.key === "mcp.enabled" && c.to === false) ? (
                <p className="notice notice-bad" role="alert">
                  Turning remote MCP off ends every open MCP session at once, including AI agents working for you. Only a signed-in user can turn it back on.
                </p>
              ) : null}
              {val.warnings.length ? (
                <div className="ops-warnings">
                  <StatusBadge tone="warn">Warnings</StatusBadge>
                  <ul>
                    {val.warnings.map((w, i) => (
                      <li key={i}>
                        <strong>{byKey.get(problemKey(w.field))?.title ?? w.field}: </strong>
                        {w.message}
                      </li>
                    ))}
                  </ul>
                  <label className="check">
                    <input type="checkbox" checked={ack} onChange={(e) => setAck(e.target.checked)} /> Save despite these warnings
                  </label>
                </div>
              ) : null}
              {needReauth.length ? (
                <div className="set-reauth">
                  <p>
                    <strong>Confirm it is you.</strong> {needReauth.map((k) => k.title).join(", ")} {needReauth.length === 1 ? "is a" : "are"} trust or secret{" "}
                    {needReauth.length === 1 ? "setting" : "settings"}. Enter your current password (and an authenticator code if you use one).
                  </p>
                  <Field label="Current password">
                    {(p) => <input {...p} type="password" autoComplete="current-password" value={password} onChange={(e) => setPassword(e.target.value)} />}
                  </Field>
                  <Field label="Authenticator or recovery code (if enabled)">
                    {(p) => <input {...p} type="text" inputMode="numeric" autoComplete="one-time-code" value={code} onChange={(e) => setCode(e.target.value)} />}
                  </Field>
                </div>
              ) : null}
            </>
          }
          confirmLabel={`Save as r${next}`}
          blocked={(val.warnings.length > 0 && !ack) || (needReauth.length > 0 && !password)}
          busy={busy}
          error={error ? error.message : undefined}
          onConfirm={() => void apply()}
          onClose={() => {
            setReview(false);
            setError(null);
          }}
        />
      ) : null}
    </form>
  );
}

/** Send a test email to the signed-in user (saved SMTP settings). */
function TestEmail({ edit, enabled, dirty }: { edit: boolean; enabled: boolean; dirty: boolean }) {
  const toast = useToast();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  if (!edit) return null;
  return (
    <div className="set-key-actions set-test-email">
      <button
        type="button"
        disabled={busy || !enabled}
        onClick={async () => {
          setBusy(true);
          setError(null);
          try {
            await settingsApi.testEmail();
            toast({ tone: "good", title: "Test email queued", detail: "Sent to your own address with the saved settings; check Operations > Jobs if it does not arrive." })
          } catch (e) {
            setError(toApiError(e));
          } finally {
            setBusy(false);
          }
        }}
      >
        {busy ? "Sending…" : "Send test email"}
      </button>
      <span className="muted small">{!enabled ? "Set and save a host and from address first." : dirty ? "Uses the saved settings, not unsaved edits." : "Uses the saved settings."}</span>
      <InlineError error={error} />
    </div>
  );
}

/** Deprecated file credentials with an import into the secret store. */
export function FileCredentials({ edit }: { edit: boolean }) {
  const toast = useToast();
  const [items, setItems] = useState<FileCredential[] | null>(null);
  const [pick, setPick] = useState<FileCredential | null>(null);
  const [name, setName] = useState("");
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    const ctl = new AbortController();
    settingsApi
      .fileCredentials(ctl.signal)
      .then((p) => !ctl.signal.aborted && setItems(p.items ?? []))
      .catch(() => !ctl.signal.aborted && setItems([]));
    return () => ctl.abort();
  }, [nonce]);
  if (!items) return null;
  if (items.length === 0)
    return (
      <Card title="File credentials (deprecated)" titleId="area-file-credentials">
        <p className="muted set-desc" id="file-credentials">
          No secrets are read from files on the controller: every password, key and cloud credential in use is a stored credential.
        </p>
      </Card>
    );
  const cols: Column<FileCredential>[] = [
    { id: "name", header: "Credential", rowHeader: true, cell: (c) => <strong>{c.name}</strong> },
    { id: "source", header: "Used for", cell: (c) => ({ cloud: "Cloud account", remote: "Remote enrollment", smtp: "Email password" })[c.source] },
    { id: "file", header: "File", cell: (c) => <code className="small">{c.file}</code> },
    { id: "used", header: "Used by", cell: (c) => (c.used_by.length ? c.used_by.join(", ") : <span className="muted">nothing</span>) },
    {
      id: "act",
      header: <span className="visually-hidden">Actions</span>,
      cell: (c) =>
        edit ? (
          <button type="button" onClick={() => { setPick(c); setName(c.name); setPassword(""); setCode(""); setError(null); }}>
            Import into stored
          </button>
        ) : null,
    },
  ];
  return (
    <Card title="File credentials (deprecated)" titleId="area-file-credentials">
      <p className="muted set-desc" id="file-credentials">
        These secrets are still read from files on the controller. Import each into a stored credential (encrypted in the controller's secret store); what uses it is
        switched to the stored credential at once. The file is left in place: delete it and its configuration entry afterwards.
      </p>
      <DataTable rows={items} columns={cols} rowKey={(c) => c.source + "/" + c.name} caption="File credentials" />
      {pick ? (
        <ReviewDialog
          open
          title={`Import ${pick.name}`}
          changes={[{ label: "Credential", before: `file ${pick.file}`, after: `stored (${pick.kind})` }]}
          impact={
            <>
              <p>{pick.used_by.length ? `Switched to the stored credential: ${pick.used_by.join(", ")}.` : "Nothing uses it yet."}</p>
              <Field label="Stored credential name">{(p) => <input {...p} type="text" maxLength={64} value={name} onChange={(e) => setName(e.target.value)} />}</Field>
              <Field label="Current password">
                {(p) => <input {...p} type="password" autoComplete="current-password" value={password} onChange={(e) => setPassword(e.target.value)} />}
              </Field>
              <Field label="Authenticator or recovery code (if enabled)">
                {(p) => <input {...p} type="text" inputMode="numeric" autoComplete="one-time-code" value={code} onChange={(e) => setCode(e.target.value)} />}
              </Field>
            </>
          }
          confirmLabel="Import"
          blocked={!password || !name.trim()}
          busy={busy}
          error={error ? error.message : undefined}
          onConfirm={async () => {
            setBusy(true);
            setError(null);
            try {
              const r = await settingsApi.importFileCredential(pick.source, pick.name, name.trim(), { password, ...(code ? { code } : {}) });
              toast({ tone: "good", title: `Stored as ${r.credential.name}`, detail: r.repointed.length ? `Now used by ${r.repointed.join(", ")}` : undefined });
              setPick(null);
              setNonce((n) => n + 1);
            } catch (e) {
              setError(toApiError(e));
            } finally {
              setBusy(false);
            }
          }}
          onClose={() => setPick(null)}
        />
      ) : null}
    </Card>
  );
}

function ValueEditor({ k, text, error, onChange }: { k: SettingKey; text: string; error?: string; onChange: (t: string) => void }) {
  const hint =
    k.type === "cidr_list"
      ? `One CIDR network per line${k.max_items ? `, at most ${k.max_items}` : ""}.`
      : k.type === "string_list"
        ? `One per line${k.max_items ? `, at most ${k.max_items}` : ""}.${k.format === "ed25519_key" ? " Format ed25519:<base64>." : k.format === "origin" ? " Format https://host[:port]." : k.format === "console_origin" ? " Format http://host[:port] or https://host[:port]." : ""}`
        : k.type === "duration"
          ? `A duration such as 30m or 2h${k.min !== undefined && k.max !== undefined ? ` (${fmtSeconds(k.min)}–${fmtSeconds(k.max)})` : ""}.`
          : k.type === "text" && k.format === "pem"
            ? "Paste one or more PEM certificates (-----BEGIN CERTIFICATE-----). Private keys are refused."
            : k.type === "int" && (k.min !== undefined || k.max !== undefined)
              ? `${k.min ?? "…"}–${k.max ?? "…"}`
              : undefined;
  return (
    <Field label={`Value for ${k.title}`} hint={hint} error={error}>
      {(p) => {
        switch (k.type) {
          case "cidr_list":
          case "string_list":
            return <textarea {...p} rows={Math.min(8, Math.max(3, text.split("\n").length + 1))} spellCheck={false} value={text} onChange={(e) => onChange(e.target.value)} />;
          case "text":
            return <textarea {...p} rows={6} spellCheck={false} className="mono" value={text} onChange={(e) => onChange(e.target.value)} />;
          case "int":
            return <input {...p} type="number" inputMode="numeric" step={1} min={k.min} max={k.max} value={text} onChange={(e) => onChange(e.target.value)} />;
          case "bool":
            return (
              <select {...p} value={text === "true" ? "true" : "false"} onChange={(e) => onChange(e.target.value)}>
                <option value="true">On</option>
                <option value="false">Off</option>
              </select>
            );
          case "enum":
            return (
              <select {...p} value={text} onChange={(e) => onChange(e.target.value)}>
                {(k.options ?? []).map((o) => (
                  <option key={o} value={o}>
                    {o}
                  </option>
                ))}
              </select>
            );
          case "secret_ref":
            return <CredentialPicker id={p.id} kind={k.secret_kind ?? ""} value={text} onChange={onChange} />;
          default:
            return <input {...p} type={k.type === "url" ? "url" : "text"} maxLength={k.max_len ?? 256} value={text} onChange={(e) => onChange(e.target.value)} />;
        }
      }}
    </Field>
  );
}

function fmtSeconds(s: number): string {
  if (s % 3600 === 0) return `${s / 3600}h`;
  if (s % 60 === 0) return `${s / 60}m`;
  return `${s}s`;
}

/** Stored credentials of one kind (secrets are never shown or entered here). */
function CredentialPicker({ id, kind, value, onChange }: { id: string; kind: string; value: string; onChange: (v: string) => void }) {
  const [items, setItems] = useState<{ id: string; name: string }[]>([]);
  useEffect(() => {
    const ctl = new AbortController();
    api
      .get<{ items: { id: string; name: string }[] }>("/api/v1/credentials", { query: { kind }, signal: ctl.signal })
      .then((p) => !ctl.signal.aborted && setItems(p.items ?? []))
      .catch(() => undefined);
    return () => ctl.abort();
  }, [kind]);
  return <Combobox id={id} value={value} options={items.map((c) => ({ value: c.id, label: c.name, hint: c.id }))} onChange={onChange} placeholder="Search stored credentials…" />;
}

function NodeSection({ id, title, description, keys, edit }: { id: string; title: string; description?: string; keys: SettingKey[]; edit: boolean }) {
  const [groups, setGroups] = useState<Group[] | null>(null);
  const [group, setGroup] = useState("");
  useEffect(() => {
    const ctl = new AbortController();
    api.groups(ctl.signal).then(
      (g) => !ctl.signal.aborted && setGroups(g),
      () => !ctl.signal.aborted && setGroups([]),
    );
    return () => ctl.abort();
  }, []);
  const g = groups?.find((x) => x.id === group);
  return (
    <Card title={title} titleId={`area-${id}`} meta="per server">
      {description ? <p className="muted set-desc">{description}</p> : null}
      <ul className="set-node-keys">
        {keys.map((k) => (
          <li key={k.key}>
            <strong>{k.title}</strong> <code className="muted small">{k.key}</code>
            {k.min !== undefined ? (
              <span className="muted small">
                {" "}
                {k.min}–{k.max}
              </span>
            ) : null}
          </li>
        ))}
      </ul>
      <p className="muted small set-chain">
        Resolved per server: <SourceBadge source="server" /> override → <SourceBadge source="group" /> defaults → <SourceBadge source="cluster" /> default →{" "}
        <SourceBadge source="file" /> on the server (imported once, a seed only afterwards). Set a server's overrides on its page under Servers.
      </p>
      {id === "agents" ? <NodeSettingsPanel target={{ kind: "cluster" }} title="Cluster defaults for every server" edit={edit} /> : null}
      {groups === null ? (
        <Loading label="Loading groups" />
      ) : groups.length === 0 ? (
        <Empty title="No groups">Create a group under Servers → Sites and groups to set defaults for its servers.</Empty>
      ) : (
        <>
          <Field label="Group defaults">
            {(p) => (
              <Combobox id={p.id} value={group} options={groups.map((x) => ({ value: x.id, label: x.name, hint: x.id }))} onChange={setGroup} placeholder="Search groups…" />
            )}
          </Field>
          {g && id === "agents" ? <AgentSettingsPanel kind="groups" id={g.id} edit={edit} name={g.name} /> : null}
          {g ? <NodeSettingsPanel target={{ kind: "groups", id: g.id }} title={`Node settings · ${g.name}`} edit={edit} /> : null}
        </>
      )}
    </Card>
  );
}

const PAGE = 50;

function Delivery({ s, siteName }: { s: Settings; siteName: (id?: string) => string }) {
  const [state, setState] = useState<NodeState | "">("");
  const [offset, setOffset] = useState(0);
  const rows = useMemo(() => {
    const order: Record<NodeState, number> = { failed: 0, pending: 1, offline: 2, applied: 3 };
    return s.nodes.filter((n) => !state || n.state === state).sort((a, b) => order[a.state] - order[b.state] || (a.hostname ?? a.node_id).localeCompare(b.hostname ?? b.node_id));
  }, [s.nodes, state]);
  useEffect(() => setOffset(0), [state]);
  const columns: Column<SettingsNode>[] = [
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
          <StatusBadge tone={stateTone[n.state]}>{NODE_STATES.find((x) => x.value === n.state)?.label}</StatusBadge>
          {n.error ? <div className="muted small">{n.error}</div> : null}
        </>
      ),
    },
    { id: "ack", header: "Acknowledged", cell: (n) => (n.applied_known ? `r${n.applied_revision}` : <span className="muted">not known</span>) },
  ];
  return (
    <Card title={`Delivery of r${s.current.revision}`} titleId="area-delivery" meta={plural(s.nodes.length, "approved server")} flush>
      <div className="ops-pad">
        <KpiBand label="Servers by settings state">
          {NODE_STATES.map((x) => (
            <Kpi key={x.value} label={x.label} value={(s.counts[x.value] ?? 0).toLocaleString()} {...(s.counts[x.value] && x.value !== "offline" ? { tone: stateTone[x.value] } : {})} />
          ))}
        </KpiBand>
      </div>
      <div className="ops-pad ops-filters" role="group" aria-label="Server filters">
        <div className="field">
          <label htmlFor="set-state">State</label>
          <select id="set-state" value={state} onChange={(e) => setState(e.target.value as NodeState | "")}>
            <option value="">All states</option>
            {NODE_STATES.map((x) => (
              <option key={x.value} value={x.value}>
                {x.label}
              </option>
            ))}
          </select>
        </div>
      </div>
      {s.nodes.length === 0 ? (
        <Empty title="No approved servers">Settings reach servers once they are approved.</Empty>
      ) : (
        <>
          <DataTable caption={`Delivery of r${s.current.revision} per server`} columns={columns} rows={rows.slice(offset, offset + PAGE)} rowKey={(n) => n.node_id} compact />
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

function History({ s, catalog, edit, onApplied }: { s: Settings; catalog: SettingsCatalog; edit: boolean; onApplied: (v: Settings) => void }) {
  const toast = useToast();
  const [target, setTarget] = useState<SettingsDocument | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const cur = s.current;
  const byKey = new Map(catalog.keys.map((k) => [k.key, k]));
  const same = (a: SettingsDocument, b: SettingsDocument) => JSON.stringify(sorted(a.values)) === JSON.stringify(sorted(b.values));
  const versions = [cur, ...s.history].map((v, i) => ({ v, i }));
  const empty: SettingsDocument = { schema: "", scope: "cluster", revision: 0, values: {} };
  const changedKeys = (t: SettingsDocument) =>
    [...new Set([...Object.keys(cur.values), ...Object.keys(t.values)])].filter((k) => JSON.stringify(cur.values[k]) !== JSON.stringify(t.values[k]));
  const needReauth = target ? changedKeys(target).filter((k) => byKey.get(k)?.reauth) : [];
  const rollback = async () => {
    if (!target) return;
    setBusy(true);
    setError(null);
    try {
      const next = await settingsApi.rollback(cur.revision, target.revision, needReauth.length ? { password, ...(code ? { code } : {}) } : undefined);
      onApplied(next);
      toast({ tone: "good", title: `Rolled back as r${next.current.revision}`, detail: `Values of ${target.revision === 0 ? "the defaults" : `r${target.revision}`}` });
      setPassword("");
      setCode("");
      setTarget(null);
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const changes = (t: SettingsDocument) =>
    [...new Set([...Object.keys(cur.values), ...Object.keys(t.values)])]
      .filter((k) => JSON.stringify(cur.values[k]) !== JSON.stringify(t.values[k]))
      .map((k) => ({ label: byKey.get(k)?.title ?? k, before: fmtValue(byKey.get(k), cur.values[k]), after: fmtValue(byKey.get(k), t.values[k]) }));
  const columns: Column<{ v: SettingsDocument; i: number }>[] = [
    {
      id: "rev",
      header: "Revision",
      rowHeader: true,
      cell: ({ v, i }) => (
        <>
          r{v.revision} {i === 0 ? <StatusBadge tone="good">Current</StatusBadge> : null}
        </>
      ),
    },
    {
      id: "values",
      header: "Values",
      cell: ({ v }) => {
        const ks = Object.keys(v.values);
        return ks.length ? ks.map((k) => <div key={k} className="small">{`${byKey.get(k)?.title ?? k}: ${fmtValue(byKey.get(k), v.values[k])}`}</div>) : <span className="muted">all defaults</span>;
      },
    },
    {
      id: "changed",
      header: "Changed",
      cell: ({ v }) => (
        <>
          {v.updated_at ? when(v.updated_at) : "—"}
          {v.updated_by ? <div className="muted small">{v.updated_by === "system:import" ? "imported from the file" : v.updated_by}</div> : null}
          {v.note && v.updated_by !== "system:import" ? <div className="muted small">{v.note}</div> : null}
        </>
      ),
    },
    {
      id: "actions",
      header: <span className="visually-hidden">Actions</span>,
      cell: ({ v, i }) =>
        edit && i > 0 && !same(v, cur) ? (
          <button type="button" className="danger" disabled={busy} aria-label={`Roll back to r${v.revision}`} onClick={() => setTarget(v)}>
            Roll back
          </button>
        ) : null,
    },
  ];
  return (
    <Card
      title="History and rollback"
      titleId="area-history"
      flush
      actions={
        edit && cur.revision > 0 && Object.keys(cur.values).length > 0 ? (
          <button type="button" disabled={busy} onClick={() => setTarget(empty)}>
            Restore defaults
          </button>
        ) : undefined
      }
    >
      <p className="ops-note">Rolling back stores the earlier values again as a new revision; nothing is rewritten. 20 earlier versions are kept.</p>
      {cur.revision === 0 ? (
        <Empty title="Never changed">Every setting uses its default or the file seed until the first save.</Empty>
      ) : (
        <DataTable caption="Settings revisions, newest first" columns={columns} rows={versions} rowKey={({ v, i }) => `${v.revision}-${i}`} compact />
      )}
      {target ? (
        <ReviewDialog
          open
          title={`Roll back as r${cur.revision + 1}`}
          changes={changes(target)}
          impact={
            <>
              <p>{`The values of ${target.revision === 0 ? "the defaults" : `r${target.revision}`} are stored again as r${cur.revision + 1} and delivered to ${plural(s.nodes.length, "approved server")}.`}</p>
              {needReauth.length ? (
                <div className="set-reauth">
                  <p>
                    <strong>Confirm it is you.</strong> This rollback changes trust or secret settings ({needReauth.map((k) => byKey.get(k)?.title ?? k).join(", ")}).
                  </p>
                  <Field label="Current password">
                    {(p) => <input {...p} type="password" autoComplete="current-password" value={password} onChange={(e) => setPassword(e.target.value)} />}
                  </Field>
                  <Field label="Authenticator or recovery code (if enabled)">
                    {(p) => <input {...p} type="text" inputMode="numeric" autoComplete="one-time-code" value={code} onChange={(e) => setCode(e.target.value)} />}
                  </Field>
                </div>
              ) : null}
            </>
          }
          blocked={needReauth.length > 0 && !password}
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

function sorted(o: Record<string, unknown>): Record<string, unknown> {
  return Object.fromEntries(Object.entries(o).sort(([a], [b]) => a.localeCompare(b)));
}
