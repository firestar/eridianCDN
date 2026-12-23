// First boot: owner creation, sign-in and the first-install wizard
// (internal/setup). Every wizard step is read back from the controller, so
// a reload or a second tab resumes exactly where setup stands; the
// invitation token is held in memory only and shown once. The wizard runs
// outside the console shell as one centred card with a five-segment bar
// (setupModel.ts maps the controller's steps onto the segments).

import { useCallback, useEffect, useId, useRef, useState, type FormEvent, type ReactNode, type Ref } from "react";
import { api, ApiError, fieldMatches, isApiError, mfaRequired } from "./api/client";
import {
  TOKEN_PLACEHOLDER,
  type NodeIdentity,
  type Session,
  type SetupCommand,
  type SetupLocation,
  type SetupMode,
  type SetupStepId,
  type SetupWizard,
  type ShareRole,
  type TeamInvitation,
} from "./api/types";
import "./accounts/accounts.css";
import { ErrorState, Loading } from "./components/States";
import { linkHandler, navigate } from "./router";
import { controllerChecks, currentSegment, ownerSegments, segmentsOf, stepHeadings, type Segment } from "./setupModel";
import { ChoiceCard, ChoiceGroup, ProgressSegments, ReviewDialog } from "./ui";

export function toApiError(e: unknown): ApiError {
  return isApiError(e) ? e : new ApiError("internal", e instanceof Error ? e.message : String(e), 0);
}

// ---- session gate ----

export type AuthState =
  | { kind: "loading" }
  | { kind: "error"; error: ApiError }
  | { kind: "needs-owner" }
  | { kind: "signed-out" }
  | { kind: "signed-in"; session: Session };

/** Resolves whether the console needs owner setup, sign-in, or is ready. */
export function useAuth() {
  const [state, setState] = useState<AuthState>({ kind: "loading" });
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    const ctl = new AbortController();
    (async () => {
      const st = await api.setupStatus(ctl.signal);
      if (!st.bootstrapped) return { kind: "needs-owner" } as const;
      const s = await api.session(ctl.signal);
      return s ? ({ kind: "signed-in", session: s } as const) : ({ kind: "signed-out" } as const);
    })().then(
      (next) => !ctl.signal.aborted && setState(next),
      (e: unknown) => !ctl.signal.aborted && setState({ kind: "error", error: toApiError(e) }),
    );
    return () => ctl.abort();
  }, [nonce]);
  const recheck = useCallback(() => setNonce((n) => n + 1), []);
  const signedIn = useCallback((session: Session) => setState({ kind: "signed-in", session }), []);
  return [state, signedIn, recheck] as const;
}

// ---- small controls ----

export function Field({
  label,
  hint,
  error,
  children,
}: {
  label: string;
  hint?: ReactNode;
  error?: string | undefined;
  children: (props: { id: string; "aria-describedby"?: string; "aria-invalid"?: boolean }) => ReactNode;
}) {
  const id = useId();
  const hintId = hint ? `${id}-hint` : undefined;
  const errId = error ? `${id}-err` : undefined;
  const describedBy = [hintId, errId].filter(Boolean).join(" ") || undefined;
  return (
    <div className="field">
      <label htmlFor={id}>{label}</label>
      {children({ id, ...(describedBy ? { "aria-describedby": describedBy } : {}), ...(error ? { "aria-invalid": true } : {}) })}
      {hint ? (
        <p id={hintId} className="field-hint">
          {hint}
        </p>
      ) : null}
      {error ? (
        <p id={errId} className="field-error">
          {error}
        </p>
      ) : null}
    </div>
  );
}

/**
 * Writes text to the clipboard. navigator.clipboard needs a secure
 * context (https or localhost); consoles opened over plain http on a LAN
 * fall back to a hidden textarea and execCommand. Focus returns to
 * restoreFocus.
 */
export async function copyText(text: string, restoreFocus?: HTMLElement | null): Promise<boolean> {
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    /* fall back below */
  }
  const ta = document.createElement("textarea");
  ta.value = text;
  ta.setAttribute("readonly", "");
  ta.setAttribute("aria-hidden", "true");
  ta.style.position = "fixed";
  ta.style.opacity = "0";
  document.body.appendChild(ta);
  ta.select();
  let ok = false;
  try {
    ok = document.execCommand("copy");
  } catch {
    ok = false;
  }
  ta.remove();
  restoreFocus?.focus();
  return ok;
}

/** Copies text; announces the result through a polite live region. */
export function CopyButton({ text, label }: { text: string; label: string }) {
  const [done, setDone] = useState<"" | "ok" | "fail">("");
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  useEffect(() => () => clearTimeout(timer.current), []);
  const copy = async (e: { currentTarget: HTMLButtonElement }) => {
    const button = e.currentTarget;
    setDone((await copyText(text, button)) ? "ok" : "fail");
    clearTimeout(timer.current);
    timer.current = setTimeout(() => setDone(""), 2500);
  };
  return (
    <>
      <button type="button" className="copy" onClick={copy} aria-label={`Copy ${label}`}>
        {done === "ok" ? "Copied" : "Copy"}
      </button>
      <span className="visually-hidden" role="status">
        {done === "ok" ? `${label} copied` : done === "fail" ? "Copy failed; select the text and copy it manually" : ""}
      </span>
    </>
  );
}

export function CommandBlock({ cmd }: { cmd: SetupCommand }) {
  return (
    <li className="cmd">
      <p className="cmd-title">{cmd.title}</p>
      <div className="cmd-row">
        <code className="cmd-text" tabIndex={0} aria-label={`${cmd.title}: ${cmd.command}`}>
          {cmd.command}
        </code>
        <CopyButton text={cmd.command} label={cmd.title} />
      </div>
    </li>
  );
}

export function InlineError({ error }: { error: ApiError | null }) {
  if (!error) return null;
  return (
    <p className="form-error" role="alert">
      {error.message}
      {error.code ? <code className="muted"> · {error.code}</code> : null}
    </p>
  );
}

/** The message of e when it is about field; a list element ("domains[0]") counts for its list ("domains"). */
export function fieldError(e: ApiError | null, field: string): string | undefined {
  return e && fieldMatches(e.field, field) ? e.message : undefined;
}

