// Listen addresses (card ST5, contract v34; api/v1/listen.go): the
// controller's API listener, node listener, public URL and the URL nodes
// use, changed from the console without lockout. A change is checked on
// the controller (bind test, port conflicts, override file, servers that
// must follow), then applied as a trial: the new listener opens next to
// the old one and servers are told the new URL first. "Keep changes" is
// offered once every changed listener saw its client reconnect — for the
// API listener this page must be opened on the new address — and the
// trial reverts by itself at its deadline otherwise.

import { useCallback, useEffect, useState, type FormEvent } from "react";
import type { ApiError } from "../api/client";
import { api } from "../api/client";
import { InlineError, Field, toApiError } from "../setup";
import { usePoll, when } from "../servers/common";
import { Card, DataTable, ReviewDialog, StatusBadge, useToast, type Column, type Tone } from "../ui";

export const ListenSchemas = {
  settings: "eridian.listen_settings/v1",
  change: "eridian.listen_change/v1",
  validation: "eridian.listen_validation/v1",
  decision: "eridian.listen_decision/v1",
} as const;

export interface ListenValues {
  listen: string;
  node_listen?: string;
  public_url?: string;
  node_url?: string;
}
type FieldName = keyof ListenValues;

export interface ListenCheck {
  name: string;
  field?: string;
  ok: boolean;
  warning?: boolean;
  message: string;
}
export interface ListenValidation {
  schema: string;
  ok: boolean;
  changed: string[];
  checks: ListenCheck[];
  reauth: boolean;
}
export interface ListenTrial {
  id: string;
  from: ListenValues;
  to: ListenValues;
  changed: string[];
  started_at: string;
  deadline: string;
  started_by: string;
  confirm_url?: string;
  api_reconnected: boolean;
  nodes_reconnected: number;
  nodes_online: number;
  ready: boolean;
  waiting?: string[];
}
export interface ListenHistoryEntry {
  values: ListenValues;
  outcome: string;
  reason?: string;
  at: string;
  by: string;
}
export interface NodeListenTrial {
  node_id: string;
  key: string;
  from?: string;
  to: string;
  state: "trial" | "committed" | "reverted" | "failed" | "override";
  message?: string;
  deadline?: string;
  at: string;
  probe?: string;
  // ST5 follow-up (contract v35): other servers' probes of the new address.
  peer_probes?: ListenPeerProbe[];
}
export interface ListenPeerProbe {
  peer_node_id: string;
  addr: string;
  state: "pending" | "reachable" | "unreachable" | "no_answer";
  message?: string;
  at?: string;
}
/** The previous node listener kept open for servers that have not moved yet. */
export interface ListenRetiring {
  trial_id: string;
  node_listen: string;
  since: string;
  pending: string[];
}
export interface ListenSettings {
  schema: string;
  revision: number;
  current: ListenValues;
  effective: ListenValues;
  file: ListenValues;
  override?: ListenValues;
  override_path: string;
  overridden: string[];
  pending?: ListenTrial;
  bound: { api: string[]; nodes: string[] };
  node_endpoint?: { urls?: string[]; ports?: number[] };
  history: ListenHistoryEntry[];
  last_outcome?: ListenHistoryEntry;
  default_timeout_seconds: number;
  node_trials: NodeListenTrial[];
  retiring?: ListenRetiring;
}

export const listenApi = {
  get: (signal?: AbortSignal) => api.get<ListenSettings>("/api/v1/settings/listen", { schema: ListenSchemas.settings, ...(signal ? { signal } : {}) }),
  async validate(values: ListenValues, timeout: number): Promise<ListenValidation> {
    return (await api.request<ListenValidation>("POST", "/api/v1/settings/listen/validate", { body: change(values, timeout), schema: ListenSchemas.validation }))
      .data;
  },
  async apply(values: ListenValues, timeout: number): Promise<ListenSettings> {
    return (await api.request<ListenSettings>("POST", "/api/v1/settings/listen", { body: change(values, timeout), schema: ListenSchemas.settings })).data;
  },
  async decide(action: "confirm" | "revert" | "close-previous", trialID: string): Promise<ListenSettings> {
    return (
      await api.request<ListenSettings>("POST", `/api/v1/settings/listen/${action}`, {
        body: { schema: ListenSchemas.decision, trial_id: trialID },
        schema: ListenSchemas.settings,
      })
    ).data;
  },
};

