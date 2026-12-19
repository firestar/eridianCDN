// My account (card 21 over card 20's /api/v1/me API): profile, password,
// effective permissions, personal MFA (TOTP + recovery codes), sessions and
// own access history. Every signed-in member reaches it, whatever the scope.

import { useState, type FormEvent, type Ref } from "react";
import { api, type ApiError } from "../api/client";
import type { MFASetup, RecoveryCodes, Session } from "../api/types";
import { ErrorState, Loading } from "../components/States";
import { useApi } from "../hooks";
import type { Section } from "../nav";
import { ConfirmButton, ago, when } from "../servers/common";
import { CopyButton, Field, InlineError, fieldError, toApiError } from "../setup";
import { Card, Dialog, PageHeader, StatusBadge, useToast } from "../ui";
import "./accounts.css";
import { ApiCredentialsPanel } from "./ApiCredentials";
import { McpGrantsPanel } from "./McpGrants";
import { browserOf, lastActiveOf, scopeText } from "./model";
import { ActivityList, Notice, PermissionList } from "./ui";

const roleLabel: Record<string, string> = { owner: "Owner", operator: "Operator", viewer: "Viewer" };

export function MyAccount({
  section,
  session,
  headingRef,
  onSignedOut,
}: {
  section: Section;
  session: Session;
  headingRef: Ref<HTMLHeadingElement>;
  onSignedOut: () => void;
}) {
  return (
    <>
      <PageHeader ref={headingRef} title={section.title} summary={section.summary} />
      <div className="acct-me">
        <Profile session={session} />
        <MFAPanel />
        <SessionsPanel onSignedOut={onSignedOut} />
        <PasswordPanel />
        <Permissions session={session} />
        <ApiCredentialsPanel session={session} />
        <McpGrantsPanel />
        <Card title="Access history" titleId="area-activity" className="acct-stack">
          <p className="muted small">Your sign-ins, denied requests and account changes, newest first.</p>
          <ActivityList label="your access history" fetch={(before, signal) => api.myActivity(before, signal)} />
        </Card>
      </div>
    </>
  );
}

function Profile({ session }: { session: Session }) {
  const [load, reload] = useApi((signal) => api.me(signal));
  const [editing, setEditing] = useState(false);
  const toast = useToast();
  const [notice, setNotice] = useState("");
  const last = load.state === "ready" ? lastActiveOf(load.data) : undefined;
  return (
    <Card
      title="Profile"
      titleId="area-profile"
      className="acct-stack"
      actions={
        load.state === "ready" ? (
          <button type="button" onClick={() => setEditing(true)}>
            Edit profile
          </button>
        ) : null
      }
    >
      {notice ? <Notice text={notice} /> : null}
      {load.state === "loading" ? <Loading label="Loading profile" /> : null}
      {load.state === "error" ? <ErrorState error={load.error} onRetry={reload} /> : null}
      {load.state === "ready" ? (
        <>
          <p className="acct-profile">
            <strong>{load.data.display_name || load.data.email}</strong>
            <span className="muted"> · {load.data.email} (sign-in)</span>
          </p>
          <p className="muted small">
            {roleLabel[session.user.role] ?? session.user.role} · member since {when(load.data.created_at)}
            {last ? ` · active ${ago(last)}` : ""}
          </p>
        </>
      ) : null}
      {load.state === "ready" && editing ? (
        <Dialog open title="Edit profile" onClose={() => setEditing(false)}>
          <div className="acct-dialog">
            <ProfileForm
              name={load.data.display_name}
              email={load.data.email}
              revision={load.data.revision}
              onCancel={() => setEditing(false)}
              onSaved={() => {
                setEditing(false);
                setNotice("Profile saved.");
                toast({ tone: "good", title: "Profile saved" });
                reload();
              }}
            />
          </div>
        </Dialog>
      ) : null}
    </Card>
  );
}