// ---- first boot screens ----

/** The Eridian mark and name, as in the console rail. */
function BrandMark() {
  return (
    <span className="brand">
      <svg width="28" height="28" viewBox="0 0 32 32" aria-hidden="true" focusable="false">
        <circle cx="16" cy="16" r="9.5" fill="none" stroke="#e0661a" strokeWidth="2.2" />
        <path d="M6.5 16h19" stroke="#e0661a" strokeWidth="2.2" strokeLinecap="round" />
        <circle cx="16" cy="6.5" r="2.6" fill="#ffb27a" />
        <circle cx="7.8" cy="21" r="2.2" fill="#6fb3e8" />
        <circle cx="24.2" cy="21" r="2.2" fill="#6fd39a" />
      </svg>
      Eridian
    </span>
  );
}

export function AuthScreen({ title, children, headingRef }: { title: string; children: ReactNode; headingRef?: Ref<HTMLHeadingElement> }) {
  return (
    <main id="main" className="setup-shell setup-shell-narrow">
      <div className="setup-top">
        <BrandMark />
      </div>
      <section className="setup-card" aria-labelledby="auth-title">
        <h1 id="auth-title" ref={headingRef} tabIndex={-1}>
          {title}
        </h1>
        {children}
      </section>
    </main>
  );
}

/** Segment bar with a label under each segment; the controller's step states drive it. */
function SetupProgress({ segments }: { segments: readonly Segment[] }) {
  const at = segments.findIndex((s) => s.state === "current");
  return (
    <div className="setup-progress">
      <ProgressSegments total={segments.length} done={at < 0 ? segments.length : at} label="Setup progress" />
      <ol className="setup-seg-labels" aria-label="Setup steps">
        {segments.map((s) => (
          <li key={s.id} className={`seg-${s.state}`} aria-current={s.state === "current" ? "step" : undefined}>
            {s.label}
            {s.state === "done" || s.state === "skipped" ? <span className="visually-hidden">, {s.state}</span> : null}
          </li>
        ))}
      </ol>
    </div>
  );
}

/** The wizard frame: brand row, one centred card with the progress bar, step count and title. */
function WizardFrame({
  segments,
  title,
  note,
  aside,
  headingRef,
  below,
  children,
}: {
  segments: readonly Segment[];
  title: string;
  /** One line above the card. */
  note?: ReactNode;
  /** Link at the right of the brand row. */
  aside?: ReactNode;
  headingRef?: Ref<HTMLHeadingElement>;
  /** Rendered under the card. */
  below?: ReactNode;
  children: ReactNode;
}) {
  const at = segments.findIndex((s) => s.state === "current");
  return (
    <main id="main" className="setup-shell">
      <div className="setup-top">
        <BrandMark />
        {aside}
      </div>
      {note ? <p className="muted setup-lead">{note}</p> : null}
      <section className="setup-card" aria-labelledby="setup-title">
        <SetupProgress segments={segments} />
        <div>
          <small className="muted">{at < 0 ? "All steps done" : `Step ${at + 1} of ${segments.length}`}</small>
          <h1 id="setup-title" ref={headingRef} tabIndex={-1}>
            {title}
          </h1>
        </div>
        {children}
      </section>
      {below}
    </main>
  );
}

export function OwnerSetup({ onSignedIn, onAlreadyDone }: { onSignedIn: (s: Session) => void; onAlreadyDone: () => void }) {
  const [form, setForm] = useState({ token: "", email: "", name: "", password: "", confirm: "" });
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const set = (k: keyof typeof form) => (e: { target: { value: string } }) => setForm({ ...form, [k]: e.target.value });
  const mismatch = form.confirm !== "" && form.confirm !== form.password;
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (mismatch) return;
    setBusy(true);
    setError(null);
    try {
      const s = await api.createOwner({
        bootstrap_token: form.token.trim(),
        email: form.email,
        display_name: form.name,
        password: form.password,
      });
      navigate("/setup", { replace: true });
      onSignedIn(s);
    } catch (err) {
      const ae = toApiError(err);
      if (ae.code === "conflict") onAlreadyDone();
      else setError(ae);
    } finally {
      setBusy(false);
    }
  };
  const tokenCmd = "sudo cat /var/lib/eridian/controller/bootstrap-token";
  return (
    <WizardFrame segments={ownerSegments()} title={stepHeadings.owner} note="First install · this runs once.">
      <p className="muted">
        The owner holds every permission and finishes setup next: naming the cluster, joining the first server and creating the first
        share.
      </p>
      <form onSubmit={submit} noValidate className="form">
        <Field
          label="Bootstrap token"
          error={fieldError(error, "bootstrap_token") ?? (error?.code === "permission_denied" ? error.message : undefined)}
          hint={
            <>
              Read it on the controller host. If the file is missing or expired the controller writes a new one within a minute.
              This command uses the default Linux data directory:
              <span className="cmd-row cmd-inline">
                <code>{tokenCmd}</code>
                <CopyButton text={tokenCmd} label="token command" />
              </span>
              With a custom <code>data_dir</code>, read <code>controller/bootstrap-token</code> inside that directory. The controller log
              shows the exact path as <code>token_file</code> each time it writes a new token.
            </>
          }
        >
          {(p) => (
            <input {...p} className="mono" value={form.token} onChange={set("token")} autoComplete="off" spellCheck={false} required />
          )}
        </Field>
        <Field label="Email (sign-in name)" error={fieldError(error, "email")}>
          {(p) => <input {...p} type="email" value={form.email} onChange={set("email")} autoComplete="username" required />}
        </Field>
        <Field label="Display name" error={fieldError(error, "display_name")}>
          {(p) => <input {...p} value={form.name} onChange={set("name")} autoComplete="name" required maxLength={100} />}
        </Field>
        <Field label="Password" hint="At least 12 characters." error={fieldError(error, "password")}>
          {(p) => (
            <input {...p} type="password" value={form.password} onChange={set("password")} autoComplete="new-password" required minLength={12} />
          )}
        </Field>
        <Field label="Confirm password" error={mismatch ? "Passwords do not match" : undefined}>
          {(p) => <input {...p} type="password" value={form.confirm} onChange={set("confirm")} autoComplete="new-password" required />}
        </Field>
        {error && !error.field && error.code !== "permission_denied" ? <InlineError error={error} /> : null}
        <button type="submit" className="primary" disabled={busy || mismatch}>
          {busy ? "Creating…" : "Create owner and continue"}
        </button>
      </form>
    </WizardFrame>
  );
}

