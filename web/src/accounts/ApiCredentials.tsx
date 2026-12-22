// API credentials (cards MCP1, MCP3; docs/api-credentials.md). My account:
// list, issue, rotate and revoke the caller's bearer credentials. Team
// member detail (team.manage): list and revoke a member's credentials. The
// secret is shown once after issue/rotate and never kept in state afterwards.

import { useEffect, useRef, useState, type FormEvent } from "react";
import { api, type ApiError } from "../api/client";
import type { APICredential, APICredentialSecret, Session, User } from "../api/types";
import { Empty, ErrorState, Loading } from "../components/States";
import { useApi, type Load } from "../hooks";
import { ConfirmButton, ago, when } from "../servers/common";
import { CopyButton, Field, InlineError, fieldError, toApiError } from "../setup";
import {
  DEFAULT_EXPIRY_DAYS,
  EXPIRY_DAYS,
  MAX_ACTIVE,
  SHARE_CONTENT_READ,
  SHARE_CONTENT_WARNING,
  activeCount,
  defaultGrants,
  dormant,
  expiringSoon,
  grantableFor,
  lastUse,
  revokeImpact,
  rotateImpact,
  stateText,
  stateTone,
  writes,
} from "./credentials";
import { permissionLabel } from "./model";
import { Badge, Notice } from "./ui";