function ProfileForm({ name: n0, email: e0, revision, onSaved, onCancel }: { name: string; email: string; revision: number; onSaved: () => void; onCancel: () => void }) {
  const [name, setName] = useState(n0);
  const [email, setEmail] = useState(e0);
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const emailChanged = email.trim().toLowerCase() !== e0.toLowerCase();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      await api.updateProfile(revision, { display_name: name.trim(), email: email.trim(), ...(emailChanged ? { current_password: password } : {}) });
      onSaved();
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <form className="stack" onSubmit={submit} aria-label="Edit profile">
      <Field label="Display name" error={fieldError(error, "display_name")}>
        {(p) => <input {...p} value={name} maxLength={128} required autoComplete="name" onChange={(e) => setName(e.target.value)} />}
      </Field>
      <Field label="Email" hint="Your sign-in name." error={fieldError(error, "email")}>
        {(p) => <input {...p} type="email" value={email} maxLength={254} required autoComplete="email" onChange={(e) => setEmail(e.target.value)} />}
      </Field>
      {emailChanged ? (
        <Field label="Current password" hint="Required to change your sign-in email." error={fieldError(error, "current_password")}>
          {(p) => <input {...p} type="password" value={password} required autoComplete="current-password" onChange={(e) => setPassword(e.target.value)} />}
        </Field>
      ) : null}
      <InlineError error={error} />
      <div className="actions">
        <button type="submit" className="primary" disabled={busy || !name.trim() || !email.trim() || (emailChanged && !password)}>
          {busy ? "Saving…" : "Save profile"}
        </button>
        <button type="button" onClick={onCancel} disabled={busy}>
          Cancel
        </button>
      </div>
    </form>
  );
}

function Permissions({ session }: { session: Session }) {
  const [load, reload] = useApi((signal) => api.myPermissions(signal));
  const [customers] = useApi((signal) =>
    session.user.scope === "customers" ? api.customers(signal).catch(() => []) : Promise.resolve([]),
  );
  const name = (id: string) => (customers.state === "ready" ? customers.data.find((c) => c.id === id)?.name : undefined) ?? id;
  return (
    <Card title="Your access" titleId="area-permissions" className="acct-stack">
      {load.state === "loading" ? <Loading label="Loading permissions" /> : null}
      {load.state === "error" ? <ErrorState error={load.error} onRetry={reload} /> : null}
      {load.state === "ready" ? (
        <>
          <p>
            <StatusBadge>{roleLabel[load.data.role] ?? load.data.role}</StatusBadge> · {scopeText(load.data.scope, load.data.customer_ids, name)}
            <span className="muted small"> · Only an owner can change your role or scope.</span>
          </p>
          <details className="acct-details">
            <summary>
              {load.data.granted.length} permission{load.data.granted.length === 1 ? "" : "s"} granted
            </summary>
            <PermissionList eff={load.data} scopeLabel={scopeText(load.data.scope, load.data.customer_ids, name)} />
          </details>
        </>
      ) : null}
    </Card>
  );
}

function PasswordPanel() {
  const [cur, setCur] = useState("");
  const [next, setNext] = useState("");
  const [confirm, setConfirm] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [notice, setNotice] = useState("");
  const [open, setOpen] = useState(false);
  const mismatch = confirm.length > 0 && confirm !== next;
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    setNotice("");
    try {
      const n = await api.changePassword(cur, next);
      setCur("");
      setNext("");
      setConfirm("");
      setNotice(`Password changed. ${n} other session${n === 1 ? "" : "s"} signed out.`);
      setOpen(false);
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Card
      title="Password"
      titleId="area-password"
      className="acct-stack"
      actions={
        <button type="button" onClick={() => setOpen(true)}>
          Change password
        </button>
      }
    >
      {notice ? <Notice text={notice} /> : <p className="muted">Changing your password signs out your other sessions.</p>}
      {open ? (
        <Dialog open title="Change password" onClose={() => setOpen(false)} dismissible={!busy}>
          <div className="acct-dialog">
      <form className="stack" onSubmit={submit} aria-label="Change password">
        <Field label="Current password" error={fieldError(error, "current_password")}>
          {(p) => <input {...p} type="password" value={cur} required autoComplete="current-password" onChange={(e) => setCur(e.target.value)} />}
        </Field>
        <Field label="New password" hint="At least 12 characters. Other sessions sign out." error={fieldError(error, "new_password")}>
          {(p) => <input {...p} type="password" value={next} required minLength={12} autoComplete="new-password" onChange={(e) => setNext(e.target.value)} />}
        </Field>
        <Field label="Repeat new password" error={mismatch ? "Passwords do not match." : undefined}>
          {(p) => <input {...p} type="password" value={confirm} required autoComplete="new-password" onChange={(e) => setConfirm(e.target.value)} />}
        </Field>
        <InlineError error={error && !error.field ? error : null} />
        <div className="actions">
          <button type="submit" className="primary" disabled={busy || !cur || next.length < 12 || next !== confirm}>
            {busy ? "Changing…" : "Change password"}
          </button>
        </div>
      </form>
          </div>
        </Dialog>
      ) : null}
    </Card>
  );
}