function change(values: ListenValues, timeout: number) {
  const v: ListenValues = { listen: values.listen.trim() };
  for (const f of ["node_listen", "public_url", "node_url"] as const) {
    const s = (values[f] ?? "").trim();
    if (s) v[f] = s;
  }
  return { schema: ListenSchemas.change, values: v, ...(timeout ? { timeout_seconds: timeout } : {}) };
}

const FIELDS: { name: FieldName; label: string; hint: string; placeholder: string }[] = [
  { name: "listen", label: "Console and API listener", hint: "host:port this controller serves the console and API on.", placeholder: "127.0.0.1:7400" },
  { name: "node_listen", label: "Node listener", hint: "host:port servers connect to (mutual TLS). Servers are told the new address first.", placeholder: ":7404" },
  { name: "public_url", label: "Public URL", hint: "External console URL: setup links, sign-in cookies and origin checks, OAuth issuer.", placeholder: "https://eridian.example.com" },
  {
    name: "node_url",
    label: "Node URL",
    hint: "https URL servers reach the node listener at. Empty: each server keeps its host and takes the node listener's port.",
    placeholder: "https://ctl.example.com:7404",
  },
];
const FIELD_LABEL: Record<string, string> = Object.fromEntries(FIELDS.map((f) => [f.name, f.label]));

// Small fixed set: a plain select.
const TIMEOUTS = [60, 120, 300, 600, 900];

const outcomeTone: Record<string, Tone> = { confirmed: "good", reverted: "warn", imported: "muted", reset: "accent" };
const nodeTone: Record<NodeListenTrial["state"], Tone> = { trial: "warn", committed: "good", reverted: "warn", failed: "bad", override: "accent" };
const probeTone: Record<ListenPeerProbe["state"], Tone> = { pending: "muted", reachable: "good", unreachable: "bad", no_answer: "warn" };
const probeLabel: Record<ListenPeerProbe["state"], string> = { pending: "asking", reachable: "reachable", unreachable: "unreachable", no_answer: "no answer" };

/** Controller and peer servers' probes of a server listener trial. */
function Reachability({ n }: { n: NodeListenTrial }) {
  const peers = n.peer_probes ?? [];
  if (!n.probe && !peers.length) return <span className="small muted">—</span>;
  return (
    <ul className="set-probes small">
      {n.probe ? (
        <li>
          <StatusBadge tone={n.probe.startsWith("reachable") ? "good" : n.probe === "probing" ? "muted" : "bad"}>controller</StatusBadge>{" "}
          <span className="muted">{n.probe}</span>
        </li>
      ) : null}
      {peers.map((p) => (
        <li key={p.peer_node_id}>
          <StatusBadge tone={probeTone[p.state]}>{probeLabel[p.state]}</StatusBadge> from <code>{p.peer_node_id}</code>
          {p.message ? <span className="muted"> · {p.message}</span> : null}
        </li>
      ))}
    </ul>
  );
}

function secondsLeft(deadline: string, now: number): number {
  return Math.max(0, Math.round((Date.parse(deadline) - now) / 1000));
}

function originOf(u: string): string {
  try {
    return new URL(u).origin.toLowerCase();
  } catch {
    return "";
  }
}

/** The page is served by the address the trial moves the console to: a new
 * public URL must be kept from a browser on it (the server checks Origin);
 * otherwise a new API listener from a page on its port. */
function onNewListener(t: ListenTrial): boolean {
  if (t.changed.includes("public_url") && t.to.public_url) {
    const want = originOf(t.to.public_url);
    if (want) return window.location.origin.toLowerCase() === want;
  }
  if (!t.changed.includes("listen")) return true;
  const port = Number(t.to.listen.split(":").pop());
  const here = Number(window.location.port || (window.location.protocol === "https:" ? 443 : 80));
  return port === here;
}

