# Remote MCP over Streamable HTTP with OAuth

Source: `internal/mcpremote/` (endpoint and authorization
server), `internal/config/mcp.go` (`controller.mcp`), wiring in
`internal/roles/controller/controller.go` (`HandlerMCP`), delegated
principals in `internal/auth/delegated.go`, in-process API calls in
`internal/mcpserver/inprocess.go`, consent page
`web/src/oauth/Consent.tsx`, connected clients on My account
(`web/src/accounts/McpGrants.tsx`). The tool registry is the one
`eridian mcp stdio` serves (`internal/mcpmodules`).

Checked against the MCP specification **2026-07-28** (latest) and
**2025-11-25**: *Authorization* and *Transports / Streamable HTTP*, with
the official Go SDK `github.com/modelcontextprotocol/go-sdk` v1.9.1
(server handler, bearer middleware, and its OAuth client in the tests).

## Turning it on

Off by default. In the console: **Settings › Remote MCP › Remote MCP endpoint**.
It applies at once and asks for your password. The controller needs an https
public URL (**Settings › Listen addresses**).

Over MCP or the API, change the settings below with `eridian_settings_set` or
`PUT /api/v1/settings/cluster`. Keys marked * need
`credentials.secret_write`.

| Setting | Default | Meaning |
| --- | --- | --- |
| `mcp.enabled` * | `false` | Endpoint, OAuth endpoints and consent page. Needs the public URL: `https://` (http only to a loopback host, for local tests), no path. |
| `mcp.allowed_origins` * | none | Extra browser origins for `/mcp` and the token/registration/revocation endpoints. Any other `Origin` → 403. Requests without `Origin` (desktop/CLI clients) pass. |
| `mcp.access_token_ttl` | `1h` | 5m–24h. |
| `mcp.refresh_token_ttl` | `720h` | 1h–2160h; sliding (each refresh extends it). |
| `mcp.dynamic_registration` * | `true` | RFC 7591 at `/oauth/register`. `false`: only `mcp.clients`. |
| `mcp.clients` * | none | Pre-registered public clients: `id` (3–64 of `a-z0-9._-`), `name`, `redirect_uris` (https or http loopback). |

For an unattended install the same keys exist as `controller.mcp.*` in the
configuration file ([example](examples/mcp/controller.json)). They are imported
once, on the first start; after that only the settings count.

TLS is terminated by the proxy in front of the controller (as for the console);
every URL the server advertises uses the public URL.

## Endpoints

| Path | What |
| --- | --- |
| `POST/GET/DELETE /mcp` | MCP endpoint (Streamable HTTP; SDK handler, sessions bound to the grant, 30 min idle timeout, 4 MiB body cap). |
| `GET /.well-known/oauth-protected-resource/mcp` (and without `/mcp`) | RFC 9728: `resource` = `<public_url>/mcp`, `authorization_servers` = [`<public_url>`], `scopes_supported`, `bearer_methods_supported: ["header"]`. |
| `GET /.well-known/oauth-authorization-server` | RFC 8414: `code` only, `authorization_code` + `refresh_token`, `token_endpoint_auth_methods_supported: ["none"]`, `code_challenge_methods_supported: ["S256"]`, `authorization_response_iss_parameter_supported: true` (RFC 9207), revocation endpoint, `registration_endpoint` when enabled, `jwks_uri`. |
| `GET /oauth/authorize` | Console consent page (SPA). Signs the user in first if needed. |
| `POST /oauth/token` | Form-encoded. Code exchange (PKCE S256, exact `redirect_uri`, `resource` checked) and refresh (rotation). `Cache-Control: no-store`. |
| `POST /oauth/register` | RFC 7591, public clients only, 10 per hour per address, 1000 kept (unused ones pruned after a day). |
| `POST /oauth/revoke` | RFC 7009 (refresh or access token; always 200). |
| `GET /oauth/jwks` | Public signing keys (ES256). |
| `POST /api/v1/oauth/authorization/check` | Session: validates a request, returns `eridian.oauth_authorization_prompt/v1`. |
| `POST /api/v1/oauth/authorization` | Session + CSRF: approve (optionally narrowing scopes) or deny; returns `redirect_to`. |
| `GET /api/v1/me/mcp-grants`, `DELETE /api/v1/me/mcp-grants/{id}` | Session: the user's connected MCP clients; revoke. |

