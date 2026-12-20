// Stored origin credentials (card ST3; USER DECISION 2026-12-20): object
// storage keys for proxy origins kept encrypted on the controller (kind
// origin.s3) and pushed over the control connection only to edges serving
// a service that references them; they stay in edge memory. This panel
// lists them (metadata only), stores new ones, rotates and deletes them,
// and imports keys edges still hold in edge.origin_credentials files.
// Every write that passes secret material needs the user's password.

import { useCallback, useEffect, useId, useState, type FormEvent } from "react";
import { api, type ApiError } from "../api/client";
import { credentials, type Reauth } from "../cloud/credentialsApi";
import { Combobox } from "../components/Combobox";
import { Empty, ErrorState, Loading } from "../components/States";
import { when } from "../servers/common";
import { Field, fieldError, InlineError, toApiError } from "../setup";

export interface OriginCredentialInfo {
  id: string;
  name: string;
  revision: number;
  created_at: string;
  rotated_at?: string;
  services: string[];
  edges: string[];
}
export interface OriginCredentialImportState {
  node_id: string;
  name: string;
  state: "pending" | "done" | "failed";
  error?: string;
  credential_id?: string;
  requested_by: string;
  requested_at: string;
}
export interface OriginCredentialList {
  schema: string;
  stored: OriginCredentialInfo[];
  files: { node_id: string; names: string[] }[];
  imports: OriginCredentialImportState[];
}

export const originCredentialsApi = {
  list: (signal?: AbortSignal) =>
    api.get<OriginCredentialList>("/api/v1/origin-credentials/stored", { schema: "eridian.origin_credential_list/v1", ...(signal ? { signal } : {}) }),
  async importFrom(nodeId: string, name: string, reauth: Reauth): Promise<OriginCredentialImportState> {
    return (
      await api.request<OriginCredentialImportState>("POST", "/api/v1/origin-credentials/import", {
        body: { schema: "eridian.origin_credential_import/v1", node_id: nodeId, name, password: reauth.password, ...(reauth.code?.trim() ? { code: reauth.code.trim() } : {}) },
      })
    ).data;
  },
};

/** Import candidates: names edges hold in files that are not stored yet. */
export function importCandidates(l: OriginCredentialList): { node_id: string; name: string }[] {
  const stored = new Set(l.stored.map((s) => s.name));
  const out: { node_id: string; name: string }[] = [];
  for (const f of l.files) for (const n of f.names) if (!stored.has(n)) out.push({ node_id: f.node_id, name: n });
  return out;
}