// ---- MFA ----

function MFAPanel() {
  const [load, reload] = useApi((signal) => api.mfaStatus(signal));
  const [setup, setSetup] = useState<MFASetup | null>(null);
  const [codes, setCodes] = useState<RecoveryCodes | null>(null);
  const [mode, setMode] = useState<"" | "start" | "disable" | "regenerate">("");
  const [notice, setNotice] = useState("");
  const finish = (msg: string) => {
    setMode("");
    setNotice(msg);
    reload();
  };
  return (
    <Card title="Multi-factor authentication" titleId="area-mfa" className="acct-stack">
      {notice ? <Notice text={notice} /> : null}
      {load.state === "loading" ? <Loading label="Loading MFA status" /> : null}
      {load.state === "error" ? <ErrorState error={load.error} onRetry={reload} /> : null}
      {codes ? (
        <RecoveryCodesView
          codes={codes}
          onDone={() => {
            setCodes(null);
            reload();
          }}
        />
      ) : load.state === "ready" ? (
        load.data.enabled ? (
          <>
            <p>
              <StatusBadge tone="good">Enabled</StatusBadge> {load.data.enabled_at ? `since ${when(load.data.enabled_at)}` : null} ·{" "}
              <span className={load.data.recovery_codes_remaining < 3 ? "bad-text" : undefined}>{load.data.recovery_codes_remaining} recovery codes left</span>
            </p>
            {mode === "" ? (
              <div className="actions">
                <button type="button" onClick={() => setMode("regenerate")}>
                  New recovery codes…
                </button>
                <button type="button" className="danger" onClick={() => setMode("disable")}>
                  Turn off MFA…
                </button>
              </div>
            ) : (
              <Challenge
                mode={mode === "disable" ? "disable" : "regenerate"}
                onCancel={() => setMode("")}
                onDisabled={() => finish("MFA turned off.")}
                onCodes={(c) => {
                  setMode("");
                  setCodes(c);
                }}
              />
            )}
          </>
        ) : setup ? (
          <EnableMFA
            setup={setup}
            onCancel={() => setSetup(null)}
            onEnabled={(c) => {
              setSetup(null);
              setCodes(c);
              setNotice("MFA enabled. Your other sessions were signed out.");
            }}
          />
        ) : (
          <>
            <p>
              <StatusBadge tone="warn">Not enabled</StatusBadge> Sign-in uses your password only.
            </p>
            {mode === "start" ? (
              <StartMFA onCancel={() => setMode("")} onStarted={(s) => (setMode(""), setSetup(s))} />
            ) : (
              <div className="actions">
                <button type="button" className="primary" onClick={() => setMode("start")}>
                  Set up MFA…
                </button>
              </div>
            )}
          </>
        )
      ) : null}
    </Card>
  );
}