export function ListenSettingsCard({ edit }: { edit: boolean }) {
  const toast = useToast();
  const [data, setData] = useState<ListenSettings | null>(null);
  const [loadError, setLoadError] = useState<ApiError | null>(null);
  const [nonce, setNonce] = useState(0);
  const reload = useCallback(() => setNonce((n) => n + 1), []);
  const [draft, setDraft] = useState<ListenValues | null>(null);
  const [timeout, setTimeoutSecs] = useState(0);
  const [val, setVal] = useState<ListenValidation | null>(null);
  const [review, setReview] = useState(false);
  const [ack, setAck] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [now, setNow] = useState(Date.now());

  useEffect(() => {
    const ctl = new AbortController();
    listenApi.get(ctl.signal).then(
      (v) => {
        if (ctl.signal.aborted) return;
        setData(v);
        setLoadError(null);
      },
      (e: unknown) => !ctl.signal.aborted && setLoadError(toApiError(e)),
    );
    return () => ctl.abort();
  }, [nonce]);
  usePoll(reload, data?.pending ? 2_000 : 10_000);
  useEffect(() => {
    if (!data?.pending) return;
    const id = window.setInterval(() => setNow(Date.now()), 1_000);
    return () => window.clearInterval(id);
  }, [data?.pending]);

  if (!data) {
    return (
      <Card title="Listen addresses" titleId="area-listen">
        <p className="muted set-desc" id="listen">
          {loadError ? "" : "Loading listen addresses…"}
        </p>
        <InlineError error={loadError} />
      </Card>
    );
  }
  const eff = data.effective;
  const d = draft ?? eff;
  const dirty = !!draft && FIELDS.some((f) => (draft[f.name] ?? "").trim() !== (eff[f.name] ?? ""));
  const t = data.pending;

  const check = async (e?: FormEvent) => {
    e?.preventDefault();
    setBusy(true);
    setError(null);
    try {
      const v = await listenApi.validate(d, timeout);
      setVal(v);
      setAck(false);
      if (v.ok) setReview(true);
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
      const v = await listenApi.apply(d, timeout);
      setData(v);
      setReview(false);
      setDraft(null);
      setVal(null);
      toast({ tone: "good", title: "Change applied as a trial", detail: "The old listeners stay until you keep it; it reverts by itself otherwise." });
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const decide = async (action: "confirm" | "revert") => {
    if (!t) return;
    setBusy(true);
    setError(null);
    try {
      const v = await listenApi.decide(action, t.id);
      setData(v);
      if (action === "confirm") {
        const reauth = t.changed.some((f) => f === "public_url" || f === "node_listen" || f === "node_url");
        toast({
          tone: "good",
          title: "Changes kept",
          detail: reauth ? "Everyone signs in again (the console origin or node listener changed)." : "The old listener closed.",
        });
        if (reauth) window.setTimeout(() => window.location.assign(t.changed.includes("public_url") && t.to.public_url ? t.to.public_url : "/"), 1_500);
      } else {
        toast({ tone: "warn", title: "Change reverted", detail: "The previous addresses stay in effect." });
      }
    } catch (err) {
      setError(toApiError(err));
      reload();
    } finally {
      setBusy(false);
    }
  };

  const closePrevious = async () => {
    const r = data.retiring;
    if (!r) return;
    setBusy(true);
    setError(null);
    try {
      setData(await listenApi.decide("close-previous", r.trial_id));
      toast({ tone: "warn", title: "Previous node listener closed", detail: `${r.node_listen} no longer accepts servers.` });
    } catch (err) {
      setError(toApiError(err));
      reload();
    } finally {
      setBusy(false);
    }
  };
  const valFor = (name: string) => val?.checks.find((c) => !c.ok && c.field === name)?.message;

  const histCols: Column<ListenHistoryEntry>[] = [
    { id: "at", header: "When", rowHeader: true, cell: (h) => when(h.at) },
    { id: "out", header: "Outcome", cell: (h) => <StatusBadge tone={outcomeTone[h.outcome] ?? "muted"}>{h.outcome}</StatusBadge> },
    {
      id: "vals",
      header: "Values",
      cell: (h) => (
        <span className="mono small">
          {h.values.listen}
          {h.values.node_listen ? ` · nodes ${h.values.node_listen}` : ""}
          {h.values.public_url ? ` · ${h.values.public_url}` : ""}
          {h.values.node_url ? ` · ${h.values.node_url}` : ""}
        </span>
      ),
    },
    { id: "by", header: "By", cell: (h) => <span className="small">{h.by}</span> },
    { id: "why", header: "Reason", cell: (h) => <span className="small muted">{h.reason ?? ""}</span> },
  ];
  const nodeCols: Column<NodeListenTrial>[] = [
    { id: "node", header: "Server", rowHeader: true, cell: (n) => <code className="small">{n.node_id}</code> },
    { id: "key", header: "Listener", cell: (n) => <code className="small">{n.key}</code> },
    { id: "move", header: "Change", cell: (n) => <span className="mono small">{`${n.from ?? "—"} → ${n.to}`}</span> },
    { id: "state", header: "State", cell: (n) => <StatusBadge tone={nodeTone[n.state]}>{n.state}</StatusBadge> },
    { id: "msg", header: "Detail", cell: (n) => <span className="small">{n.message ?? ""}</span> },
    { id: "probe", header: "Reachability", cell: (n) => <Reachability n={n} /> },
  ];

  return (
    <Card title="Listen addresses" titleId="area-listen" meta={data.revision ? `r${data.revision}` : undefined}>
      <p className="muted set-desc" id="listen">
        Where the controller listens. Changes are tried first: the new address opens next to the old one, servers learn the new controller URL before anything
        closes, and nothing is kept until you confirm it from a client that reached the new address. Without confirmation the change reverts by itself.
      </p>
      {data.override ? (
        <div className="notice" role="status">
          <p>
            <strong>Break-glass override in effect.</strong> <code>{data.override_path}</code> sets {data.overridden.map((f) => FIELD_LABEL[f] ?? f).join(", ")}; it
            always wins. Remove the file and restart to manage {data.overridden.length === 1 ? "it" : "them"} here again.
          </p>
        </div>
      ) : null}
      {data.retiring ? <RetiringPanel r={data.retiring} edit={edit} busy={busy} onClose={() => void closePrevious()} /> : null}
      {t ? (
        <TrialPanel t={t} now={now} edit={edit} busy={busy} onDecide={decide} />
      ) : data.last_outcome && data.last_outcome.outcome !== "imported" && data.last_outcome.outcome !== "reset" ? (
        <p className={`notice ${data.last_outcome.outcome === "reverted" ? "notice-bad" : ""}`} role="status">
          Last change {data.last_outcome.outcome} {when(data.last_outcome.at)}
          {data.last_outcome.reason ? `: ${data.last_outcome.reason}` : ""}.
        </p>
      ) : null}
      <dl className="set-listen-now">
        <div>
          <dt>Console and API</dt>
          <dd className="mono">{data.bound.api.join(", ") || "—"}</dd>
        </div>
        <div>
          <dt>Node listener</dt>
          <dd className="mono">{data.bound.nodes.join(", ") || "not configured"}</dd>
        </div>
        <div>
          <dt>Servers are told</dt>
          <dd className="mono">
            {data.node_endpoint
              ? [...(data.node_endpoint.urls ?? []), ...(data.node_endpoint.ports ?? []).map((p) => `port ${p}`)].join(", ")
              : "their controller_url (never changed)"}
          </dd>
        </div>
      </dl>
      <form onSubmit={check} noValidate className="stack">
        <fieldset className="set-keys" disabled={!edit || busy || !!t}>
          <legend className="visually-hidden">Listen addresses</legend>
          {FIELDS.map((f) => {
            const over = data.overridden.includes(f.name);
            const fileVal = data.file[f.name] ?? "";
            return (
              <div key={f.name} className="set-key">
                <Field
                  label={f.label}
                  hint={
                    <>
                      {f.hint}
                      {fileVal ? (
                        <>
                          {" "}
                          File seed: <code>{fileVal}</code>
                          {fileVal !== (data.current[f.name] ?? "") ? " (shadowed)" : ""}.
                        </>
                      ) : null}
                      {over ? " Set by the override file." : ""}
                    </>
                  }
                  error={valFor(f.name)}
                >
                  {(p) => (
                    <input
                      {...p}
                      type={f.name.endsWith("url") ? "url" : "text"}
                      inputMode={f.name.endsWith("url") ? "url" : "text"}
                      spellCheck={false}
                      autoComplete="off"
                      placeholder={f.placeholder}
                      maxLength={f.name.endsWith("url") ? 512 : 255}
                      readOnly={over}
                      value={d[f.name] ?? ""}
                      onChange={(e) => {
                        setDraft({ ...d, [f.name]: e.target.value });
                        setVal(null);
                      }}
                    />
                  )}
                </Field>
              </div>
            );
          })}
          <Field label="Revert if not confirmed within" hint="Time to reconnect on the new address and keep the change.">
            {(p) => (
              <select {...p} value={timeout || data.default_timeout_seconds} onChange={(e) => setTimeoutSecs(Number(e.target.value))}>
                {[...new Set([...TIMEOUTS, data.default_timeout_seconds])]
                  .sort((a, b) => a - b)
                  .map((s) => (
                    <option key={s} value={s}>
                      {s < 120 ? `${s} seconds` : `${s / 60} minutes`}
                    </option>
                  ))}
              </select>
            )}
          </Field>
        </fieldset>
        {val && !val.ok ? (
          <div className="notice notice-bad" role="alert">
            {val.checks
              .filter((c) => !c.ok && !(c.field && FIELDS.some((f) => f.name === c.field)))
              .map((c, i) => (
                <p key={i}>{c.message}</p>
              ))}
            {val.checks.some((c) => !c.ok && c.field && FIELDS.some((f) => f.name === c.field)) ? <p>Fix the fields marked above.</p> : null}
          </div>
        ) : null}
        <InlineError error={review ? null : error} />
        {edit ? (
          <div className="ops-form-foot set-foot">
            <button type="button" disabled={busy || !dirty} onClick={() => { setDraft(null); setVal(null); setError(null); }}>
              Reset
            </button>
            <button type="submit" className="primary" disabled={busy || !dirty || !!t}>
              {busy && !review ? "Checking…" : "Check and review"}
            </button>
          </div>
        ) : (
          <p className="muted small">Your role can view these addresses but not change them.</p>
        )}
      </form>
      {val && val.ok ? (
        <ReviewDialog
          open={review}
          title="Try new listen addresses"
          size="lg"
          changes={val.changed.map((f) => ({ label: FIELD_LABEL[f] ?? f, before: eff[f as FieldName] || "—", after: d[f as FieldName]?.trim() || "—" }))}
          impact={
            <>
              <p>
                The new {val.changed.length === 1 ? "address opens" : "addresses open"} next to the current ones now. Keep the change within{" "}
                {(timeout || data.default_timeout_seconds) / 60 >= 2 ? `${(timeout || data.default_timeout_seconds) / 60} minutes` : `${timeout || data.default_timeout_seconds} seconds`}
                , otherwise it reverts by itself.
              </p>
              <ul className="set-listen-checks">
                {val.checks.map((c, i) => (
                  <li key={i}>
                    <StatusBadge tone={!c.ok ? "bad" : c.warning ? "warn" : "good"}>{!c.ok ? "Fails" : c.warning ? "Note" : "OK"}</StatusBadge> {c.message}
                  </li>
                ))}
              </ul>
              {val.changed.includes("listen") ? (
                <p>You will confirm from the console on the new address; this page shows the link once the trial starts.</p>
              ) : null}
              {val.reauth ? (
                <div className="ops-warnings">
                  <StatusBadge tone="warn">Sign-in</StatusBadge>
                  <p>Keeping this change signs every console user out, including you. API credentials keep working.</p>
                  <label className="check">
                    <input type="checkbox" checked={ack} onChange={(e) => setAck(e.target.checked)} /> I understand everyone signs in again
                  </label>
                </div>
              ) : null}
            </>
          }
          confirmLabel="Start trial"
          blocked={val.reauth && !ack}
          busy={busy}
          error={error ? error.message : undefined}
          onConfirm={() => void apply()}
          onClose={() => {
            setReview(false);
            setError(null);
          }}
        />
      ) : null}
      {data.node_trials.length ? (
        <>
          <h3 className="set-subhead">Server listener changes</h3>
          <p className="muted small">
            Server listeners (peer, lookup, edge) are node settings — change them under the server's node settings or the node defaults below. Each server keeps the old
            address until a client reached the new one.
          </p>
          <DataTable rows={data.node_trials} columns={nodeCols} rowKey={(n) => n.node_id + n.key} caption="Server listener changes" compact />
        </>
      ) : null}
      <h3 className="set-subhead">History</h3>
      <DataTable rows={data.history.slice(0, 10)} columns={histCols} rowKey={(h) => h.at + h.outcome} caption="Listen address history" compact />
      <details className="set-breakglass">
        <summary>Locked out?</summary>
        <p className="small">
          Write <code>{data.override_path}</code> with a JSON object such as <code>{'{"listen":"0.0.0.0:7400"}'}</code> and restart the controller: it always wins.
          Or stop the controller and run <code>eridian settings reset</code> to return to the configuration file's addresses. Servers keep the controller URLs they were
          told and fall back to their own <code>controller_url</code>; a server's <code>listen_override</code> file does the same for its listeners.
        </p>
      </details>
    </Card>
  );
}

function TrialPanel({ t, now, edit, busy, onDecide }: { t: ListenTrial; now: number; edit: boolean; busy: boolean; onDecide: (a: "confirm" | "revert") => void }) {
  const left = secondsLeft(t.deadline, now);
  const here = onNewListener(t);
  const canKeep = t.ready && here;
  return (
    <section className="set-trial notice" aria-labelledby="listen-trial-title">
      <h3 id="listen-trial-title" className="set-subhead">
        Keep these changes? <span className="mono">{`${Math.floor(left / 60)}:${String(left % 60).padStart(2, "0")}`}</span>
        <span className="visually-hidden"> remaining before it reverts</span>
      </h3>
      <ul className="small">
        {t.changed.map((f) => (
          <li key={f}>
            {FIELD_LABEL[f] ?? f}: <span className="mono">{t.from[f as FieldName] || "—"}</span> → <span className="mono">{t.to[f as FieldName] || "—"}</span>
          </li>
        ))}
      </ul>
      <p className="small" role="status" aria-live="polite">
        {t.changed.includes("listen") ? (t.api_reconnected ? "A client reached the new console address. " : "No client on the new console address yet. ") : ""}
        {t.nodes_online ? `${t.nodes_reconnected} of ${t.nodes_online} servers reconnected on the new node listener. ` : ""}
        {!here ? "Keep it from the console on the new address." : t.ready ? "Ready to keep." : (t.waiting ?? []).join("; ")}
      </p>
      {!here && t.confirm_url ? (
        <p>
          <a className="button primary" href={t.confirm_url}>
            Open the console on the new address
          </a>{" "}
          <span className="small muted">
            {t.changed.includes("public_url")
              ? "Sign in there and keep the change: that proves browsers reach the new URL and keep their session."
              : "Keep the change from there: that proves the new address is reachable."}
          </span>
        </p>
      ) : null}
      {edit ? (
        <div className="set-key-actions">
          <button type="button" className="primary" disabled={busy || !canKeep} onClick={() => onDecide("confirm")}>
            Keep changes
          </button>
          <button type="button" disabled={busy} onClick={() => onDecide("revert")}>
            Revert now
          </button>
        </div>
      ) : null}
    </section>
  );
}

/** The previous node listener kept open after a node listener change until
 * every known server moved to the new one (ST5 follow-up). */
function RetiringPanel({ r, edit, busy, onClose }: { r: ListenRetiring; edit: boolean; busy: boolean; onClose: () => void }) {
  const [ask, setAsk] = useState(false);
  const shown = r.pending.slice(0, 5);
  return (
    <section className="set-trial notice" aria-labelledby="listen-retiring-title">
      <h3 id="listen-retiring-title" className="set-subhead">
        Previous node listener still open
      </h3>
      <p className="small" role="status" aria-live="polite">
        <span className="mono">{r.node_listen}</span> stays open since {when(r.since)} for{" "}
        {r.pending.length === 1 ? "1 server that has" : `${r.pending.length} servers that have`} not connected on the new node listener yet. They learn the new
        address on their next connection and move; it closes by itself once all did.
      </p>
      {shown.length ? (
        <ul className="small">
          {shown.map((id) => (
            <li key={id}>
              <code>{id}</code>
            </li>
          ))}
          {r.pending.length > shown.length ? <li className="muted">and {r.pending.length - shown.length} more</li> : null}
        </ul>
      ) : null}
      {edit ? (
        <div className="set-key-actions">
          <button type="button" disabled={busy} onClick={() => setAsk(true)}>
            Close it now…
          </button>
        </div>
      ) : null}
      <ReviewDialog
        open={ask}
        title="Close the previous node listener"
        changes={[{ label: "Node listener", before: r.node_listen, after: "closed" }]}
        impact={
          <p>
            {r.pending.length
              ? `${r.pending.length} server(s) that have not moved yet lose the controller until their controller_url is updated or a listen_override is written on them.`
              : "Every server already moved."}
          </p>
        }
        confirmLabel="Close listener"
        danger={r.pending.length > 0}
        busy={busy}
        onConfirm={() => {
          setAsk(false);
          onClose();
        }}
        onClose={() => setAsk(false)}
      />
    </section>
  );
}