export function SignIn({ onSignedIn }: { onSignedIn: (s: Session) => void }) {
  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  // Shown once the controller says this account needs a second factor.
  const [needCode, setNeedCode] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const codeRef = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (needCode) codeRef.current?.focus();
  }, [needCode]);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      onSignedIn(await api.login(email, password, needCode ? code.trim() : undefined));
    } catch (err) {
      if (mfaRequired(err) && !needCode) setNeedCode(true);
      else setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <AuthScreen title="Sign in">
      <form onSubmit={submit} className="form">
        <Field label="Email">
          {(p) => <input {...p} type="email" value={email} onChange={(e) => setEmail(e.target.value)} autoComplete="username" required />}
        </Field>
        <Field label="Password">
          {(p) => (
            <input {...p} type="password" value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="current-password" required />
          )}
        </Field>
        {needCode ? (
          <Field
            label="Authentication code"
            hint="Enter the 6-digit code from your authenticator app, or one of your recovery codes."
            error={fieldError(error, "mfa_code")}
          >
            {(p) => (
              <input
                {...p}
                ref={codeRef}
                className="mono"
                value={code}
                onChange={(e) => setCode(e.target.value)}
                autoComplete="one-time-code"
                spellCheck={false}
                required
                maxLength={64}
              />
            )}
          </Field>
        ) : null}
        {error && error.field !== "mfa_code" ? <InlineError error={error} /> : null}
        <button type="submit" className="primary" disabled={busy}>
          {busy ? "Signing in…" : needCode ? "Verify and sign in" : "Sign in"}
        </button>
      </form>
    </AuthScreen>
  );
}

/** Path of team invitation links: /invite#token=<token> (kept out of server logs). */
export const INVITE_PATH = "/invite";

const roleLabels = { owner: "Owner", operator: "Operator", viewer: "Viewer" } as const;

function inviteTokenFromHash(): string {
  return new URLSearchParams(window.location.hash.slice(1)).get("token") ?? "";
}

/** Accept a team invitation: shows the granted access, sets a password and signs in. */
export function AcceptInvite({ onSignedIn }: { onSignedIn: (s: Session) => void }) {
  const [token, setToken] = useState(inviteTokenFromHash);
  const [invite, setInvite] = useState<TeamInvitation | null>(null);
  const [form, setForm] = useState({ name: "", password: "", confirm: "" });
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const mismatch = form.confirm !== "" && form.confirm !== form.password;

  const look = useCallback(async (tok: string) => {
    setBusy(true);
    setError(null);
    try {
      const inv = await api.lookupInvitation(tok.trim());
      setInvite(inv);
      setForm((f) => ({ ...f, name: f.name || inv.display_name || "" }));
      // The token stays in memory only, not in history.
      window.history.replaceState(window.history.state, "", INVITE_PATH);
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  }, []);
  useEffect(() => {
    if (token) void look(token);
    // Only the token from the link is looked up automatically.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const accept = async (e: FormEvent) => {
    e.preventDefault();
    if (mismatch) return;
    setBusy(true);
    setError(null);
    try {
      const s = await api.acceptInvitation({ token: token.trim(), password: form.password, ...(form.name.trim() ? { display_name: form.name.trim() } : {}) });
      navigate("/overview", { replace: true });
      onSignedIn(s);
    } catch (err) {
      setError(toApiError(err));
    } finally {
      setBusy(false);
    }
  };

  if (!invite) {
    return (
      <AuthScreen title="Accept invitation">
        <form
          className="form"
          onSubmit={(e) => {
            e.preventDefault();
            void look(token);
          }}
        >
          <Field label="Invitation token" hint="Paste the token from the invitation link an owner sent you." error={fieldError(error, "token")}>
            {(p) => (
              <input {...p} className="mono" value={token} onChange={(e) => setToken(e.target.value)} autoComplete="off" spellCheck={false} required />
            )}
          </Field>
          {error && error.field !== "token" ? <InlineError error={error} /> : null}
          <button type="submit" className="primary" disabled={busy || !token.trim()}>
            {busy ? "Checking…" : "Continue"}
          </button>
          <a href="/" onClick={linkHandler("/")}>
            Back to sign in
          </a>
        </form>
      </AuthScreen>
    );
  }
  const scope =
    invite.role === "owner" || invite.scope !== "customers"
      ? "All infrastructure"
      : `${invite.customer_ids?.length ?? 0} selected customer${invite.customer_ids?.length === 1 ? "" : "s"}`;
  return (
    <AuthScreen title="Accept invitation">
      <dl className="kv">
        <div>
          <dt>Email (sign-in name)</dt>
          <dd>{invite.email}</dd>
        </div>
        <div>
          <dt>Role</dt>
          <dd>{roleLabels[invite.role]}</dd>
        </div>
        <div>
          <dt>Scope</dt>
          <dd>{scope}</dd>
        </div>
        <div>
          <dt>Expires</dt>
          <dd>{new Date(invite.expires_at).toLocaleString()}</dd>
        </div>
      </dl>
      <form onSubmit={accept} noValidate className="form">
        <Field label="Display name" error={fieldError(error, "display_name")}>
          {(p) => <input {...p} value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value })} autoComplete="name" maxLength={100} />}
        </Field>
        <Field label="Password" hint="At least 12 characters." error={fieldError(error, "password")}>
          {(p) => (
            <input
              {...p}
              type="password"
              value={form.password}
              onChange={(e) => setForm({ ...form, password: e.target.value })}
              autoComplete="new-password"
              required
              minLength={12}
            />
          )}
        </Field>
        <Field label="Confirm password" error={mismatch ? "Passwords do not match" : undefined}>
          {(p) => (
            <input {...p} type="password" value={form.confirm} onChange={(e) => setForm({ ...form, confirm: e.target.value })} autoComplete="new-password" required />
          )}
        </Field>
        {error && error.field !== "password" && error.field !== "display_name" ? <InlineError error={error} /> : null}
        <button type="submit" className="primary" disabled={busy || mismatch || form.password === ""}>
          {busy ? "Creating account…" : "Create account and sign in"}
        </button>
      </form>
    </AuthScreen>
  );
}