An unauthenticated request to `/mcp` answers `401` with
`WWW-Authenticate: Bearer resource_metadata="<public_url>/.well-known/oauth-protected-resource/mcp", scope="audit.read team.read cluster.read customer.read service.read"`
(the read-only defaults). Invalid, expired or revoked tokens add
`error="invalid_token"`.

## Scopes

Scopes are the permission names an API credential may carry
(`audit.read team.read cluster.read cluster.edit customer.read
customer.edit customer.manage service.read service.edit
credentials.secret_write share_content.read service_log.read`). The last three
(store secrets, read the contents of share files, read access logs with personal
data of visitors) are never part of the defaults. `team.manage`
and `setup.manage` are never grantable. Unknown requested scopes
(`openid`, `offline_access`, other servers') are ignored; a request with no
known scope gets the read-only defaults. On the consent page the user sees
every scope, the requested ones pre-selected, and can untick any; scopes
the account lacks cannot be granted.

Every request is limited to **granted scopes ∩ what the account may do at
that moment** (role, active status, customer scope): demoting the user
hides tools at the next list refresh and the controller refuses the call
at once; disabling or removing the user makes every request `401`.

**Step-up.** A `tools/call` of a tool whose permissions the account holds
but the token lacks answers `403` with
`WWW-Authenticate: Bearer error="insufficient_scope", scope="<granted> <missing>", resource_metadata="…"`
so a client can re-authorize with the union. Tools the account itself
cannot use are hidden and refused by the tool layer instead.

## Tokens and validation

- Access tokens: JWT (`typ: at+jwt`, ES256, key in the database,
  `jwks_uri` publishes the public key). Claims `iss` (= `public_url`),
  `aud` (= `<public_url>/mcp`), `sub` (user), `client_id`, `scope`, `jti`
  (grant ID `mcpg_…`), `iat`, `exp`.
- On **every HTTP request** to `/mcp`: signature, `alg`/`typ`/`kid`,
  issuer, audience, expiry, `iat` not in the future; then the grant row:
  not revoked, not expired, same user, client and resource; then the user:
  active. Tokens in the query string are refused (`400`).
- On **every tool call** the grant and user are read again and the API
  request runs with a delegated principal for that call.
- No token passthrough: tools call the controller API **in process**
  (`mcpserver.HandlerController` + `auth.WithDelegated`); no
  `Authorization` header or cookie is forwarded. MCP tokens are refused by
  the REST API (`401`), API credentials (`erdk1_…`) by `/mcp` (`401`).
  Delegated principals are refused on browser-only routes (sessions,
  `/api/v1/me/…`, credentials, setup, `/api/v1/oauth/…`) exactly like API
  credentials, and audit denials record `via: mcp_grant`.
- Refresh tokens (`erdr1_…`) rotate on every use; presenting a rotated-out
  one revokes the grant (`refresh_token_reuse`). A refresh may narrow the
  scope, never widen it.
- Authorization codes (`erdc1_…`) live 60 s in memory, are single use
  (a failed exchange burns them) and a replayed code revokes the grant it
  produced. Only SHA-256 hashes of refresh tokens are stored.
- A user may have 25 active grants.

## Sessions, Origin and transport security

- The SDK handler is wrapped so the verified token is in its context:
  a session ID presented with another grant's token is refused (`403`,
  session hijacking).