export function ApiCredentialsPanel({ session }: { session: Session }) {
  const [load, reload] = useApi((signal) => api.myAPICredentials(signal));
  const [mfa] = useApi((signal) => api.mfaStatus(signal));
  const [mode, setMode] = useState<{ kind: "idle" } | { kind: "create" } | { kind: "rotate"; cred: APICredential }>({ kind: "idle" });
  const [secret, setSecret] = useState<APICredentialSecret | null>(null);
  const [notice, setNotice] = useState("");
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const needCode = mfa.state === "ready" && mfa.data.enabled;
  const held = session.permissions;
  const active = load.state === "ready" ? activeCount(load.data) : 0;
  const atCap = active >= MAX_ACTIVE;

  const revoke = async (c: APICredential) => {
    setBusy(true);
    setError(null);
    try {
      await api.revokeAPICredential(c.id);
      // A revoked secret is useless; drop it from the page if still shown.
      setSecret((s) => (s?.credential.id === c.id ? null : s));
      setMode((m) => (m.kind === "rotate" && m.cred.id === c.id ? { kind: "idle" } : m));
      setNotice(`Credential “${c.name}” revoked. Requests using it now fail.`);
      reload();
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  const issued = (s: APICredentialSecret) => {
    setMode({ kind: "idle" });
    setNotice("");
    setSecret(s);
    reload();
  };

  return (
    <section className="panel stack" aria-labelledby="area-credentials">
      <h2 id="area-credentials" tabIndex={-1}>
        API credentials
      </h2>
      <p className="muted small">
        Bearer secrets for scripts and the MCP bridge. A credential never does more than your account can do right now, and cannot
        sign in, change your account or manage credentials.
        {session.user.scope === "customers" ? " Like your account, it reaches only your assigned customers." : ""}
      </p>
      {notice ? <Notice text={notice} /> : null}
      {secret ? <SecretView secret={secret} onDone={() => setSecret(null)} /> : null}
      {load.state === "loading" ? <Loading label="Loading API credentials" /> : null}
      {load.state === "error" ? <ErrorState error={load.error} onRetry={reload} /> : null}
      {load.state === "ready" ? (
        load.data.length === 0 ? (
          <Empty title="No API credentials">Create one to let a script or the MCP bridge read Eridian.</Empty>
        ) : (
          <ul className="label-list" aria-label="Your API credentials">
            {load.data.map((c) => (
              <CredentialRow
                key={c.id}
                cred={c}
                busy={busy}
                by="owner"
                onRotate={() => {
                  setSecret(null);
                  setMode({ kind: "rotate", cred: c });
                }}
                onRevoke={() => void revoke(c)}
              />
            ))}
          </ul>
        )
      ) : null}
      <InlineError error={error} />
      {mode.kind === "create" ? (
        <CreateForm held={held} needCode={needCode} onCancel={() => setMode({ kind: "idle" })} onIssued={issued} />
      ) : mode.kind === "rotate" ? (
        <RotateForm cred={mode.cred} needCode={needCode} onCancel={() => setMode({ kind: "idle" })} onIssued={issued} />
      ) : (
        <div className="actions">
          <button
            type="button"
            className="primary"
            disabled={grantableFor(held).length === 0 || atCap}
            aria-describedby={atCap ? "cred-cap" : undefined}
            onClick={() => {
              setSecret(null);
              setNotice("");
              setMode({ kind: "create" });
            }}
          >
            New API credential
          </button>
          {load.state === "ready" && load.data.length ? (
            <span id="cred-cap" className={atCap ? "bad-text small" : "muted small"}>
              {active} of {MAX_ACTIVE} active{atCap ? " — revoke one to create another" : ""}
            </span>
          ) : null}
        </div>
      )}
    </section>
  );
}

/**
 * A member's credentials for an owner on the team member page (card MCP3):
 * state, grants, last use, and revoke with its impact. No rotate or issue —
 * only the member can hold a secret. The list is loaded by the caller so
 * disable/remove previews can count it too.
 */
export function MemberCredentials({
  u,
  self,
  load,
  reload,
  onDone,
}: {
  u: User;
  self: boolean;
  load: Load<APICredential[]>;
  reload: () => void;
  onDone: (msg: string) => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const revoke = async (c: APICredential) => {
    setBusy(true);
    setError(null);
    try {
      await api.revokeUserAPICredential(u.id, c.id);
      reload();
      onDone(`API credential “${c.name}” of ${u.email} revoked. Requests using it now fail.`);
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="panel stack" aria-labelledby="mcred-h">
      <h2 id="mcred-h">API credentials</h2>
      <p className="muted small">
        Bearer secrets {self ? "you" : "this member"} issued for scripts and the MCP bridge. Each acts with at most {self ? "your" : "the member's"}{" "}
        current permissions. Revoking one stops it at once; only {self ? "you" : "the member"} can issue or rotate.
        {self ? " Manage your own under My account." : ""}
      </p>
      {load.state === "loading" ? <Loading label="Loading API credentials" /> : null}
      {load.state === "error" ? <ErrorState error={load.error} onRetry={reload} /> : null}
      {load.state === "ready" ? (
        load.data.length === 0 ? (
          <p className="muted">No API credentials.</p>
        ) : (
          <>
            <p className="small">
              {activeCount(load.data)} of {MAX_ACTIVE} active
            </p>
            <ul className="label-list" aria-label={`API credentials of ${u.email}`}>
              {load.data.map((c) => (
                <CredentialRow key={c.id} cred={c} busy={busy} by="admin" onRevoke={() => void revoke(c)} />
              ))}
            </ul>
          </>
        )
      ) : null}
      <InlineError error={error} />
    </section>
  );
}

function CredentialRow({
  cred: c,
  busy,
  by,
  onRotate,
  onRevoke,
}: {
  cred: APICredential;
  busy: boolean;
  by: "owner" | "admin";
  onRotate?: () => void;
  onRevoke: () => void;
}) {
  const lost = dormant(c);
  const soon = expiringSoon(c);
  return (
    <li>
      <div>
        <strong>{c.name}</strong> <Badge tone={stateTone(c.state)}>{stateText(c)}</Badge>{" "}
        {soon ? <Badge tone="warn">expires soon</Badge> : null}{" "}
        <code className="muted" aria-label={`Secret ends in ${c.hint}`}>
          …{c.hint}
        </code>
        <div className="muted small">
          {c.state === "active" ? `expires ${when(c.expires_at)}` : c.state === "expired" ? `expired ${when(c.expires_at)}` : `revoked ${when(c.revoked_at)}`}
          {" · "}
          {lastUse(c, ago)}
          {c.rotated_at ? ` · rotated ${when(c.rotated_at)}` : ""}
          {` · created ${when(c.created_at)}`}
        </div>
        <div className="small">
          {c.permissions.map(permissionLabel).join(" · ")}
          {lost.length ? (
            <span className="muted">
              {" "}
              — inactive while {by === "owner" ? "your account lacks" : "the member lacks"}: {lost.map(permissionLabel).join(", ")}
            </span>
          ) : null}
        </div>
      </div>
      {c.state !== "revoked" ? (
        <div className="actions">
          {onRotate ? (
            <button type="button" disabled={busy} onClick={onRotate} aria-label={`Rotate ${c.name}`}>
              Rotate
            </button>
          ) : null}
          <ConfirmButton
            label="Revoke"
            name={`Revoke ${c.name}`}
            message={revokeImpact(c, ago, by)}
            disabled={busy}
            onConfirm={onRevoke}
          />
        </div>
      ) : null}
    </li>
  );
}

function Reauth({
  password,
  code,
  needCode,
  error,
  setPassword,
  setCode,
}: {
  password: string;
  code: string;
  needCode: boolean;
  error: ApiError | null;
  setPassword: (v: string) => void;
  setCode: (v: string) => void;
}) {
  return (
    <>
      <Field label="Current password" error={fieldError(error, "current_password") ?? fieldError(error, "password")}>
        {(p) => <input {...p} type="password" value={password} required autoComplete="current-password" onChange={(e) => setPassword(e.target.value)} />}
      </Field>
      {needCode ? (
        <Field label="Authenticator or recovery code" error={fieldError(error, "code")}>
          {(p) => <input {...p} value={code} required autoComplete="one-time-code" maxLength={64} onChange={(e) => setCode(e.target.value)} />}
        </Field>
      ) : null}
    </>
  );
}

function ExpirySelect({ value, onChange }: { value: number; onChange: (v: number) => void }) {
  return (
    <Field label="Expires after" hint="Every credential expires; rotate it to extend.">
      {(p) => (
        <select {...p} value={value} onChange={(e) => onChange(Number(e.target.value))}>
          {EXPIRY_DAYS.map((d) => (
            <option key={d} value={d}>
              {d} days
            </option>
          ))}
        </select>
      )}
    </Field>
  );
}

function CreateForm({
  held,
  needCode,
  onCancel,
  onIssued,
}: {
  held: string[] | undefined;
  needCode: boolean;
  onCancel: () => void;
  onIssued: (s: APICredentialSecret) => void;
}) {
  const options = grantableFor(held);
  const [name, setName] = useState("");
  const [perms, setPerms] = useState<string[]>(() => defaultGrants(held));
  const [days, setDays] = useState(DEFAULT_EXPIRY_DAYS);
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const toggle = (p: string, on: boolean) => setPerms((cur) => options.filter((o) => (o === p ? on : cur.includes(o))));
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      onIssued(
        await api.createAPICredential({
          name: name.trim(),
          permissions: perms,
          expires_in_days: days,
          password,
          ...(needCode ? { code: code.trim() } : {}),
        }),
      );
    } catch (err) {
      setError(toApiError(err));
      setBusy(false);
    }
  };
  return (
    <form className="stack" onSubmit={submit} aria-label="New API credential">
      <h3>New API credential</h3>
      <Field label="Name" hint="Where it is used, e.g. “MCP bridge on laptop”." error={fieldError(error, "name")}>
        {(p) => <input {...p} value={name} required maxLength={100} autoComplete="off" onChange={(e) => setName(e.target.value)} />}
      </Field>
      <fieldset className="plain field">
        <legend className="label-like">Permissions</legend>
        <p className="field-hint">Read-only by default. Only permissions your account holds are offered; team management and setup stay browser-only.</p>
        {options.map((p) => (
          <label key={p} className="inline-check">
            <input type="checkbox" checked={perms.includes(p)} onChange={(e) => toggle(p, e.target.checked)} /> {permissionLabel(p)}{" "}
            <code className="muted small">{p}</code>
          </label>
        ))}
        {fieldError(error, "permissions") ? <p className="field-error">{fieldError(error, "permissions")}</p> : null}
      </fieldset>
      {writes(perms) ? <p className="notice small">This credential can change Eridian. Keep it out of shared machines and logs.</p> : null}
      {perms.includes("credentials.secret_write") ? (
        <p className="notice small" role="note">
          Secret write: this credential can store and replace stored credentials (SMTP, origin, remote-enrollment and cloud
          secrets) and change trust settings without your password. Grant it only where an MCP client or script must do that.
        </p>
      ) : null}
      {perms.includes(SHARE_CONTENT_READ) ? (
        <p className="notice small" role="note">
          Share file contents: {SHARE_CONTENT_WARNING} Every read is in the audit log.
        </p>
      ) : null}
      <ExpirySelect value={days} onChange={setDays} />
      <Reauth password={password} code={code} needCode={needCode} error={error} setPassword={setPassword} setCode={setCode} />
      <InlineError error={error && !["name", "permissions", "password", "current_password", "code"].includes(error.field ?? "") ? error : null} />
      <div className="actions">
        <button type="submit" className="primary" disabled={busy || !name.trim() || perms.length === 0 || !password || (needCode && !code.trim())}>
          {busy ? "Creating…" : "Create credential"}
        </button>
        <button type="button" onClick={onCancel} disabled={busy}>
          Cancel
        </button>
      </div>
    </form>
  );
}

function RotateForm({
  cred,
  needCode,
  onCancel,
  onIssued,
}: {
  cred: APICredential;
  needCode: boolean;
  onCancel: () => void;
  onIssued: (s: APICredentialSecret) => void;
}) {
  const [days, setDays] = useState(DEFAULT_EXPIRY_DAYS);
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      onIssued(await api.rotateAPICredential(cred.id, { expires_in_days: days, password, ...(needCode ? { code: code.trim() } : {}) }));
    } catch (err) {
      setError(toApiError(err));
      setBusy(false);
    }
  };
  return (
    <form className="stack" onSubmit={submit} aria-label={`Rotate ${cred.name}`}>
      <h3>Rotate “{cred.name}”</h3>
      <p className="muted">{rotateImpact(cred, ago)}</p>
      {cred.state === "expired" ? <p className="muted small">Rotating an expired credential makes it active again with a new secret.</p> : null}
      <ExpirySelect value={days} onChange={setDays} />
      <Reauth password={password} code={code} needCode={needCode} error={error} setPassword={setPassword} setCode={setCode} />
      <InlineError error={error && !["password", "current_password", "code"].includes(error.field ?? "") ? error : null} />
      <div className="actions">
        <button type="submit" className="primary" disabled={busy || !password || (needCode && !code.trim())}>
          {busy ? "Rotating…" : "Rotate secret"}
        </button>
        <button type="button" onClick={onCancel} disabled={busy}>
          Cancel
        </button>
      </div>
    </form>
  );
}