// ---- wizard ----

const lifetimes: [number, string][] = [
  [900, "15 minutes"],
  [3600, "1 hour"],
  [86400, "24 hours"],
  [604800, "7 days"],
];

const roles: [ShareRole, string][] = [
  ["read_write", "Read and write (sends and receives changes)"],
  ["receive_only", "Receive only"],
  ["send_only", "Send only"],
];

type Platform = "linux" | "windows";

function platformOf(n?: NodeIdentity): Platform {
  return n?.platform.os === "windows" ? "windows" : "linux";
}

interface Ctx {
  w: SetupWizard;
  owner: boolean;
  /** The signed-in member, shown as the administrator. */
  admin: string;
  run: <T>(fn: () => Promise<T>) => Promise<T | undefined>;
  busy: boolean;
  error: ApiError | null;
  setWizard: (w: SetupWizard) => void;
}

function ClusterStep({ c }: { c: Ctx }) {
  const [name, setName] = useState(c.w.cluster?.name ?? "");
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const w = await c.run(() => api.nameCluster(name.trim(), c.w.revision));
    if (w) c.setWizard(w);
  };
  return (
    <form onSubmit={submit} className="form">
      <div className="setup-grid">
        <Field label="Cluster name" hint="1–64 characters. Shown in the console and in audit history; you can rename it later." error={fieldError(c.error, "name")}>
          {(p) => <input {...p} value={name} onChange={(e) => setName(e.target.value)} maxLength={64} required />}
        </Field>
        <div className="field">
          <span className="label-like">Administrator</span>
          <p className="setup-static">{c.admin}</p>
          <p className="field-hint">The owner account created in the previous step.</p>
        </div>
      </div>
      <section className="setup-checks" aria-labelledby="setup-checks-h">
        <h2 id="setup-checks-h">Controller checks</h2>
        <ul>
          {controllerChecks(c.w).map((k) => (
            <li key={k.label} className={k.ok ? "ok" : "attention"}>
              <span aria-hidden="true">{k.ok ? "✓" : "!"}</span>
              <span>
                {k.label}
                {k.ok ? null : <span className="visually-hidden"> (needs attention)</span>}
                {k.note ? <small>{k.note}</small> : null}
              </span>
            </li>
          ))}
        </ul>
      </section>
      <button type="submit" className="primary" disabled={c.busy || !c.owner || name.trim() === ""}>
        Continue
      </button>
    </form>
  );
}