- `Origin` is checked on `/mcp`, `/oauth/token`, `/oauth/register` and
  `/oauth/revoke`: absent or `public_url`'s origin or listed in
  `allowed_origins`; otherwise `403` with a JSON-RPC error body. Requests
  marked `Sec-Fetch-Site: cross-site` without an Origin are refused too.
  Allowed origins get CORS (`Mcp-Session-Id`, `MCP-Protocol-Version`,
  `WWW-Authenticate` exposed). The SDK's localhost DNS-rebinding check stays
  on.
- HTTPS: `public_url` must be https (loopback http only for local
  testing), redirect URIs must be https or loopback http, the consent page
  shows the redirect host and warns when it is this computer.
- Consent redirects only to a redirect URI registered for the client
  (loopback IP literals may use any port, RFC 8252 §7.3); requests with an
  unknown client or redirect fail on the page and never redirect. Errors
  for valid redirects go back with `error`, `state` and `iss`.

## Client setup

1. Turn on **Settings › Remote MCP** (above). No restart is needed.
2. Add the server to an MCP client as a remote (Streamable HTTP) server:
   `https://eridian.example.net/mcp`. Clients that support MCP OAuth
   discover everything from the 401 challenge, register (or use a
   pre-registered `client_id`), open the consent page in the browser, and
   handle tokens themselves.
3. The user signs in to the console if needed, checks the client name and
   redirect host, picks permissions and approves.
4. Manage or disconnect clients under **My account → Connected MCP
   clients**.

Example (Claude Code style):

```json
{"mcpServers": {"eridian": {"type": "http", "url": "https://eridian.example.net/mcp"}}}
```

A pre-registered client for a tool without dynamic registration (setting
`mcp.clients`):

```json
[{"id": "desk-agent", "name": "Desk agent",
  "redirect_uris": ["http://127.0.0.1/callback"]}]
```

## Audit events

`mcp.client_registered`, `mcp.grant_created` (actor: the user; client,
scopes, redirect host), `mcp.authorization_denied`, `mcp.grant_revoked`
(`revoked_by_user`, `revoked_by_client`, `refresh_token_reuse`,
`code_replay`). Tool calls are logged as for stdio, with
`transport=streamable-http`; API writes are attributed to the user.

## Tests

- `internal/mcpremote/e2e_test.go` — real controller handler (auth,
  shares) on an isolated `httptest` TLS issuer and the SDK's
  `AuthorizationCodeHandler` + `StreamableClientTransport` (dynamic
  registration, PKCE, resource, RFC 9207 `iss`): discovery documents and
  challenges, grant-filtered tools, identity, browser-only routes refused,
  token not usable on the REST API, API credential refused on `/mcp`,
  tampered token, step-up `insufficient_scope`, session bound to its
  grant, refresh rotation and reuse revocation, demotion and disabling
  applied per call, user revocation, code single-use and replay,
  registration validation, configured clients, any-port loopback redirect,
  Origin refusal and CORS preflight, audit events.
- `internal/mcpremote/token_test.go` — JWT validation (issuer, audience,
  expiry, iat, jti, alg none/HS256, wrong typ, foreign key), key
  persistence, redirect matching, PKCE S256, resource comparison.

## Not covered

- Client ID Metadata Documents (the 2026-07-28 preferred registration):
  not offered (`client_id_metadata_document_supported` absent), because
  fetching client-chosen URLs from the controller needs SSRF controls;
  clients fall back to dynamic registration or pre-registration.
- OpenID Connect (no ID tokens, no `/.well-known/openid-configuration`).
- Signing key rotation is manual (the newest key in `mcp_oauth_keys`
  signs; older ones still verify).
- Authorization codes are in memory: a controller restart during the
  60-second consent window makes the client retry.
- MCP sessions are in memory. On SIGTERM the controller ends every open
  event stream (`GET /mcp`) at once so shutdown is not held for the drain
  timeout; in-flight tool calls finish. After a restart clients must
  start a new MCP session.