function SecretView({ secret, onDone }: { secret: APICredentialSecret; onDone: () => void }) {
  const [saved, setSaved] = useState(false);
  const box = useRef<HTMLDivElement>(null);
  // Focus once per new secret; an inline ref callback refocused on every
  // render and pulled focus off the checkbox after each toggle.
  useEffect(() => {
    box.current?.focus();
  }, [secret.token]);
  return (
    <div className="notice stack" role="region" aria-labelledby="cred-secret-h" tabIndex={-1} ref={box}>
      <h3 id="cred-secret-h">Copy the secret for “{secret.credential.name}”</h3>
      <p>It is shown only now; Eridian stores only its hash. Send it as <code>Authorization: Bearer …</code>.</p>
      <div className="cmd-row">
        <code className="cmd-text secret-token" tabIndex={0} aria-label="API credential secret">
          {secret.token}
        </code>
        <CopyButton text={secret.token} label="API credential secret" />
      </div>
      <p className="muted small">Expires {when(secret.credential.expires_at)}.</p>
      <label className="inline-check">
        <input type="checkbox" checked={saved} onChange={(e) => setSaved(e.target.checked)} /> I stored this secret somewhere safe
      </label>
      <div className="actions">
        <button type="button" className="primary" disabled={!saved} onClick={onDone}>
          Done
        </button>
      </div>
    </div>
  );
}