function JoinStep({ c, token, onToken }: { c: Ctx; token: { token: string; commands: SetupCommand[] } | null; onToken: (t: { token: string; commands: SetupCommand[] } | null) => void }) {
  const { w } = c;
  const [mode, setMode] = useState<SetupMode>(w.cluster?.setup.mode ?? (w.local_node.available ? "single_host" : "invitation"));
  // Card PD4: a server on the controller's LAN gets an invitation; one
  // elsewhere is installed with a control listener and the controller
  // dials it (no controller URL, no node listener needed).
  const [where, setWhere] = useState<SetupLocation>(w.cluster?.setup.reach_enrollment_id ? "elsewhere" : "lan");
  const [ttl, setTtl] = useState(3600);
  const [name, setName] = useState("");
  const [platform, setPlatform] = useState<Platform>("linux");
  const [ctlUrl, setCtlUrl] = useState(w.controller_url ?? "");
  const [away, setAway] = useState({ address: "", host_key: "", public: true });
  const revoked = w.node && !["pending", "approved"].includes(w.node.membership) ? w.node : undefined;
  const elsewhere = mode === "invitation" && where === "elsewhere";
  const addrOK = /^(\[[0-9a-fA-F:.]+\]|[A-Za-z0-9.-]+):([0-9]{1,5})$/.test(away.address.trim());
  const keyOK = !away.host_key.trim() || /^sha256:[0-9a-f]{64}$/i.test(away.host_key.trim());

  const start = async () => {
    const req =
      mode === "single_host"
        ? { mode, ...(name.trim() ? { name: name.trim() } : {}) }
        : elsewhere
          ? {
              mode,
              location: "elsewhere" as const,
              address: away.address.trim(),
              public: away.public,
              ...(away.host_key.trim() ? { host_key: away.host_key.trim().toLowerCase() } : {}),
              ...(name.trim() ? { name: name.trim() } : {}),
            }
          : { mode, expires_in: ttl };
    const res = await c.run(() => api.joinFirstServer(req, w.revision));
    if (!res) return;
    onToken(res.token ? { token: res.token, commands: res.commands ?? [] } : null);
    c.setWizard(res.wizard);
  };
  const withUrl = (cmd: string) => (w.controller_url && ctlUrl && ctlUrl !== w.controller_url ? cmd.split(w.controller_url).join(ctlUrl) : cmd);
  const inv = w.invitation;
  const reach = w.reach_enrollment;
  const waiting = inv && inv.state === "active" && w.cluster?.setup.mode === "invitation";
  const dialing = reach && reach.state === "dialing" && !w.node;
  const awayCommands = w.commands.filter((x) => x.purpose === "enroll" && x.location === "elsewhere" && x.platform === platform);

  return (
    <div className="stack">
      {!w.node_listener ? (
        <p className="notice notice-bad" role="alert">
          <strong>No node listener.</strong> Servers on the controller's network connect to it, so set it (for example{" "}
          <code>0.0.0.0:7404</code>) in{" "}
          <a href="/settings/listen" onClick={linkHandler("/settings/listen")}>
            Settings › Listen addresses
          </a>{" "}
          (applies without a restart). A server elsewhere needs none: the controller dials it. You can also finish setup without servers.
        </p>
      ) : null}
      {revoked ? (
        <p className="notice" role="status">
          Server {revoked.name} ({revoked.id}) was {revoked.membership}. Join a server again.
        </p>
      ) : null}
      {!token ? (
        <ChoiceGroup label="How does the first server join?" columns={2}>
          <ChoiceCard
            eyebrow="This host"
            title="Single-host setup"
            description={
              w.local_node.available
                ? "The agent running in this controller process enrolls now. The invitation never leaves the controller."
                : `Unavailable: ${w.local_node.reason ?? "no agent in this process"}.`
            }
            selected={mode === "single_host"}
            disabled={!w.local_node.available}
            onSelect={() => setMode("single_host")}
          />
          <ChoiceCard
            eyebrow="Install"
            title="Another server"
            description="Install Eridian on another server. On the controller's network it joins with an invitation; elsewhere the controller dials it."
            selected={mode === "invitation"}
            onSelect={() => setMode("invitation")}
          />
        </ChoiceGroup>
      ) : null}
      {!token && mode === "single_host" ? (
        <Field label="Server name (optional)" hint="Defaults to this host's name.">
          {(p) => <input {...p} value={name} onChange={(e) => setName(e.target.value)} maxLength={128} />}
        </Field>
      ) : null}
      {!token && mode === "invitation" ? (
        <Field
          label="Where is the server?"
          hint={
            where === "lan"
              ? "On the controller's network: the server connects to the controller with a one-use invitation."
              : "Anywhere else (a cloud, another site): the server runs a control listener and the controller connects to it. It is never given the controller's address."
          }
        >
          {(p) => (
            <select {...p} value={where} onChange={(e) => setWhere(e.target.value as SetupLocation)}>
              <option value="lan">On the controller's network (LAN)</option>
              <option value="elsewhere">Elsewhere (cloud, another site)</option>
            </select>
          )}
        </Field>
      ) : null}
      {!token && mode === "invitation" && !elsewhere ? (
        <Field label="Invitation lifetime">
          {(p) => (
            <select {...p} value={ttl} onChange={(e) => setTtl(Number(e.target.value))}>
              {lifetimes.map(([v, l]) => (
                <option key={v} value={v}>
                  {l}
                </option>
              ))}
            </select>
          )}
        </Field>
      ) : null}
      {!token && elsewhere ? (
        <div className="stack">
          <Field label="Server platform">
            {(p) => (
              <select {...p} value={platform} onChange={(e) => setPlatform(e.target.value as Platform)}>
                <option value="linux">Linux (.deb / .rpm)</option>
                <option value="windows">Windows (MSI, PowerShell as Administrator)</option>
              </select>
            )}
          </Field>
          <ol className="cmds" aria-label="Install commands for a server elsewhere">
            {awayCommands.map((x) => (
              <CommandBlock key={x.id} cmd={x} />
            ))}
          </ol>
          <p className="field-hint">Let the controller reach port 7405 on the server. The controller itself needs no inbound port.</p>
          <Field
            label="Server address and control port"
            hint="host:port the controller dials, e.g. 203.0.113.9:7405."
            error={away.address && !addrOK ? "Use host:port, for example 203.0.113.9:7405." : undefined}
          >
            {(p) => <input {...p} className="mono" value={away.address} placeholder="203.0.113.9:7405" spellCheck={false} onChange={(e) => setAway({ ...away, address: e.target.value })} />}
          </Field>
          <Field label="Server key (recommended)" hint="From the identity command above. Only that key can enroll." error={keyOK ? undefined : "Use sha256:<64 hex>."}>
            {(p) => <input {...p} className="mono" value={away.host_key} placeholder="sha256:…" spellCheck={false} onChange={(e) => setAway({ ...away, host_key: e.target.value })} />}
          </Field>
          <Field label="Server name (optional)">{(p) => <input {...p} value={name} onChange={(e) => setName(e.target.value)} maxLength={128} />}</Field>
          <label className="inline-check">
            <input type="checkbox" checked={away.public} onChange={(e) => setAway({ ...away, public: e.target.checked })} /> The address is public (reached over the internet)
          </label>
        </div>
      ) : null}
      {inv && !token && mode === "invitation" && !elsewhere && w.cluster?.setup.mode === "invitation" ? (
        <p className="notice" role="status">
          Invitation {inv.id} is <strong>{inv.state}</strong>
          {inv.state === "active" ? ` until ${new Date(inv.expires_at).toLocaleString()}` : ""}. Its token is shown only once; if you no
          longer have it, issue a new invitation (the old one is revoked).
        </p>
      ) : null}
      {!token ? (
        <div className="actions">
          <button
            type="button"
            className="primary"
            disabled={
              c.busy ||
              !c.owner ||
              (mode === "single_host" && (!w.node_listener || !w.local_node.available)) ||
              (mode === "invitation" && !elsewhere && !w.node_listener) ||
              (elsewhere && (!addrOK || !keyOK))
            }
            onClick={start}
          >
            {mode === "single_host" ? "Enroll this host" : elsewhere ? (dialing ? "Dial again" : "Dial and enroll") : inv ? "Issue a new invitation" : "Create invitation"}
          </button>
        </div>
      ) : (
        <div className="stack">
          <Field label="Invitation token" hint="Single use. Shown once; copy it now.">
            {(p) => (
              <div className="cmd-row">
                <input {...p} className="mono" readOnly value={token.token} onFocus={(e) => e.currentTarget.select()} />
                <CopyButton text={token.token} label="invitation token" />
              </div>
            )}
          </Field>
          <Field label="Controller address servers connect to" hint="The controller's node listener as the new server on its network reaches it.">
            {(p) => <input {...p} className="mono" value={ctlUrl} onChange={(e) => setCtlUrl(e.target.value)} spellCheck={false} />}
          </Field>
          <Field label="Server platform">
            {(p) => (
              <select {...p} value={platform} onChange={(e) => setPlatform(e.target.value as Platform)}>
                <option value="linux">Linux (.deb / .rpm)</option>
                <option value="windows">Windows (MSI, PowerShell as Administrator)</option>
              </select>
            )}
          </Field>
          <ol className="cmds" aria-label="Enrollment commands">
            {token.commands
              .filter((x) => x.platform === platform && x.location !== "elsewhere")
              .map((x) => (
                <CommandBlock key={x.id} cmd={{ ...x, command: withUrl(x.command) }} />
              ))}
          </ol>
          <div className="actions">
            <button type="button" disabled={c.busy} onClick={() => onToken(null)}>
              Show invitation options
            </button>
          </div>
        </div>
      )}
      {waiting ? (
        <p className="waiting" role="status">
          <span className="spinner" aria-hidden="true" /> Waiting for the server to enroll. This page updates by itself.
        </p>
      ) : null}
      {dialing ? (
        <p className="waiting" role="status">
          <span className="spinner" aria-hidden="true" /> The controller dials <span className="mono">{reach.address}</span>
          {reach.dial.last_error ? ` (last attempt: ${reach.dial.last_error})` : ""}. This page updates by itself once the server enrolled.
        </p>
      ) : reach && !w.node && reach.state !== "enrolled" ? (
        <p className="notice" role="status">
          Dialing {reach.address} {reach.state}. Check the server and dial again.
        </p>
      ) : null}
    </div>
  );
}