export function OriginCredentialsPanel({ edit, nodeName }: { edit: boolean; nodeName: (id: string) => string }) {
  const [list, setList] = useState<OriginCredentialList | null>(null);
  const [err, setErr] = useState<ApiError | null>(null);
  const load = useCallback(async (signal?: AbortSignal) => {
    try {
      const l = await originCredentialsApi.list(signal);
      if (!signal?.aborted) {
        setList(l);
        setErr(null);
      }
    } catch (e) {
      if (!signal?.aborted) setErr(toApiError(e));
    }
  }, []);
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  // Imports finish when the edge uploads: poll while one is pending.
  const pending = list?.imports.some((i) => i.state === "pending");
  useEffect(() => {
    if (!pending) return;
    const t = setInterval(() => void load(), 3000);
    return () => clearInterval(t);
  }, [pending, load]);
  const headId = useId();
  return (
    <section className="panel stack wide" aria-labelledby={headId}>
      <h3 id={headId}>Origin credentials</h3>
      <p className="muted small">
        Object-storage keys stored encrypted on the controller. Each is sent over the control connection only to edges serving a service that uses it
        (credential set to the stored credential, or to its name), kept in the edge's memory and dropped when the service leaves the edge. Keys are
        never shown again.
      </p>
      {err && !list ? <ErrorState error={err} onRetry={() => void load()} /> : null}
      {!list && !err ? <Loading label="Loading origin credentials" /> : null}
      {list ? (
        <>
          {list.stored.length === 0 ? (
            <Empty title="No stored origin credentials">Store one below, or import one an edge holds in a file.</Empty>
          ) : (
            <div className="table-wrap">
              <table className="table">
                <caption className="visually-hidden">Stored origin credentials</caption>
                <thead>
                  <tr>
                    <th scope="col">Name</th>
                    <th scope="col">Services</th>
                    <th scope="col">Delivered to</th>
                    <th scope="col">Changed</th>
                    {edit ? <th scope="col">Actions</th> : null}
                  </tr>
                </thead>
                <tbody>
                  {list.stored.map((c) => (
                    <tr key={c.id}>
                      <td>
                        <strong>{c.name}</strong>
                        <div className="mono small muted">{c.id}</div>
                      </td>
                      <td className="small">{c.services.length ? c.services.join(", ") : "unused"}</td>
                      <td className="small">{c.edges.length ? c.edges.map(nodeName).join(", ") : "no edge"}</td>
                      <td className="small">
                        r{c.revision} · {when(c.rotated_at ?? c.created_at)}
                      </td>
                      {edit ? (
                        <td>
                          <RotateOrDelete c={c} reload={() => load()} />
                        </td>
                      ) : null}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
          {edit ? <StoreForm reload={() => load()} /> : null}
          <ImportSection list={list} edit={edit} nodeName={nodeName} reload={() => load()} />
        </>
      ) : null}
    </section>
  );
}

function ReauthFields({ reauth, set, error }: { reauth: Reauth; set: (r: Reauth) => void; error: ApiError | null }) {
  return (
    <>
      <Field label="Your password" hint="Confirms it is you: secret material is about to be stored." error={fieldError(error, "password")}>
        {(p) => <input {...p} type="password" autoComplete="current-password" value={reauth.password} onChange={(e) => set({ ...reauth, password: e.target.value })} />}
      </Field>
      <Field label="MFA code" hint="When two-factor authentication is on." error={fieldError(error, "code")}>
        {(p) => <input {...p} inputMode="numeric" autoComplete="one-time-code" value={reauth.code ?? ""} onChange={(e) => set({ ...reauth, code: e.target.value })} />}
      </Field>
    </>
  );
}

function StoreForm({ reload }: { reload: () => Promise<void> }) {
  const [open, setOpen] = useState(false);
  const [name, setName] = useState("");
  const [ak, setAk] = useState("");
  const [sk, setSk] = useState("");
  const [token, setToken] = useState("");
  const [reauth, setReauth] = useState<Reauth>({ password: "" });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [done, setDone] = useState("");
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      const c = await credentials.create("origin.s3", name.trim(), { access_key_id: ak, secret_access_key: sk, ...(token ? { session_token: token } : {}) }, reauth);
      setDone(`Stored ${c.name} (${c.id}). Use it as a service endpoint's credential.`);
      setName("");
      setAk("");
      setSk("");
      setToken("");
      setReauth({ password: "" });
      setOpen(false);
      await reload();
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  if (!open)
    return (
      <div className="actions">
        <button type="button" className="primary" onClick={() => setOpen(true)}>
          Store an origin credential
        </button>
        {done ? (
          <p className="ok-line" role="status">
            {done}
          </p>
        ) : null}
      </div>
    );
  return (
    <form className="stack" onSubmit={submit} aria-label="Store an origin credential">
      <div className="grid tight">
        <Field label="Name" hint="Shown in the service form. A name an edge file uses takes over that name." error={fieldError(error, "name")}>
          {(p) => <input {...p} value={name} spellCheck={false} onChange={(e) => setName(e.target.value)} />}
        </Field>
        <Field label="Access key ID" error={fieldError(error, "data.access_key_id")}>
          {(p) => <input {...p} value={ak} autoComplete="off" spellCheck={false} onChange={(e) => setAk(e.target.value)} />}
        </Field>
        <Field label="Secret access key" error={fieldError(error, "data.secret_access_key")}>
          {(p) => <input {...p} type="password" autoComplete="new-password" value={sk} onChange={(e) => setSk(e.target.value)} />}
        </Field>
        <Field label="Session token" hint="Optional." error={fieldError(error, "data.session_token")}>
          {(p) => <input {...p} type="password" autoComplete="off" value={token} onChange={(e) => setToken(e.target.value)} />}
        </Field>
        <ReauthFields reauth={reauth} set={setReauth} error={error} />
      </div>
      <InlineError error={error} />
      <div className="actions">
        <button type="submit" className="primary" disabled={busy || !name.trim() || !ak || !sk || !reauth.password}>
          {busy ? "Storing…" : "Store"}
        </button>
        <button type="button" disabled={busy} onClick={() => setOpen(false)}>
          Cancel
        </button>
      </div>
    </form>
  );
}

function RotateOrDelete({ c, reload }: { c: OriginCredentialInfo; reload: () => Promise<void> }) {
  const [mode, setMode] = useState<"" | "rotate">("");
  const [ak, setAk] = useState("");
  const [sk, setSk] = useState("");
  const [reauth, setReauth] = useState<Reauth>({ password: "" });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const act = async (fn: () => Promise<void>) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
      setMode("");
      await reload();
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  const entry = { schema: "", id: c.id, revision: c.revision, kind: "origin.s3", name: c.name, created_by: "", created_at: c.created_at, used_by: c.services.length };
  return (
    <div className="stack">
      {mode === "rotate" ? (
        <form
          className="stack"
          aria-label={`Rotate ${c.name}`}
          onSubmit={(e) => {
            e.preventDefault();
            void act(async () => void (await credentials.rotate(entry, { access_key_id: ak, secret_access_key: sk }, reauth)));
          }}
        >
          <Field label="New access key ID">{(p) => <input {...p} value={ak} autoComplete="off" onChange={(e) => setAk(e.target.value)} />}</Field>
          <Field label="New secret access key">{(p) => <input {...p} type="password" autoComplete="new-password" value={sk} onChange={(e) => setSk(e.target.value)} />}</Field>
          <ReauthFields reauth={reauth} set={setReauth} error={error} />
          <div className="actions">
            <button type="submit" className="primary" disabled={busy || !ak || !sk || !reauth.password}>
              Rotate
            </button>
            <button type="button" onClick={() => setMode("")}>
              Cancel
            </button>
          </div>
        </form>
      ) : (
        <div className="actions">
          <button type="button" onClick={() => setMode("rotate")} aria-label={`Rotate ${c.name}`}>
            Rotate
          </button>
          <button
            type="button"
            className="danger"
            disabled={busy || c.services.length > 0}
            title={c.services.length ? "In use by services: change them first" : undefined}
            aria-label={`Delete ${c.name}`}
            onClick={() => void act(() => credentials.remove(entry))}
          >
            Delete
          </button>
        </div>
      )}
      <InlineError error={error} />
    </div>
  );
}

function ImportSection({ list, edit, nodeName, reload }: { list: OriginCredentialList; edit: boolean; nodeName: (id: string) => string; reload: () => Promise<void> }) {
  const cands = importCandidates(list);
  const [pick, setPick] = useState("");
  const [reauth, setReauth] = useState<Reauth>({ password: "" });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const options = cands.map((c) => ({ value: `${c.node_id}/${c.name}`, label: c.name, hint: `held by ${nodeName(c.node_id)}` }));
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const [node, name] = pick.split("/");
    setBusy(true);
    setError(null);
    try {
      await originCredentialsApi.importFrom(node!, name!, reauth);
      setPick("");
      setReauth({ password: "" });
      await reload();
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="stack">
      <h4>Import from edge</h4>
      {cands.length === 0 ? (
        <p className="muted small">No edge reports a file credential (edge.origin_credentials) that is not stored yet.</p>
      ) : (
        <>
          <p className="muted small">
            Edges still hold these keys in local files. Importing asks the edge to send the file's keys over the control connection; the controller
            stores them under the same name, and services using that name switch to the stored credential. Then remove the file from the edge.
          </p>
          {edit ? (
            <form className="grid tight" onSubmit={submit} aria-label="Import an origin credential from an edge">
              <Field label="File credential" error={fieldError(error, "name")}>
                {(p) => <Combobox id={p.id} value={pick} options={options} onChange={setPick} placeholder="Search file credentials…" />}
              </Field>
              <ReauthFields reauth={reauth} set={setReauth} error={error} />
              <div className="actions">
                <button type="submit" className="primary" disabled={busy || !pick || !reauth.password}>
                  {busy ? "Requesting…" : "Import"}
                </button>
              </div>
            </form>
          ) : null}
        </>
      )}
      <InlineError error={error} />
      {list.imports.length ? (
        <ul className="small" aria-label="Import requests">
          {list.imports.map((i) => (
            <li key={`${i.node_id}/${i.name}`}>
              <strong>{i.name}</strong> from {nodeName(i.node_id)} ·{" "}
              <span className={`badge ${i.state === "done" ? "badge-good" : i.state === "failed" ? "badge-bad" : "badge-warn"}`}>
                {i.state === "pending" ? "Waiting for the edge" : i.state === "done" ? "Imported" : "Failed"}
              </span>
              {i.error ? <span className="bad-text"> · {i.error}</span> : null} · {when(i.requested_at)}
            </li>
          ))}
        </ul>
      ) : null}
    </div>
  );
}