function StartMFA({ onStarted, onCancel }: { onStarted: (s: MFASetup) => void; onCancel: () => void }) {
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      onStarted(await api.beginMFA(password));
    } catch (err) {
      setError(toApiError(err));
      setBusy(false);
    }
  };
  return (
    <form className="stack" onSubmit={submit} aria-label="Start MFA setup">
      <Field label="Current password" hint="Confirms it is you before showing a new secret.">
        {(p) => <input {...p} type="password" value={password} required autoComplete="current-password" autoFocus onChange={(e) => setPassword(e.target.value)} />}
      </Field>
      <InlineError error={error} />
      <div className="actions">
        <button type="submit" className="primary" disabled={busy || !password}>
          {busy ? "Checking…" : "Continue"}
        </button>
        <button type="button" onClick={onCancel} disabled={busy}>
          Cancel
        </button>
      </div>
    </form>
  );
}

/** Groups a base32 secret in fours for reading aloud or typing. */
export function groupSecret(s: string): string {
  return s.replace(/(.{4})/g, "$1 ").trim();
}

function EnableMFA({ setup, onEnabled, onCancel }: { setup: MFASetup; onEnabled: (c: RecoveryCodes) => void; onCancel: () => void }) {
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      onEnabled(await api.enableMFA(code.replace(/\s+/g, "")));
    } catch (err) {
      setError(toApiError(err));
      setBusy(false);
    }
  };
  return (
    <form className="stack" onSubmit={submit} aria-label="Confirm authenticator">
      <ol className="steps-plain">
        <li>
          In your authenticator app, add an account with this setup key ({setup.algorithm}, {setup.digits} digits, {setup.period} s):
          <div className="cmd-row">
            <code className="cmd-text mono" tabIndex={0} aria-label={`Setup key ${setup.secret}`}>
              {groupSecret(setup.secret)}
            </code>
            <CopyButton text={setup.secret} label="setup key" />
          </div>
          <details>
            <summary>Setup link for apps that accept otpauth URIs</summary>
            <div className="cmd-row">
              <code className="cmd-text">{setup.otpauth_uri}</code>
              <CopyButton text={setup.otpauth_uri} label="otpauth link" />
            </div>
          </details>
        </li>
        <li>Enter the {setup.digits}-digit code the app shows. MFA is not enforced until this succeeds.</li>
      </ol>
      <Field label="Authenticator code" error={fieldError(error, "code")}>
        {(p) => (
          <input {...p} value={code} required inputMode="numeric" autoComplete="one-time-code" maxLength={12} autoFocus onChange={(e) => setCode(e.target.value)} />
        )}
      </Field>
      <InlineError error={error && error.field !== "code" ? error : null} />
      <div className="actions">
        <button type="submit" className="primary" disabled={busy || code.replace(/\s+/g, "").length < 6}>
          {busy ? "Verifying…" : "Turn on MFA"}
        </button>
        <button type="button" onClick={onCancel} disabled={busy}>
          Cancel
        </button>
      </div>
    </form>
  );
}

function Challenge({
  mode,
  onCancel,
  onDisabled,
  onCodes,
}: {
  mode: "disable" | "regenerate";
  onCancel: () => void;
  onDisabled: () => void;
  onCodes: (c: RecoveryCodes) => void;
}) {
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      if (mode === "disable") {
        await api.disableMFA(password, code.trim());
        onDisabled();
      } else onCodes(await api.regenerateRecoveryCodes(password, code.trim()));
    } catch (err) {
      setError(toApiError(err));
      setBusy(false);
    }
  };
  return (
    <form className="stack" onSubmit={submit} aria-label={mode === "disable" ? "Turn off MFA" : "Generate new recovery codes"}>
      <p className="muted">
        {mode === "disable"
          ? "Sign-in will need your password only."
          : "Your current recovery codes stop working; the new set is shown once."}
      </p>
      <Field label="Current password">
        {(p) => <input {...p} type="password" value={password} required autoComplete="current-password" autoFocus onChange={(e) => setPassword(e.target.value)} />}
      </Field>
      <Field label="Authenticator or recovery code">
        {(p) => <input {...p} value={code} required autoComplete="one-time-code" maxLength={64} onChange={(e) => setCode(e.target.value)} />}
      </Field>
      <InlineError error={error} />
      <div className="actions">
        <button type="submit" className={mode === "disable" ? "danger" : "primary"} disabled={busy || !password || !code.trim()}>
          {busy ? "Working…" : mode === "disable" ? "Turn off MFA" : "Generate new codes"}
        </button>
        <button type="button" onClick={onCancel} disabled={busy}>
          Cancel
        </button>
      </div>
    </form>
  );
}