function ApproveStep({ c }: { c: Ctx }) {
  const n = c.w.node!;
  const local = c.w.cluster?.setup.mode === "single_host";
  const [fp, setFp] = useState("");
  const norm = (s: string) => s.trim().toLowerCase().replace(/^sha256:/, "");
  const matches = fp !== "" && norm(fp) === norm(n.fingerprint);
  const approve = async (e: FormEvent) => {
    e.preventDefault();
    const done = await c.run(() => api.approveNode(n.id, n.revision, n.fingerprint));
    if (done) c.setWizard(await api.wizard());
  };
  const [revoking, setRevoking] = useState(false);
  const revoke = () => setRevoking(true);
  const confirmRevoke = async () => {
    const done = await c.run(() => api.revokeNode(n.id, n.revision));
    setRevoking(false);
    if (done) c.setWizard(await api.wizard());
  };
  const idCmd = c.w.commands.find((x) => x.id === `${platformOf(n)}-identity`);
  return (
    <form onSubmit={approve} className="stack">
      {revoking ? (
        <ReviewDialog
          open
          danger
          title={`Revoke ${n.name}`}
          changes={[{ label: "Server", before: "Awaiting approval", after: "Revoked" }]}
          impact="Its identity can never enroll again. You then join a server again from the previous step."
          confirmLabel="Revoke and start over"
          busy={c.busy}
          onConfirm={() => void confirmRevoke()}
          onClose={() => setRevoking(false)}
        />
      ) : null}
      <dl className="kv">
        <div>
          <dt>Server</dt>
          <dd>
            {n.name} <span className="muted">({n.hostname})</span>
          </dd>
        </div>
        <div>
          <dt>Node ID</dt>
          <dd>
            <code>{n.id}</code>
          </dd>
        </div>
        <div>
          <dt>Platform</dt>
          <dd>
            {n.platform.os}/{n.platform.arch} · {n.roles.join(", ")} · {n.version}
          </dd>
        </div>
        <div>
          <dt>Fingerprint</dt>
          <dd>
            <code className="fp">{n.fingerprint}</code>
          </dd>
        </div>
      </dl>
      <p className="muted">
        Approve only if this fingerprint equals the one the server printed{local ? " (it runs in this controller process)" : " when it enrolled"}.
        Delivery stays held after approval; nothing is served until you release it.
      </p>
      {idCmd ? (
        <ol className="cmds" aria-label="Fingerprint command">
          <CommandBlock cmd={idCmd} />
        </ol>
      ) : null}
      <Field
        label="Fingerprint printed on the server"
        hint={local ? "Paste the output of the command above, or fill it from this host." : "Paste the fingerprint from `eridian enroll` or `eridian identity`."}
        error={fp !== "" && !matches ? "Does not match the enrolled key. Do not approve; revoke it and investigate." : undefined}
      >
        {(p) => <input {...p} className="mono" value={fp} onChange={(e) => setFp(e.target.value)} spellCheck={false} autoComplete="off" />}
      </Field>
      <div className="actions">
        {local ? (
          <button type="button" onClick={() => setFp(n.fingerprint)} disabled={c.busy}>
            Fill from this host
          </button>
        ) : null}
        <button type="submit" className="primary" disabled={c.busy || !c.owner || !matches}>
          Approve server
        </button>
        <button type="button" className="danger" disabled={c.busy || !c.owner} onClick={revoke}>
          Revoke and start over
        </button>
      </div>
      {matches ? (
        <p className="ok-line" role="status">
          Fingerprints match.
        </p>
      ) : null}
    </form>
  );
}

function ShareStep({ c }: { c: Ctx }) {
  const { w } = c;
  const windows = w.node?.platform.os === "windows";
  const [name, setName] = useState(w.share?.name ?? "files");
  const [path, setPath] = useState(w.member?.path ?? (windows ? "D:\\Eridian\\files" : "/srv/eridian/files"));
  const [role, setRole] = useState<ShareRole>(w.member?.role ?? "read_write");
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const res = await c.run(() => api.createFirstShare({ name: name.trim(), path: path.trim(), role }, w.revision));
    if (res) c.setWizard(res);
    else c.setWizard(await api.wizard());
  };
  return (
    <form onSubmit={submit} className="stack">
      <p className="muted">
        A share is a folder Eridian keeps in sync between servers. This only replicates: nothing is published until you create a
        service under Delivery.
      </p>
      <Field label="Share name" hint="Starts with a letter; letters, digits, '_' or '-'." error={fieldError(c.error, "name")}>
        {(p) => <input {...p} value={name} onChange={(e) => setName(e.target.value)} maxLength={64} pattern="[A-Za-z][A-Za-z0-9_\-]{0,63}" required />}
      </Field>
      <Field
        label={`Folder on ${w.node?.name ?? "the server"}`}
        hint={
          windows
            ? "Absolute path, e.g. D:\\Eridian\\files. Created if its parent exists."
            : "Absolute path. The Linux service may write only below /srv/eridian unless you add a ReadWritePaths drop-in. Created if its parent exists."
        }
        error={fieldError(c.error, "path")}
      >
        {(p) => <input {...p} className="mono" value={path} onChange={(e) => setPath(e.target.value)} spellCheck={false} required />}
      </Field>
      <Field label="Role on this server">
        {(p) => (
          <select {...p} value={role} onChange={(e) => setRole(e.target.value as ShareRole)}>
            {roles.map(([v, l]) => (
              <option key={v} value={v}>
                {l}
              </option>
            ))}
          </select>
        )}
      </Field>
      <div className="actions">
        <button type="submit" className="primary" disabled={c.busy || !c.owner}>
          {w.share ? "Save share" : "Create share"}
        </button>
      </div>
    </form>
  );
}

