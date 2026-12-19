# Eridian source layout and contracts

Single Go executable `eridian` (Go module path `eridian`, Go 1.26). Third-party
dependencies: `modernc.org/sqlite` (pure-Go SQLite, keeps `CGO_ENABLED=0`),
`golang.org/x/sys` (Windows service), `golang.org/x/crypto/ssh`
(controller-initiated enrollment over SSH), `golang.org/x/crypto/acme`
(managed certificates), `github.com/quic-go/quic-go/http3`
(pure-Go HTTP/3 edge listener) and the official MCP SDK
`github.com/modelcontextprotocol/go-sdk` (with `github.com/google/jsonschema-go`;
`eridian mcp stdio`, see `docs/mcp.md`).
Roles: `controller`, `agent`, `lookup`, `edge`. One process runs one or more
roles (single-host setups run all four).

## Build and run

```
go build -trimpath -ldflags "-X eridian/internal/buildinfo.version=X.Y.Z \
  -X eridian/internal/buildinfo.commit=<sha> -X eridian/internal/buildinfo.date=<RFC3339>" \
  -o bin/eridian ./cmd/eridian
eridian version [--json]
eridian config example --role controller > eridian.json
eridian config validate --config eridian.json [--json]
eridian run --config eridian.json [--role agent,edge]
go test -race ./...            # go test ./api/v1 -args -update rewrites golden files
```

Targets: linux/amd64, linux/arm64, windows/amd64 (`CGO_ENABLED=0`).
Config path: `--config`, else `$ERIDIAN_CONFIG`, else
`/etc/eridian/eridian.json` / `C:\ProgramData\Eridian\eridian.json`.

Exit codes: 0 ok, 1 runtime error, 2 usage, 3 invalid configuration.

## Configuration (`eridian.config/v1`, JSON)

Strict: unknown fields rejected, all problems reported together with field
paths. Role sections may be present for disabled roles (packages ship one file,
`--role` selects). Rules: absolute `data_dir`; `shutdown_timeout` 1s–10m
(default 30s); listeners `host:port`, no overlapping port binds; nodes need
`controller_url` unless the controller runs in-process (then the agent uses
`controller.node_listen` on loopback); `controller_url` is the https URL of
the controller node listener (always TLS); no URL credentials.

Data layout: `<data_dir>/controller` (controller state), `<data_dir>/node`
(node identity, indexes). Created 0700 at start.

