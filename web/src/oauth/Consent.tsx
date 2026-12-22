// OAuth consent page for remote MCP clients (card MCP5). The controller's
// authorization endpoint is this console route: the signed-in user sees
// which client asks, where the answer is sent and which permissions it
// gets, then approves or denies. The browser is only ever sent to a
// redirect URI the controller verified for the client.

import { useEffect, useMemo, useRef, useState } from "react";
import { api, type ApiError } from "../api/client";
import { linkHandler } from "../router";
import type { Session } from "../api/types";
import { permissionLabel } from "../accounts/model";
import { Badge } from "../accounts/ui";
import { Loading } from "../components/States";
import { useApi } from "../hooks";
import { AuthScreen, InlineError, toApiError } from "../setup";
import { SHARE_CONTENT_READ } from "../accounts/credentials";
import { approvedScopes, checkAuthorization, decideAuthorization, preselectedScopes, requestFromQuery } from "./api";
interface McpStatus {
  enabled: boolean;
  dynamic_registration: boolean;
  clients: number;
  allowed_origins: string[];
  access_token_ttl_seconds: number;
  refresh_token_ttl_seconds: number;
  can_edit: boolean;
}

const hours = (s: number) => (s % 3600 === 0 ? `${s / 3600} h` : `${Math.round(s / 60)} min`);

/** The live remote MCP settings (card ST2) with a link to change them for
 * users who may; turning MCP on needs no restart. */
function McpState({ off }: { off?: boolean }) {
  const [st, setSt] = useState<McpStatus | null>(null);
  useEffect(() => {
    const ctl = new AbortController();
    api
      .get<McpStatus>("/api/v1/oauth/mcp-status", { signal: ctl.signal })
      .then((v) => !ctl.signal.aborted && setSt(v))
      .catch(() => undefined);
    return () => ctl.abort();
  }, []);
  if (!st) return null;
  const link = st.can_edit ? (
    <a href="/settings/mcp" onClick={linkHandler("/settings/mcp")}>
      {off ? "Turn it on in Settings › Remote MCP" : "Change in Settings › Remote MCP"}
    </a>
  ) : null;
  if (off || !st.enabled) {
    return <p className="small">{st.can_edit ? <>As an administrator you can {link} (applies at once, no restart).</> : "Ask an administrator to turn on remote MCP in Settings."}</p>;
  }
  return (
    <details className="consent-mcp-state small">
      <summary>Remote MCP settings on this controller</summary>
      <dl className="consent-facts">
        <dt>Client registration</dt>
        <dd>{st.dynamic_registration ? "Any client may register itself" : "Only pre-registered clients"} ({st.clients} pre-registered)</dd>
        <dt>Access token lifetime</dt>
        <dd>{hours(st.access_token_ttl_seconds)}</dd>
        <dt>Idle authorization lifetime</dt>
        <dd>{hours(st.refresh_token_ttl_seconds)}</dd>
        <dt>Extra browser origins</dt>
        <dd>{st.allowed_origins.length ? st.allowed_origins.join(", ") : "none"}</dd>
      </dl>
      {link ? <p>{link}</p> : null}
    </details>
  );
}