function MemberStatus({ w }: { w: SetupWizard }) {
  const m = w.member;
  if (!m) return null;
  const st = m.status?.state ?? "pending";
  const text =
    st === "active"
      ? "The server accepted the folder and is indexing it."
      : st === "rejected" || st === "unavailable"
        ? `The server ${st === "rejected" ? "rejected" : "cannot reach"} the folder: ${m.status?.message ?? "no reason given"}. Choose another folder.`
        : "Waiting for the server to accept the folder…";
  return (
    <p className={`notice${st === "rejected" || st === "unavailable" ? " notice-bad" : ""}`} role="status">
      <strong>
        {w.share?.name} at <code>{m.path}</code>:
      </strong>{" "}
      {text}
    </p>
  );
}

/** Not part of the wizard: the controller has no setup step for them yet. */
const afterSetup = [
  { to: "/delivery#services", title: "Publish your first route", text: "Create a service under Delivery to serve a share on your domain. Setup publishes nothing." },
  { to: "/accounts#cloud", title: "Connect a cloud account", text: "Only needed to provision cloud servers." },
  { to: "/accounts#team", title: "Invite your team", text: "Add operators and viewers, limited to customers where needed." },
  { to: "/me#mfa", title: "Turn on MFA for your account", text: "The owner holds every permission." },
];

function AfterSetup({ links }: { links: boolean }) {
  return (
    <section className="setup-after" aria-labelledby="setup-after-h">
      <h2 id="setup-after-h">
        After setup <span className="muted">· optional</span>
      </h2>
      <ul>
        {afterSetup.map((a) => (
          <li key={a.to}>
            {links ? (
              <a href={a.to} onClick={linkHandler(a.to)}>
                {a.title}
              </a>
            ) : (
              <b>{a.title}</b>
            )}
            <span>{a.text}</span>
          </li>
        ))}
      </ul>
    </section>
  );
}

function FinishStep({ c }: { c: Ctx }) {
  const finish = async () => {
    const w = await c.run(() => api.completeSetup(false, c.w.revision));
    if (w) c.setWizard(w);
  };
  return (
    <div className="stack">
      <Summary w={c.w} />
      <MemberStatus w={c.w} />
      <p className="muted">Finishing closes this wizard for good; manage servers, shares and delivery from the console afterwards.</p>
      <AfterSetup links={false} />
      <div className="actions">
        <button type="button" className="primary" disabled={c.busy || !c.owner} onClick={finish}>
          Finish setup
        </button>
      </div>
    </div>
  );
}

function Summary({ w }: { w: SetupWizard }) {
  const skipped = !!w.cluster?.setup.skipped_servers;
  const rows: { k: string; v: string; d?: string }[] = [
    { k: "Cluster", v: w.cluster?.name ?? "—" },
    w.node
      ? { k: "Server", v: w.node.name, d: `${w.node.membership} · delivery ${w.node.delivery} · ${w.node.platform.os}/${w.node.platform.arch}` }
      : { k: "Server", v: skipped ? "Skipped" : "—", ...(skipped ? { d: "Add servers later under Servers." } : {}) },
    w.share && w.member ? { k: "Share", v: w.share.name, d: w.member.path } : { k: "Share", v: skipped ? "Skipped" : "—" },
  ];
  return (
    <dl className="setup-summary">
      {rows.map((r) => (
        <div key={r.k}>
          <dt>{r.k}</dt>
          <dd>
            <b>{r.v}</b>
            {r.d ? <span>{r.d}</span> : null}
          </dd>
        </div>
      ))}
    </dl>
  );
}

function CommandsPanel({ w, node }: { w: SetupWizard; node?: NodeIdentity }) {
  const [platform, setPlatform] = useState<Platform>(platformOf(node));
  const list = w.commands.filter((x) => x.purpose !== "enroll" && (x.platform === platform || x.platform === "any"));
  return (
    <details className="setup-commands">
      <summary>
        <h2 id="area-commands">Validation and recovery commands</h2>
      </summary>
      <Field label="Platform">
        {(p) => (
          <select {...p} value={platform} onChange={(e) => setPlatform(e.target.value as Platform)}>
            <option value="linux">Linux</option>
            <option value="windows">Windows</option>
          </select>
        )}
      </Field>
      <ol className="cmds" aria-label="Validation and recovery commands">
        {list.map((x) => (
          <CommandBlock key={x.id} cmd={x} />
        ))}
      </ol>
      {list.some((x) => x.command.includes(TOKEN_PLACEHOLDER)) ? (
        <p className="muted">
          Replace <code>{TOKEN_PLACEHOLDER}</code> with a new invitation token.
        </p>
      ) : null}
    </details>
  );
}