Agent share roots: `agent.roots: [{"share_id", "path"}]` (absolute,
clean, non-overlapping, outside `data_dir`), `agent.scan_interval` 10s–24h
(default 10m, full reconcile period).
Replication: `agent.advertise` (host:port peers reach `agent.listen`
at; default `listen` when its host is specific, else `:port` completed by the
controller with the node's source address), `agent.transfer.concurrency`
(1–64, default 4), `agent.transfer.min_free_bytes` (default 256 MiB).
Edge listeners: `edge.listen` (plain HTTP) and/or `edge.tls_listen`
(HTTPS; optional `edge.certificates: [{"cert_file", "key_file"}]`, absolute
PEM paths, loaded when `edge.https` starts and re-read every 10s when they
change; managed/imported certificates come from the controller).
`edge.quic_listen` (UDP host:port, needs `tls_listen`) runs HTTP/3;
`edge.public_https_port` overrides the port used in redirects and Alt-Svc.
Controller `controller.acme {directory_url, email, accept_terms, ca_file}`
enables managed certificates.
`edge.capacity_bytes_per_second` (≥0, 0 = 1 Gbit/s) is reported to
lookups for utilization and round robin weights.

## Node inventory (`internal/inventory`)

Index `<data_dir>/node/inventory.db` (modernc.org/sqlite, pure Go, WAL).
`inventory.Service` (`agent.inventory`) scans every root on start, rescans
directories on inotify / ReadDirectoryChangesW hints, retries unsettled files
after `Settle` (2s), and fully reconciles every `scan_interval`. Each committed
batch with a visible change is one generation; `Index.Inventory` /
`Index.WriteInventory` (streaming) export full or delta `eridian.inventory/v1`
documents (`ErrUpToDate`, `failed_precondition` below the tombstone floor or
ahead of current, `unavailable` before the first full scan).
`Index.Subscribe` delivers per-generation change hints. Excluded paths
(unportable names, case collisions, escaping symlinks, special files,
unreadable) are listed by `Index.Issues`. Writers of in-progress files use the
`inventory.PartialPrefix` (`.eridian-partial-`) name prefix; such names are
never indexed. Unavailable roots fail the scan without tombstoning.

`internal/lifecycle.Group` starts services in role order controller → agent →
lookup → edge and stops them in reverse, each fully stopped before the next is
cancelled, under one `shutdown_timeout`. SIGINT/SIGTERM start graceful
shutdown; a second signal kills immediately. Any service failure or early exit
stops the rest and exits 1. HTTP listeners (`internal/httpapi.Server`) report
`/healthz` 503 once stopping and drain in-flight requests.

## Controller store (`internal/store`)

One SQLite file `<data_dir>/controller/eridian.db` (`store.Path`), WAL,
`synchronous=FULL`, file 0600, `application_id` "ERDN". Single owner:
`eridian.db.lock` holds an exclusive SQLite lock for the process lifetime
(`store.ErrLocked`, code `unavailable`); the OS frees it on crash.
Service `controller.store` runs first in the controller (opens, migrates,
`RecoverJobs`, stops last); others wait on `Service.Ready()` then
`Service.Store()`.

- Migrations: `migrations` in `internal/store/migrate.go`, append-only,
  contiguous versions, sha256-checksummed in `schema_migrations`. Each runs
  in one transaction; failure leaves the prior version. Newer-than-build or
  edited migrations → `failed_precondition`, store refuses to open.
- Writes: `Store.Update(ctx, func(*Tx) error)` = one IMMEDIATE transaction
  on the single writer connection. Reads: `Store.View` on a read pool.
- Versioned resources: `Tx.Create/Update/Delete(kind, id, …, Change)`;
  Update/Delete take the expected revision and call `v1.CheckRevision`.
  Deletes are tombstones; IDs never reused; `ReadTx.History` returns
  `v1.Revision`s. Each write appends `<kind>.created|updated|deleted` event
  in the same transaction.
- Events/audit: `Tx.Append` fills ID/time, redacts `data` (`store.Redact`:
  secret-looking keys, PEM/Bearer/Basic values → `[REDACTED]`, sets
  `redacted`), dedupes by event ID, assigns `seq` (AUTOINCREMENT, never
  reused, even after `PruneEvents`). `Events(EventQuery{After, Subject,
  Type})` for resume/audit views.
- Jobs: `Tx.Enqueue` (atomic with the write that needs it; `DedupeKey` for
  idempotence), `Claim(owner, lease, types…)`, `Heartbeat`, `Complete`,
  `Fail` (backoff 1s doubling to 5m, then `failed` at `MaxAttempts`),
  `Cancel`. Expired leases requeue on next Claim; startup `RecoverJobs`
  requeues all running jobs; a job out of attempts fails instead of looping.
  Payloads are stored verbatim — reference secrets, don't embed them.
  Events `job.queued|succeeded|failed|canceled` carry type and attempts only.
- Feature tables: owners append migrations here and use `ReadTx.QueryRow/Query`,
  `Tx.Exec`, `store.DBError`, `store.Nanos/FromNanos` so their rows commit
  with resource writes and events (e.g. migration 2 `auth_*`).

## First boot, sessions and authorization (`internal/auth`)

Service `controller.auth` runs after `controller.store`; `controller.api`
opens its listener only once the store is ready.

- Bootstrap: while no owner exists the controller keeps one single-use token
  (256-bit, only its SHA-256 stored in `auth_bootstrap`), written 0600 to
  `<data_dir>/controller/bootstrap-token` after commit and logged by path
  (never by value) with the setup URL. Valid 24h; expired or lost tokens are
  rotated within a minute. `POST /api/v1/setup/owner` (`eridian.owner_setup/v1`)
  checks the token before hashing, then in one transaction re-checks it,
  creates the `user` resource (role `owner`), credential and session and
  marks the token used — concurrent or replayed calls get `conflict`,
  wrong/expired tokens `permission_denied`; both audited `setup.rejected`.
  The token file is deleted after setup; it is never reissued.
- Passwords: PBKDF2-HMAC-SHA256, 600k iterations, 16-byte salt, encoded
  `pbkdf2-sha256$iter$salt$key` (stdlib, no new dependency); weaker hashes
  are upgraded on sign-in. Policy 12 chars – 1024 bytes. Hashing is bounded by
  a CPU-sized semaphore; unknown emails verify a dummy hash.
- Sign-in: `POST /api/v1/session` (`eridian.login/v1`). Same error for
  unknown user / bad password / disabled. Throttle (in memory): 5 failures per
  client IP+email or 20 per IP in 15m → `resource_exhausted` + `Retry-After`.
- Sessions: 256-bit cookie `eridian_session` (`__Host-eridian_session`
  + Secure when served over TLS or `public_url` is https), HttpOnly,
  SameSite=Strict, Path=/. Only SHA-256 stored (`auth_sessions`, `ses_` IDs).
  Idle 12h (last-seen written at most once a minute), absolute 7d, revoked
  rows kept 30d. `GET /api/v1/session` → `eridian.session/v1`;
  `DELETE /api/v1/session` revokes (logout). Disabled users lose sessions on
  next request.
- CSRF: every non-GET/HEAD/OPTIONS `/api` request is refused if
  `Sec-Fetch-Site` is cross-site/same-site or `Origin` is not the request's
  own origin or `public_url`'s; authenticated ones also need header
  `X-CSRF-Token` = `Session.csrf_token` (HMAC of the cookie, not stored).
  Request bodies must be `application/json` ≤ 64 KiB.
- Authorization: `auth.Service.Protect` wraps the whole `/api/` mux; public
  routes are only `GET /api/v1/version`, `GET /api/v1/setup`,
  `POST /api/v1/setup/owner`, `POST /api/v1/session`,
  `POST /api/v1/team/invitations/lookup|accept` — anything else
  (including unknown paths) is 401 without a session. Handlers gate with
  `auth.Require(Permission, h)`. Denials are audited `access.denied`.
  `GET /api/v1/events` (`audit.read`) pages the audit log (`after`,
  `limit`, `type`, `subject_kind`, `subject_id`, and `user=<usr_>`
  — events the user caused or that are about them — and `order=desc` with
  `before=<seq>` paging; next_cursor is then the `before` value).
- Accounts views: `POST /api/v1/users/{id}/permissions/preview`
  (`team.manage`, body `eridian.user_update/v1`) and
  `POST /api/v1/team/invitations/preview` (`team.manage`, body
  `eridian.team_invitation_request/v1`) return
  `eridian.effective_permissions/v1` without storing anything; the member
  preview runs the same customer and last-owner checks as the write.
  `GET /api/v1/users/{id}/activity` (`audit.read`) and
  `GET /api/v1/me/activity` (every signed-in user, own events only) return
  newest-first access history (`before`, `limit`). The user filter has no
  index: a reverse scan stops after `limit` matches.
- Effective permission (`authorize.go`) = active status ∧ role
  grant (`rolePermissions`; owners hold all) ∧ scope. Users have scope
  `infrastructure` (default; owners always) or `customers` + `customer_ids`.
  Customer-scoped users keep only the scopable grants `customer.read|edit`,
  `service.read|edit`, and only for their customers and services those
  customers own: handlers call `a.CheckCustomer(r, perm, customerID, kind,
  id)` (out of scope → audited 404) and list through `auth.ScopeFrom(ctx)`.
  Everything else (`cluster.*`, `audit.read`, `team.*`, `customer.manage`,
  `setup.manage`) needs infrastructure scope; creating/deleting customers
  and changing their domains/share links/quota need `customer.manage` with
  infrastructure scope (`a.RequireInfrastructure`). Two more
  infrastructure-only changes: lifting or rewording a customer suspension
  (scoped members may only suspend; If-Match must match the revision the
  handler checked), and setting or redirecting a proxy endpoint's
  `credential_ref` (`publish/scope.go`: scoped callers keep inherited
  credential endpoints unchanged — URL, bucket, region, key prefix, host
  header, ref — on services and drafts; edge credentials belong to no
  customer). Services API moved from
  `cluster.*` to `service.*`. Role/scope/status changes apply to live
  sessions at the next request (Authenticate reloads the user).
  `Session.permissions` lists effective permissions for the console
  (`web/src/access.ts` hides sections and controls; the API still enforces).
- Team (`team.go`, `me.go`, `mfa.go`, `team_http.go`; migration 6
  `team`): invitations (`tinv_`, token hash only, default 7 d, max 30 d,
  one pending per email, single use in the accept transaction; console link
  `/invite#token=…`; an invitation also dies once its creator is removed,
  disabled or loses `team.manage` — audited reason `inviter_inactive`),
  member update/delete with If-Match, last-owner
  protection inside the write transaction (demote/disable/delete of the only
  active owner → 422 `failed_precondition`, detail `reason=last_owner`),
  disabling/removing revokes sessions. My account: profile (email change
  needs current password), password change (revokes other sessions),
  session list/revoke. MFA: TOTP RFC 6238 (SHA1, 6 digits, 30 s, ±1 step,
  replay refused via `last_step`), seed in `auth_mfa` (plaintext; DB and
  backups must stay protected), 10 single-use recovery codes (SHA-256
  hashes). Login with MFA needs `mfa_code` (TOTP or recovery); missing →
  401 detail `mfa_required=true` (not throttled), wrong → throttled like a
  bad password; the account throttle resets only after the second factor.
  Owners reset a member's lost MFA with `DELETE /api/v1/users/{id}/mfa`
  (not their own). Routes listed in `team_http.go`. Browser fixture:
  `go run ./tools/teamfixture` (127.0.0.1:7490, TOTP helper :7491).
- Audit events: `setup.token_issued|rejected|completed`, `user.created|
- API credentials (`credentials.go`, `credentials_http.go`;
  migration 10 `api_credentials`): per-user bearer secrets
  `erdk1_<43 base64url>` (`apic_` IDs, SHA-256 only in
  `auth_api_credentials`, last 4 chars kept as hint) for scripts and the MCP
  bridge. `Protect` authenticates any request carrying `Authorization`
  by credential (cookie ignored, no CSRF; Origin checks still apply) and
  refuses `/api/v1/session*`, `/api/v1/me*`, `/api/v1/setup*`,
  invitation lookup/accept and every `/api-credentials` route. Effective
  permission = credential grants ∩ owner's current `Allowed` (role, status,
  scope), re-evaluated per request through `Principal.allowed` in
  `Require`, `CheckCustomer` and `RequireInfrastructure`; customer reach is
  the owner's scope. `PrincipalFrom` hides a credential principal from
  handlers not behind `Require`, so ungated routes stay session-only.
  Default grants are the read set the owner holds; `team.manage` and
  `setup.manage` are never grantable. Create/rotate need a browser session,
  CSRF, current password and (MFA on) a TOTP/recovery code. Expiry 1–365 d
  (default 90), max 25 live per user, rotation keeps ID/grants and kills
  the old secret at once, disable/removal of the owner revokes (removal
  deletes rows), password change and logout do not. Ended rows are pruned
  after 30 d. Event redaction also catches `erdk1_` anywhere in values.
  Full contract: `docs/api-credentials.md`.
- Audit events: `setup.token_issued|rejected|completed`, `user.created|
  updated|deleted`, `session.created|login_failed|revoked`, `access.denied`
  (credential requests add `via=api_credential`, `via_id=apic_…`),
  `team.invitation_created|accepted|revoked|rejected`,
  `user.password_changed|mfa_setup_started|recovery_codes_regenerated|
  reauth_failed`, `api_credential.created|rotated|revoked` — with client IP
  and user agent, never passwords, tokens, MFA seeds or recovery codes.
## Node enrollment and identity (`internal/enroll`)

Controller listener `controller.node_listen` (optional config; without it no
node can enroll) serves only `/healthz` and `/node/v1/*` over TLS 1.3 with a
mandatory client certificate. Cluster CA: ECDSA P-256, 20 years,
`<data_dir>/controller/ca/{ca.key (0600), ca.crt}`; created on first start,
never silently replaced (a half-present CA refuses to start). The controller
certificate is issued in memory by the CA for DNS name `eridian-controller`
(ServerAuth only) and renewed after 2/3 of its life. Agents verify it
against the pinned CA and that name, not the URL host.

- Invitations (`enroll_invitations`, migration 3): single use, expiring
  (default 1h, 5m–7d), only SHA-256 of the 256-bit secret stored. Token
  `erdn1.<secret>.<CA SPKI sha256 hex>`; the pin lets the agent authenticate
  the controller before sending the token. API (session + CSRF):
  `POST/GET /api/v1/invitations` (`cluster.edit`/`cluster.read`),
  `DELETE /api/v1/invitations/{id}` (unused only).
- Enroll: `eridian enroll --token|--token-file|$ERIDIAN_ENROLL_TOKEN`
  generates an ECDSA key in `<data_dir>/node/identity/node.key` (0600) and
  presents it as a self-signed client certificate; the TLS handshake proves
  possession. `POST /node/v1/enroll` creates `node` resource pending/held and
  records the key fingerprint in `enroll_keys` (every key ever used, so a
  cloned or revoked key can never enroll again: `already_exists` /
  `permission_denied`). Same key + same token again returns the same node
  (lost-response retry). Failures are audited `enroll.rejected` with reason
  (`unknown_token|used_token|expired_token|revoked_token|duplicate_identity|
  revoked_identity|wrong_cluster|malformed_token`) and throttled per IP
  (30/15m).
- Approve: `POST /api/v1/nodes/{id}/approve` with `If-Match` and
  `eridian.node_approval/v1` repeating the fingerprint printed by
  `eridian enroll` (identity confirmation; mismatch → `failed_precondition`
  + `node.approval_rejected`). Only pending nodes; delivery stays held.
  `GET /api/v1/nodes[?membership=]`, `GET /api/v1/nodes/{id}` (ETag).
- Certificates: `GET /node/v1/enrollment` returns status; an approved node
  identified by key only gets a CA certificate (CN = node ID, ClientAuth
  only, 30 days; `enroll_certs` by serial). Expired certificates recover the
  same way (key possession). `POST /node/v1/certificate` (CSR, current
  certificate required) rotates: new key → node fingerprint updated, same
  node ID, old key retired; superseded certificates stay valid 1h. Agents
  rotate after 2/3 of the lifetime; the pending key (`node.key.next`) is
  reused on retry and adopted if the controller already switched.
- Revoke: `POST /api/v1/nodes/{id}/revoke` (`If-Match`): membership
  revoked, delivery held, all certificates revoked at once. Node-listener
  calls check revocation per request (`AuthenticateNode`/`RequireNode` for
  later endpoints; long-lived streams must re-check). The agent sees
  `revoked`, deletes its certificate and `eridian enroll` with a new
  invitation discards the identity and enrolls a new node.
- Agent loop `node.enroll` (any node role): polls 15s while pending, checks
  status every 5m, retries an unreachable controller with backoff ≤1m; never
  exits on controller errors. `enroll.Client.TLSConfig()` is the client
  config for later controller connections.
- Audit: `invitation.created|revoked|used`, `node.enrolled|approved|
  approval_rejected|revoked|certificate_issued|certificate_rotated`,
  `enroll.rejected`, plus `node.created|updated`. Never secrets or PEM.

## Controller-initiated enrollment (`internal/enroll/remote`)

Direction is relative to Eridian: the controller connects out to a target
listed in `controller.remote_enroll.targets` (the API names targets, never
addresses, so it cannot be used to reach arbitrary hosts), verifies the
host identity against the pinned `host_key` before sending credentials or
secrets, gives the host a fresh single-use invitation and lets the agent
call back through `POST /node/v1/enroll`. The node arrives pending with
delivery held; approval stays `POST /api/v1/nodes/{id}/approve` with the
fingerprint the enrollment shows (callback approval).

```json
"controller": { "node_listen": "0.0.0.0:7404", "remote_enroll": {
  "callback_url": "https://ctl.example.internal:7404",
  "package_dir": "/var/lib/eridian/packages",
  "trusted_keys": ["ed25519:<base64>"],
  "credentials": [
    {"name": "deploy", "kind": "ssh_key", "user": "deploy", "key_file": "/etc/eridian/creds/deploy_ed25519"},
    {"name": "win", "kind": "winrm_basic", "user": "Administrator", "password_file": "/etc/eridian/creds/win.pass"}],
  "targets": [
    {"name": "sfo-07", "transport": "ssh", "address": "10.0.7.7:22", "host_key": "SHA256:<ssh-keygen -lf>",
     "credential": "deploy", "become": "sudo", "os": "linux", "arch": "amd64", "package": "eridian_1.2.3_amd64.deb"},
    {"name": "win-01", "transport": "winrm", "address": "10.0.8.1:5986", "host_key": "sha256:<cert sha256>",
     "credential": "win", "package": "Eridian-Node-1.2.3-x64.msi", "roles": ["agent", "edge"]},
    {"name": "edge-pre", "transport": "agent", "address": "edge.example:7405", "host_key": "sha256:<eridian identity>"}]}}
```
Preinstalled node: `"accept_enrollment": {"listen": "0.0.0.0:7405", "controller_ca": "sha256:<CA pin>"}`
(the CA pin is the last part of any invitation token). `concurrency` bounds
simultaneous attempts (default 4, ≤64).
- Transports: `agent` — a preinstalled node with `accept_enrollment
  {listen, controller_ca}` serves `POST /agent/v1/enroll`
  (`eridian.agent_enroll_request/v1`, service `node.accept_enroll`) with a
  self-signed certificate of its node key; the controller pins that key
  (`eridian identity` prints it, created on demand) and presents its
  CA-issued controller certificate, which the node checks against the
  pinned cluster CA (and the token's CA pin). `ssh` — OpenSSH
  `SHA256:` host key pin (no TOFU/known_hosts), key or password credential,
  optional `become: sudo` (`sudo -n`), installs a signed `.deb`/`.rpm`.
  `winrm` — HTTPS only, SHA-256 pin of the listener certificate, Basic
  auth (local admin; enable Basic on the HTTPS listener), installs the
  signed MSI (`START_SERVICE=0`, then `eridian enroll`, `eridian service
  start`). NTLM/Kerberos are not implemented.
- Packages: `package_dir/<name>` + `<name>.sig` = base64 Ed25519 signature
  of `eridian.package/v1\n<name>\nsha256:<hex>\n`, checked against
  `trusted_keys` (`ed25519:<base64>`) before connecting; the hash the host
  computes after upload must match before install. `tools/signpkg`
  (`genkey|sign|verify`) makes test keys and signatures.
- Secrets: credentials are file references (`key_file`, `passphrase_file`,
  `password_file`, owner-only permissions enforced on Unix) read per
  attempt. The token travels only on stdin into a 0600 file inside a
  private `mktemp` directory, is deleted right after `eridian enroll`, and
  the directory is removed after every attempt (also on cancel/shutdown;
  result in `cleanup`). Nothing secret reaches the resource, job payload
  or events.
- State: resource `remote_enrollment` (`renr_`, `eridian.remote_enrollment/v1`)
  driven by durable jobs `enroll.remote` (lease 2m, heartbeat; dedupe key per
  target, so one run per target). States `queued → connecting → installing →
  enrolling → awaiting_approval`, derived `approved`/`rejected` from the node,
  `failed`, `canceled`. Permanent errors (pin mismatch, untrusted package,
  bad credentials, wrong platform, already enrolled, identity mismatch)
  fail at once; others retry with backoff up to `max_attempts` (default 3,
  ≤10), each with a new invitation (the previous one revoked). If the key
  that called back differs from the host-reported or pinned key, the node
  is revoked. Controller shutdown leaves the job leased; it resumes after
  lease expiry.
- API (session + CSRF; `cluster.read` / `cluster.edit`):
  `GET /api/v1/remote-targets`, `POST/GET /api/v1/remote-enrollments`,
  `GET /api/v1/remote-enrollments/{id}` (ETag),
  `POST /api/v1/remote-enrollments/{id}/cancel|retry` (If-Match required).
  Cancel stops the running attempt (kills the remote command), removes
  uploaded files and revokes the unused invitation (or a node that already
  called back while still pending). Retry restarts failed/canceled runs.
- Audit: `remote_enrollment.created|updated` (each step),
  `remote_enroll.host_verified|host_key_mismatch|identity_mismatch|callback|failed`.
- Limits: no sweep of temp directories left by an attempt whose connection
  died (`cleanup: failed`; their token's invitation is already revoked);
  an existing node config on the host keeps its own `controller_url`.
## Console (`web/`, `internal/console`)

React 19 + TypeScript (Vite 7), source in `web/`, versions pinned exact in
`web/package-lock.json`. Node is a build-time tool only; the built bundle is
committed in `internal/console/dist` and embedded with `go:embed`, so
`go build` needs no Node and the binary needs no runtime besides itself.

```
npm --prefix web ci && npm --prefix web run build   # rewrites internal/console/dist
npm --prefix web run typecheck && npm --prefix web test
npm --prefix web run dev                            # proxies /api, /healthz to 127.0.0.1:7400
```

Controller mux: `/healthz`, `/api/...` keep JSON contracts; everything else
goes to `console.Handler`. Hashed `/assets/*` immutable-cached, other files
`no-cache` + ETag; extensionless paths (not `/api`, `/assets`, `/healthz`)
return `index.html` for client routes; unknown assets 404. Strict same-origin
CSP, no inline script, no CDNs or web fonts (`TestOfflineAssets`).
`web/src/api/client.ts` is the typed api/v1 client: errors become `ApiError`
with the wire `code`, revisions travel as `If-Match`/`ETag`, and responses are
schema-checked like `v1.CheckSchema`. Feature views add sections/areas in
`web/src/nav.ts` (also feeds search).

Accounts and My account (`web/src/accounts/`): `/accounts#customers|
team|cloud` (tabs follow `Session.permissions`; customer-scoped members see
Customers only, listed by the API's scope), details at
`/accounts/customers/{id}` (ownership/quota edit with an impact review that
blocks dropping claims or share links an owned service still uses, usage by
month, suspend/resume with the affected services, over-quota restore,
delete, change history) and `/accounts/team/{id}` (permission preview before
any role/scope/status change, sessions, MFA reset, access history, remove).
`/me` covers profile, password, effective access, TOTP MFA with one-time
recovery codes, sessions and own access history. Pure helpers in
`accounts/model.ts` (tested). Browser fixture: `go run ./tools/teamfixture`
(now also one owned service per customer).

## Control stream, cluster state and node health (`internal/control`)

Service `controller.control` (after `controller.enroll`) and node service
`node.control` (every node process, after `node.enroll`). One outbound
HTTPS long poll per node on the mutual-TLS node listener:
`POST /node/v1/control` (`enroll.RequireNode`, re-authenticated per
request, so revocation is immediate) with `eridian.heartbeat/v1` →
`eridian.control/v1`. The controller answers at once when the node's
desired snapshot revision differs from `applied_revision` (snapshot
included) or the agent has not seen this controller boot yet, otherwise
holds the request up to `heartbeat_seconds` (25s) and wakes it on change.
The next request is heartbeat, acknowledgment and poll at once.

- Snapshots (`eridian.cluster_snapshot/v1`): per node — its
  `NodeIdentity` (membership, delivery, maintenance), site and groups.
  Rebuilt whenever the event log's `LastSeq` advances (checked every 1s,
  and synchronously after this package's own writes); a node's revision
  moves only when its content hash changes. `control_nodes` (migration 4)
  keeps desired revision + hash, so restarts never bump or regress
  revisions. Agents apply any revision the controller sends (restored
  controller) and persist it in `<data_dir>/node/control/snapshot.json`;
  the last known state stays in force through partitions and restarts.
  Feature cards add snapshot fields additively in `control.build`.
  Features add snapshot fields additively in `control.build`.
  Rebuilds build every node's snapshot in parallel and outside
  the node-state lock, so heartbeats and health reads keep flowing; this
  package's writes call `reconcileCovering`, which returns once any
  rebuild that read the log after the write finished (concurrent writers
  share one rebuild).
  without one (`unknown` before the first). After a controller restart,
  nodes that were online get 60s from the restart before they are flagged.
  Heartbeat details are flushed every 30s; transitions are written at once.
- Agent loop: waits for an approved identity with a certificate; capped,
  jittered backoff 1s→10s forever (a longer cap let reconnects
  after a restart or healed partition run past the 60s stale grace); ≥1s between requests unless
  acknowledging; `Nudge()` sends a heartbeat now; probes (`AddProbe`,
  e.g. inventory) give `status`/`checks`; `InFlight` drives drain.
  `Snapshot()`, `Changed()`, `Status().Connected` for in-process consumers.
  A revoked snapshot or auth failure triggers `enroll.Client.Refresh`.
- Shutdown: the node listener's `OnShutdown` (`httpapi.Server`) releases
  held polls immediately.
- Operator API (session + CSRF; `cluster.read` / `cluster.edit`):
  `GET/POST /api/v1/sites`, `GET/PUT/DELETE /api/v1/sites/{id}` (If-Match;
  delete refused while nodes reference it), same for `/api/v1/groups`;
  `POST /api/v1/nodes/{id}/assignment|maintenance|delivery` (If-Match,
  no-op requests create no revision; `active` only for approved nodes,
  `draining` only from `active`); `GET /api/v1/nodes/{id}/health`,
  `GET /api/v1/node-health?connectivity=&after=&limit=`.
  `eligible` = approved ∧ active ∧ ¬maintenance ∧ online ∧ status≠failing;
  `drained` = draining and the node reported `in_flight` 0.
- Audit: `node.online|stale|offline|agent_restarted|status_changed|
  snapshot_rejected|drained` (actor node or system `control`),
  `node.assignment_changed|maintenance_changed|delivery_changed`,
  `site.*`, `group.*`.
## Backup, upgrade and recovery (`internal/backup`)

Operator guide: `docs/backup-upgrade-recovery.md`. `eridian backup
create|verify|restore`, `eridian upgrade check`.

- Archives: gzip tar, `manifest.json` first, then `controller/eridian.db`
  (`store.SnapshotFile` = `VACUUM INTO`, one read transaction, online-safe),
  `controller/ca/ca.crt`, `controller/ca/ca.key.enc` (passphrase ≥ 12 chars,
  PBKDF2-SHA256 600k, AES-256-GCM, AAD bound to CA pin). Verify/Restore
  check digests, `PRAGMA integrity_check`, schema history vs manifest and
  build (`store.Inspect`, read-only), CA pin, key decrypt + match.
- Restore: needs the store lock (`store.AcquireLock`; controller stopped),
  `--force` to replace state; stages, moves old dir to
  `controller.replaced-<time>` (kept), carries `backups/`, chowns to the data
  dir owner when root, revokes all `auth_sessions`, writes `restore.json`.
  Keyless archives reuse the CA in place (pin must match).
- Upgrades: `store.Options.BeforeMigrate` runs after applied migrations are
  checked and before pending ones on a non-empty database; the controller
  sets `backup.PreUpgradeHook` (keyless `pre_upgrade` archive in
  `<data_dir>/controller/backups`, newest 3 kept). Hook failure aborts Open
  with the schema untouched.
- Node rejoin: `enroll.Options.RejoinAfter/RejoinUntil` from `restore.json`
  (backup time, restore + 31 days). In that window `AuthenticateNode`,
  `Status` and `Rotate` adopt a valid CA-issued client certificate for an
  approved node whose serial the restored DB lacks, issued after the backup
  and newer than every certificate on record for that node (records cert +
  key, updates fingerprint, supersedes older certs, audits `node.rejoined`).
  Nodes enrolled after the backup must re-enroll.
## Shares and per-node folders (`internal/shares`)

Replication only: no share or membership write touches node delivery,
creates services or emits anything but `share.*` / `share_member.*` events
(publication is separate, see below). Controller `shares.Service` (routes only, no
lifecycle service; `Options.Reports` = `control.Service.ShareReports`,
`Changed` = `control.Service.Notify`). Session + CSRF, `cluster.read` /
`cluster.edit`:

- `GET/POST /api/v1/shares`, `GET/PUT/DELETE /api/v1/shares/{id}` (If-Match;
  PUT with nil policy keeps it; no-op writes make no revision; delete refused
  while members exist), `POST /api/v1/shares/{id}/pause`.
- Members: `GET /api/v1/shares/{id}/members` (after = node ID),
  `GET/PUT/DELETE /api/v1/shares/{id}/members/{node}` (PUT without If-Match
  creates, 201), `POST .../members/{node}/pause`,
  `POST /api/v1/shares/{id}/assignments` (bulk, one transaction, 1 MiB body),
  `GET /api/v1/nodes/{id}/shares`.
- Controller checks: node exists and is not revoked/decommissioned (pending
  may be pre-assigned); path valid for the node's OS (`apiv1.CleanLocalPath`:
  Linux absolute+clean, not `/`, not /proc /sys /dev /run /boot; Windows drive
  path, `/`→`\`, no UNC/device/drive root/\Windows/reserved names); no
  overlap (equal or nested, Windows case-insensitive) with the node's other
  memberships (`failed_precondition`, field `path`, detail `share_id`);
  ≤256 shares per node.
- Delivery: `control.build` adds `snapshot.shares` (approved nodes; hash
  field omitempty so share-less nodes keep their revision).
- Node `shares.Node` (`agent.shares`, `inventory.RootSource`): per
  membership rejects static `agent.roots` share IDs and overlaps with the data
  dir, static roots or earlier-accepted shares (symlinks resolved, checked
  before any write), then requires a listable folder, writable (temp
  `.eridian-partial-probe-*`) for receiving roles. A missing folder is
  created (leaf only, parent must exist) only for a receiving membership never
  accepted at that path. Accepted folders persist in
  `<data_dir>/node/shares.json`; one that later vanishes stays a root as
  `unavailable` (never recreated, index kept). States go out in
  `heartbeat.shares` (controller audits `share_member.state_changed`) and the
  `shares` health check (degraded on rejected/unavailable).
  `Node.TransfersAllowed` (accepted ∧ ¬paused ∧ schedule) and `Node.Share`
  (policy incl. bandwidth) are the hooks for replication.
- Inventory: `inventory.Service.Source` supervises roots at run time (removed
  root → index entries dropped, files untouched; path or exclusion change →
  full rescan); `Options.Exclude` skips excluded paths (tombstones indexed
  ones, never descends excluded dirs).
## Replication between nodes (`internal/transfer`)

Content moves node↔node only; the controller just tells members who their
peers are. Agents report `heartbeat.peer_address` (`agent.PeerAddress`);
the controller stores it as `node.peer_address` (audit
`node.peer_address_changed`, actor the node) and lists every other member
of a share on an approved node in `snapshot.shares[].peers` (`SharePeer`:
node, role, address). A revoked node drops out with the next snapshot.

**Share peer sets.** Agents that send
`heartbeat.capabilities: ["peer_sets"]` get memberships with
`snapshot.shares[].peer_set: true` and no inline `peers`; each share's
members are one shared document (`internal/control/peerset.go`) with its
own `epoch` (the controller boot that first built it) and `revision`, delivered in
`control.peer_sets[]` (`PeerSetUpdate`: `full` set, or upserted `peers` and
`removed` node IDs since the revision the agent acknowledged in
`heartbeat.peer_sets[]` (`PeerSetAck`), plus `hash` = `PeerSetHash` of the
result). The set lists every approved member (≤1001), the agent included;
the agent drops itself, verifies the hash (mismatch: drops the set and
acks nothing → full set next), persists sets in
`<data_dir>/node/control/peer_sets.json` and fills `NodeShare.Peers` in
`Agent.Snapshot()` so transfer/placement/peer authorization are unchanged.
A liveness/address/site/group change bumps one peer-set revision per share
and wakes members with a one-entry delta; no snapshot revision moves.
Change log 4096 entries per share (older acks, other epochs, or deltas ≥
half the set get the full set; an ack whose hash matches the current set
only moves epoch/revision). Each set's epoch, revision, member entry
fingerprints and last 512 log entries are persisted in
`control_peer_sets` (migration 9) in the rebuild's
transaction, before any agent is sent the revision; a restarted
controller (also after SIGKILL) keeps the epoch, diffs the rebuilt sets
against the fingerprints (changes while down become one more revision)
and serves deltas to agents that missed the last change. An ack at the
current revision with another hash (lineage rolled back by a restore)
gets the full set.
Agents without the capability keep inline peers. The controller keeps
each node's mode in memory (heartbeat capability; after a restart it is
inferred from the persisted snapshot hash, so no revision moves); a mode
change triggers one rebuild.

- Peer listener `agent.peer` (`agent.listen`): TLS 1.3 with the node's
  CA-issued certificate (`enroll.Client.PeerCredentials`), client
  certificate requested (so `/healthz` stays reachable) and required by
  `/peer/v1/*`. Both sides verify chain to the pinned cluster CA (client
  auth EKU, as issued) and CN = node ID; the client accepts only the node ID
  it dialed. Served only when the caller is listed as a receiving peer
  (`read_write`/`receive_only`), this member sends (`read_write`/
  `send_only`) and `shares.Node.TransfersAllowed` (active, unpaused,
  schedule); else `permission_denied` / `unavailable`.
- `GET /peer/v1/shares/{share}/inventory?base=N` → `eridian.inventory/v1`
  (streamed; 304 when current; `failed_precondition` → full resync).
  `GET .../manifest?path=&hash=` → `eridian.file_manifest/v1` (SHA-256 per
  chunk; chunk size = `ChunkSize(size)`, 4 MiB doubling so ≤16384 chunks;
  LRU-cached). `GET .../chunk?path=&hash=&index=` → raw bytes. Only the
  indexed version is served; a file whose size/mtime moved since indexing,
  or whose content no longer hashes to it, is `failed_precondition` with
  detail `reason=source_changed`. Reads go through `os.Root`.
- Receiver `agent.transfer` (`transfer.Replicator`, after `agent.shares`):
  for each receiving membership (active, allowed, local index complete) it
  polls each sending peer's inventory (10s ± jitter, backoff 5s→10m on
  failure, ≤8 at once) into `<data_dir>/node/transfer.db` (tables `peers`,
  `remote`, `pending`; deltas must start at the held generation, whole
  document in one transaction). Changed paths become durable `pending`
  work, re-planned hourly (repairs lost files). Version choice: version
  vectors, conflicts, deletions and retention (section below).
  Symlinks are not replicated; directories are created.
- Download (`agent.transfer.concurrency` at once): staging in
  `<share root>/.eridian-partial-staging/<hex>.part` + `.manifest` (never
  indexed; same volume, so promotion is a rename). Resume re-verifies the
  existing prefix chunk by chunk and keeps the longest valid prefix (torn
  writes discarded). Each chunk is verified before the next; a bad chunk
  is rolled back and refetched (3 attempts across sources, then
  `corrupt_chunk`, manifest dropped, prefix kept); the whole content must
  match the inventory hash (`corrupt`: staging dropped). Before fetching,
  free space must cover the rest + `min_free_bytes`; ENOSPC mid-write →
  `resource_exhausted`, staging truncated to the verified prefix, retry in
  1m. Source changes (`source_changed`) drop that source, then the
  version. Pause/schedule are checked per chunk.
- Promotion: fsync, source mode (non-Windows) and mtime applied, then
  `rename` over the destination only if the local file is still the one
  planned against (unindexed/changed local file → `local_changed`, retry
  10s; folder/symlink in the way → `conflict`, retry 10m); parent dir
  fsynced. The inventory then indexes the file and must arrive at the same
  hash, so only verified versions enter inventory.
- Rate limits: token buckets; `per_transfer` per download (receiver),
  `per_node` shared by all of a share's transfers into the node (receiver)
  and out of it (sender). Policy changes apply to running transfers.
- Health: check `transfer` degraded for 5 min after a failed transfer
  (disk full, unreachable, corrupt, conflict). Staging files of versions no
  longer pending are swept after 24h.
- Limits: every receiver polls every sending peer's inventory (placement,
  decides what it fetches and prefers local sources); NAT
  traversal not handled (peers need a reachable address).
## Replica placement and repair (`internal/placement`)

Replication only (no effect on publication). `share.policy.placement`
(`SharePlacement`, nil = full replication on every receiving member):
`copies` per zone (0 = every eligible member keeps every file, 1–16),
`site_ids` / `group_ids` filters (empty = all; IDs must exist on write,
`failed_precondition`, field `policy.placement.site_ids[i]`). Zone = site
(members without a site form zone `""`).

- Algorithm (`placement.New/Plan`, pure, used by controller and nodes):
  eligible = role receives (`read_write`/`receive_only`) ∧ site filter ∧
  ≥1 listed group. Available = eligible ∧ not lost. Per zone and path the
  holders are the top `copies` available members by rendezvous score
  `SHA-256(node ID ‖ 0 ‖ path)[:8]` (ties by ID); fewer available than
  copies → all of them (`insufficient`). Losing/adding a member moves
  only the paths it held/gains. `send_only` members are origins, never
  holders. Ineligible members receive nothing new and keep what they hold
  (remove the membership to free it).
- Lost (controller, `control.Service.LostReason`, `placement.LostReason`):
  node never reported (`never_connected`), connectivity `offline`
  (`OfflineAfter`, default 5m; stale does not count), or folder
  `rejected`/`unavailable` (`folder_unavailable`). Every transition is an
  event, so snapshots rebuild: `snapshot.shares[].peers[]` carry
  `site_id`, `group_ids`, `lost` (omitempty). A node never treats itself
  as lost.
- Node (`transfer.Replicator`): builds the plan from its snapshot; fetches
  a file only when it is a holder (directories go to every receiver);
  sources ordered available → senders → same zone → others. Plan
  fingerprint change re-evaluates every path, at most once per
  `ReplanGap` (1m) per share; hourly replan still repairs local losses.
  Under hashed placement it also polls the receiving peers of its own
  zone, and a receiving member serves its inventory, manifests and chunks
  to the share's receivers. Receiving peers whose inventory
  (confirmed within 5m) lists exactly the version senders decided (same
  hash and size) are fallback sources ranked after available senders and
  before lost ones, so copies are repaired when every sender is lost.
  They never take part in version decisions.
- Surplus and eviction (prior copies kept until verified): every
  `EvictInterval` (30s) a batch of ≤2000 local files is classified; copies
  this eligible node no longer holds are marked in `transfer.db` table
  `surplus` (since = first seen, reset on version change). After
  `EvictAfter` (10m) a copy is removed only if every holder of its zone
  lists this version or a newer one in an inventory confirmed within 5m
  (`peers.synced_ns`, refreshed on 304 too), a sending member also sees
  another available sending member with this version, and the file still
  matches its index row. ≤64 removals per pass. Each is recorded in
  `evicted` first; such tombstones are not user deletions (a later
  reassignment fetches the version again; conflict handling must not propagate
  them). State schema v2 adds both tables.
- Bounded repairs: only the lost member's paths move; downloads share
  `agent.transfer.concurrency`; replans rate-limited; eviction batches
  bounded. Disk pressure: existing free-space check (`resource_exhausted`,
  retry 1m, health degraded) per receiver; others continue.
- Local loss (`Replicator.repairLocal`): each step compares the
  share's local index generation with the last one seen; deletions in
  that local delta that some peer holds are queued at once
  (`state.markPaths`), so a file removed locally is fetched again within
  seconds of the scanner recording it (before: the hourly full replan).
  Files removed before the scanner ever indexed them still wait for that
  replan.
- Reports: `heartbeat.shares[]` adds `files`, `bytes` (local index),
  `free_bytes` (folder volume), `pending`, `surplus` (refreshed every
  10s; `Replicator.Reports` wraps `shares.Node.Reports`).
- API (session, `cluster.read`): `GET /api/v1/shares/{id}/placement` and
  `POST /api/v1/shares/{id}/placement/plan` (`eridian.placement_plan_request/v1`,
  dry run, nothing written) → `eridian.share_placement/v1`: mode, logical
  bytes/files (largest member report), full vs planned bytes, per zone
  members/eligible/available/lost, copies vs effective copies,
  `insufficient`, planned bytes, per node expected bytes (logical × copies
  ÷ available), reported files/bytes/free/pending/surplus,
  `over_capacity` (bytes still to place > free), lost reason; summary
  `under_replicated`, `insufficient_zones`, `over_capacity_nodes`. Only
  members on approved nodes count.
## Conflicts, tombstones, retention and restore (`internal/transfer`)

Multi-writer shares order versions by **version vector**, never by clock,
so clock skew and members rejoining after an outage cannot replace content
they have not seen.

- Vectors (`apiv1.VersionVector`, node ID → counter): stored per index
  entry (`internal/inventory`, schema 2: `entries.version`, own key
  `inventory.SelfKey` ".", exports substitute the node ID; schema 1
  upgrades in place, every entry `.:1`). A content change (kind, hash,
  target, deletion) bumps the own counter to max(old+1, Unix seconds) — a
  rebuilt index still produces versions above earlier ones; metadata-only
  changes keep the vector. The replicator announces what it is about to
  put in place with `Index.Expect` (peer vector + content); the next
  commit with that content adopts it instead of bumping (mismatch → normal
  bump of the version on disk). `Index.SetVersion` records merged
  histories (same content) without a new generation.
- Wire: `InventoryEntry.version` (omitempty, additive). Tombstones carry
  vectors; full inventories include them when asked (`?tombstones=1`,
  `Inventory.tombstones`), so a full resync still learns deletions.
  Receivers keep peers' tombstones in `transfer.db` `remote_deleted`
  (state schema 3; the upgrade drops peer state for a full resync).
- Decision per path (`transfer.decide`, pure): peer versions another peer
  version descends from are ignored. Local ⊇ peer → keep. Peer ⊃ local →
  take it (file fetched and verified, folder created, deletion applied).
  Concurrent, same content → merge vectors. Concurrent, different content
  → **conflict**: every member picks the same winner (content beats a
  deletion, then later mtime, then larger kind+hash). A member whose live
  local file loses first keeps it, verified, as
  `<stem>.conflict-<UTC mtime>-<hash8><ext>` next to it (deterministic, so
  members holding the same loser make the same copy), records it
  (`conflicts` table) and then takes the winner, adopting the winner's
  vector. The copy is a normal file and replicates. An edit always beats
  a concurrent deletion (resurrection, never loss); a deletion that
  descends from the local version propagates. Placement evictions (card
  12) keep the version's vector on the tombstone, so peers never take them
  for deletions. `receive_only` members ignore their own counter and
  mirror the winner of the versions not already included locally.
- Retention (`policy.retention`, days + versions, zero keeps none): a file
  replaced by a peer version, removed by a peer deletion, or replaced by a
  restore/resolution is first hard-linked (copied where links fail) into
  `<share root>/.eridian-partial-versions/<id>` (never indexed, served or
  replicated) and recorded in `retained`. Every `MaintainInterval` (30s)
  versions older than `days` or beyond the newest `versions` per path are
  deleted; unrecorded files there are swept after 1h.
- Operator actions (`eridian.share_action_request/v1`, controller only
  stores and delivers; content stays on members): `restore` (retained
  version ID) and `resolve` (conflict ID; `keep_both` | `keep_current`:
  copy retained then deleted | `keep_copy`: verified copy replaces the
  path, current retained). Stored as resource `share_action` (`sact_…`,
  ≤64 pending per member), delivered in `snapshot.shares[].actions` to
  that receiving member, executed once (`actions` table), staged and
  **verified against the recorded hash** before anything is put back (a
  corrupt retained copy fails the action, nothing changes). Results ride
  `heartbeat.shares[].action_results`; `control.Options.ShareActions` →
  `shares.Service.RecordActionResults` settles the record (done/failed,
  message, finished_at; node actor, audited), which drops it from the
  snapshot. Transient failures (local file not indexed yet, folder
  unavailable) retry. Restores and resolutions are new local edits, so
  they replicate everywhere.
- Reports: `heartbeat.shares[]` adds `conflicts` (open, ≤100, newest
  first), `conflict_count`, `versions` (≤200), `version_count`,
  `retained_bytes`. Conflicts whose copy was deleted are settled
  automatically. API (session): `GET /api/v1/shares/{id}/conflicts`
  (`eridian.share_conflicts/v1`), `GET …/versions?node_id=&path=`
  (`eridian.share_versions/v1`), `GET|POST …/actions`, `GET
  …/actions/{action}` (`eridian.share_action/v1`; POST needs
  `cluster.edit`).
- Limits: deletions and edits made by users while a member is offline are
  only detected once it rescans; folders are deleted only once empty
  (retried); a conflict copy name collision with a user file reuses the
  existing file. Console views are described below.

## Share management and placement views (console Shares)

- Code: `web/src/shares/` (`SharesPage`, `ShareDetail`, `Members`,
  `Placement`, `Conflicts`, pure helpers in `model.ts`) and
  `web/src/api/shares.ts` (wire types and calls for the
  endpoints; kept apart from `api/client.ts`). No new server API.
- `/shares`: list with search, state filter (active, paused, no members,
  under-replicated, open conflicts) and per-share health from
  `GET .../placement` and `GET .../conflicts` (at most 200 shares, 6
  requests at a time). Areas `#list`, `#placement`, `#conflicts`.
- `/shares/{id}#settings|members|placement|conflicts`: name, description,
  schedule windows, bandwidth, retention and exclusions (If-Match PUT,
  pending-change list); pause/resume, delete; members (paged, filter,
  edit role/path, pause, remove, bulk remove) and add by server, site or
  group through one all-or-nothing `assignments` call with separate
  Linux/Windows folders; placement cost (full vs planned bytes), coverage
  per site, under-replication, repair progress (held/planned bytes on
  available eligible members), surplus, per-member drilldown, and a
  policy editor whose `placement/plan` dry run shows planned movement per
  member before Apply; conflicts (resolve), retained versions (restore)
  and action history polled until members report.
- Verified by `internal/cli/placement_e2e_test.go`: one-copy-per-site
  placement puts each file on exactly one receiver, switching the share
  to full puts every file on both, no service exists and nodes stay held.
  `tools/fleetfixture` agents report placement figures, conflicts,
  versions and action results for browser checks.
## Published services and edge serving (`internal/publish`)

Publication is explicit and separate from replication: content leaves only
through a service. Controller `publish.Service` (routes only; `Changed` =
`control.Service.Notify`, `Folder` = live share reports). Session + CSRF,
`cluster.read` / `cluster.edit`:

- `GET/POST /api/v1/services`, `GET/PUT/DELETE /api/v1/services/{id}`
  (If-Match; identical PUT makes no revision; DELETE = unpublish),
  `GET /api/v1/services/{id}/targets` (`eridian.service_resolution/v1`).
- Checks: origin share, sites, groups and node IDs exist
  (`failed_precondition`); name unique; a (domain, path prefix, listener)
  binding belongs to one service (`already_exists`). Shares refuse deletion
  while a service uses them. Audit: `service.created|updated|deleted`.
- Placement (`publish.Selects/Delivers/Resolve`): nodes in any listed site
  or group plus listed node IDs, minus `exclude_node_ids`. `control.build`
  adds `snapshot.services` (`NodeService`) only for approved nodes with the
  edge role holding a delivered membership of the origin share (held,
  draining and maintenance nodes still receive it; omitempty hash keeps
  other nodes' revisions). Resolution states: serving, excluded, not_edge,
  not_approved, no_member, held, draining, maintenance, folder_unavailable.
- Edge (`publish.Edge`, services `edge.http` / `edge.https`, wired in
  `roles/edge`): routes by listener kind, Host (lowercase, port dropped;
  on HTTPS must equal SNI, else 421) and longest path prefix (`/p` → 308
  `/p/`). Gates in order: method GET/HEAD (405), node approved, not in
  maintenance, delivery `active` (held/draining → 503 + Retry-After), last
  controller contact (`Agent.Status().LastContact`, else snapshot
  `generated_at`) younger than `policy_ttl_seconds` (default 3600, 60s–7d;
  stale → 503), local share folder accepted by `shares.Node` (active or
  paused; else 503). An edge without the agent role serves nothing.
- Files: request rest must be a canonical portable path; served through
  `os.Root` at `<member folder>/<origin path>` (no `..`, no escapes);
  every component must not be a symlink (links refused, fail closed);
  `.eridian-partial-*` names, share exclusions (also
  lowercase on Windows) and non-regular files are 404; directories serve
  `index_document` or 404 (never listings; missing slash → 301).
  `http.ServeContent`: Range/multi-range/If-Range, If-None-Match (ETag =
  size-mtime), If-Modified-Since, HEAD. `InFlight` feeds heartbeats so
  drains complete.
- TLS: `publish.TLSConfig` picks the certificate whose DNS names cover the
  SNI name (exact or one-label wildcard); unknown names and no-SNI
  handshakes fail (no default certificate). TLS 1.2+. Managed/imported
  certificates, renewals, HTTP/2/3 and redirects: see the certificates section below.

## Proxy and object-storage origins, edge cache (`internal/publish`)

Contract: `api/v1/origin.go` (goldens `service_proxy.json`,
`service_cache.json`, `cache_purge_request.json`).

- Origin kinds: `origin.kind` empty/`share` = share folder;
  `proxy` = ordered `origin.endpoints` (max 8): `upstream` (http/https base
  URL, optional `host_header`) or `object` (S3-compatible, path-style
  `<url>/<bucket>/<key_prefix>/<path>`, SigV4 via `credential_ref`, or
  anonymous). Proxy services have no `share_id`; `publish.Delivers` treats
  them as member of every selected approved edge (edge-only nodes serve
  them). Tenancy: proxy services own domains only (no share link check).
- Delivery: `NodeService.origin_kind/endpoints/health_check/cache` plus
  `purge_seq/purge_floor/purges` (from resource `service_cache`, ID =
  service ID, via `publish.ReadServiceCaches` in `control.readState` and
  `publish.DecoratePurges` in `control.build`). Edge gates (approved,
  maintenance, held/draining, policy TTL, suspension) are unchanged and run
  before the proxy (`Edge.gate`); `Edge.Proxy == nil` → 503.
- Origin restrictions: edge dialer (`originTransport`) checks every
  *resolved* address with `apiv1.OriginAddrAllowed` (public only; loopback,
  RFC 1918, ULA, link-local incl. 169.254.169.254, CGNAT, reserved refused
  unless in `edge.allow_origin_networks`); no proxy env vars; redirects are
  relayed, never followed. Controller refuses literal non-public IPs unless
  in `controller.allow_origin_networks`. Object endpoints never get the
  client query (no `?acl`, listing) and never a bucket-root request.
- Credentials: `edge.origin_credentials[] {name, file}`; file JSON
  `access_key_id`, `secret_access_key`, `session_token`; re-read on
  mtime/size change; never sent to or stored by the controller; unknown ref
  fails the endpoint (502).
- Credential owners: `controller.origin_credentials[] {name,
  customers[]}` binds ref names to customer IDs (names only). An owned
  service may use only refs listing its customer; an unowned service only
  refs bound to no customer (unlisted or empty `customers`). Otherwise
  create/update/rollout fail `failed_precondition` on
  `origin.endpoints[i].credential_ref` (`internal/publish/credentials.go`,
  in the write transaction via `checkOwner`), audited as
  `service.credential_refused`. Customer-scoped members may pick any ref
  bound to their customer; other refs need infrastructure scope
  (`scope.go`). Delivery re-check: every snapshot rebuild runs
  the same check on stored services and active rollouts' previous specs
  against the current registry (`publish.HoldRefusedCredentials`, from
  `control.readState` via `control.Options.OriginCredentials`). Refused
  specs are held: absent from edge snapshots and zone routing (unreleased
  rollout nodes get no spec). Each is audited once per service revision and
  ref per controller process as `service.credential_refused` (actor
  system/publish, `delivery: held`; `NoteRefusedCredentials`). Covers
  services stored before 26b and registry edits followed by restart.
- Requests forwarded: GET/HEAD only; `cache.key_headers`, X-Forwarded-For
  (client IP, not appended), -Host, -Proto (upstream only); Range/If-*
  only on uncached passthrough. Never Authorization/Cookie. Responses:
  header allowlist (no Set-Cookie, no x-amz-*); object 403/404 → 404,
  other object errors → 502.
- Fallback/health (`health.go`): request order = healthy endpoints in
  configured order, then down ones as last resort. Connection error,
  timeout (`timeout_seconds`, connect → headers) or 5xx fails over and
  counts a failure; `unhealthy_threshold` consecutive failures mark down,
  `healthy_threshold` successes mark up. With `health_check.path`,
  `Proxy.Run` (service `edge.origins`) probes each endpoint every
  `interval_seconds` (2xx/3xx healthy); without it a down endpoint gets one
  half-open request per interval. All failed → 502 (504 on timeout) with
  Retry-After, unless a stale entry may be served.
- Cache (`cache.go`, `<data_dir>/edge/cache`, `edge.cache_max_bytes`
  default 10 GiB, LRU to 90%): body `<key>-<rand>.body` + atomic
  `<key>.meta`, written via `tmp/`; open removes temp files, bad metadata
  and orphan bodies, so restarts keep the cache. Key = SHA-256(service ID,
  digest(endpoints, index, key policy), path, normalized query per
  `cache.query` all/ignore/allowlist — empty for object-only services, key
  header values). Only GET 200s stored; never no-store/private/Set-Cookie/
  Vary outside key headers/over `max_object_bytes` (or half the cache).
  TTL: s-maxage > max-age > Expires−Date > `default_ttl_seconds`
  (`override_origin` forces default), capped by `max_ttl_seconds`;
  no-cache = revalidate always. Misses download the full object once
  (single flight per key, detached from the client, 10 min cap), then serve
  from disk with `http.ServeContent` (Range, If-Range, If-None-Match, HEAD).
  Unknown-length bodies over the limit are spilled and streamed uncached.
  Expired: conditional GET (ETag/Last-Modified) → 304 refresh
  (`X-Cache: REVALIDATED`); within `stale_while_revalidate_seconds` serve
  STALE + one background refresh; on origin failure within
  `stale_if_error_seconds` serve STALE. `X-Cache` HIT/MISS/STALE/
  REVALIDATED/BYPASS, `Age`.
- Purge API (`purge.go`, scoped like services: `service.read`/
  `service.edit` + `CheckCustomer`, out of scope = 404 + audit):
  `GET|POST /api/v1/services/{id}/purges` (`eridian.cache_purge_request/v1`
  paths exact / prefixes / all → 202 `eridian.cache_purge/v1`). Seq per
  service; last 64 retained, older fold into `floor`; `all` sets floor =
  seq−1. Entry with mark m (purge seq at fetch) is invalid if m < floor,
  m > seq (controller state went back) or a retained purge > m matches its
  request path — no clock dependence. Lookups drop entries lazily; Run
  sweeps disk on purge-seq change and every 30 s (also entries of services
  no longer delivered). Partitioned edges stop serving at policy TTL.
  Deleting a service deletes its `service_cache`.
- Not done here: HTTP/2-specific tuning, negative caching, per-edge origin
  health in heartbeats/console, lookup routing of proxy
  services (zone routing reads the replica index).

## Domains, certificates and listeners (`internal/certs`)

Contract `api/v1/certificate.go` (goldens `certificate.json`,
`certificate_request.json`, `service_tls.json`). Resource `certificate`
(`crt_…`), `certificate_key` (`<id>.<version>`: chain + AES-256-GCM sealed
PKCS#8 key, key = HKDF of the cluster CA key via `enroll.CA.DeriveKey`,
AAD = record ID), `acme_account` (`default`, sealed key + KID),
`acme_challenge` (ID = token). Keys never appear in API documents or audit
events.

- Sources: `managed` (ACME, exact host names, no wildcards — HTTP-01) and
  `imported` (PEM chain leaf-first + key; wildcards allowed). Every new
  version is validated before activation (`parseMaterial`: PEM
  certificates only, each signed by the next, key matches, DNS SANs,
  serverAuth, valid now; issued ones must cover every ordered domain).
  `current` + `previous` kept; state pending/active/failed, `expired` is
  derived on read.
- Domain validation: names must pass tenancy rules (`tenancy.CheckDomains`:
  claimed by the owner, by no other customer); services referencing a
  certificate (`Service.tls.certificate_id`) must share its owner and be
  covered by it (`certs.CheckService`, run in `publish` writes); updates,
  rollbacks and domain changes re-check every user; delete refused in use.
- Issuance (`Service.Run`, lifecycle `controller.certificates`, every 1m and
  on kick): due = never issued, renewal requested, or past `renew_after`
  (lifetime/3 before expiry, ≤30 days) and past `next_attempt_at`. Order →
  http-01 challenges stored → snapshots deliver `challenges` to approved
  edges whose services bind that domain → wait until every online such edge
  applied the snapshot (`control.Service.Acknowledged`, ≤60s; none at all =
  failure "no online edge serves …") → accept → finalize with a fresh P-256
  key → validate → activate (old current becomes previous). Challenges are
  removed after every attempt and at start.
- Failure never touches the active version: `renewal.failures`,
  `last_error`, `next_attempt_at` = now + 1m·2^(n−1) (≤12h); first issuance
  failure = state `failed`. Rollback (`POST …/rollback`, If-Match) swaps
  current/previous when previous is unexpired and still covers its users;
  managed renewal then holds 24h. `POST …/renew` forces an attempt.
- API (session + CSRF, `service.read`/`service.edit`, customer-scoped like
  services, out of scope = 404): `GET/POST /api/v1/certificates`,
  `GET/PUT/DELETE /api/v1/certificates/{id}` (If-Match), `POST
  /api/v1/certificates/{id}/renew` (202), `POST …/rollback`.
- Delivery: `control.Options.TLS` = `certs.Service.ReadDelivery` in the
  snapshot transaction; `build` adds `snapshot.certificates` (active versions
  referenced by the node's services, key included) and `challenges`, both in
  the snapshot hash. Agents persist snapshots 0600 in a 0700 dir.
- Edge (`publish.EdgeTLS`): per SNI name, prefer a valid snapshot
  certificate referenced by a service for that name, then any snapshot
  certificate, then local files; else the first covering one (expired);
  none → handshake fails. ALPN `h2` only when an https service for the name
  sets `tls.http2`. `edge.quic_listen` runs `publish.H3` (quic-go) accepting
  only names with a `tls.http3` service; HTTPS responses of those carry
  `Alt-Svc: h3=":port"; ma=86400`. HTTP listener: `/.well-known/acme-challenge/<token>`
  for a pending challenge of the Host is answered first (other paths fall
  through, e.g. an external webroot); `tls.redirect_http` services answer
  308 to `https://host[:public_https_port]<uri>` after the delivery gates.
  Local files changing on disk are reloaded; a broken file keeps the last
  good certificate.
- Tests: `internal/certs` (import validation, versions, rollback, key
  sealing, ACME issue/renew/failure/backoff via `internal/certs/acmetest`
  local CA), `internal/publish/tls_test.go` (SNI choice, rotation, file
  reload, h2, HTTP/3, redirect, challenge), `roles/controller`
  `TestManagedCertificateEndToEnd` (real control stream + edge).
- Not here: console UI, DNS-01/wildcard issuance, OCSP stapling,
  lookup-role HTTPS (13b), certificates for zone edge host names.
## Service revisions and staged rollout (`internal/publish`)

Contract `api/v1/rollout.go` (goldens `service_draft.json`,
`service_draft_request.json`, `service_preview.json`, `rollout_request.json`,
`service_rollout.json`, `service_drift.json`). Code: `draft.go`,
`rollout.go`, `rollout_http.go`; control side `control.Service.ServiceAcks`,
`Redeliver`, `Drifted`.

- Drafts (resource `service_draft`, `sdr_…`): a spec for an existing
  service (`base_revision` = its revision when drafted; spec defaults to
  the current one) or a new one (service ID reserved). Stored even when
  invalid; `PUT` with `base_revision` = current rebases a stale draft.
- Preview (`GET /api/v1/drafts/{id}/preview`): every problem, not just the
  first — stale base (`revision_mismatch`), rollout in progress, no-op,
  `Service.Validate`, refs, binding conflicts, origin/cert/tenancy
  (`checkOwner`), and zone routes (`checkRoutes`: proxy origin while
  routed, hostname+prefix already routed, route left without an edge in
  its site/fallback = error if it had one, else warning). Targets compare
  `Resolve` before/after per node: add/remove/update/unchanged/none.
- Rollout (`POST /api/v1/drafts/{id}/rollout`, If-Match draft): refused
  with the first error problem; otherwise in one transaction the service
  takes the new revision, resource `service_rollout` (ID = service ID,
  latest rollout, keeps `previous` spec + frozen node plan) is written and
  the draft deleted. Plan = every node either spec delivers to; order =
  stage `node_ids` first, then node ID; position p is in the first stage
  with p < ceil(percent·N/100). Strategy: stages (≤10, cumulative, last
  100), `manual`, `bake_seconds`, `stage_timeout_seconds` (default 900),
  `max_failed_nodes`, `disconnected` skip|wait.
- Delivery: `publish.ReadRollouts` in `control.readState`;
  `Rollouts.Effective` gives unreleased nodes (and nodes outside the plan)
  the previous spec, or nothing for a new service, in `build`
  (`NodeServicesWith`) and `routing.Build` (`Inputs.Effective`: a route
  lists only edges whose own spec delivers it; route fields follow the
  new spec).
- Acks: control keeps each node's last 8 desired snapshots' service
  revisions (memory only) so the acknowledged snapshot revision tells
  which service revision a node applied. A node is applied when
  applied = desired ∈ {target, 0} and the snapshots were built from an
  event-log position at or after the one first seen with that rollout
  revision (`seqTracker`), so a not-yet-rebuilt snapshot never counts.
  Status per node: pending, applying, applied, failed (apply error or
  timeout), disconnected, skipped (no longer an approved edge).
- Runner (`publish.Service.Run`, lifecycle `controller.rollouts`, every
  2s): running rollout with failures > max → paused (message names up to
  3 nodes); complete stage → `stage_complete_at`, then auto-advance after
  bake (manual waits for `advance`); last stage complete → completed;
  service revision ≠ `to_revision` → superseded. Writes only on
  transitions. Disconnected nodes under skip never block; they apply on
  reconnect (shown applied later).
- Actions `POST /api/v1/services/{id}/rollout/{advance|pause|resume|rollback}`
  (If-Match rollout). Rollback (running/paused/completed, service still at
  `to_revision`) re-validates the previous spec and writes it as a new
  revision on every node at once; for a new service it unpublishes it
  (rollout removed too). Resume restarts the stage timer.
  `PUT /api/v1/services/{id}` is refused while a rollout is running or
  paused; `DELETE` always works and removes the rollout.
- Drift: `GET /api/v1/services/{id}/drift` (in_sync / pending / drifted /
  failed / disconnected per node); `POST …/drift/reconcile` re-sends
  snapshots of pending/drifted connected nodes (`Redeliver`: new snapshot
  revision, same content). The runner also re-sends to
  `Drifted(DriftGrace = 2m)` nodes, once per grace per node.
- Scope: like services (`service.read`/`service.edit`, out of scope =
  404 + audit); drafts check both the spec's and the service's customer.
- Tests: `internal/publish/rollout_test.go` (plan, partial deployment,
  stale acks, failure pause/resume, timeouts, skip/wait disconnected,
  manual/bake, rollback, new-service rollback, validation and zone
  routes), `internal/control/acks_test.go`, `internal/routing/build_test.go`,
  `roles/controller` `TestRolloutEndToEnd` (3 real agents: canary stage,
  disconnected node, reconnect, rollback, redeliver) and
  `TestRolloutCustomerScope`.
- Not here: console UI; per-service apply results from edges
  (acks are per snapshot); lookup route fields switching per edge
  mid-rollout.
## First-install wizard (`internal/setup`)

After the owner exists, the console (`/setup`, the auth `SetupURL`) walks
owner → cluster name → join first server → approve identity → first share →
finish. Progress lives in resource `cluster`/`main` (`eridian.cluster/v1`,
`setup` block: mode, invitation, node, share, completed); invitation, node
and member state are always re-read from `enroll`/`shares`, so reloads,
restarts and partial failures resume (node derived from the invitation's
`node_id` when not recorded; a share created by a failed attempt, or an
unassigned share of the same name, is reused). Every write needs
`setup.manage` (owners only) and `If-Match` = wizard revision (none only to
name a new cluster); after finish all of them answer `failed_precondition`
with detail `reason=setup_completed` (other reasons: `cluster_unnamed`,
`server_joined`, `no_local_agent`, `no_node_listener`,
`server_not_approved`, `steps_incomplete`).

- `GET /api/v1/setup/wizard` (`cluster.read`) → `eridian.setup_wizard/v1`
  + ETag: steps (done/current/pending/skipped), cluster, invitation (never
  the token), node, share, member, suggested `controller_url` (node_listen
  host, else public_url host, else the request host — sanitized because it
  lands in shell commands), `local_node`, copyable `commands`
  (enroll/validate/recovery, linux/windows, token as `<invitation-token>`).
- `PUT /api/v1/setup/cluster` (`eridian.cluster_request/v1`).
- `POST /api/v1/setup/join` (`eridian.setup_join_request/v1`, mode
  `single_host|invitation`, `expires_in`) → `eridian.setup_join/v1`.
  Always issues a new invitation and revokes the previous unused one
  (lost-token recovery). `invitation`: the token and enroll commands appear
  only in this response. `single_host`: the controller hands the token to
  the in-process agent's `enroll.Client` (`roles.Build` passes it to
  `controller.ServicesWith` when the process also runs `agent`); it never
  leaves the process. An in-process identity already enrolled with this
  CA is adopted instead. Refused while a first server is pending/approved.
- Approval stays `POST /api/v1/nodes/{id}/approve` (fingerprint).
- `POST /api/v1/setup/share` (`eridian.setup_share_request/v1`) creates the
  share and places it on the approved node (role default `read_write`); the
  step is done only while the node has not rejected the folder.
- `POST /api/v1/setup/complete` (`eridian.setup_complete/v1`,
  `skip_servers`) — without skip the node must be approved with a share;
  skipping revokes an unused invitation.
- Audit: `setup.cluster_named|join_started|share_created|finished` plus
  `cluster.created|updated`. No token in any event.
- CLI: `eridian node status [--json]` reads `<data_dir>/node` only and
  exits 0 when approved with a valid certificate, else 1 with a `Next:`
  hint. Linux commands run node CLI as the service user
  (`sudo -u eridian eridian enroll …`) so identity files stay readable by
  the service.
- Console: `web/src/setup.tsx` (owner creation, sign-in, wizard); `App`
  gates the shell on `GET /api/v1/setup` + `GET /api/v1/session`, sends
  `X-CSRF-Token` on writes, and shows a "Continue setup" banner until the
  wizard is finished.
## Zone routing and lookups (`internal/routing`)

Zone routes (`/api/v1/zones`, cluster.read/edit, If-Match) bind one
service in one site to a zone hostname answered by that site's lookup
nodes. Writes check: service and sites exist, lookups have the lookup role,
are in the site and not revoked/decommissioned, one route per (service,
site), (hostname, service path prefix) unique. Audit `zone.created|updated|deleted`.

- Delivery (`routing.Build`, called from `control.readState`): each
  approved listed lookup gets `snapshot.routes[]` = binding + share
  exclusions + suspension + edges of the site, then of the fallback site:
  nodes the service is delivered to (`publish.Delivers`) with host
  `<label>.<edge_domain>` (`apiv1.EdgeLabel`: node name if a DNS label,
  else first hostname label), peer address and state
  (serving/held/draining/maintenance). Edges without a label, or whose
  host equals any zone hostname (loop) or another edge's host, are left
  out. Each such edge's `NodeService` gets `edge_hosts` (accepted by
  `publish.Edge` like domains — destination authorization: an edge never
  accepts a sibling's host) and `lookup_node_ids`.
- Edge side (`routing.EdgeServer`, agent peer listener, mutual TLS):
  `GET /peer/v1/routing/status` (`eridian.edge_status/v1`, gates from
  `publish.Edge.ServiceStatus`, rate over ~30s of `BytesServed`, capacity
  `edge.capacity_bytes_per_second`, default 1 Gbit/s) and
  `GET /peer/v1/routing/shares/{share}/inventory?base=N` (the share
  inventory, delta or full, 304 when current). Only lookups listed in a
  delivered service's `lookup_node_ids`, only for those services/shares.
- Lookup (`routing.Lookup`, services `lookup.routing` + `lookup.http` on
  `lookup.listen`): replica index `<data_dir>/node/routing.db` (SQLite,
  per (edge, share) generation, deltas applied only on matching base,
  persisted so restarts keep routing), status probes every 5s (health
  expiry 15s), index sync every 10s (index expiry 2m). Requests: Host +
  longest prefix → route; GET/HEAD only (405); suspended → 403; no
  controller contact within the service's `policy_ttl_seconds` → 503;
  invalid/hidden/excluded paths and directories without index document
  → 404. Candidates = route edges with state serving, fresh status saying
  serving, fresh index listing the path, host ≠ any zone hostname. Local
  site first; the fallback site only when no local candidate; never a
  third site. Strategies: least utilization (bytes/s ÷ capacity), least
  connections (reported in_flight + redirects issued since that report),
  smooth weighted round robin (weight = capacity MiB/s), consistent hash
  `Cache-Control: no-store`. No candidate: 503 when any index (even
  expired) lists the file, no index is fresh yet, or a live
  edge — state serving, fresh status serving the service — has an
  unknown/expired index (it may hold the file); else 404. Edges with
  expired health or not serving do not hold back a 404.
- Bounds: a lookup in a controller outage keeps its snapshot and edge
  views up to the policy TTL. Route configuration UI: console Delivery
  section below.
- HTTPS: `lookup.tls_listen` (+ optional `lookup.certificates`
  local PEM files, absolute paths, reloaded on change; `lookup.listen`
  becomes optional when tls_listen is set) runs `lookup.https`
  (`Lookup.ServerTLS` = `publish.EdgeTLS` with `Names: Lookup.TLSNames`):
  TLS 1.2+, HTTP/1.1. A handshake is accepted only when SNI is the
  hostname of a route whose service binds https; other names, edge hosts
  (even under a wildcard certificate), no SNI, and http-only zones are
  refused (`publish.ErrNoCertificate`). Certificate: the route's
  `NodeRoute.certificate_id` (= service `tls.certificate_id` when https
  is bound, delivered to the lookup in `snapshot.certificates` via
  `certs.Delivery.ForRoutes`) when it covers the name, else another
  delivered or local certificate covering it. The service certificate
  must therefore cover the zone hostname (e.g. a wildcard), or local
  files are needed. Host ≠ SNI → 421. Route tests still probe
  `lookup_http` only; no `lookup_https` heartbeat listener kind yet.
- Bounds: a lookup in a controller outage keeps its snapshot and edge
  views up to the policy TTL. Lookups listen on plain HTTP only (no TLS
  listener yet). Route configuration UI: console Delivery section.
- Probe pool: probes and index syncs share a worker pool sized
  `probeWorkers(edges + indexes)` = items/4 within [8, 256], resized each
  step, so a lookup covering 500 edges keeps every health fresh at up to
  ~1 s round trip (a fixed 8 expired health at 200 ms). Measurements and
  limits: `docs/fleet-scale.md`.

## Publishing and route tests (console Delivery)

- Console `web/src/delivery/*`: `/delivery#services` publishes a share
  (service API; shows `/services/{id}/targets` resolution),
  `#zones` creates zone routes and assigns lookup hosts (Combobox over
  `GET /api/v1/fleet?role=lookup&site=`), `#test` runs a route test.
  Delivery API helpers live in `web/src/delivery/api.ts`, not client.ts.
- Listener addresses: heartbeats carry `listeners`
  ([]`{kind: lookup_http|edge_http|edge_https, address}`, from
  lookup.listen / edge.listen / edge.tls_listen; unspecified host -> `:port`,
  filled with the connection's source address like peer_address); the
  controller stores them on the node (`node.listeners`,
  `control.Service.SetListeners`, event `node.listeners_changed`).
- `POST /api/v1/zones/{id}/test` (cluster.read; `eridian.route_test_request/v1`
  {path incl. query, method GET|HEAD, lookup_node_id?} ->
  `eridian.route_test/v1`): `routing.Service.TestRoute` sends GET to the
  lookup's `lookup_http` address with `Host: <zone hostname>` and
  `Eridian-Trace: <token>`, never follows redirects, then sends the chosen
  method to the redirect target's edge listener (node found by
  `EdgeHost(node, edge_domain)`, TLS SNI = edge host) reading at most 1 MiB
  (bytes, sha256, ≤1 KiB text preview). Outcome served | rejected |
  edge_failed | lookup_unreachable. Only these diagnostic requests touch the
  controller.
- Trace token (`routing.TraceToken`): `mrt1.<b64 claims {h,u,e}>.<b64 sig>`,
  ECDSA-SHA256 by the cluster CA key (`enroll.CA` implements
  crypto.Signer) over `eridian-trace/v1\n` + claims, valid 60 s for one
  host + request URI. Lookups verify against their pinned CA
  (`Creds.PeerCredentials`); invalid or absent tokens change nothing.
- With a valid token the lookup answers with the normal status and
  headers but body `eridian.route_trace/v1`: matched route, resolved share
  key, strategy, selected node, fallback flag and every candidate edge with
  index/status age, load and reject reason (held, draining, maintenance,
  index_unknown, index_expired, file_not_held, health_unknown,
  health_expired, probe_failed + probe error, not_serving + edge detail,
  loop, fallback_not_needed). An edge whose latest status probe failed
  (`probe_failed`) is passed over while any other edge of the local or
  fallback site is eligible, and used only as a last resort until its
  health expires; failed probes retry after 1 s, 2 s, 4 s …
  capped at the probe interval.
  `Lookup.choose` records these without changing the decision.
- Browser fixture: `go run ./tools/routefixture -host 127.0.0.2` (controller,
  3 agent+edge nodes in SFO/LAX — sfo-edge-02 held — and 2 lookups, share
  web-assets; `-publish` also creates service + zone). Use a distinct
  loopback host per fixture: browser cookies ignore ports.

## Delivery and Zones controls (console Delivery)

- Tabs `#services #origins #domains #rollouts #zones #test` (`web/src/delivery/`).
  `ServiceForm.tsx` + `serviceModel.ts` edit every ServiceRequest field: origin
  kind (share folder / proxy endpoints in fallback order, health check, cache
  policy), listeners, TLS (certificate combobox with coverage hint, redirect,
  h2, h3), placement (sites, groups, servers, exclusions). New services are
  POSTed; existing ones change only through a draft (`Change…` → `#rollouts?draft=`):
  preview (problems, per-server change), rebase when stale, staged strategy
  (percent + canary servers, bake, timeout, tolerated failures, disconnected
  policy, manual), then advance/pause/resume/rollback and drift reconcile.
  Origins tab: endpoint table + scoped purges (paths/prefixes/all, history).
  Domains tab: domain → service/listener/certificate bindings; certificates
  managed (ACME) or imported, renew, replace PEM, rollback to previous.
- Zones: every zone field editable (hostname, edge domain, site, lookups,
  strategy, fallback); `Redundancy` asks each lookup separately
  (`trace_only`) and shows connectivity and reported listener.
- Route test failure simulations: `RouteTestRequest.simulate`
  {`edge_offline` | `edge_stale` | `site_unavailable` | `lookup_offline`,
  optional `node_ids`; default = the lookup's normal choice, found with a
  baseline trace}. Edge scenarios travel as signed claims in the trace token
  (`traceClaims.Sim`), so clients cannot forge them; the lookup applies them
  in `choose` for that request only and marks `RouteTrace.simulated` /
  `RouteCandidate.simulated`. A lookup that ignores them (older version) makes
  the controller answer failed_precondition, never a real decision labelled
  simulated. `lookup_offline` is controller-side: the next lookup of the zone
  is asked (none left: `lookup_unreachable`). `trace_only` skips the edge hop.
- Traced requests are dry: `Lookup.pickEdge` uses `wrrState.peek` and does
  not count a redirect, so tests (and the console's 3 s live candidate
  refresh) never shift production balancing.
- File choices: `GET /api/v1/zones/{id}/files?dir=/prefix/sub/` (cluster.read)
  signs a listing token (`traceClaims.List`); the lookup answers
  `eridian.route_files/v1` from its replica index (`replicaIndex.children`,
  direct children, edge counts, hidden/excluded left out, at most 500).

## Customers, ownership and quotas (`internal/tenancy`)

Controller service `controller.tenancy` (after `controller.control`) plus
routes. Session + CSRF, `customer.read` (operator, viewer) /
`customer.edit` (operator); owners hold both.

- API: `GET/POST /api/v1/customers`, `GET/PUT/DELETE /api/v1/customers/{id}`
  (If-Match; identical PUT makes no revision; DELETE refused while the
  customer owns services, usage history kept),
  `POST /api/v1/customers/{id}/suspension` (`eridian.customer_suspension/v1`,
  If-Match), `GET /api/v1/customers/{id}/usage?period=YYYY-MM`
  (`eridian.customer_usage/v1`, per-service breakdown). Customer responses
  carry live `state` (active/suspended/over_quota) and current `usage`.
- Ownership (checked in the writer's transaction): a claim `example.com`
  covers itself and subdomains; claims never overlap between customers
  (`already_exists`). `service.customer_id` (optional) — an owned service may
  use only its customer's claims and shares linked to it; any service using
  a claimed domain must be owned by the claimant; unowned services use
  unclaimed domains only (`failed_precondition`). Customers cannot drop a
  claim or share link an owned service still uses. Share links grant
  publication rights only; replication is untouched; shares may be linked
  to several customers. Hook: `publish.Options.Tenancy`
  (`CheckService`, `Suspension`).
- Metering: `publish.Edge` counts requests that passed every delivery gate
  and response body bytes per service (`Edge.Usage`, cumulative per process)
  → `heartbeat.usage` (`control.Agent.Usage`). `control.Service` passes only
  services in the node's snapshot to `Options.Usage` = `tenancy.Record`
  (memory), flushed every 10s (`Flush`): per (node, service) the last
  cumulative counter + agent boot is kept in `tenancy_counters`, the
  difference goes to `tenancy_usage` (UTC month, customer, service), so
  retried/reordered heartbeats count once. Bounds: counts not yet
  reported when an edge process stops are lost (≤ one heartbeat); usage
  of a service after it left the node's snapshot is dropped.
- Quotas: `quota.requests` / `quota.bytes` per month (0 = unlimited),
  `action` `advisory` (record only) or `suspend`. `evaluate` after each
  flush and every customer write: over quota → `tenancy_quota` row
  (`enforced` for suspend) + `customer.quota_exceeded`; back under (raised
  quota, new month, action change) → row removed + `customer.quota_cleared`
  (`reason` quota_changed/period_ended).
- Suspension delivery: `control.readState` adds `tenancy.Blocked`
  (operator suspension first, then enforced overage); `control.build` sets
  `NodeService.customer_id` and `suspended` (`customer_suspended` /
  `quota_exceeded`). Edges answer 403 `permission_denied`, details
  `reason`, `Cache-Control: no-store`, before node gates; the binding stays
  so resuming needs no placement. A partitioned edge that never receives
  the suspension stops at the latest after `policy_ttl_seconds` (503).
  Lookups must apply the same rule. `ServiceResolution.suspended`
  explains it. Edges older than this build ignore `suspended` — upgrade
  edges with the controller.
- Restore: all state is in `eridian.db`, so backups carry customers,
  ownership, suspension, usage and quota rows; usage counted after the
  backup is recounted from edges' cumulative counters on their next
  heartbeat (same boot).
- Audit: `customer.created|updated|deleted|suspended|resumed|quota_exceeded|quota_cleared`.

## Fleet management (`internal/fleet`)

Owns no state: reads nodes and share memberships from the store and joins
live health (`control.Service.HealthFor`); every change goes through the
owning service (enroll: approve/revoke/decommission; control: delivery,
maintenance, site/groups; shares: memberships), so events stay per node.

- `GET /api/v1/fleet` → `eridian.fleet_page/v1`: filters `q` (name, host,
  ID, fingerprint, peer address), `site` (ID or `none`), `group`, `share`,
  `membership`, `delivery`, `maintenance`, `connectivity`, `role`, `version`,
  `os`; sorted by name then ID; filtered *before* paging (every page but the
  last is full; opaque cursor = name+ID key). Default 50, max 1000. Carries
  `matching`, `total` (excludes decommissioned), fleet `counts`, `versions`.
  Decommissioned nodes are listed only with `membership=decommissioned`.
- `POST /api/v1/fleet/actions` (`eridian.fleet_action/v1`, ≤1000 nodes,
  body ≤512 KiB) → `eridian.fleet_action_result/v1`: per-node revision
  checks and results, never all-or-nothing. `approve` requires each node's
  confirmed fingerprint (the console matches fingerprints the operator
  pastes). Snapshots are rebuilt once per request (`control.WithBatch`
  skips the per-write full reconcile): 500-node approve/release ≈ 0.3 s.
- `POST /api/v1/nodes/{id}/decommission` (If-Match): only with delivery
  held (drain, then hold); revokes certificates, retires keys, clears the
  peer address, then deletes the node's share memberships (reported in
  `Eridian-Detail`). Audited `node.decommissioned`.
- `GET /api/v1/nodes/{id}/services` (`internal/publish/nodes.go`) →
  `Page[eridian.node_service_placement/v1]`: every service selecting the
  node with the state `Resolve` reports for it.
- Console: `web/src/servers/` — tabs `/servers#inventory|enrollment|sites`,
  filters in the query string, detail at `/servers/nodes/{id}`. Enrollment
  shows incoming invitations (commands from the wizard templates) and
  outgoing remote enrollment jobs with retry/cancel.
- Browser fixture: `go run ./tools/fleetfixture -dir .fixture/fleet` starts
  an isolated controller on 127.0.0.1:7480 with 500 nodes enrolled over
  mTLS, 300 live agents and failing remote targets (owner
  `owner@fleet.test` / `fleet-fixture-password`, fixture only).
## Stored credentials (`internal/secrets`)

Generic controller-side store for secret material entered in the console
(v25). First consumer: cloud accounts; SMTP passwords, ACME accounts,
remote-enroll SSH/WinRM, bucket origin keys and MCP config can register
kinds later without API changes.

- Entry: resource `stored_credential` (`scred_` ID) with `{kind, name,
  created_by, created_at, rotated_at}`; the secret bytes are write-only.
  They are sealed with AES-256-GCM (AAD = schema label + ID + kind, so a
  file cannot be swapped onto another entry) under a 32-byte controller
  master key and written to `<data_dir>/controller/secrets/<id>.sec`
  (dir 0700, files and `master.key` 0600, temp + fsync + rename + dir
  fsync, writes serialized). Group/other-readable files are refused. The
  master key sits next to the files: this protects database dumps, copied
  files and backups, not a full read of the controller's data directory.
  No certificate-key encryption existed to reuse (backups seal the CA key
  with the passphrase; that sealing is reused for backups below).
- Kinds (`secrets.Kind`): `Prepare` (validate input, return bytes to
  store), optional `Check` (Test connection; create/rotate store nothing
  unless it passes), `BeforeRotate` (veto), `Rotated` (after commit),
  `UsedBy` (delete refused while > 0), `ReadPerm`/`EditPerm` (default
  cluster.read/cluster.edit). Consumers read bytes with
  `Service.Read(ctx, id, kind)` (kind must match).
- API (session + CSRF; cluster.read baseline, then the kind's grant):
  `GET /api/v1/credential-kinds`, `GET /api/v1/credentials?kind=`,
  `GET /api/v1/credentials/{id}` (ETag; `used_by`),
  `POST /api/v1/credentials/test` (`{kind, data}` → `eridian.credential_check/v1`),
  `POST /api/v1/credentials` (`{kind, name, data, password, code}` → 201),
  `POST /api/v1/credentials/{id}/rotate` (If-Match; `{data, password, code}`),
  `DELETE /api/v1/credentials/{id}` (If-Match; `reason=credential_in_use`).
  Create and rotate need a fresh re-authentication:
  `auth.Service.Reauthenticate` checks the current password under the
  sign-in throttle and, with MFA on, consumes a TOTP/recovery code; API
  credentials (bearer) are refused. No response, event or log carries data.
- Audit: `stored_credential.created|updated|deleted` (kind, name, re-auth
  factor, checked account), `stored_credential.tested|check_failed|
  rotate_failed`, `user.reauth_failed`. Redaction also covers
  `service_account_key`.
- Backups: full archives (passphrase) carry the master key and the sealed
  files as one member `controller/secrets.enc` sealed with the CA-key
  passphrase key (AAD `eridian.backup_secrets/v1`; manifest refuses the
  member without keys); `--no-keys`/pre-upgrade archives omit it and an
  in-place restore keeps the current files; restore writes them back 0600
  in a 0700 directory, owned like the rest of the restored state. Older
  builds reject archives carrying the new member.

## Cloud accounts and provisioning (`internal/cloud`)

Service `controller.cloud` (after `controller.enroll`). Provider-neutral:
adapters implement `cloud.Provider` (`Validate`, `Catalog`, `Create`
`cloud.Options.Providers` (AWS, Azure and GCP
wired in the controller). Sizes may carry `os` (license-included price):
estimate refuses an image of another OS. Disks may list billing `tiers`
(`{name, max_gib, monthly_usd_micros}`): the estimate then prices the
smallest tier holding `disk_gib` instead of `disk_gib × per-GiB`.
refuses an image of another OS.
`internal/cloud/fake` is an in-memory provider with failure injection for
tests and fixtures. Nothing contacts a real provider in tests.

```json
"controller": { "cloud": {
  "callback_url": "https://ctl.example.internal:7404",
  "enroll_timeout": "30m", "concurrency": 4,
  "credentials": [{"name": "aws-prod", "provider": "aws", "file": "/etc/eridian/cloud/aws-prod.json"}]}}
```
- Secrets: an account stores only `credential_ref`; the file (adapter's
  format, owner-only on Unix, ≤64 KiB) is read per provider call. Nothing
  secret reaches resources, job payloads, events or the API; the bootstrap
  invitation token goes only to the instance.
- Stored credentials (v25): cloud accounts are the first consumer of
  `internal/secrets` (see "Stored credentials"). Kinds `cloud.aws|azure|gcp`
  take the provider's fields (`apiv1.CloudAWSSecret|CloudAzureSecret|
  CloudGCPSecret`, unknown fields refused, shape errors name `data.<field>`
  only), are checked with the adapter's `Validate` (nothing stored on
  failure) and stored in the adapter's file format; `credential_ref` = the
  entry's `scred_` ID (`credential_source: console`), config refs resolved
  first. `UsedBy` counts accounts; rotation must reach the same
  `provider_account` as every account using the entry and records the new
  check on them; deleting the last account using an entry deletes it. AWS
  role assumption is not supported (access keys, optional session token).
- Accounts: connect = access check first (credentials accepted, no
  `missing` permissions), nothing stored on failure (`reason=access_denied`).
  `check` moves connected ↔ `error`; `disconnect` blocks new provisioning
  (create, estimate, retry and the worker before each new server) while
  existing servers stay managed and cleanup still works; `reconnect` needs a
  passing check. Delete refused while servers whose instance may exist or
  queued/running provisions depend on the account (`reason=account_in_use`).
- Cost review: `POST /api/v1/cloud-provisions/estimate` checks region, image,
  size, network, arch and disk against the catalog and prices
  (size + disk/GiB) × quantity; create must repeat the current
  `monthly_usd_micros` as `confirm_monthly_usd_micros` (else
  `reason=cost_changed` with the new amount).
- Idempotency: `idempotency_key` per user (resource `cloud_request`,
  `creq.<sha256>`): same request → same provision (HTTP 200), different
  request → `conflict`. Provider calls use token `<cprv>-<index>[-g<gen>]`,
  so a lost create response or a crash finds the instance instead of
  creating another; retry after cleanup bumps the generation.
- Jobs: `cloud.provision` (dedupe per provision, lease 2m + heartbeat,
  `max_attempts` default 3) issues one invitation per server (ID stored
  before the create call; TTL enroll timeout + 10m), creates the instance
  with `Bootstrap{callback_url, token, node name, roles}` and tags
  `eridian-provision|server|account`, then waits for the invitation to be
  used. Enrolled nodes are pending with delivery held: the engine never
  approves (`POST /api/v1/nodes/{id}/approve` with the server fingerprint).
  Transient errors retry with backoff; `cloud.Permanent` errors (quota,
  bad credentials, disconnected account) and servers that die or miss
  `enroll_timeout` fail the provision. `cloud.cleanup` (dedupe per
  provision, 10 attempts) deletes `deleting` servers: revokes the pending
  node or unused invitation, finds orphans by token, deletes the instance;
  a node approved meanwhile keeps its server. Failure queues cleanup of every
  server that did not enroll; cancel of everything not approved; shutdown
  leaves jobs leased to resume.
- API (session + CSRF; `cluster.read`/`cluster.edit`, estimate needs edit):
  `GET /api/v1/cloud-providers`, `GET/POST /api/v1/cloud-accounts`,
  `GET/DELETE /api/v1/cloud-accounts/{id}`, `POST …/{id}/check|disconnect|
  reconnect`, `GET …/{id}/catalog|dependents`,
  `POST /api/v1/cloud-provisions/estimate`, `POST/GET /api/v1/cloud-provisions`
  (`account_id`, `after`, `limit`), `GET …/{id}`, `POST …/{id}/cancel|retry`,
  `POST …/{id}/servers/{index}/remove` (If-Match; approved nodes must be
  decommissioned first, `reason=node_in_use`). Reasons in `details.reason`.
  Credentials entered in the console use the generic stored-credential API
  (see "Stored credentials"); an account names one by its `scred_` ID.
- Audit: `cloud_account.created|updated|deleted|checked|check_failed|
  disconnected|reconnected|credentials_rotated`, `cloud_provision.created|updated|canceled|
  retried|failed|server_created|server_enrolled|server_setup|server_removal|
  server_deleted|cleanup_failed`.
- Placement and shares: requests may carry
  `placement {site_id, group_ids}` and `shares [{share_id, role, path}]`
  (≤32 groups, ≤16 shares, absolute paths; referenced resources must exist
  at create, `reason=not_found`). Once a server enrolls, the worker calls
  `cloud.Options.Setup` (`controller.CloudNodeSetup`: sets the site, adds
  the groups, assigns share memberships) while the node is still pending
  with delivery held; the outcome is `servers[].setup` = `applied` |
  `failed` + `setup_error` (a failure, e.g. an overlapping folder, never
  fails the provision). Without a `Setup` the request is refused
  (`reason=no_node_setup`). No spend cap beyond per-request review.
- Console (`web/src/cloud/`): Accounts → Cloud accounts (status,
  last check, missing permissions, **Add cloud account** (stepped: provider
  → setup steps and minimum permissions → password/JSON-paste credential
  fields without browser autocomplete → name → Test connection → Save,
  which needs a passing test of the current values), **Use credentials from
  controller configuration** (connect by credential reference), rotate
  credentials (console credentials only),
  check, disconnect after listing dependents, reconnect, delete) and
  `/provisioning` (provider-specific selectors filtered by region, arch
  and OS, live server-side estimate, review with idempotency key and
  confirmed amount, placement and share assignments, per-server progress,
  fingerprint approval single or bulk, delivery-hold notice, cancel, retry,
  server removal and cleanup status).
- Browser fixture: `go run ./tools/cloudfixture` (127.0.0.1:7490) runs the
  real controller via `controller.ServicesExtra` with fake providers
  registered as aws/azure/gcp; instances enroll real agent identities.
  Name prefix `flaky-` fails the first generation (retry), `slow-` boots
  after 2 minutes (cancel).
- First boot (`internal/cloud/bootstrap.go`, shared by adapters):
  `LinuxUserData` (cloud-init `#!/bin/sh`) / `WindowsUserData`
  (`<powershell>`). Installs Eridian only when the image lacks it, from
  `controller.cloud.packages` (`[{os, arch, url (https .deb/.rpm/.msi),
  sha256}]`, verified before install), writes a config with the callback
  URL when none exists, enrolls from a private token file (as the
  `eridian` user when present), deletes it, starts the service. Logs to
  `/var/log/eridian-bootstrap.log` / `C:\ProgramData\Eridian-bootstrap.log`
  without the token. The token sits in user data (readable on the instance
  via IMDSv2 and by principals allowed `ec2:DescribeInstanceAttribute`);
  it is single-use and expires with the invitation.

### AWS adapter (`internal/cloud/aws`)

No SDK: SigV4-signed EC2/STS query API and Price List Query API
(`api.pricing.us-east-1`) over HTTPS; commercial partition only (no China
or GovCloud). Credential file (provider `aws`, owner-only):

```json
{"access_key_id": "AKIA…", "secret_access_key": "…", "session_token": "optional",
 "regions": ["us-east-1", "eu-central-1"], "instance_types": ["t3.medium", "m7g.large"]}
```
- Validate: `sts:GetCallerIdentity` (account ID), then DryRun probes of
  `ec2:DescribeRegions|DescribeImages|DescribeInstanceTypes|
  DescribeInstanceTypeOfferings|DescribeSubnets|DescribeInstances|
  RunInstances|CreateTags|TerminateInstances` and a one-item
  `pricing:GetProducts`; `UnauthorizedOperation`/`AccessDenied` → `missing`,
  other answers inconclusive. Nothing is created.
- Catalog (cached 10 min per credential, prices 24 h): regions = listed
  ones (must be enabled) or every enabled region; images per region =
  latest Canonical Ubuntu 24.04 amd64/arm64, Windows Server 2022 Base, and
  own AMIs tagged `eridian-image` (≤50); sizes = `instance_types`
  (default `aws.DefaultInstanceTypes`) offered in the region with on-demand
  shared-tenancy list prices × 730 h, rounded up, id
  `<type>@<region>` (Linux) and `<type>@<region>.windows` (license
  included, amd64); networks = available subnets; disk gp3 16–16384 GiB
  at the highest listed region's gp3 price (never understates). Pricing
  denied → catalog fails (`permission_denied`); no prices, no cost review.
- Create: `DescribeImages` (root device, minimum size, OS must match the
  size), `RunInstances` with `ClientToken` = engine token, subnet, gp3
  encrypted root `DeleteOnTermination`, IMDSv2 required, user data, tags
  `Name`, `eridian-token`, `eridian-provision|server|account` on
  instance and volume. `IdempotentParameterMismatch` (retry with a new
  invitation) returns the instance the token already launched.
- Find: `DescribeInstances` filter `client-token` (terminated ignored).
  Get: state pending/running; shutting-down/terminated/stopping/stopped →
  terminated, or failed when the state reason is `Server.*`/`Client.*`
  (not user shutdown); not found within 5 min of launch → pending
  (eventual consistency). Delete: `TerminateInstances`, not found = done.
- Errors: throttling/5xx/network retried in-call (4 attempts, jittered
  backoff from 300 ms; all retried calls idempotent); auth codes →
  permanent `permission_denied` (AWS message dropped); quota codes →
  permanent `resource_exhausted`; parameter/AMI/subnet codes → permanent
  `invalid_argument`; unknown → `unavailable` for the engine's job retries.
- Tests: `internal/cloud/aws` runs against an in-process mock of EC2/STS/
  Pricing that verifies signatures (plus the AWS SigV4 `get-vanilla`
  vector), injects throttling, lost responses, eventual consistency and
  denied actions, and drives the engine end to end; nothing reaches AWS.

### Azure adapter (`internal/cloud/azure`)

No SDK: Entra ID client-credentials sign-in (`login.microsoftonline.com`,
scope Resource Manager), ARM REST (`management.azure.com`) and the public
Retail Prices API (`prices.azure.com`, no credentials); public cloud only.
Credential file (provider `azure`, owner-only):

```json
{"tenant_id": "<GUID or domain>", "client_id": "<app GUID>", "client_secret": "…",
 "subscription_id": "optional GUID", "resource_group": "eridian-nodes",
 "locations": ["westeurope"], "vm_sizes": ["Standard_D2s_v5"],
 "disk_sku": "Premium_LRS|StandardSSD_LRS", "public_ip": true, "ssh_public_key": "optional"}
```
- Selection: `subscription_id` may be omitted when the principal sees
  exactly one enabled subscription (else `failed_precondition` listing
  them); `resource_group` must exist and holds every server resource.
  Account = subscription (`provider_account`).
- Validate: sign-in, subscription, resource group, then
  `Microsoft.Authorization/permissions` on the resource group
  (deployments read/write/delete/cancel, VMs, extensions, disks, NICs,
  public IPs), the subscription (skus, images, image versions, vnets read)
  and vnet resource groups (`subnets/join/action`); not granted →
  `missing`. Nothing is created.
- Catalog (cached 10 min per credential, prices 24 h): physical locations
  (or listed ones, must exist); images = latest Ubuntu 24.04 amd64/arm64
  and Windows Server 2022 Azure Edition where offered (`<publisher>:<offer>:
  <sku>:latest`), plus managed images tagged `eridian-image` (value
  `arm64` marks Arm; id `image:<rg>:<name>`); sizes = `vm_sizes` (default
  `azure.DefaultVMSizes`) without a location restriction, Gen2, Premium
  IO when `disk_sku` is Premium, priced pay-as-you-go × 730 h rounded up
  (spot/low priority ignored), id `<size>@<location>[.windows]`, plus the
  Standard static IPv4 price when `public_ip`; networks = vnet subnets
  (Azure-reserved and delegated subnets skipped), id `<rg>:<vnet>:<subnet>`;
  disk = tiers P4–P50 / E4–E50 at the highest location price, 30 GiB to
  the largest priced tier (≤4095). No price → catalog fails.
- Create: one incremental ARM template deployment per server in the
  resource group, named `erd-<token>` (VM too; NIC `-nic`, IP `-ip`, disk
  `-osdisk`): Standard static IP → NIC on the subnet → VM (image checked:
  OS must match size, disk ≥ image size; osDisk/NIC `deleteOption:
  Delete`, admin `eridianadmin`, Linux SSH key only (throwaway unless
  `ssh_public_key`), Windows random password never stored) → Windows
  `CustomScriptExtension` that runs and deletes
  `C:\AzureData\CustomData.bin`. Custom data (`LinuxUserData` /
  `WindowsScript`) and the password are `secureString` parameters. Tags
  `eridian-token`, `eridian-provision|server|account` on the deployment
  and every resource. Returns pending at once; a running/succeeded
  deployment for the token is returned as is (lost answers →
  `DeploymentActive` = success); a failed one is rolled back (resources
  deleted) and redeployed; a synchronous rejection (template/quota
  preflight) rolls back leftovers.
- Find/Get: deployment running → pending, failed/canceled → failed (code
  logged), succeeded → VM state (PowerState running → running with public
  or private address; stopped/deallocated/deleting → terminated; VM gone →
  terminated, nothing left → nil). Delete: cancel a running deployment and
  wait for it to stop, then delete VM, NIC, IP, OS disk and the deployment
  record, waiting on each `Azure-AsyncOperation`/`Location`; missing = done.
- Errors: 429/5xx/network and transient codes (AllocationFailed, NIC still
  reserved, AnotherOperationInProgress …) retried in-call (4 attempts,
  jittered backoff from 500 ms, `Retry-After` capped at 15 s); expired
  token → one fresh sign-in; auth → permanent `permission_denied` (Entra
  description dropped); quota (incl. `OperationNotAllowed` quota messages,
  deployment `details`) → `resource_exhausted`; subscription/RG state →
  `failed_precondition`; bad parameters → `invalid_argument`. Bearer tokens
  are only sent to the management host (poll and paging links checked).
- Limits: a create that fails and whose rollback also fails is retried by
  the engine; if the engine gives up first, a NIC/IP without a VM may stay
  behind (tagged `eridian-provision`). No availability zones, accelerated
  networking or spot. Windows Server images only on amd64.
- Tests: `internal/cloud/azure` runs against an in-process mock of Entra ID,
  ARM (deployments and deletes as asynchronous operations) and Retail
  Prices that injects throttling, lost answers, expired tokens, failed and
  rejected deployments and denied permissions, and drives the engine end to
  end; nothing reaches Azure.

### GCP adapter (`internal/cloud/gcp`)

No SDK: service-account key → RS256 JWT exchanged at
`oauth2.googleapis.com/token` (scope `cloud-platform`, token cached until
1 min before expiry, one refresh on 401), Compute Engine REST
(`compute.googleapis.com/compute/v1`), Cloud Resource Manager
`testIamPermissions`, Cloud Billing Catalog (`services/6F81-5844-456A/skus`,
USD). Endpoints are fixed (the key's `token_uri` is ignored). Credential
file (provider `gcp`, owner-only) = the downloaded key file, optionally
with Eridian fields:

```json
{"type": "service_account", "project_id": "…", "private_key_id": "…", "private_key": "-----BEGIN PRIVATE KEY-----…",
 "client_email": "eridian@<project>.iam.gserviceaccount.com",
 "project": "optional override", "zones": ["us-central1-a"], "machine_types": ["e2-medium", "t2a-standard-2"],
 "no_external_ip": false}
```
- Validate: token, then `testIamPermissions` on the project for
  `compute.projects.get|zones.list|machineTypes.list|images.list|images.get|
  images.useReadOnly|subnetworks.list|subnetworks.use|
  subnetworks.useExternalIp|instances.create|instances.get|instances.delete|
  instances.setMetadata|instances.setLabels|disks.create|disks.setLabels|
  zoneOperations.get`; Compute/Resource Manager/Billing API disabled →
  `missing` `service:<api>`; billing catalog denied → missing. Account =
  project ID. Nothing is created.
- Catalog (cached 10 min per credential, prices 24 h): catalog "regions"
  are zones (listed ones, must be UP, or every UP zone), named
  `<zone> · <city>`; images (global) = latest `ubuntu-os-cloud`
  `ubuntu-2404-lts-amd64|arm64` and `windows-cloud` `windows-2022`, plus
  ≤50 newest own READY images labelled `eridian-image`, id
  `<project>:<image>`; sizes = `machine_types` (default
  `gcp.DefaultMachineTypes`, pd-balanced-capable families) from one
  aggregated list filtered by name, id `<type>@<zone>[.windows]`, price =
  (vCPU × family core SKU + GiB × family RAM SKU) × 730 h rounded up,
  shared-core e2-micro/small/medium billed ¼/½/1 vCPU, Windows adds the
  per-vCPU Windows Server license (amd64, not shared-core); networks =
  subnetworks (proxy-only/special purpose skipped) id
  `<region>:<subnet>`, available in that region's zones; disk pd-balanced
  10–65536 GiB at the highest listed region price. SKUs used: OnDemand
  "<FAMILY> [vendor] Instance Core|Ram running in …", "Balanced PD
  Capacity …", "Licensing Fee for Windows Server … (CPU cost)" (spot,
  preemptible, custom, sole-tenant, commitment SKUs ignored; highest tier
  price). A zone whose region has no disk price, or a type without core/
  RAM price, offers no sizes; no disk price at all → catalog fails.
- Create: image read (OS must match size, disk ≥ image size), then
  `instances.insert` named from the token (`cprv_<id>-<n>[-g<gen>]` →
  `cprv-<id>-<n>[-g<gen>]`; names are unique per zone, so a retry or lost
  answer gets `alreadyExists` and the existing instance is returned when
  its `eridian-token` label matches, else permanent
  `failed_precondition`). Boot disk pd-balanced `autoDelete`, subnetwork
  with ephemeral external IP unless `no_external_ip`, no service account,
  labels `eridian-token|provision|server|account|name` on instance and
  disk (sanitized to label rules). Metadata `startup-script` /
  `windows-startup-script-ps1`: Compute Engine runs it at every boot, so
  it wraps `LinuxUserData` / `WindowsScript` to run until it succeeds
  once (marker `/var/lib/eridian-bootstrap.done` /
  `C:\ProgramData\Eridian-bootstrap.done`; inner script in a private temp
  file, deleted after). Waits on the zone operation (≤45 s) so quota and
  capacity errors surface; still running → returns the pending instance.
- Find: get by token-derived name, label must match (stopped instances
  are returned so cleanup deletes them). Get: PROVISIONING/STAGING/
  REPAIRING → pending, RUNNING → running (NAT IP, else internal IP),
  STOPPING/STOPPED/SUSPENDED/TERMINATED → terminated, 404 → nil. Delete:
  `instances.delete` and wait the operation; 404 = done; still running →
  `unavailable` (engine retries).
- Errors: 429/5xx/network and `rateLimitExceeded`/`backendError`/
  `resourceNotReady` retried in-call (4 attempts, jittered backoff from
  300 ms); `quotaExceeded`/`QUOTA_EXCEEDED` (request or operation) →
  permanent `resource_exhausted`; `ZONE_RESOURCE_POOL_EXHAUSTED` →
  `unavailable` (engine job retries); 401/403/`SERVICE_DISABLED`/OAuth
  `invalid_grant` → permanent `permission_denied`; 400/404/409 → permanent
  `invalid_argument`.
- Limits: SKU matching relies on Google's description wording (checked
  against fixtures, not the live catalog); unknown families are simply not
  offered. No Hyperdisk-only families (N4/C4/C4A), Spot, GPUs, shared VPC
  host-project subnets or OS Login. The startup script (with the
  single-use token) stays in instance metadata, readable on the instance
  and by principals with `compute.instances.get`.
- Tests: `internal/cloud/gcp` runs against an in-process mock of the token
  endpoint (verifies the JWT signature and claims), Compute Engine
  (instances and zone operations), Resource Manager and Billing Catalog
  that injects rate limits, lost answers, slow operations, quota and
  capacity failures, denied permissions, disabled APIs and revoked tokens,
  and drives the engine end to end; nothing reaches Google.

## Fleet telemetry and directional link health (`internal/telemetry`)

Contract `api/v1/telemetry.go` (goldens `heartbeat_telemetry.json`,
`node_telemetry.json`, `link_health_page.json`).

- Nodes: `control.Agent.AddTelemetry` contributors fill
  `Heartbeat.telemetry` with cumulative counters since the agent boot —
  edge requests/bytes/5xx/latency sum (`publish.Edge.Telemetry`, monotonic
  clock), proxy cache HIT/MISS/STALE/REVALIDATED/BYPASS + size
  (`Proxy.CacheCounters`), replication files/bytes/failures
  (`transfer.Replicator.Telemetry`), data-dir disk free/total
  (`transfer.DiskUsage`). An invalid report is dropped agent-side, never
  the heartbeat.
- Directional links: the receiver's peer client (`transfer.peerClient.get`)
  records per sending peer requests, answered, failures (unreachable,
  5xx, interrupted body; cancellations not counted), bytes and
  time-to-headers. Link `peer -> reporter` is reported only by the
  reporter, so A→B and B→A are independent series. Peers leaving the
  share are forgotten (counter reset is handled controller-side).
- Controller: `control.Options.Telemetry` hands each heartbeat to
  `telemetry.Service.Observe` (never blocks). Backpressure: one pending
  report per node, newer replaces older (cumulative counters → lossless
  coalescing), `MaxPending` (default `MaxNodes`) beyond which reports are
  dropped and counted (`fleet_telemetry.dropped`). `Run` (lifecycle
  `controller.telemetry`, before `controller.control`) drains on signal.
- Deltas: first report from a node = baseline only; same boot = cur −
  last (a counter below its base = reset, counts in full); new boot =
  full counters; seq ≤ last of the same boot ignored (duplicates,
  reorders). A faulty report is recovered from and dropped.
- History: buckets on the controller clock only (node `sent_at` only
  gives `clock_offset_ms`, skewed beyond 30 s). Node/fleet buckets 5 min,
  link buckets 15 min, 24 h retention in fixed rings (epoch mod n);
  bucket epochs never go back per series (controller clock stepped back
  lands in the latest bucket). Missing buckets are `missing`, not zero;
  the first report after > 2 buckets silence is flagged `gap`. Bounds:
  2048 nodes, 8192 node links (an idle-for-window link is evicted, else
  the new one is `untracked`), 1024 site links (site pairs by the nodes'
  sites, `none` without site).
- Health over `Window` (15 min): unknown when the receiving side has not
  reported in the window (missing telemetry is never healthy), idle
  without requests or when absent from the receiver's last report,
  failing ≥ 50 % failures, degraded ≥ 5 % or mean latency ≥ 500 ms.
- Persistence: `<data_dir>/controller/telemetry.db` (own SQLite, WAL;
  derived data, not in backups; unreadable → recreated; unopenable →
  memory only). Flush every 1 min and at stop: dirty buckets + node
  baselines (boot, seq, counters, link counters) so deltas continue
  across controller restarts; rows older than retention pruned; bucket
  widths recorded (`meta.layout`), other widths discard history.
- API (`cluster.read`): `GET /api/v1/telemetry?range=1h|6h|24h`,
  `GET /api/v1/nodes/{id}/telemetry`, `GET /api/v1/telemetry/links`
  (`node`, `site`, `state`, `after`, `limit` ≤1000; `counts` over all
  matches), `GET /api/v1/telemetry/links/{from}/{to}`,
  `GET /api/v1/telemetry/site-links[/{from}/{to}]`.
- Console charts and link explorer: see below. Not done here:
  alerting on link state (`internal/ops`), per-edge origin health in telemetry.
### Console data (v25 redesign)

Contract: `docs/console-data-contract.md`; types `api/v1/console_data.go`.
All additive and optional: data a node or controller does not report is
omitted, never zero.

- p95: edges keep a latency histogram (`publish.Edge.latencyHist`,
  `apiv1.LatencyBoundsMs` + overflow) sent cumulative as
  `telemetry.edge.latency_buckets`. The collector stores per-bucket deltas
  (`nodeBucket.H`), sums them per fleet bucket and per site, and reports
  `latency_p95_ms` via `apiv1.LatencyQuantile` (linear inside the slot).
- `range=15m`: a second per-node ring of 60 s buckets (`nodeSeries.fine`,
  16 slots, memory only — refills 15 minutes after a controller restart).
- Host gauges: agents sample `internal/hoststat` (Linux `/proc/stat` +
  `/proc/meminfo`, Windows `GetSystemTimes` + `GlobalMemoryStatusEx`) into
  `telemetry.host`; shown on node points and `NodeHealth.cpu_ratio/mem_ratio`.
- Rates: heartbeat `usage[]` (per service) and `shares[].received_bytes`
  (per share, `transfer.counters.shareBytes`) feed 60 s rate rings;
  `ServiceRate` / `ShareRate` average the last 5 complete minutes. Wired
  into `GET /api/v1/services` (`rates`), `/services/{id}/targets` (`rate`),
  `GET /api/v1/shares` (`stats`, fleet `conflicts` from members' reported
  `conflict_count`, `shares.Service.ConflictCounts`) and
  `GET /api/v1/telemetry/services|shares`.
- Latency incidents: `evalIncidentsLocked` judges each site per complete
  60 s bucket (p95, else mean, vs `DegradedLatency` and twice it) and keeps
  open/escalate/recover events in memory (last 1000):
  `GET /api/v1/telemetry/events`.
- Elsewhere: site location (`label.City/Latitude/Longitude` override,
  `apiv1.LookupSiteLocation` built-in table, `shares_affected` in
  `control.decorateSites`); `User.last_active` derived from session /
  credential last use (`auth.withLastActive`, no extra writes);
  `NodeIdentity.enrollment_direction` from the invitation label
  (`enroll.directionOf`: `remote:` outgoing, `cloud:` cloud);
  `POST /api/v1/config/retry-reachable` (`control.RetryReachable`:
  reconcile, wake online out-of-sync polls, audit `config.retry_reachable`).

## Overview, network and protocol diagnostics (`internal/transport`, `web/src/network`)

Contract `api/v1/transport.go` (goldens `transport_settings.json`,
`transport.json`, `transport_validation.json`, `transport_rollback.json`);
additive `ClusterSnapshot.transport`, `FleetTelemetry.sites`
(`SiteTelemetry`), link list filters `from_site` / `to_site`.

- Peer transport settings: one resource `transport/cluster` holding
  `current` + `history` (≤20 earlier versions, newest first). Knobs:
  `concurrency` 1–64 (4), `poll_interval_seconds` 2–3600 (10),
  `handshake_timeout_seconds` 1–120 (15), `response_timeout_seconds`
  5–600 (60), `idle_timeout_seconds` 5–3600 (90), `max_idle_per_peer`
  1–64 (4); defaults = the replicator/peer client built-ins, revision 0.
  `Problems()` returns every error (refused) and warning (needs an
  explicit acknowledgment in the console): response ≤ handshake, idle <
  poll, pool > concurrency+1, concurrency > 16, poll > 300 s.
- API: `GET /api/v1/transport` (`cluster.read`; view with per-node
  progress), `POST /api/v1/transport/validate` (`cluster.read`; writes
  nothing; all errors, warnings, diff, targets, offline),
  `PUT /api/v1/transport` and `POST /api/v1/transport/rollback`
  (`cluster.edit`, If-Match; omitted only before the first write; equal
  values refused 422). Rollback writes the chosen version (or built-in
  defaults, revision 0) as a new revision; history only grows forward.
- Delivery: `control.Options.Transport = transport.Read` puts the current
  settings (nil until first changed, so existing snapshot hashes keep)
  into approved nodes' snapshots and hash. `snapRevs.transport` maps an
  acknowledged snapshot revision to its transport revision;
  `control.Service.TransportAcks` → node state applied / pending
  (online, not acked) / offline / failed (apply error). Agents:
  `transfer.Replicator.applyTransport` each step (concurrency and poll at
  once; `peerClient.configure` rebuilds peer transports with the new
  timeouts, closes idle ones); an invalid copy falls back to local config.
- Console: Overview fleet charts (`network/FleetOverview.tsx`, range
  select 1h/6h/24h, live poll 30 s with pause, missing buckets drawn as
  gaps, current bucket dashed, gap markers, table per chart) and site
  summaries (`FleetTelemetry.sites` + site-link counts outbound/inbound).
  Network (`network/NetworkPage.tsx`): site matrix (row sends → column
  receives), outbound list with reverse state and "asymmetric" label,
  node link explorer (from/to site, server comboboxes, state select,
  cursor paging, filters in the URL), link detail with forward and
  reverse side by side plus history. Protocols
  (`network/ProtocolsPage.tsx`): form → server validation → apply with
  If-Match, concurrent-change notice, per-node progress (paged, filtered),
  history with rollback. Stale labeling: fetch failures keep the last
  data labeled with its time; last complete bucket without reports;
  nodes not reporting; link samples older than the health window.
- Fixture: `tools/fleetfixture` `-telemetry` (default on) makes live
  agents report counters and three peer links each, with NYC → FRA
  failing while FRA → NYC is healthy, TYO → SIN slow, and agents that stop
  after 20 s (their inbound links turn unknown).

## Agent settings per group and server (`internal/agentsettings`)

- Knobs (`api/v1/agent_settings.go`, `eridian.agent_settings/v1`):
  `transfer_cap_mib_per_second` 1–10000 (MiB/s, 1 MiB = 1048576 B),
  `report_interval_seconds` 2–60, `scan_interval_minutes` 1–1440. Unset =
  inherit. One revisioned record per group or node in resource
  `agent_settings` (ID = the group's or node's ID; IDs are never reused,
  so "inherit all" stores an empty record rather than deleting).
- Resolution (`apiv1.ResolveNodeAgent`): node override → its defaults
  group → agent local config. A node's defaults group is the override's
  `defaults_group_id` when the node is in it, else the first of its
  groups with settings by name (then ID); one group supplies every
  inherited knob (no per-field mixing of groups). Out-of-range stored
  values are skipped.
- API (cluster.read / cluster.edit, session + CSRF): `GET
  /api/v1/agent-settings` (list), `GET|PUT /api/v1/{groups|nodes}/{id}/agent-settings`
  (+ ETag; If-Match required once a record exists), `POST
  .../agent-settings/validate` (every error, warnings, record changes and
  `affected` = live nodes whose resolved values change; writes nothing).
  Warnings: report interval above the controller heartbeat (has no
  effect), report < 5 s, scan < 5 min. Node view: override, groups,
  defaults group, effective values with sources, delivery state
  (applied/pending/offline/failed/not_delivered from
  `control.Service.AgentAcks`).
- Delivery: `control.Options.AgentSettings = agentsettings.Read`;
  `ClusterSnapshot.agent` (`AgentEffective`) only for approved nodes and
  only when non-zero, so snapshots and hashes of clusters without
  settings are unchanged.
- Agent application: transfer cap — `transfer.Replicator.applyAgent`,
  lowers each incoming transfer's per-transfer limiter (min with the
  share's `per_transfer`) from the next chunk; report interval —
  `control.Agent` heartbeat wait = min(controller heartbeat, report
  interval); scan interval — `agent.settings` lifecycle service
  (`roles/agent.Settings`) calls `inventory.Service.SetInterval`, which
  re-arms each running share from its last full scan (overdue → now);
  0 restores `agent.scan_interval`, which the controller value overrides.
- Console: `web/src/servers/AgentSettings.tsx` (+ `agentSettings.ts`):
  server detail "Agent settings" panel (defaults-group select, Combobox
  above 8 groups; "Inherit all defaults"); Sites and groups → group row
  "Agent defaults" toggles the group panel. Review → validate → Apply
  with If-Match; warnings need an explicit acknowledgement.

## Link policies and the share filter (`internal/linkpolicy`)

Contract `api/v1/linkpolicy.go` (goldens `link_policy.json`,
`link_policy_request.json`, `link_policy_page.json`); additive
`ClusterSnapshot.link_policies` (`NodeLinkPolicy`) and `LinkHealth.slow_ms`.

- Resource `link_policy` (ID `lnk_…`), one per unordered node pair
  (create refuses either order with `already_exists`, detail
  `resource_id`). `from_node_id`/`to_node_id` as entered; forward = data
  from → to. Fields: `enabled`, `forward_bytes_per_second`,
  `reverse_bytes_per_second` (0 = no cap), `slow_ms` (0 = fleet
  default), `max_attempts` (0 = 3), `note`. A replacement keeps the pair
  (order may flip). Bound `MaxLinkPolicies` = 4096.
- API (`cluster.read` / `cluster.edit`): `GET /api/v1/link-policies?node=&peer=`,
  `GET|PUT|DELETE /api/v1/link-policies/{id}` (If-Match required on PUT and
  DELETE), `POST /api/v1/link-policies` → 201.
- Delivery: `control.Options.LinkPolicies = linkpolicy.Read`; the rebuild
  indexes them per node (`apiv1.LinkPoliciesByNode`) and approved nodes
  get the ones naming them, seen from their side (`peer_id`,
  `receive_bytes_per_second` = the direction they pull). Omitted when
  none, so snapshot hashes are unchanged for nodes without policies.
- Enforcement (receiver, `internal/transfer/linkpolicy.go`): disabled
  peers are never polled (`maybePoll`) nor sources (`dropDisabled` in
  evaluate); a change of the disabled set re-plans every share so paths
  skipped meanwhile are fetched. The receive cap is one more limiter in
  `limiters` (with share bandwidth, the agent transfer cap and the automation
  throttles). `fetchChunk` counts attempts per source: a source that used
  its link's `max_attempts` is dropped from the transfer; the chunk fails
  after as many attempts in all as the most patient source allows
  (no policies: unchanged 3).
- Health: `linkpolicy.Service` pushes `slow_ms` per directional node pair
  to `telemetry.Service.SetSlowThresholds` at start and after each write;
  node links with a threshold are degraded at or above it and report
  `slow_ms`; site links keep the fleet default.
- Share filter: `GET /api/v1/telemetry/links?share=` keeps node links whose
  two ends are members (`telemetry.Options.ShareMembers` =
  `controller.ShareMemberSet`); unknown share 404; site links ignore it.
- Console: `web/src/network/LinkPolicies.tsx` (+ `linkModel.ts`):
  Links tab "Add link policy", Policy column, Share Combobox filter
  (`?share=`), link detail "Link policy" panel with Edit/Remove, new
  "Link policies" tab (`/network#policies`). Share detail "Network links"
  → `/network?share=…#links`. Not ported from the preview: route policy
  / relay, address preference, scheduling priority, fault lab, replay.

## Operations, automation and alerts (`internal/ops`)

Contract `api/v1/ops.go` (goldens `automation_rule*.json`, `automation_dry_run.json`,
`automation_approval.json`, `approval_decision.json`, `ops_settings.json`,
`alert_page.json`, `notification_inbox.json`, `notification_read.json`,
`alert_preferences.json`, `job_page.json`); config `controller.smtp`
(`internal/config/smtp.go`); migration 7 `ops` (`ops_alerts`,
`ops_approvals`, `ops_notifications`, `ops_notification_reads`, `ops_inbox`).
Service `controller.ops` (after `controller.control` and telemetry): one
evaluation every 30 s in one transaction, one job worker.

- Job history: store additions `ListJobs` (newest first, state, type exact
  or `prefix.`, cursor `created_at.id`), `JobCounts`, `Retry` (failed or
  canceled → queued, attempts 0, `job.retried`; conflict while another
  job holds the dedupe key), `FailFinal`. Every feature's jobs are
  listed; only `ops.action` / `ops.email` are retried or canceled here,
  others through their resource (cloud provision, remote enrollment).
- Rules (resource `automation_rule`, ≤200, names unique): conditions
  `link_failing|link_degraded|link_high_latency|link_unknown` (telemetry
  link health; `target` from/to picks the node acted on) and
  `node_heartbeat_overdue|node_failing` (control health). Scope: sites,
  groups, nodes, explicit links (empty = fleet; a link is in scope when
  listed or either end is). A condition must hold `consecutive` samples
  (1–60), `recovery` clear samples (1–60) resolve it. Actions:
  `alert`, `maintenance`, `drain` (real control writes, actor system
  `automation`, revision-checked). Per target: `cooldown_seconds`,
  `budget` actions until recovery; per rule `max_actions_per_hour`;
  cluster `max_actions_per_hour` (settings); `automation_paused` still
  opens alerts. Rate-limited triggers audit `automation.rate_limited`
  (≤1 per rule per 10 min). Not actable (already in maintenance, not
  active) → no action. Agent-side actions `redial`, `alternate_path`,
  `throttle`, `rescan`: see agent-side actions below.
- Execution: `ops.action` jobs (dedupe rule+node+action, 5 attempts,
  backoff); revision mismatch/unavailable retry, failed_precondition
  fails at once; final failure → `automation.action_failed` + critical
  notification. `require_approval` creates `ops_approvals` (one pending
  per rule, node, action; TTL from settings, expired by the evaluator);
  approve enqueues the job in the same transaction.
- Dry run: `POST /api/v1/automation/dry-run` (draft, as if held for
  `consecutive` samples) and `/rules/{id}/dry-run` (live samples,
  cooldown, budget) return outcomes would_act / needs_approval / waiting /
  cooldown / budget_exhausted / rate_limited / paused / not_actable and
  write nothing. Rules in `mode: dry_run` evaluate live: alerts marked
  `dry_run`, `automation.dry_run` audit, no action, no notification.
- Heartbeat alerts (settings `heartbeat`, default on, 60 s, in-app):
  approved nodes (maintenance only with `include_maintenance`) silent for
  `overdue_seconds`, measured from no earlier than the ops service start
  (restart grace: nodes without a heartbeat since then are neither
  opened nor resolved until the threshold passes). Severity critical
  when the node is offline. Resolved when heartbeats resume.
- Alerts: key `heartbeat:<node>` or `rule:<rule>:<target>`; one open per
  key (unique index), repeats bump `occurrences`/`last_seen_at` without
  notifying (dedup). Open rule alerts reload as tracks after a restart
  (no re-notification, budget from `actions`); rate windows reload from
  the last hour's jobs and approvals. Disabled/deleted rules resolve
  their alerts. Ack: `alert.acknowledged`.
- Notifications: shared inbox (`ops_notifications`, seq order), per-user
  read marks + read-all watermark. Delivery per rule / heartbeat setting:
  in_app, email (inbox + email), disabled. Email goes to active
  infrastructure users with `cluster.read` who opted in
  (`/api/v1/me/alert-preferences`, min severity), one `ops.email` job
  per recipient (5 attempts; 5xx replies and config errors final), at
  most `max_emails_per_hour` (beyond: `email` suppressed). Counters on
  the notification settle `sent`/`failed`.
- SMTP (`controller.smtp`): host, port (587/465/25 by security),
  `security` starttls (default; refuses servers without STARTTLS) / tls /
  none (credentials only to loopback), `from`, `username` +
  `password_file` (read per delivery, never stored), `ca_file`,
  `hello_name`, `timeout` (30 s). `POST /api/v1/ops/test-email` queues a
  test message to the caller. Local sink for tests: `internal/ops/smtptest`
  (STARTTLS self-signed, AUTH PLAIN, injected RCPT failures).
- API (`internal/ops/http.go`): reads `cluster.read`, changes
  `cluster.edit`; inbox, read marks and preferences are the caller's
  own. Rules and settings use ETag/If-Match (rules always; settings
  except the first write).
- Retention: resolved alerts, decided approvals and notifications older
  than 90 days are pruned hourly. Audit: `alert.opened|resolved|
  acknowledged`, `automation.triggered|dry_run|rate_limited|
  budget_exhausted|recovered|action_applied|action_failed|paused|resumed|
  approval_requested|approval_approved|approval_rejected|approval_expired`,
  `notification.created|email_sent|email_failed`,
  `user.alert_preferences_changed`, `job.retried`, plus resource events.
- Console screens: see the Operations console.

### Agent-side automation actions

Contract `api/v1/node_action.go` (golden `node_action.json`): resource
`node_action` (`nact_`), `ClusterSnapshot.actions[]` (≤16 pending per
node), `Heartbeat.action_results[]` (id, done|failed, message, at),
capability `node_actions`. Rule fields `throttle_bytes_per_second`
(65536–10^10, default 5000000) and `duration_seconds` (60–86400, default
900); `AutomationApproval.peer_node_id`; migration 8
`ops_peer_actions` (approval peer column, pending unique per rule, node,
action, peer). All additive, omitempty.

- Kinds: `redial` (receiver drops its transport to the sending peer,
  clears that peer's inventory-poll backoff, polls now), `alternate_path`
  (receiver orders the peer last among sources for `duration_seconds`;
  still the last resort when it holds the only copy), `throttle` (extra
  per-link limiter on bytes from the peer for `duration_seconds`, on top
  of share bandwidth policy), `rescan` (full inventory reconcile of every
  running share now). The three link kinds require a link condition with
  `target: to` (Normalize defaults it); `rescan` takes any condition.
- Controller: `ops.action` jobs call `control.Service.RequestNodeAction`
  (node and peer approved; agent must advertise `node_actions` once
  heard from, else failed_precondition → final fail; ≤16 pending, else
  resource_exhausted → retried; a pending duplicate of kind+peer is
  returned). The job succeeds once delivered (`result.node_action_id`).
  Pending records ride the node's snapshot (hash includes them) until a
  heartbeat reports them; then the record is settled (revision bump,
  resource event), the snapshot drops it, and
  `Options.NodeActionDone` → `ops.Service.NodeActionFinished` notifies
  failures of rule-requested actions (warning, rule delivery). Actions
  expire 1 h after issue (node reports `expired before the node ran it`);
  one never acknowledged is settled failed by the controller 1 h after it
  expired (on the node's next request), freeing its pending slot.
  ≤32 finished records kept per node. `GET /api/v1/nodes/{id}/actions`
  (`cluster.read`) lists them newest first (`eridian.node_action_list/v1`).
- Agent: `agent.actions` (`internal/nodeactions`, after `agent.transfer`,
  waits for replicator and inventory ready) runs each action once,
  persists outcomes + timed effects in `<data_dir>/node/actions.json`,
  re-applies unexpired alternate-path/throttle effects after restart,
  nudges a heartbeat. Handlers: `transfer.Replicator.Redial|AvoidPeer|
  ThrottlePeer`, `inventory.Service.Rescan`. Lookup/edge-only nodes do
  not advertise the capability.
- Console: rule editor offers the four actions (select);
  throttle shows rate (MB/s = 10^6 B/s) + duration, alternate_path
  duration only; link actions force and require `target: to` and a link
  condition (`web/src/ops/model.ts` `ruleFormErrors` mirrors Validate).
  Approvals and `ops.action` jobs show the peer (`peer_node_id` /
  payload). Server page lists node actions (`web/src/ops/NodeActions.tsx`:
  state, message, peer, rate/duration, issued/finished, rule). fleetfixture
  agents advertise `node_actions` and report each action done (throttle:
  failed) so the flow is browser-testable.
## Wire contracts (`api/v1`)

Every document has `"schema": "eridian.<kind>/v1"`. Readers ignore unknown
fields; additive changes only within v1; breaking changes need `api/v2`.
Golden files in `api/v1/testdata/` pin encodings.

| Schema | Type | Notes |
|---|---|---|
| `eridian.node/v1` | `NodeIdentity` | `node_` ID stable across cert rotation; `fingerprint` sha256 of cert key; membership `pending/approved/revoked/decommissioned`; delivery `held/active/draining` (held default; only approved may leave hold); `maintenance` flag; `Serving()` |
| `eridian.inventory/v1` | `Inventory`, `InventoryEntry` | per (node, share) strictly increasing `generation`; `full` or delta with `base_generation`; tombstones only in deltas; canonical portable paths (`ValidatePath`); `sha256:<hex>` hashes; symlink targets stay inside share |
| `eridian.revision/v1` | `Revision` | `number` starts at 1, `parent = number-1`; `ETag`/`ParseETag` for If-Match; `CheckRevision` → `revision_mismatch` (412) or `failed_precondition` when no precondition sent |
| `eridian.event/v1` | `Event` | `evt_` ID for dedupe, controller-assigned global `seq` for resume, dotted `type` (`node.enrolled`), source role/node, actor, subject, optional `data` object; doubles as audit — never secrets |
| `eridian.error/v1` | `ErrorEnvelope{error: Error}` | stable `code` → HTTP status; `field`, non-secret `details`; wrapped causes never serialized; non-typed errors become `internal` |
| `eridian.version/v1` | `VersionInfo` | `GET /api/v1/version`, `eridian version --json` |
| `eridian.health/v1` | `Health` | `GET /healthz` on every listener |
| `eridian.user/v1` | `User` | resource kind `user`; normalized `email` is the sign-in name; `role` owner/operator/viewer; `status` active/disabled; never carries credentials |
| `eridian.session/v1` | `Session` | `ses_` ID, `user`, `csrf_token`, `expires_at`, `idle_expires_at`; secret only in the cookie |
| `eridian.setup_status/v1` | `SetupStatus` | `GET /api/v1/setup` → `bootstrapped` |
| `eridian.owner_setup/v1`, `eridian.login/v1` | `OwnerSetup`, `Login` | request bodies only (carry secrets, no goldens) |
| `eridian.invitation/v1` | `Invitation` | `inv_` ID; `state` active/used/expired/revoked (derived); `token` only in the create response |
| `eridian.enrollment/v1` | `Enrollment` | node-facing status: membership, delivery, CA PEM; `certificate` + `not_after`/`renew_after` only when issued (approved only) |
| `eridian.invitation_request/v1`, `eridian.enroll_request/v1`, `eridian.cert_request/v1`, `eridian.node_approval/v1` | request bodies | `expires_in` 300–604800 s (default 3600); enroll carries the token (no golden); CSR PEM; approval repeats the fingerprint |
| `eridian.heartbeat/v1`, `eridian.control/v1` | `Heartbeat`, `ControlResponse` | control long poll: `boot_id`, `seq`, `applied_revision` (ack), `status`/`checks`, `in_flight`, `wait_seconds` ≤60; response `revision`, optional `snapshot`, `controller_boot`, `heartbeat_seconds`, `stale_after_seconds` |
| `eridian.node_telemetry/v1`, `eridian.fleet_telemetry/v1`, `eridian.link_health_page/v1`, `eridian.link_telemetry/v1` | `NodeTelemetry`, `FleetTelemetry`, `LinkHealthPage`, `LinkTelemetry` | bucketed history on the controller clock (`points[].missing` = no report, `gap` = delta spans missing time), `clock_offset_ms`/`clock_skewed`; directional links `from -> to` observed by `to`, state healthy/degraded/failing/idle/unknown over `window_seconds`. Heartbeat gains optional `telemetry` (`TelemetryReport`: cumulative edge/cache/replication counters since `boot_id`, disk gauge, ≤1024 `links`) |
| `eridian.cluster_snapshot/v1` | `ClusterSnapshot` | per-node `revision`, `node`, `site`, `groups` |
| `eridian.site/v1`, `eridian.group/v1` | `Site`, `Group` | resource kinds `site`, `group`; requests `eridian.site_request/v1`, `eridian.group_request/v1` |
| `eridian.node_assignment/v1`, `eridian.node_maintenance/v1`, `eridian.node_delivery/v1` | request bodies | site + ≤64 groups; maintenance flag + reason; delivery + reason |
| `eridian.backup_manifest/v1` | `BackupManifest` | first member of a `.mbak` archive: kind `full`/`pre_upgrade`, schema version + migration checksums, CA pin, `keys` (PBKDF2-SHA256 + AES-256-GCM params) only when the CA key is included, sha256 per member |
| `eridian.restore_record/v1` | `RestoreRecord` | `<data_dir>/controller/restore.json`; backup time opens the enroll rejoin window |
| `eridian.upgrade_check/v1` | `UpgradeCheck` | `eridian upgrade check --json`: controller schema vs build, pending migrations, in-use, node identity/index versions, problems |
| `eridian.node_health/v1` | `NodeHealth` | connectivity `unknown/online/stale/offline`, last report, desired/applied revision, `in_sync`, `drained`, `eligible` |
| `eridian.remote_target/v1`, `eridian.remote_enrollment/v1` | `RemoteTarget`, `RemoteEnrollment` | configured target (no secrets, credential by name); enrollment `renr_` resource: target, transport, state, step, attempts/max_attempts, job, verified `host_key`, `package` (name, sha256, signer), invitation/node IDs, `fingerprint`, `cleanup`, `error_code`/`error` |
| `eridian.remote_enrollment_request/v1`, `eridian.agent_enroll_request/v1` | request bodies | target name, node name, `max_attempts`; controller → preinstalled agent: token + name (no golden) |
| `eridian.share/v1` | `Share` | resource `share`; name `^[A-Za-z][A-Za-z0-9_-]{0,63}$` unique case-insensitive; `paused`; `policy` = schedule (`continuous/manual/windows`, UTC windows), bandwidth (`per_transfer`/`per_node` bytes/s, 0 = unlimited, else 64 KiB/s–100 GiB/s), retention (days ≤3650, versions ≤1000), exclusions (≤256, `ExclusionSet` gitignore-like) |
| `eridian.share_member/v1` | `ShareMember` | resource `share_member`, ID `ShareMemberID(node, share)` = `<node>.<share>`; role `read_write/receive_only/send_only`; canonical node-local `path` for `os` (`CleanLocalPath`); `paused`; live `status` (pending/active/paused/rejected/unavailable) in responses only |
| `eridian.share_request/v1`, `eridian.share_pause/v1`, `eridian.share_member_request/v1`, `eridian.share_assignment/v1`, `eridian.share_assignment_result/v1` | request/response bodies | assignment: ≤1000 nodes, all-or-nothing, removals first |
| `eridian.cluster/v1` | `Cluster` | resource `cluster`, ID `main`; `name` 1–64 printable; `setup` progress (mode, invitation/node/share IDs, `skipped_servers`, `completed_at`/`completed_by`) |
| `eridian.setup_wizard/v1`, `eridian.setup_join/v1` | `SetupWizard`, `SetupJoin` | derived wizard state (`steps`, `current`, `revision`, `commands`); join response carries the token once |
| `eridian.cluster_request/v1`, `eridian.setup_join_request/v1`, `eridian.setup_share_request/v1`, `eridian.setup_complete/v1` | request bodies | wizard writes (If-Match) |
| (snapshot / heartbeat fields) | `NodeShare`, `ShareReport` | `cluster_snapshot.shares` (approved nodes only; effective `paused`), `heartbeat.shares` (node's per-membership state + message) |
| `eridian.file_manifest/v1` | `FileManifest` | source node, share, path, size, `hash`, mode, mtime, `chunk_size` (= `ChunkSize(size)`), `chunks` sha256 per chunk |
| (snapshot / heartbeat / node fields) | `SharePeer`, `peer_address` | `cluster_snapshot.shares[].peers` (other members on approved nodes: node, role, address; ≤1000), `heartbeat.peer_address` (`host:port` or `:port`), `node.peer_address` |
| (heartbeat / control / snapshot fields, peer sets) | `PeerSetAck`, `PeerSetUpdate`, `PeerSetHash`, `CapabilityPeerSets` | `heartbeat.capabilities` (≤16, `[a-z][a-z0-9_]*`, unknown allowed), `heartbeat.peer_sets[]` (share, epoch, revision, hash), `control.peer_sets[]` (share, epoch, revision ≥1, hash, `full`, `peers` ≤1001, `removed`), `cluster_snapshot.shares[].peer_set`; all omitempty — older agents and controllers unaffected |
| `eridian.service/v1`, `eridian.service_request/v1` | `Service`, `ServiceRequest` | resource `service` (`svc_`); lowercase `domains` (≤32, no IP/wildcard/port), `path_prefix` `/` or `/x/`, `listeners` http/https, `origin` share + optional subfolder, `targets` sites/groups/nodes/exclusions, `index_document`, `policy_ttl_seconds`; request normalizes case, empty prefix → `/`, ttl 0 → 3600 |
| `eridian.service_resolution/v1` | `ServiceResolution`, `ServiceTarget` | selected nodes in ID order with `state`, `delivered`, member `path`; `serving` count |
| `eridian.share_placement/v1`, `eridian.placement_plan_request/v1` | `SharePlacementStatus`, `PlacementZone`, `PlacementNode`, `PlacementPlanRequest` | placement status / dry-run plan; policy `SharePlacement` in `share.policy.placement` (copies 0–16, ≤64 site/group IDs) |
| (snapshot field) | `NodeService` | `cluster_snapshot.services`: binding for this edge; origin share must be in `snapshot.shares` |
| `eridian.customer/v1`, `eridian.customer_request/v1`, `eridian.customer_suspension/v1` | `Customer`, `CustomerRequest`, `CustomerSuspension` | resource `customer` (`cust_`); `domains` claims (≤256, ≥2 labels, no overlap), `share_ids` (≤256), `quota` requests/bytes per UTC month + action `advisory`/`suspend`; `suspended` + `suspend_reason`; live `state`, `usage` in responses only |
| `eridian.customer_usage/v1` | `CustomerUsage`, `ServiceUsage` | period `YYYY-MM`, start/end, totals, `exceeded_at`, `services` |
| (fields) | `Service.customer_id`, `NodeService.customer_id`/`suspended`, `ServiceResolution.suspended`, `Heartbeat.usage` | owner; suspension reason `customer_suspended`/`quota_exceeded`; edge cumulative counters per boot (≤4096) |
| `eridian.zone_route/v1`, `eridian.zone_route_request/v1` | `ZoneRoute`, `ZoneRouteRequest` | resource `zone` (`zone_`): service, site, zone `hostname`, `edge_domain`, ≤16 `lookup_node_ids`, `strategy` `least_utilization` (default) / `least_connections` / `weighted_round_robin` / `consistent_hash`, optional `fallback_site_id` (≠ site) |
| (snapshot fields) | `NodeRoute`, `RouteEdge`, `NodeService.edge_hosts`/`lookup_node_ids` | `cluster_snapshot.routes` for lookups (binding, exclusions, edges of site + fallback site with host, peer address, state); edges' own hosts and authorized lookups |
| `eridian.edge_status/v1` | `EdgeStatus`, `EdgeServiceStatus` | edge → lookup `GET /peer/v1/routing/status`: in_flight, bytes/s, capacity, per-service serving + reason |
| `eridian.cloud_provider/v1`, `eridian.cloud_account/v1`, `eridian.cloud_account_request/v1` | `CloudProviderInfo`, `CloudAccount`, `CloudAccountRequest` | resource `cloud_account` (`cacct_`): provider, display name (unique per provider), `credential_ref` (name only), `status` connected/error/disconnected, `last_check`; derived `dependent_servers`, `active_provisions` |
| `eridian.cloud_catalog/v1`, `eridian.cloud_provision_request/v1`, `eridian.cloud_estimate/v1` | `CloudCatalog`, `CloudProvisionRequest`, `CloudEstimate` | prices integer micro-USD/month excl. traffic; optional `disk.tiers` (tier-billed disks; estimate uses the smallest tier holding `disk_gib`); request repeats `confirm_monthly_usd_micros`, optional `idempotency_key` |
| `eridian.cloud_provision/v1`, `eridian.cloud_server/v1` | `CloudProvision`, `CloudServer` | resource `cloud_provision` (`cprv_`): reviewed `estimate`, state queued/running/awaiting_approval/completed(derived)/failed/canceled, `cleanup`, per-server state, instance, invitation, node, fingerprint, `generation` |
| `eridian.job/v1`, `eridian.job_page/v1` | `Job`, `JobPage` | job history newest first; redacted `payload`/`result`, derived `subject`, `retryable`/`cancelable` (ops jobs only), `timeline` (detail only), per-state `counts` |
| `eridian.automation_rule/v1`, `eridian.automation_rule_request/v1`, `eridian.automation_dry_run/v1` | `AutomationRule`, `AutomationRuleRequest`, `AutomationDryRun` | resource `automation_rule` (`arule_`): condition, action, scope, thresholds, consecutive/recovery samples, cooldown, budget, hourly rate, approval, delivery; dry run lists matches with `outcome` |
| `eridian.automation_approval/v1`, `eridian.approval_decision/v1` | `AutomationApproval`, `ApprovalDecision` | `appr_`: pending/approved/rejected/expired, `job_id` once approved |
| `eridian.ops_settings/v1` | `OpsSettings` | resource `ops_settings/main`: `automation_paused`, `heartbeat` (enabled, overdue_seconds, delivery, include_maintenance), hourly action/email limits, approval TTL; `email_configured` in responses |
| `eridian.alert/v1`, `eridian.alert_page/v1` | `Alert`, `AlertPage` | `alrt_`: one open per `key`, `occurrences`, `actions`, source heartbeat/rule, subject + link ends, ack |
| `eridian.notification/v1`, `eridian.notification_inbox/v1`, `eridian.notification_read/v1`, `eridian.alert_preferences/v1` | `Notification`, `NotificationInbox`, `NotificationRead`, `AlertPreferences` | `ntf_`: in-app inbox (per-user `read`, `unread`), `email` none/queued/sent/failed/suppressed; caller's email opt-in + min severity |

IDs: `<prefix>_<26 lowercase Crockford base32>` (128 random bits). Prefixes:
`node site grp share svc zone evt job cust usr inv ses renr tinv crt cacct cprv arule alrt appr ntf`. Use `v1.NewID`,
`v1.ValidateID`. Typed errors: `v1.NewError/Errorf/Wrap`, `errors.Is(err,
v1.ErrNotFound)`, `v1.CodeOf(err)`.

## Package map

| Package | Purpose |
|---|---|
| `api/v1`, `internal/{cli,config,lifecycle,httpapi,buildinfo,roles}` | shared contracts, CLI, configuration, role wiring (change via additive edits) |
| `internal/store` | controller SQLite store, migrations, events |
| `internal/console`, `web/` | embedded console |
| `internal/inventory` | node file inventory |
| `internal/auth` | accounts, sessions, team, API credentials |
| `internal/enroll` | node enrollment (`internal/enroll/remote`: controller-initiated) |
| `internal/control` | control stream, snapshots |
| `internal/shares` | shares, conflicts and retention routes |
| `internal/transfer` | node-to-node replication |
| `internal/publish` | services, edge serving, proxy origins and cache (`proxy.go`, `cache.go`, `health.go`, `sigv4.go`, `originnet.go`, `purge.go`), TLS and HTTP/3 (`tls.go`, `http3.go`), staged rollout (`draft.go`, `rollout.go`, `rollout_http.go`) |
| `internal/certs` | certificates, ACME issuer, delivery (`acmetest` local CA for tests) |
| `internal/placement` | replica placement and repair |
| `internal/routing` | zone routing and lookups |
| `internal/tenancy` | customers, ownership, quotas |
| `internal/cloud` (+ `aws`, `azure`, `gcp`) | cloud accounts and provisioning |
| `internal/telemetry` | fleet telemetry and link health |
| `internal/ops` | jobs, automation, alerts |
| `internal/backup` | backup, restore, upgrade check |
| `internal/agentsettings`, `web/src/servers/AgentSettings.tsx` | agent settings per group and server |
| `internal/fleet`, `web/src/servers`, `tools/fleetfixture` | fleet management |
| `internal/setup` | first-install wizard |
| `internal/mcp*` | MCP server, remote transport, guide, fleet and delivery tools |
| `internal/e2e` (end-to-end tests driving real `eridian` processes; `docs/milestone-18.md`) | install-to-delivery and MCP checks |

Role wiring lives in `internal/roles/<role>`; each feature adds its services there.
The controller never serves published content; content moves edge↔client and
node↔node only.