function RecoveryCodesView({ codes, onDone }: { codes: RecoveryCodes; onDone: () => void }) {
  const [saved, setSaved] = useState(false);
  const all = codes.codes.join("\n");
  return (
    <div className="notice stack" role="region" aria-labelledby="rc-h" tabIndex={-1} ref={(el) => el?.focus()}>
      <h3 id="rc-h">Save your recovery codes</h3>
      <p>Each code signs you in once if you lose your authenticator. They are shown only now; Eridian stores only their hashes.</p>
      <ul className="codes mono" aria-label="Recovery codes">
        {codes.codes.map((c) => (
          <li key={c}>{c}</li>
        ))}
      </ul>
      <div className="actions">
        <CopyButton text={all} label="all recovery codes" />
      </div>
      <label className="inline-check">
        <input type="checkbox" checked={saved} onChange={(e) => setSaved(e.target.checked)} /> I stored these codes somewhere safe
      </label>
      <div className="actions">
        <button type="button" className="primary" disabled={!saved} onClick={onDone}>
          Done
        </button>
      </div>
    </div>
  );
}

// ---- sessions ----

function SessionsPanel({ onSignedOut }: { onSignedOut: () => void }) {
  const [load, reload] = useApi((signal) => api.mySessions(signal));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [notice, setNotice] = useState("");
  const run = async (fn: () => Promise<string>) => {
    setBusy(true);
    setError(null);
    try {
      setNotice(await fn());
      reload();
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Card title="Sessions" titleId="area-sessions" className="acct-stack">
      {notice ? <Notice text={notice} /> : null}
      {load.state === "loading" ? <Loading label="Loading sessions" /> : null}
      {load.state === "error" ? <ErrorState error={load.error} onRetry={reload} /> : null}
      {load.state === "ready" ? (
        <>
          <ul className="label-list">
            {load.data.map((s) => (
              <li key={s.id}>
                <div>
                  <strong>{browserOf(s.user_agent)}</strong> {s.current ? <StatusBadge tone="good">This session</StatusBadge> : null}
                  <div className="muted small">
                    {s.client_ip ?? "unknown address"} · signed in {when(s.created_at)} · active {ago(s.last_seen_at)} · expires {when(s.expires_at)}
                  </div>
                </div>
                <div className="actions">
                  {s.current ? (
                    <ConfirmButton
                      label="Sign out"
                      name="Sign out this session"
                      message="Ends this session."
                      confirmLabel="Sign out"
                      disabled={busy}
                      onConfirm={() =>
                        void api.revokeMySession(s.id).then(
                          () => {
                            api.setCsrf(null);
                            onSignedOut();
                          },
                          (e: unknown) => setError(toApiError(e)),
                        )
                      }
                    />
                  ) : (
                    <ConfirmButton
                      label="Revoke"
                      name={`Revoke session ${browserOf(s.user_agent)} from ${s.client_ip ?? "unknown address"}`}
                      message="That browser is signed out."
                      disabled={busy}
                      onConfirm={() =>
                        void run(async () => {
                          await api.revokeMySession(s.id);
                          return "Session revoked.";
                        })
                      }
                    />
                  )}
                </div>
              </li>
            ))}
          </ul>
          {load.data.some((s) => !s.current) ? (
            <div className="actions">
              <ConfirmButton
                label="Sign out other sessions"
                message="Every other browser and device is signed out. This one stays."
                disabled={busy}
                onConfirm={() =>
                  void run(async () => {
                    const n = await api.revokeOtherSessions();
                    return `${n} session${n === 1 ? "" : "s"} signed out.`;
                  })
                }
              />
            </div>
          ) : (
            <p className="muted small">No other active sessions.</p>
          )}
        </>
      ) : null}
      <InlineError error={error} />
    </Card>
  );
}