export function SetupPage({
  session,
  onWizard,
  onSignedOut,
}: {
  session: Session;
  /** Ignored: the wizard runs outside the shell and focuses its own heading. */
  headingRef?: Ref<HTMLHeadingElement>;
  onWizard?: (w: SetupWizard) => void;
  onSignedOut: () => void;
}) {
  const [w, setW] = useState<SetupWizard | null>(null);
  const [loadErr, setLoadErr] = useState<ApiError | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  const [token, setToken] = useState<{ token: string; commands: SetupCommand[] } | null>(null);
  const [announce, setAnnounce] = useState("");
  const [skipping, setSkipping] = useState(false);
  const owner = session.user.role === "owner";
  const lastStep = useRef<SetupStepId | null>(null);
  const stepHeading = useRef<HTMLHeadingElement>(null);

  useEffect(() => {
    document.title = "Setup · Eridian";
  }, []);

  const setWizard = useCallback(
    (next: SetupWizard) => {
      setW(next);
      onWizard?.(next);
    },
    [onWizard],
  );

  const load = useCallback(
    async (signal?: AbortSignal) => {
      try {
        const next = await api.wizard(signal);
        setLoadErr(null);
        setWizard(next);
      } catch (e) {
        const ae = toApiError(e);
        if (ae.code === "canceled") return;
        if (ae.code === "unauthenticated") onSignedOut();
        else setLoadErr(ae);
      }
    },
    [setWizard, onSignedOut],
  );

  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);

  // Poll while the controller, not the owner, has to move: a server
  // enrolling, or a node reporting on its new folder.
  const pending =
    !!w &&
    !w.completed &&
    ((w.current === "join" && w.invitation?.state === "active" && w.cluster?.setup.mode === "invitation") ||
      // Card PD4: the controller dials a server elsewhere.
      (w.current === "join" && w.reach_enrollment?.state === "dialing") ||
      (w.current !== "share" && !!w.member && (w.member.status?.state ?? "pending") === "pending"));
  useEffect(() => {
    if (!pending) return;
    const t = setInterval(() => void load(), 3000);
    return () => clearInterval(t);
  }, [pending, load]);

  // Move focus to the new step's heading when the step changes.
  useEffect(() => {
    if (!w) return;
    if (lastStep.current && lastStep.current !== w.current) {
      stepHeading.current?.focus();
      window.scrollTo(0, 0);
      setAnnounce(w.completed ? "Setup complete" : `Step ${currentSegment(w) + 1}: ${stepHeadings[w.current]}`);
    }
    lastStep.current = w.current;
    if (w.current !== "join") setToken(null);
  }, [w]);

  const run = useCallback(
    async <T,>(fn: () => Promise<T>): Promise<T | undefined> => {
      setBusy(true);
      setError(null);
      try {
        return await fn();
      } catch (e) {
        const ae = toApiError(e);
        if (ae.code === "unauthenticated") onSignedOut();
        setError(ae);
        // Someone else moved setup on (another tab, or it finished):
        // show the current state instead of a stale form.
        if (ae.code === "revision_mismatch" || ae.code === "failed_precondition" || ae.code === "invalid_argument") void load();
        return undefined;
      } finally {
        setBusy(false);
      }
    },
    [load, onSignedOut],
  );

  const skip = async () => {
    const next = await run(() => api.completeSetup(true, w!.revision));
    setSkipping(false);
    if (next) setWizard(next);
  };

  const admin = `${session.user.display_name || session.user.email} · ${session.user.email}`;
  const c: Ctx | null = w ? { w, owner, admin, run, busy, error, setWizard } : null;
  const consoleLink = (
    <a href="/overview" onClick={linkHandler("/overview")}>
      Open console
    </a>
  );
  const live = (
    <div className="visually-hidden" aria-live="polite" aria-atomic="true">
      {announce}
    </div>
  );

  if (!w || !c) {
    return (
      <AuthScreen title="Set up Eridian" headingRef={stepHeading}>
        {loadErr ? <ErrorState error={loadErr} onRetry={() => void load()} /> : <Loading label="Loading setup" />}
        {loadErr ? consoleLink : null}
      </AuthScreen>
    );
  }

  return (
    <>
      <WizardFrame
        segments={segmentsOf(w)}
        title={w.completed ? "Setup is complete" : stepHeadings[w.current]}
        note={w.completed ? null : "First install · every step is saved, so you can leave and come back."}
        aside={consoleLink}
        headingRef={stepHeading}
        below={<CommandsPanel w={w} {...(w.node ? { node: w.node } : {})} />}
      >
        {!owner && !w.completed ? (
          <p className="notice" role="status">
            Only an owner can run setup. You can follow its progress here.
          </p>
        ) : null}
        {w.completed ? (
          <div className="stack">
            <Summary w={w} />
            <MemberStatus w={w} />
            <p className="muted">
              Finished {w.cluster?.setup.completed_at ? new Date(w.cluster.setup.completed_at).toLocaleString() : ""}. This wizard cannot run again;
              manage the cluster from the console.
            </p>
            <AfterSetup links />
            <div className="actions">
              <a className="button" href="/servers" onClick={linkHandler("/servers")}>
                Servers
              </a>
              <a className="button primary" href="/overview" onClick={linkHandler("/overview")}>
                Go to Overview
              </a>
            </div>
          </div>
        ) : (
          <>
            {w.current === "cluster" ? <ClusterStep c={c} /> : null}
            {w.current === "join" ? <JoinStep c={c} token={token} onToken={setToken} /> : null}
            {w.current === "approve" && w.node ? <ApproveStep c={c} /> : null}
            {w.current === "share" ? (
              <>
                <MemberStatus w={w} />
                <ShareStep c={c} />
              </>
            ) : null}
            {w.current === "finish" ? <FinishStep c={c} /> : null}
            <InlineError error={error && !error.field ? error : null} />
            {owner && w.cluster && ["join", "approve", "share"].includes(w.current) ? (
              <p className="skip">
                <button type="button" className="link" disabled={busy} onClick={() => setSkipping(true)}>
                  Finish without a server
                </button>
              </p>
            ) : null}
          </>
        )}
      </WizardFrame>
      {skipping ? (
        <ReviewDialog
          open
          title="Finish without a server"
          changes={[
            { label: "First server", after: "Skipped" },
            { label: "First share", after: "Skipped" },
          ]}
          impact="Setup closes now and cannot run again. Add servers later under Servers and shares under Shares."
          confirmLabel="Finish setup"
          busy={busy}
          onConfirm={() => void skip()}
          onClose={() => setSkipping(false)}
        />
      ) : null}
      {live}
    </>
  );
}
