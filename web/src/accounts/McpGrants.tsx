// Connected MCP clients (card MCP5): the OAuth authorizations this user
// approved for remote MCP clients, with what each may do now and a
// disconnect button. Hidden when remote MCP is not enabled.

import { useState } from "react";
import { isApiError, type ApiError } from "../api/client";
import { ErrorState, Loading } from "../components/States";
import { useApi } from "../hooks";
import { disconnectNames, revokeReasonText, myMCPGrants, revokeMCPGrant, sortGrants, type MCPGrant } from "../oauth/api";
import { ConfirmButton, ago, when } from "../servers/common";
import { InlineError, toApiError } from "../setup";
import { permissionLabel } from "./model";
import { Badge, Notice } from "./ui";

export function McpGrantsPanel() {
  const [load, reload] = useApi((signal) => myMCPGrants(signal));
  const [notice, setNotice] = useState("");
  const [error, setError] = useState<ApiError | null>(null);
  const [busy, setBusy] = useState(false);
  // Remote MCP off: the routes do not exist.
  if (load.state === "error" && isApiError(load.error) && load.error.code === "not_found") return null;

  const revoke = async (g: MCPGrant) => {
    setBusy(true);
    setError(null);
    try {
      await revokeMCPGrant(g.id);
      setNotice(`${g.client_name} disconnected. Its tokens stop working at once.`);
      reload();
    } catch (e) {
      setError(toApiError(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <section className="panel stack" aria-labelledby="area-mcp-clients">
      <h2 id="area-mcp-clients" tabIndex={-1}>
        Connected MCP clients
      </h2>
      <p className="muted small">
        Remote MCP clients you approved. Each acts with at most the permissions you approved and your account holds right now.
      </p>
      {notice ? <Notice text={notice} /> : null}
      {load.state === "loading" ? <Loading label="Loading connected MCP clients" /> : null}
      {load.state === "error" ? <ErrorState error={load.error} onRetry={reload} /> : null}
      {load.state === "ready" ? (
        load.data.length === 0 ? (
          <p className="muted">No MCP client is connected. Add this controller&apos;s /mcp URL to an MCP client to connect one.</p>
        ) : (
          <GrantList grants={load.data} busy={busy} onRevoke={(g) => void revoke(g)} />
        )
      ) : null}
      <InlineError error={error} />
    </section>
  );
}

function GrantList({ grants, busy, onRevoke }: { grants: MCPGrant[]; busy: boolean; onRevoke: (g: MCPGrant) => void }) {
  // Only active grants get a Disconnect button; their names must differ.
  const names = disconnectNames(
    grants.filter((g) => g.state === "active"),
    when,
  );
  return (
    <ul className="label-list" aria-label="Connected MCP clients">
      {sortGrants(grants).map((g) => (
        <GrantRow key={g.id} g={g} name={names.get(g.id) ?? `Disconnect ${g.client_name}`} busy={busy} onRevoke={() => onRevoke(g)} />
      ))}
    </ul>
  );
}

function GrantRow({ g, name, busy, onRevoke }: { g: MCPGrant; name: string; busy: boolean; onRevoke: () => void }) {
  const inactive = g.state === "active" ? g.scopes.filter((s) => !g.effective_scopes.includes(s)) : [];
  const status =
    g.state === "active" ? `renews until ${when(g.expires_at)}` : g.state === "expired" ? `expired ${when(g.expires_at)}` : revokeReasonText(g.revoke_reason);
  return (
    <li>
      <div>
        <strong>{g.client_name}</strong>{" "}
        <Badge tone={g.state === "active" ? "good" : "muted"}>{g.state}</Badge>{" "}
        {g.client_kind === "configured" ? <Badge tone="muted">configured</Badge> : null}
        <div className="muted small">
          {status}
          {" · "}
          {g.last_used_at ? `last used ${ago(g.last_used_at)}${g.last_used_ip ? ` from ${g.last_used_ip}` : ""}` : "never used"}
          {` · approved ${when(g.created_at)} · answers to ${g.redirect_host}`}
        </div>
        <div className="small">
          {g.scopes.map(permissionLabel).join(" · ")}
          {inactive.length ? <span className="muted"> — inactive while your account lacks: {inactive.map(permissionLabel).join(", ")}</span> : null}
        </div>
      </div>
      {g.state === "active" ? (
        <div className="actions">
          <ConfirmButton
            label="Disconnect"
            name={name}
            message={`${g.client_name} loses access at once and must be authorized again to reconnect.`}
            disabled={busy}
            onConfirm={onRevoke}
          />
        </div>
      ) : null}
    </li>
  );
}
