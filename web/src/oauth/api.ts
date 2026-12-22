// Remote MCP OAuth consent and connected clients (card MCP5;
// docs/mcp-remote.md). Session-only routes: the consent page and My account.

import { api } from "../api/client";
import type { Page, User } from "../api/types";
import { SECRET_WRITE, SHARE_CONTENT_READ } from "../accounts/credentials";

export const OAUTH_AUTHORIZE_PATH = "/oauth/authorize";

export interface OAuthAuthorizationRequest {
  schema: "eridian.oauth_authorization_request/v1";
  response_type: string;
  client_id: string;
  redirect_uri: string;
  scope?: string;
  state?: string;
  code_challenge: string;
  code_challenge_method: string;
  resource?: string;
}

export type MCPClientKind = "registered" | "configured";

export interface OAuthScopeChoice {
  name: string;
  requested: boolean;
  held: boolean;
}

export interface OAuthAuthorizationPrompt {
  schema: "eridian.oauth_authorization_prompt/v1";
  client: { id: string; name: string; kind: MCPClientKind; redirect_uri: string; redirect_host: string; loopback: boolean };
  resource: string;
  scopes: OAuthScopeChoice[];
  user: User;
  error_redirect?: string;
  error_message?: string;
}

export interface MCPGrant {
  schema: "eridian.mcp_grant/v1";
  id: string;
  user_id: string;
  client_id: string;
  client_name: string;
  client_kind: MCPClientKind;
  redirect_host: string;
  scopes: string[];
  effective_scopes: string[];
  state: "active" | "expired" | "revoked";
  created_at: string;
  expires_at: string;
  last_used_at?: string;
  last_used_ip?: string;
  revoked_at?: string;
  revoke_reason?: string;
}

/** The authorization request carried in the consent page's query string. */
export function requestFromQuery(search: string): OAuthAuthorizationRequest {
  const q = new URLSearchParams(search);
  const get = (k: string) => q.get(k) ?? "";
  const req: OAuthAuthorizationRequest = {
    schema: "eridian.oauth_authorization_request/v1",
    response_type: get("response_type"),
    client_id: get("client_id"),
    redirect_uri: get("redirect_uri"),
    code_challenge: get("code_challenge"),
    code_challenge_method: get("code_challenge_method"),
  };
  for (const k of ["scope", "state", "resource"] as const) if (q.has(k)) req[k] = get(k);
  return req;
}

export async function checkAuthorization(req: OAuthAuthorizationRequest, signal?: AbortSignal): Promise<OAuthAuthorizationPrompt> {
  const r = await api.request<OAuthAuthorizationPrompt>("POST", "/api/v1/oauth/authorization/check", {
    body: req,
    schema: "eridian.oauth_authorization_prompt/v1",
    ...(signal ? { signal } : {}),
  });
  return r.data;
}

export async function decideAuthorization(req: OAuthAuthorizationRequest, approve: boolean, scopes: string[]): Promise<string> {
  const r = await api.request<{ redirect_to: string }>("POST", "/api/v1/oauth/authorization", {
    body: { schema: "eridian.oauth_authorization_decision/v1", request: req, approve, ...(approve ? { scopes } : {}) },
    schema: "eridian.oauth_authorization_result/v1",
  });
  return r.data.redirect_to;
}

export async function myMCPGrants(signal?: AbortSignal): Promise<MCPGrant[]> {
  const p = await api.get<Page<MCPGrant>>("/api/v1/me/mcp-grants", signal ? { signal } : {});
  return p.items ?? [];
}

export async function revokeMCPGrant(id: string): Promise<void> {
  await api.request<void>("DELETE", `/api/v1/me/mcp-grants/${encodeURIComponent(id)}`);
}

/** Grants a user would care about first: active, then most recent. */
export function sortGrants(gs: MCPGrant[]): MCPGrant[] {
  const rank = (g: MCPGrant) => (g.state === "active" ? 0 : 1);
  return [...gs].sort((a, b) => rank(a) - rank(b) || b.created_at.localeCompare(a.created_at));
}

/**
 * Accessible names for each grant's Disconnect button, unique within the
 * list: clients choose their own names, so two grants may share one. A
 * shared name adds the approval time (shown in the row); a shared name and
 * time adds the end of the grant ID.
 */
export function disconnectNames(gs: MCPGrant[], fmt: (iso: string) => string): Map<string, string> {
  const dupes = (labels: string[]) => {
    const n = new Map<string, number>();
    for (const l of labels) n.set(l, (n.get(l) ?? 0) + 1);
    return (l: string) => (n.get(l) ?? 0) > 1;
  };
  const named = gs.map((g) => `Disconnect ${g.client_name}`);
  const sameName = dupes(named);
  const dated = gs.map((g, i) => (sameName(named[i] ?? "") ? `${named[i]}, approved ${fmt(g.created_at)}` : (named[i] ?? "")));
  const sameDate = dupes(dated);
  return new Map(gs.map((g, i) => [g.id, sameDate(dated[i] ?? "") ? `${dated[i]}, grant …${g.id.slice(-6)}` : (dated[i] ?? "")]));
}
export function approvedScopes(choices: OAuthScopeChoice[], checked: ReadonlySet<string>): string[] {
  return choices.filter((c) => c.held && checked.has(c.name)).map((c) => c.name);
}

/** Scopes never ticked for the user, with the hint shown when a client asks for one. */
export const SENSITIVE_SCOPES: Readonly<Record<string, string>> = {
  [SHARE_CONTENT_READ]: "tick it only if the client should read files",
  [SECRET_WRITE]: "tick it only if the client should store secrets or change trust settings",
};

/**
 * Scopes ticked when the consent page opens: what the client asked for and
 * the account holds, except the sensitive ones. Clients often ask for every
 * supported scope, so the user ticks these on purpose.
 */
export function preselectedScopes(choices: OAuthScopeChoice[]): string[] {
  return choices.filter((c) => c.requested && c.held && !(c.name in SENSITIVE_SCOPES)).map((c) => c.name);
}

export function revokeReasonText(r?: string): string {
  switch (r) {
    case "revoked_by_user":
      return "disconnected by you";
    case "revoked_by_client":
      return "disconnected by the client";
    case "refresh_token_reuse":
      return "revoked: a refresh token was used twice (possible copy)";
    case "code_replay":
      return "revoked: an authorization code was replayed";
    default:
      return r ? `revoked (${r})` : "revoked";
  }
}