export function Consent({ session, search }: { session: Session; search: string }) {
  const req = useMemo(() => requestFromQuery(search), [search]);
  const [load, reload] = useApi((signal) => checkAuthorization(req, signal), [req]);
  const [checked, setChecked] = useState<Set<string>>(new Set());
  const [busy, setBusy] = useState<"approve" | "deny" | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [leaving, setLeaving] = useState("");
  const heading = useRef<HTMLHeadingElement>(null);

  useEffect(() => {
    document.title = "Authorize MCP client · Eridian";
    heading.current?.focus();
  }, []);
  useEffect(() => {
    if (load.state === "ready") setChecked(new Set(preselectedScopes(load.data.scopes)));
  }, [load]);

  const go = (to: string, host: string) => {
    setLeaving(host);
    window.location.assign(to);
  };
  const decide = async (approve: boolean) => {
    if (load.state !== "ready") return;
    setBusy(approve ? "approve" : "deny");
    setError(null);
    try {
      go(await decideAuthorization(req, approve, approvedScopes(load.data.scopes, checked)), load.data.client.redirect_host);
    } catch (e) {
      setError(toApiError(e));
      setBusy(null);
    }
  };

  if (leaving) {
    return (
      <AuthScreen title="Returning to the client" headingRef={heading}>
        <p role="status">
          Sending your answer to <strong>{leaving}</strong>. You can close this tab once the client confirms.
        </p>
      </AuthScreen>
    );
  }
  if (load.state === "loading") {
    return (
      <AuthScreen title="Authorize MCP client" headingRef={heading}>
        <Loading label="Checking the authorization request" />
      </AuthScreen>
    );
  }
  if (load.state === "error") {
    const disabled = load.error.code === "not_found" && load.error.field !== "client_id";
    return (
      <AuthScreen title="Cannot authorize this client" headingRef={heading}>
        <p className="notice notice-bad" role="alert">
          {disabled ? "Remote MCP is turned off on this controller." : load.error.message}
        </p>
        {disabled ? <McpState off /> : null}
        <p className="muted small">Nothing was sent to the client. Start the connection again from the client, or ask the operator.</p>
        <div className="actions">
          <button type="button" onClick={reload}>
            Try again
          </button>
          <a className="button" href="/overview">
            Go to the console
          </a>
        </div>
      </AuthScreen>
    );
  }

  const p = load.data;
  const c = p.client;
  if (p.error_redirect) {
    return (
      <AuthScreen title="Invalid authorization request" headingRef={heading}>
        <p className="notice notice-bad" role="alert">
          {c.name} sent a request this controller cannot accept: {p.error_message}
        </p>
        <div className="actions">
          <button type="button" className="primary" onClick={() => go(p.error_redirect!, c.redirect_host)}>
            Return to {c.name}
          </button>
        </div>
      </AuthScreen>
    );
  }
  const grant = approvedScopes(p.scopes, checked);
  const writes = grant.filter((s) => !s.endsWith(".read"));
  const toggle = (name: string, on: boolean) =>
    setChecked((cur) => {
      const next = new Set(cur);
      if (on) next.add(name);
      else next.delete(name);
      return next;
    });

  return (
    <AuthScreen title="Authorize MCP client" headingRef={heading}>
      <p>
        <strong>{c.name}</strong>{" "}
        <Badge tone={c.kind === "configured" ? "good" : "warn"}>{c.kind === "configured" ? "configured by your operator" : "self-registered"}</Badge>{" "}
        wants to use Eridian as <strong>{session.user.email}</strong> through the MCP endpoint.
      </p>
      <dl className="consent-facts">
        <dt>Answer goes to</dt>
        <dd>
          <code>{c.redirect_host}</code>
          {c.loopback ? <span className="muted small"> — a program on this computer</span> : null}
        </dd>
        <dt>Access to</dt>
        <dd>
          <code>{p.resource}</code>
        </dd>
      </dl>
      {c.kind === "registered" ? (
        <p className="notice small">
          The name was chosen by the client itself and is not verified. Approve only if you just started connecting{" "}
          <strong>{c.name}</strong>
          {c.loopback ? " on this computer" : <> from <code>{c.redirect_host}</code></>}.
        </p>
      ) : null}
      <fieldset className="consent-scopes">
        <legend>Permissions</legend>
        <p className="muted small" id="consent-scope-hint">
          The client never does more than your account can do at the moment it acts. Untick anything it does not need.
        </p>
        {p.scopes.map((s) => (
          <label key={s.name} className="check">
            <input
              type="checkbox"
              checked={s.held && checked.has(s.name)}
              disabled={!s.held || busy !== null}
              onChange={(e) => toggle(s.name, e.target.checked)}
              aria-describedby="consent-scope-hint"
            />
            <span>
              {permissionLabel(s.name)} <code className="muted small">{s.name}</code>
              {!s.held ? <span className="muted small"> — your role does not allow this</span> : null}
              {s.requested && s.held ? (
                <span className="muted small"> — requested{s.name === SHARE_CONTENT_READ ? "; tick it only if the client should read files" : ""}</span>
              ) : null}
            </span>
          </label>
        ))}
      </fieldset>
      {writes.length ? (
        <p className="small" role="note">
          This lets the client change things: {writes.map(permissionLabel).join("; ")}.
        </p>
      ) : null}
      {grant.includes(SHARE_CONTENT_READ) ? (
        <p className="notice small" role="note">
          Share file contents: the client, and whoever controls it, can read every file in every share. Every read is in the audit log.
        </p>
      ) : null}
      <InlineError error={error} />
      <div className="actions">
        <button type="button" className="primary" disabled={busy !== null || grant.length === 0} onClick={() => void decide(true)}>
          {busy === "approve" ? "Approving…" : `Approve ${grant.length} permission${grant.length === 1 ? "" : "s"}`}
        </button>
        <button type="button" disabled={busy !== null} onClick={() => void decide(false)}>
          {busy === "deny" ? "Denying…" : "Deny"}
        </button>
      </div>
      <p className="muted small">You can disconnect the client at any time under My account → Connected MCP clients.</p>
      <McpState />
    </AuthScreen>
  );
}
