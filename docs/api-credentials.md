# API credentials — contract for the console and MCP

Controller source: `internal/auth/credentials.go`,
`internal/auth/credentials_http.go`, `internal/auth/http.go` (`Protect`,
`Require`), documents in `api/v1/credential.go`, table in migration 10
`api_credentials`.

An API credential is a bearer secret owned by one Eridian user. Scripts and
the MCP bridge use it instead of a browser session. It can never do more
than its owner can do at the moment of each request.

## Using a credential (MCP bridge, scripts)

```
Authorization: Bearer erdk1_<43 base64url characters>
```

- Send it on any `/api/v1/...` request. No cookie and no `X-CSRF-Token`
  are needed (a request with an `Authorization` header ignores cookies).
  Do not send an `Origin` header from a foreign site: state-changing
  requests with a cross-site `Origin`/`Sec-Fetch-Site` are still refused.
- Failure modes:
  - `401 unauthenticated`, `WWW-Authenticate: Bearer realm=…` —
    unknown, malformed, expired or revoked secret, or the owner is disabled
    or removed. There is no fallback to a cookie. Do not retry; ask the
    user for a new credential.
  - `403 permission_denied` "API credentials cannot call session, account,
    credential or setup endpoints" — the route is browser-only (below).
  - `403 permission_denied` "this API credential is not granted X" — the
    owner holds X but the credential does not (detail `permission`).
  - `403 permission_denied` "your role does not allow X" / "needs
    infrastructure scope" — the owner no longer holds X.
  - `404 not_found` on a customer-owned resource outside the owner's
    customer scope (same as for the owner's browser session).
- Browser-only routes, refused for credentials even when public:
  `/api/v1/session*`, `/api/v1/me` and `/api/v1/me/*` (profile, password,
  sessions, MFA, alert preferences, credentials), `/api/v1/setup*`,
  `/api/v1/team/invitations/lookup|accept`, and every path containing
  `/api-credentials`. Routes not behind a permission gate are also
  unreachable (the handler sees no principal → 401).
- Effective permissions = stored grants ∩ the owner's current permissions
  (role, active status, scope). Customer reach is the owner's current scope.
  Demoting the owner shrinks every credential at the next request;
  promoting back restores at most the stored grants.
- Writes made with a credential are attributed to the owner (`actor` =
  `user`/`usr_…`). Denials are audited `access.denied` with
  `via=api_credential`, `via_id=apic_…`. `last_used_at` / `last_used_ip`
  are refreshed at most once a minute (or when the IP changes).
- The secret starts with `erdk1_`; event redaction drops any value that
  contains it. Never log it.
- `GET /api/v1/credential` is the one route only a credential
  may call: `eridian.credential_identity/v1` with `credential` (the
  `eridian.api_credential/v1` document, never the secret, including
  `effective_permissions`), `user` (the owner) and `server_time`. A browser
  session gets `403 permission_denied`. See `docs/mcp.md`.

Read-only credentials (the default) may still call the few POST endpoints
that are gated by a read permission because they change nothing shared:
`POST /api/v1/automation/dry-run`, `/automation/rules/{id}/dry-run`,
`/transport/validate`, and `POST /api/v1/notifications/read` (marks the
owner's inbox).

## Grants

`GET` the owner's grants from `Session.permissions` in the console. A
credential may carry any of:

`audit.read`, `team.read`, `cluster.read`, `cluster.edit`, `customer.read`,
`customer.edit`, `customer.manage`, `service.read`, `service.edit`,
`credentials.secret_write`, `share_content.read`, `service_log.read`

that the owner holds when it is created. `team.manage` and `setup.manage`
are never grantable (`invalid_argument`). Asking for a permission the owner
lacks is `permission_denied` (detail `permission`). An empty list means the
default read-only set: `audit.read`, `team.read`, `cluster.read`,
`customer.read`, `service.read`, limited to those the owner holds (a
customer-scoped member gets `customer.read`, `service.read`).

`credentials.secret_write` (owners and operators hold it; never a default)
lets the credential write secret material where a browser must re-enter
its password: stored-credential create/rotate (`POST /api/v1/credentials`,
`/{id}/rotate`), credential imports and settings keys marked re-auth. The
request then carries no `password`/`code` (sending one is
`invalid_argument`); without the grant it is `permission_denied` (detail
`permission`, `reason: reauth_required`). Audit events record the factor
`grant:credentials.secret_write`. Grant it only to credentials that must
store secrets: a leaked token with it can replace origin, SMTP and
remote-enrollment secrets.

`share_content.read` (owners and operators hold it, viewers do not; never a
default) lets the credential read the contents of share files: `GET
/api/v1/shares/{id}/files/{path}` and MCP `eridian_share_file_read`. Listing the
files needs only `cluster.read`. Every read is audited.

`service_log.read` (owners and operators hold it, a customer's operator for that
customer's services; viewers do not; never a default) lets the credential read the
access logs of services: `GET /api/v1/services/{id}/access-log`, `.../content` and
MCP `eridian_delivery_access_log`. The logs hold personal data of visitors. Every
read of log lines is audited (`service.access_log_read`).

## Managing credentials (console, browser session only)

All routes need the session cookie; writes need `X-CSRF-Token`. Create and
rotate also re-authenticate: `password` (current password) and, when MFA is
enabled, `code` (TOTP or recovery code). Without `code` for an MFA user the
answer is `403 permission_denied`, field `code`, detail `mfa_required=true`.
A wrong password is `403` field `current_password`; wrong code `403` field
`code`; both count against the sign-in throttle.

| Method | Path | Body → reply |
| --- | --- | --- |
| GET | `/api/v1/me/api-credentials` | → `Page[eridian.api_credential/v1]`, newest first |
| POST | `/api/v1/me/api-credentials` | `eridian.api_credential_request/v1` → 201 `eridian.api_credential_secret/v1` |
| POST | `/api/v1/me/api-credentials/{id}/rotate` | `eridian.api_credential_rotate/v1` → `eridian.api_credential_secret/v1` |
| DELETE | `/api/v1/me/api-credentials/{id}` | → 204 (revoke; idempotent) |
| GET | `/api/v1/users/{id}/api-credentials` | `team.manage` → `Page[eridian.api_credential/v1]` |
| DELETE | `/api/v1/users/{id}/api-credentials/{cid}` | `team.manage` → 204 (reason `revoked_by_admin`) |

`eridian.api_credential_request/v1`:

```json
{"schema":"eridian.api_credential_request/v1","name":"MCP bridge",
 "permissions":["cluster.read","service.read"],"expires_in_days":90,
 "password":"…","code":"123456"}
```

- `name` 1–100 printable characters. `expires_in_days` 1–365, 0/omitted =
  90. At most 25 unexpired, unrevoked credentials per user (422
  `failed_precondition`).

`eridian.api_credential_rotate/v1`: `{"schema":…, "expires_in_days":30,
"password":"…", "code":"…"}`. Keeps ID, name and grants; issues a new
secret, restarts expiry and ends the old secret immediately. Revoked
credentials cannot be rotated (422); expired ones can.

`eridian.api_credential_secret/v1` — the only response that contains the
secret; show it once with a copy control and never store it in the console:

```json
{"schema":"eridian.api_credential_secret/v1",
 "credential":{…eridian.api_credential/v1…}, "token":"erdk1_…"}
```

`eridian.api_credential/v1` (golden: `api/v1/testdata/api_credential.json`):
`id` (`apic_…`), `user_id`, `name`, `permissions` (stored grants),
`effective_permissions` (what a request would hold now; empty unless
active), `hint` (last 4 characters of the secret), `state`
(`active|expired|revoked`), `created_at`, `expires_at`, `rotated_at?`,
`last_used_at?`, `last_used_ip?`, `revoked_at?`, `revoke_reason?`
(`revoked_by_user`, `revoked_by_admin`, `user_disabled`, `user_removed`).

## Lifecycle rules

- Hash at rest: SHA-256 of the full 256-bit secret; the secret is returned
  only by create and rotate.
- Owner disabled → all live credentials revoked (`user_disabled`);
  re-enabling does not restore them. Owner removed → revoked, then rows
  deleted. Password change, MFA changes and logout leave credentials alone.
- Expired and revoked rows stay listed for 30 days, then are pruned.
- Audit: `api_credential.created` (name, permissions, expires_at, factor),
  `api_credential.rotated`, `api_credential.revoked` (reason) — subject
  `api_credential`/`apic_…`, never the secret.
- Node identity is unaffected: nodes authenticate with mTLS on the node
  listener (`/node/v1/*`), which never accepts API credentials.
