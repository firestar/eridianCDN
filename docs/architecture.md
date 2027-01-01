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
addresses, so it cannot be used to reach arbitrary hosts) and verifies the
host identity against the pinned `host_key` before sending credentials.
Card PD4: the controller is private and only dials out, so nothing calls
back and there is no callback URL. ssh/winrm installs configure the host's
`control_listener` (port 7405 or the target's `control_listen`, pinned to
the cluster CA), print the node key and start the service; no invitation
goes to the host. The controller then creates a reach enrollment (card
PD1, `reach.Service.CreateEnrollment`) for the control address, pinned to
the key the host printed over the verified session, and the node enrolls
over the controller-opened connection. LAN agent targets still get the
invitation pushed and enroll through their LAN `controller_url`; agent
targets with `network: remote` are dialed on their control listener
instead. The node arrives pending with delivery held and reach
`controller_dials` (address recorded as LAN or public by `network`);
approval stays `POST /api/v1/nodes/{id}/approve` with the fingerprint the
enrollment shows.

```json
"controller": { "remote_enroll": {
  "package_dir": "/var/lib/eridian/packages",
  "trusted_keys": ["ed25519:<base64>"],
  "credentials": [
    {"name": "deploy", "kind": "ssh_key", "user": "deploy", "key_file": "/etc/eridian/creds/deploy_ed25519"},
    {"name": "win", "kind": "winrm_basic", "user": "Administrator", "password_file": "/etc/eridian/creds/win.pass"}],
  "targets": [
    {"name": "sfo-07", "transport": "ssh", "address": "10.0.7.7:22", "host_key": "SHA256:<ssh-keygen -lf>",
     "credential": "deploy", "become": "sudo", "os": "linux", "arch": "amd64", "package": "eridian_1.2.3_amd64.deb"},
    {"name": "fra-cloud-1", "transport": "ssh", "address": "203.0.113.7:22", "network": "remote",
     "host_key": "SHA256:<ssh-keygen -lf>", "credential": "deploy", "package": "eridian_1.2.3_amd64.deb"},
    {"name": "win-01", "transport": "winrm", "address": "10.0.8.1:5986", "host_key": "sha256:<cert sha256>",
     "credential": "win", "package": "Eridian-Node-1.2.3-x64.msi", "roles": ["agent", "edge"]},
    {"name": "edge-pre", "transport": "agent", "address": "edge.example:7405", "host_key": "sha256:<eridian identity>"}]}}
```
The retired `callback_url` is still accepted in old files and ignored;
the settings key `remote.callback_url` is dropped from stored documents
(`apiv1.RetiredSettingKeys`).
Preinstalled LAN node: `"accept_enrollment": {"listen": "0.0.0.0:7405", "controller_ca": "sha256:<CA pin>"}`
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
  signed MSI (`CONTROL_LISTEN`, `CONTROLLER_CA`, `START_SERVICE=0`, then
  `eridian identity`, `eridian service start`). NTLM/Kerberos are not
  implemented.
- Packages: `package_dir/<name>` + `<name>.sig` = base64 Ed25519 signature
  of `eridian.package/v1\n<name>\nsha256:<hex>\n`, checked against
  `trusted_keys` (`ed25519:<base64>`) before connecting; the hash the host
  computes after upload must match before install. `tools/signpkg`
  (`genkey|sign|verify`) makes test keys and signatures.
- Secrets: credentials are file references (`key_file`, `passphrase_file`,
  `password_file`, owner-only permissions enforced on Unix) or stored
  credentials, read per attempt. No invitation token goes to ssh/winrm
  hosts (the reach enrollment hands the node one over the
  controller-opened connection); the private `mktemp` directory holding
  the package is removed after every attempt (also on cancel/shutdown;
  result in `cleanup`). Nothing secret reaches the resource, job payload
  or events.
- State: resource `remote_enrollment` (`renr_`, `eridian.remote_enrollment/v1`)
  driven by durable jobs `enroll.remote` (lease 2m, heartbeat; dedupe key per
  target, so one run per target). States `queued → connecting → installing →
  enrolling → awaiting_approval`, derived `approved`/`rejected` from the node,
  `failed`, `canceled`. Permanent errors (pin mismatch, untrusted package,
  bad credentials, wrong platform, already enrolled, identity mismatch)
  fail at once; others retry with backoff up to `max_attempts` (default 3,
  ≤10), each with a new reach enrollment or (LAN agent push) invitation,
  the previous one cancelled/revoked. An attempt whose control listener
  does not enroll within the wait (2 min) fails with the controller's last
  dial error and stops dialing. If the key that enrolled differs from the
  host-reported or pinned key, the node is revoked. Controller shutdown
  leaves the job leased; it resumes after lease expiry.
- API (session + CSRF; `cluster.read` / `cluster.edit`):
  `GET /api/v1/remote-targets`, `POST/GET /api/v1/remote-enrollments`,
  `GET /api/v1/remote-enrollments/{id}` (ETag),
  `POST /api/v1/remote-enrollments/{id}/cancel|retry` (If-Match required).
  Cancel stops the running attempt (kills the remote command), removes
  uploaded files and cancels the dialing reach enrollment or revokes the
  unused invitation (or a node that already enrolled while still
  pending). Retry restarts failed/canceled runs.
- Audit: `remote_enrollment.created|updated` (each step),
  `remote_enroll.host_verified|host_key_mismatch|identity_mismatch|callback|failed`.
- Limits: no sweep of temp directories left by an attempt whose connection
  died (`cleanup: failed`); an existing node config on the host keeps its
  own settings (a host configured with only `controller_url` is not
  dialed; reinstall or add `control_listener`).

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
- Last contact (`control/contact.go`): `last_contact.json` next to the
  snapshot keeps the time of the last response that confirmed the held
  snapshot, so a restarted edge or lookup counts `policy_ttl_seconds` from
  there. Written atomically at most every 20 s, plus once per new snapshot
  and at a clean stop; after a crash it is less than 20 s behind the real
  last contact, which can only end the lifetime earlier.
  It counts only for the same node ID, cluster CA pin and snapshot bytes
  (sha256). A time in the future is not trusted, and the age is at least the
  host uptime passed since the contact, so setting the clock back does not
  extend the lifetime; after a reboot with the clock set back as well, only
  the time the host was off can be missed. Missing, corrupt or not matching:
  the snapshot's `generated_at` counts, and one in the future is stale.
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
  `drained` = draining, applied by the node, and the node reported
  `in_flight` 0; during the drain grace (below) it reports at least 1.
- Audit: `node.online|stale|offline|agent_restarted|status_changed|
  snapshot_rejected|drained` (actor node or system `control`),
  `node.assignment_changed|maintenance_changed|delivery_changed`,
  `site.*`, `group.*`.

## ACME DNS-01 and edge ports for certificates (`internal/acmedns`, card PD5, contract v40)

The controller is private: an ACME CA never connects to it; the controller
only calls the CA's API. Each domain of a managed certificate chooses its
challenge (`Certificate.challenges`, `[{domain, type, dns_provider_id}]`;
omitted domains use http-01; wildcards need dns-01; normalized to dns-01
entries in domain order).

- **HTTP-01** (card 27): the challenge travels in the snapshot of every
  online edge serving the domain on its HTTP listener, or answering it as a
  zone hostname with both the edge and lookup roles, over the control
  connection, including edges the controller dials (PD1; e2e
  `internal/roles/controller/acme_reach_e2e_test.go`). The CA must reach
  public port 80 → `edge.listen`.
- **DNS-01**: `internal/acmedns` publishes TXT `_acme-challenge.<base>`
  (values of one name are grouped: `example.com` + `*.example.com`) through
  a DNS provider, polls the zone's nameservers (provider `nameservers`, else
  NS lookup; `propagation_seconds`, default 120) until every one answers
  every value, then the CA validates; records are removed after the
  attempt (and at issuer start for records an interrupted attempt left:
  `acme_challenge` records with `type: dns-01` are never delivered to
  edges). Adapters: Cloudflare (API token), Route 53 (SigV4, waits for
  INSYNC), Azure DNS (ARM, client credentials), Google Cloud DNS (service
  account JWT), RFC 2136 (TCP UPDATE signed with TSIG, `dnswire.go`). Add
  keeps existing values, Remove deletes only ours.
- Resource `dns_provider` (`dnsp_`): kind, zones, non-secret `settings`,
  `auth_ref` = stored credential (`internal/secrets`, kinds
  `dns.cloudflare|route53|azure_dns|google_dns|rfc2136`, Prepare validates
  fields, Check signs in except rfc2136), `last_test`. Deleting a provider
  (or its credential) is refused while a certificate's challenges name it.
  API `/api/v1/dns-providers` (read service.read, write cluster.edit,
  `/{id}/test`), `/api/v1/dns-provider-kinds`.
- Readiness: `GET /api/v1/certificates/readiness` (every managed
  certificate) and `POST` (domains + challenges before creating). HTTP-01:
  online edges serving the domain (`control.Service.ACMEEdges`, reach mode
  named) and their public `edge_http` address on port 80; DNS-01: provider,
  credential kind, zone, last test. Status ok|warning|blocking per check.
- Cloud `open_web` (PD2 firewall 80/443): the installer
  (`internal/enroll/remote/webredirect.go`) redirects public TCP 80/443 to
  7403/7443 inside the server (nftables, else iptables; boot unit
  `eridian-web-redirect.service`; firewalld/ufw opened when active; Windows:
  netsh portproxy + firewall rule, client address becomes 127.0.0.1), and the
  edge's public `edge_http` reach address is recorded as host:80.
- MCP: `eridian_dns_providers`, `eridian_dns_provider_change` (create,
  update, delete, test), `eridian_certificate_readiness`; certificate
  `challenges` through `eridian_certificate_change`. Console: Delivery ›
  Domains (challenge per domain: select HTTP-01/DNS-01, searchable provider
  combobox, readiness; "Validation" editor per certificate; DNS providers
  panel). Browser fixture: `go run ./tools/acmefixture` (mock CA + mock
  DNS providers on 127.0.0.1; evidence `docs/evidence/pd5-acme-dns01/`).
- Card PD6: every edge has the `edge.https` listener slot; without
  `edge.tls_listen` it is idle until the per-server `listen.edge_tls` node
  setting gives it an address (controller-installed and cloud edges).

## Private-controller integration lab (card PD6)

`tools/privlab` proves the controller needs no inbound connection: Docker
hosts (systemd, real .deb, real sshd) on two `--internal` networks, a
router that NATs lan→public and counts every non-reply packet from public.
The run provisions through the AWS adapter against `awsmock` (instances map
onto VM containers that run their user data like cloud-init), SSH-installs,
enrolls over :7405, exercises settings/rollout/purge/node action, replicates
both ways (reversed links), serves internal/public edges, issues a DNS-01
certificate from `acmetest`/`dnstest` served on the public network
(`NewOn`), restarts controller and nodes, and requires the drop counters to
stay 0. Evidence and the upgrade drill from 1.0.2:
`docs/evidence/pd6-private-controller/`. `RetiredSettingKeys` are dropped on
write too (warning), so a pre-upgrade document can be saved.

## Node reachability and controller-dialed control (`internal/reach`, card PD1, contract v36)

Hard constraint: the controller may be on a private network that nothing can
dial into. Every flow that needs a connection between controller and node can
therefore run with the controller as the dialer.

- **Records** (resource `node_reach`, ID = node or group ID;
  `eridian.node_reach/v1`): `mode` (`node_dials` default |
  `controller_dials`), `addresses` per role (`control`, `peer`,
  `lookup_http`, `edge_http`, `edge_https`; `lan` and/or `public` host:port;
  servers only) and `controller_urls`. A server's own record wins over its
  groups' (group_ids order); `apiv1.ResolveReach` is shared by the control
  stream, the reach service and MCP. API and MCP table in `api/v1/reach.go`.
- **Explicit addresses**: `control.Service.applyReach` replaces heartbeat
  peer/listener addresses with the preferred explicit one (LAN, else public)
  before they are stored; only bare `:port` ones are still resolved against the
  source address (`ResolvePeerAddress`) and recorded as *guessed*
  (`ReachStatus.guessed`, console badge).
- **Split horizon**: snapshots of approved nodes carry `controller` =
  the resolved `controller_urls` when set, else the cluster endpoint (ST5).
  `ClusterSnapshot.reach` tells controller-dialed nodes their mode; the node
  then never dials (`reach.Pool.Only`).
- **Reversed transport**: node config `control_listener` (bootstrap: listen,
  `controller_ca` pin until enrolled) runs `reach.Listener`: TLS 1.3, ALPN
  `eridian-reach/1`, mandatory client certificate verified against the stored
  CA (or the pin) for `eridian-controller`; it presents the node's current
  certificate (CA-issued, else the self-signed key certificate) and writes the
  acknowledgment `eridian-reach/1 ok\n` (TLS 1.3 clients finish before the
  server verified them). Accepted connections wait in `reach.Pool`, watched for
  closure; `enroll.Client.Reverse`/`DialTLS` hands them to the enrollment
  client's and control agent's `http.Transport` (`DialTLSContext`), so the node
  stays the HTTP client and the control protocol is unchanged. Connections
  handshaken with a certificate the node no longer presents are dropped.
- **Controller side**: `reach.Dialer` keeps, per target, one unused spare and
  at most 6 connections (dial 10 s, backoff 1-30 s with jitter, 50 ms pacing),
  checks the node key (`enroll.Service.IdentifyKey` = the target node; or the
  pinned `host_key` for enrollments), reads the acknowledgment and serves the
  node listener's routes over the connection with a plain HTTP/1.1
  `http.Server` (wrapped `reachConn`: net/http closes TLS connections with an
  unknown ALPN; `withTLS` restores `r.TLS`). Requests carry
  `control.WithControllerDialed`; heartbeats are counted per direction
  (`ReachObservation`) and the ST5 listen-trial accounting ignores them
  (`NodeListenerOnline/Known`). `reach.Service` ("controller.reach") syncs
  targets every 2 s from live nodes in `controller_dials` with a control
  address and dialing enrollments. Every node it dials gets a dial mark
  (resource `reach_dialed`, by node ID: address, since; controller
  bookkeeping, system actor). A node that leaves `controller_dials` keeps
  being dialed (explicit control address, else the marked one) until it
  heartbeats over a connection it opened itself after the mark and after its
  last controller-dialed heartbeat; then the mark is dropped. This covers a
  node switched to `node_dials` while still pending (no heartbeats; it learns
  the mode only from an approved snapshot) and a controller restart
  mid-handover (observations are in memory only). Without a mark, a pending
  node enrolled via `reach_enrollment` is dialed at the enrollment address.
- **Enrollment over a controller-opened connection**
  (`eridian.reach_enrollment/v1`, resource `reach_enrollment`, `rch_` IDs):
  the controller dials the address; the node's `reach.Enroller` asks
  `GET /node/v1/reach/invitation` (served only on controller-opened
  connections of that enrollment; invitation created lazily, label
  `reach:<address>`, token in memory only), checks the token's CA pin against
  `controller_ca` and enrolls with `POST /node/v1/enroll` over the same kind of
  connection. The enroll response is observed: the enrollment becomes
  `enrolled`, the node gets a `controller_dials` record with the dialed address
  and the requested groups. Approval and certificate pickup run over
  controller-opened connections too. Building block for PD2/PD4.
- Tests: `internal/reach` (handshake, refusals, pool), `control`
  (`TestApplyReachGuessedAndExplicit`), and
  `internal/roles/controller/reach_e2e_test.go` (controller with no node
  listener: enroll, approve, settings, rollout, purge, node action, controller
  and node restart).

## Peer links across private networks (card PD3, contract v38)

Private networks dial out only. Replication pulls and a lookup's edge index
and status reads normally dial the serving node's peer listener; when only the
serving side can open the connection the controller reverses the link.

- Reachability model (`api/v1/peerlink.go`): `LinkEndpointOf` — a node is on
  the controller's network (`OnLAN`) when it dials the controller
  (`node_dials`) or has an explicit LAN address; its peer listener is its
  explicit LAN/public peer address, else the reported one. `DialAddress`:
  public addresses from anywhere (LAN viewers prefer a LAN address), LAN
  addresses from the LAN, reported addresses from the same side or from the
  LAN to an off-LAN node. `ChooseLink(puller, server, failing)`: direct, else
  reverse (server dials puller), else none, with a reason.
- Controller (`internal/control/peerlinks.go`): per node, for every share
  co-member (both directions), every edge of its routes (it pulls) and every
  lookup routing to its services (they pull), only non-default entries go
  into `ClusterSnapshot.peer_links` (`pull`, `serve`, `address` to dial,
  `reason`), so clusters without reach records keep their snapshot hashes.
  Live link health: `Options.LinkHealth` (telemetry) is read at most every
  30 s; a direct link reported failing (server → puller) is reversed for 30
  min when the server can dial the puller (`modeDirty` triggers the rebuild).
- Reversed connections (`internal/transfer/reverse.go`, service
  `agent.reverse` on nodes with a peer listener): the serving node opens
  mutual-TLS connections (it accepts only the puller's node certificate, ALPN
  http/1.1) to the puller's peer listener, `POST /peer/v1/reverse` with
  `Upgrade: eridian-peer-reverse/1`; the puller verifies the caller's node
  certificate, accepts only peers its snapshot names as `pull: reverse`,
  hijacks the connection (101) into a per-peer pool (≤4, liveness-watched).
  The serving node keeps 2 spare connections (≤8) and answers the puller's
  ordinary peer requests on them with the peer listener's own mux (r.TLS
  restored from the handshake, so authorization is unchanged). Pullers use
  `Reverse.Transport(peer)`, whose dial takes a pooled connection (waits ≤10
  s). Replication (`peerClient.route`): none → refused without dialing and not
  polled; reverse → pooled connections; direct → the link's address when set.
  Catch-up, conflicts, retention and placement use the same client.
- Lookups (`routing.Lookup`): an edge with no path is neither probed nor
  synced and is never counted failed (trace reason `no_path`); a reversed edge
  is read through `Lookup.Reverse`. A lookup-only node (no agent role) opens
  the peer listener when `agent.listen` is set (only `agent.listen` and
  `agent.advertise` apply there): `agent.LookupPeer` runs `agent.reverse`
  and an `agent.peer` listener carrying only `/healthz` and
  `POST /peer/v1/reverse` (`Reverse.PeerMux`), and advertises its peer
  address, so LAN edges (`node_dials`) dial it (PD3 gap, contract v41).
  Without a peer listener the link is no path.
- Lookup peer listener everywhere (PD3 gap 2; no wire change, contract v41
  unchanged): `config example` / `eridian configure` / the packages and cloud
  installs write `agent.listen: :7401` for a lookup without the agent role;
  cloud provisioning records the peer reach address (`cloud.rolePorts`) and
  every provider firewall opens 7401 for it (`cloud.PortRoles`; plan entry
  labelled lookup, `cloud.EntryRoles`). A lookup-only node always runs the
  `agent.peer` slot: without `agent.listen` it starts idle
  (`listenslot.Slot.Idle`) and the console/MCP "Peer listener" setting
  (`listen.agent`) binds it as an ST5 trial; on commit the heartbeat peer
  address follows, and a restart binds the committed address
  (`listeners.json`) and advertises it (`roles.registerListeners`). An empty
  target never moves a listener. `agent.advertise` from the console applies
  only while the listener is bound or about to be.
- Exposure: `site.exposure` and `node_reach.exposure` (node over group over
  site, default public) → `RouteEdge.internal`. Lookups classify the client
  by `RemoteAddr` (`apiv1.InternalClient`: RFC 1918, ULA, loopback,
  link-local, 100.64/10): public clients skip internal edges in every
  strategy (trace reason `internal_only`); only-internal holders → 404.
- Client network (contract v41): route tests and previews take
  `client_network` (`public` | `internal`; empty: by the controller's own
  address). It rides the signed trace claim (`cn`) or the preview body; the
  lookup echoes the network it applied (`route_trace.client_network`,
  `route_preview.client_network`, `route_test.client_network`) and the
  controller refuses (failed_precondition) when a lookup ignores a requested
  network. Console: URL tester and Traffic replay "Client network" select;
  MCP: `client_network` on `eridian_zone_test` and
  `eridian_zone_route_preview`.
- Controller probes: route tests and previews use `routing.Options.Advertise`
  (explicit role address, LAN first); listen-change trials
  (`listenctl.Options.Reach`) probe from the controller at the explicit role
  address and ask only peers that can reach the node, each at its host
  (`apiv1.ProbeHost`).
- Placement and what-if: `link_warnings` / `link_warnings_total` list
  sending → receiving member pairs with no path either way.
- API/MCP/console: `reach_status` gains `exposure`, `exposure_from`, `on_lan`,
  `peer_links`; `eridian_reach_change exposure`, `eridian_site_exposure`;
  console Reachability card (network, exposure, peer links table and editor),
  Sites (exposure select + badge), Placement/what-if warnings.
## Backup, upgrade and recovery (`internal/backup`)

Operator guide: `docs/backup-upgrade-recovery.md`. `eridian backup
create|verify|restore`, `eridian upgrade check`.

- Archives: gzip tar, `manifest.json` first, then `controller/eridian.db`
  (`store.SnapshotFile` = `VACUUM INTO`, one read transaction, online-safe),
  `controller/ca/ca.crt`, `controller/ca/ca.key.enc` (passphrase ≥ 12 chars,
  PBKDF2-SHA256 600k, AES-256-GCM, AAD bound to CA pin) and
  `controller/secrets.enc` (stored credentials and their master key, sealed
  the same way; absent when nothing is stored or with `--no-keys`). Verify/Restore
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
- What-if (PG6, session, `cluster.read`, dry run, nothing written):
  `POST /api/v1/shares/{id}/placement/whatif`
  (`eridian.placement_whatif_request/v1`: optional `placement`,
  `extra_servers[] {site_id, count, group_ids?}` ≤64 sites and ≤1024
  servers in total, `compare_copies[]` 0–16 unique) →
  `eridian.placement_whatif/v1` {`plan` = `share_placement/v1` over the
  real members plus the hypothetical servers, `hypothetical_servers`,
  `scenarios[]` per compared copy count: mode, full/planned bytes,
  insufficient zones, `holders` (Σ effective copies), per zone available,
  effective copies, insufficient, planned and `server_bytes` (= that
  zone's node `expected_bytes`)}. `placement.WhatIf` appends receive-only
  `StatusMember`s (`Hypothetical`, IDs `hypothetical.<site>.<nnn>`, never
  node IDs) and runs the same `Status` once per copy count, so the
  console never computes placement itself; with no extra servers `plan`
  equals the plan endpoint's (unit + e2e tested). Hypothetical servers
  join `group_ids` (the console passes the policy's group filter) and are
  marked `hypothetical` on `PlacementNode`. Sites and groups must exist
  (`failed_precondition`, field `extra_servers[i].site_id`).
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

### Rules, decisions and versions across servers (PG3)

Every decision names the rule that settled it, so the console can explain
outcomes from real member history (the site playground's "Resolve a
conflict" brought to live data). All additions are optional fields of the
existing v1 schemas plus one read endpoint.

- Rules (`apiv1.VersionRule`, set by `transfer.decide`): `follows` (one
  version descends from the other: replaced or deleted), `conflict`
  (concurrent, different content: winner stays, loser kept as conflict
  copy), `edit_beats_delete` (concurrent edit and deletion: the deleting
  member takes the file back, no conflict), `merged` (same change made on
  two members: vectors merged), `mirror` (receive-only member took the
  senders' version), `restored` (operator restore or resolution).
  `winner_by` (`content_over_delete` | `later_mtime` | `larger_hash`)
  names the tie-break whenever the versions were concurrent (not for
  `mirror`).
- `apiv1.VersionDecision`: rule, winner_by, `local` / `peer` / `result`
  vectors in wire form (node IDs; the own `.` key is mapped), their
  mtimes and deleted flags, `peer_node_id`, `at`. Recorded on the member:
  `ShareConflict.decision` (local = the version kept as the copy, peer =
  the winner), `RetainedVersion.decision` (local = the retained version,
  peer = what replaced it; restores carry only local), and the last
  decision per path (merges, deletions, fetches, folders). Decisions with
  more than 96 vector entries keep only their rule.
- `transfer.db` schema 4: `conflicts.decision`, `retained.decision` (JSON,
  `''` for rows from schema 3: reported without a decision) and
  `decisions (share_id, path, at_ns, data)`, newest 2000 per share kept
  (pruned with maintenance). A fetch's decision is written right before
  the verified file is promoted and dropped again if promotion is undone.
- File versions: every member (all roles) reports
  `heartbeat.shares[].file_versions` (≤ `MaxReportedFileVersions` = 100,
  refreshed with the placement figures every 10s): its current version
  (kind, hash, size, mtime, deleted, wire vector, last decision) of the
  paths that matter most — open conflict paths and their copies, retained
  paths, then the most recently changed files (`Index.Recent`, by
  generation, tombstones included). Folders are left out.
- API (session, `cluster.read`): `GET /api/v1/shares/{id}/files`
  (`eridian.share_files/v1`): the union of reported paths, newest change
  first (≤1000), each with `state` (`in_sync` | `behind` | `concurrent`),
  `members`, distinct `versions`, `latest` (merged frontier),
  `latest_mtime`, `deleted`; `reporting` and `silent` (members that sent
  no file versions: offline, older agent, nothing indexed). `?path=`
  returns that path with `copies[]`: each member's version and its
  `relation` to the newest (`latest` | `ancestor` | `concurrent`;
  `apiv1.RelateVersions`: the frontier is the set of versions no other
  descends from; several distinct frontier versions, or equal vectors with
  different content, are concurrent). The controller still holds no file
  lists of its own: this is what members last reported, bounded.
- Console: `web/src/shares/Files.tsx` (section `#files`, "Files across
  servers": search, state filter, then "Versions across servers" for one
  file — every server's content, vector chips, relation to a chosen
  reference server (searchable), last rule with its explanation, the
  file's open conflicts with in-place Keep winner / Keep copy / Keep both,
  and its retained versions with in-place Restore), `Explain.tsx` (rule
  badge, explanation, both vectors, comparison, adopted vector),
  `versions.ts` (pure compare/relation/explanation wording, unit tested),
  `Conflicts.tsx` (each conflict: "Why?" disclosure and the three in-place
  resolutions; retained versions: "Why" rule column opening the
  explanation with Restore). Resolve and restore use the card 24 actions.
- Fixture: `go run ./tools/conflictfixture -dir .fixture/conflict -port
  7650` — controller and three real agents (osl-01, lis-02 read_write,
  ams-03 receive_only); the share is paused for partitioned edits that
  hit every rule (conflict, edit beats delete, merge, follows), then
  resumed. Nothing is simulated.
- Limits: members report a bounded, most-recent set, so a quiet file can
  drop out of "Files across servers" (it is not a full browser); relations
  reflect the last reports (≤ report interval old); decisions from before
  schema 4 and from older agents show "not recorded".
- Same change reaching a receive-only member (PG3 follow-up): a merge
  (`Index.SetVersion`) records knowledge only and bumps no generation, so
  peers never see a member's merged vector. Instead every member computes
  it: when several peer versions to take have the winner's content,
  `decide` adopts the winner's vector merged with all of theirs (taking the
  content takes their histories). A receive-only member behind two writers
  that made the same change thus ends on the vector they merged to, and
  `RelateVersions` / the console stay strict (equal vectors = in sync).
- Re-check race (PG3 follow-up): a poll that stores a new peer version
  re-marks the path in `pending`; an evaluation or transfer already in
  flight for it used to delete the row when it finished, so the new
  version waited for the next peer change or the hourly replan.
  `transfer.db` schema 6 adds `pending.mark` (bumped by every re-mark);
  `done` / `retry` only touch the row if its mark is the one read by
  `due`, otherwise it stays due now.
### Per-server catch-up (PG7)

The site playground's "Reconnect a server" on live data: a server that was
disconnected while the source kept editing catches up chunk by chunk,
verified staged chunks survive a cut and are resumed, and intermediate
versions are skipped because peers offer only their current version. The
console shows per server what is still to fetch. Additive v1 fields plus
two read endpoints (`api/v1/catchup.go`).

- Index sequence: every member reports `heartbeat.shares[].index_seq`
  (its `inventory.ShareState.Seq`: +1 per visible index change). Inventory
  documents carry the sender's `seq` (absent from older nodes: the
  highest entry `seq` counts).
- Agent (`internal/transfer/catchup.go`): `transfer.db` schema 5 adds
  `peers.seq` (highest peer sequence applied) and `peers.skipped`.
  `applyInventory` counts skipped intermediate versions exactly: every
  peer change after the held sequence is one version, the listed entries
  above it are the latest of them, the rest were replaced before this
  node saw them (deltas, or full documents with tombstones; never on the
  first sync). Receiving members report `heartbeat.shares[].catchup`
  (`eridian` `ShareCatchup`, refreshed with the placement figures every
  10s): `files`/`bytes`/`chunks` still to fetch — for up to 1000 pending
  paths (`partial` beyond) the version `decide` would fetch now
  (read-only `Replicator.wanted`: same vectors, eviction and placement
  checks as `evaluateVersions`, no side effects), minus whole chunks
  already in `.eridian-partial-staging/<hash>.part` (`staged_*`);
  `received_chunks` / `resumed_chunks` since boot; `skipped_versions`
  (largest per peer, durable); `sources[]` (≤32: peer, applied seq,
  synced_at); `active[]` (≤16, live from the receiver's `progressBook`:
  chunks done, resumed from staging, bytes, peer, start); `top[]` (≤16
  largest remaining files). While transfers run the agent asks for a
  heartbeat at most every 10s (`Nudge`); when a burst of transfers ended
  (even files too small to be seen running) it refreshes the figures at
  once and asks for one more, so the last report before a disconnect is
  current.
- Controller (`internal/shares/catchup.go`, nothing stored): rows from
  the members' last reports (offline members keep theirs) and
  `control.Service.Connectivity` (connectivity, last heartbeat).
  `versions_behind` = largest (source `index_seq` − sequence this member
  applied) over sending members it has synced with before. For stale or
  offline members `changed_since_seen` lists the files the sources
  reported (`file_versions`, PG3, bounded) changed after it was last seen
  and not held at that hash, and `will_skip` = versions_behind − those
  files. `status`: `syncing` (active transfers), `behind`, `offline`
  (stale/offline), `unknown` (no figures: never reported or older agent),
  `caught_up`, `sending` (send_only). `progress` = (staged chunks + chunks
  fetched in running transfers) / (that + remaining chunks).
- API (session, `cluster.read`, infrastructure scope like every share
  route; there is no separate share.read permission):
  `GET /api/v1/shares/{id}/catchup` (`eridian.share_catchup/v1`: totals
  over every member, sources with their `index_seq`, rows most behind
  first, ≤1000 listed with `total`, each row's `top` cut to 3;
  `?node_id=` returns that member's row with every reported file, 404 for
  a non-member) and `GET /api/v1/nodes/{id}/catchup`
  (`eridian.node_catchup/v1`: the server's row in each of its shares).
  Bounded at fleet scale: per member a fixed-size report, per request one
  pass over the share's members.
- Console: `web/src/shares/Catchup.tsx` — share page section `#catchup`
  (summary, server search, status select with counts, paged rows of 50
  with progress bars, what is left, versions behind / to skip,
  connection; "On reconnect: …" for offline servers; detail panel with
  transfers in progress, largest remaining files, changed-since-seen
  paths and chunk tallies) and the server page's "Catch-up" card (one row
  per share). Polls every 3s while a server syncs, else 10s.
  `catchup.ts` holds the wording (unit tested).
- Fixture: `go run ./tools/catchupfixture -dir .fixture/catchup -port
  7670` — controller and three real agents; ams-03 is stopped while
  osl-01 saves notes.txt three more times and adds a 24 MiB file, then
  reconnects under a 256 KiB/s per-transfer limit, is cut mid-file and
  reconnects to resume (phases logged as `PHASE …`).
- Limits: figures are as old as the last heartbeat (≤25s, ≤10s while
  syncing); `changed_since_seen` is a lower bound (sources report a
  bounded recent set) so `will_skip` is an estimate; `versions_behind`
  counts index changes (including folder and metadata changes), not only
  file edits; staged chunks are counted by size and re-verified when the
  transfer resumes.

## Share file upload (v45, `internal/shares/files.go`, `internal/control/sharefiles.go`)

Operators write or delete one file in a share through the controller; the
controller stores nothing and never accepts a connection from a node for
it.

- **API** (cluster.edit; session + CSRF or API credential):
  `PUT /api/v1/shares/{id}/files/{path...}` with the raw file as body
  (Content-Length required: chunked → 411; above the cluster setting
  `shares.upload_max_bytes`, default 512 MiB, hard max 4 GiB → 413, body
  never read) → `eridian.share_file_upload/v1` `{share_id, path,
  member_node_id, size, sha256, replaced}` (201 new, 200 replaced).
  Optional `?member=<node_id>`, `If-None-Match: *` (409 already_exists,
  enforced on the member with link(2), so no race), `X-Eridian-Mtime`
  (RFC 3339 or Unix seconds), `X-Eridian-Sha256` (hex; a mismatch cuts the
  stream at its end, 400, nothing is written).
  `DELETE /api/v1/shares/{id}/files/{path...}` → `eridian.share_file_delete/v1`
  `{share_id, path, member_node_id, size}` (404 when the member has no
  such file; folders are refused). Paths: `apiv1.ValidateShareFilePath` =
  `ValidatePath` (relative, clean, portable on every platform) plus no
  `.eridian*` segment.
- **Writer**: `?member` when given, else the first member in node ID order
  whose role sends changes (read_write, send_only), is not paused, last
  reported its folder `active` and is online with an agent advertising
  `share_files`. Without one: 422 failed_precondition listing why each
  member was passed over. A paused share is refused.
- **Transport** (both reach modes; the node is always the HTTP client of
  the control protocol): `control.Service.ShareFileOp` registers the
  operation in memory (`sfop_` ID) and wakes the member's held poll; the
  control response carries it in `share_file_ops` (only to agents with
  `CapabilityShareFiles`; repeated until claimed). The agent fetches
  `GET /node/v1/share-file-ops/{id}/content` on the node listener —
  over its own connection or, for `controller_dials` nodes, over a
  controller-opened one (`reach.Dialer` serves the same routes) — which
  claims the operation once and copies the API request body through while
  hashing it; the SHA-256 arrives as HTTP trailer `X-Eridian-Sha256`.
  Headers are flushed first, and a short or failed caller body aborts the
  stream, so the member never sees a clean end of a truncated file.
  Deletes are claimed by their result. Results:
  `POST /node/v1/share-file-ops/{id}/result` (`eridian.share_file_op_result/v1`,
  member error codes are passed through). Timeouts: 30 s to claim, 5 min
  for the outcome after the stream; the member aborts a stream idle for
  1 min. Memory: one 32 KiB copy buffer per upload (test
  `TestShareFileOpStreamsWithoutBuffering`: 64 MiB with a few MiB in
  flight).
- **Member** (`shares.Node.FileOp`): refuses unless the membership is
  accepted and active, neither share nor member is paused, the role sends,
  the path is not excluded by the share's exclusions and the folder's
  mount is writable (ST2 ReadWritePaths check). It writes through `os.Root`
  on the accepted folder (no `..`, absolute or symlink escape), creates
  parent folders, writes `.eridian-partial-upload-*` next to the target
  (ignored by the inventory), verifies size and SHA-256, fsyncs, sets the
  mtime, renames (or links for no-replace) into place, fsyncs the folder
  and calls `inventory.Service.Touch(share, dir)` so the directory is
  rescanned at once; replication then treats it as a local edit. A
  replaced file keeps its mode; folders and symlinks at the path are
  never replaced.
- **Audit**: `share.file_uploaded` (path, node_id, size, sha256, replaced)
  and `share.file_deleted` (path, node_id, size), actor = caller, subject
  the share.
- **MCP**: `eridian_share_file_upload` (base64 ≤ 8 MiB; preview binds the
  content hash; replacing is disruptive) and `eridian_share_file_delete`
  (disruptive). `mcpserver.Request` gained `Raw` and `Header`.
- Tests: `api/v1/sharefile_test.go`, `internal/control/sharefiles_test.go`,
  `internal/shares/{nodefiles,upload}_test.go`,
  `internal/roles/controller/share_upload_e2e_test.go` (controller with no
  node listener, member reached by dialing), milestone e2e step
  "uploaded" (upload on node-a replicates to node-b, delete too).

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
- PG6 what-if card on `#placement` (`web/src/shares/WhatIf.tsx`,
  `whatIfModel.ts`): copies select (Full, 1–16), zone filter chips +
  searchable site combobox, hypothetical servers per site (combobox +
  count, or +/− on a site tile), debounced `placement/whatif` call (200
  ms, stale requests aborted). Shows full vs planned bytes, % saved,
  copies of each file, sites short, per-server share and bytes range,
  a Full/1/2/3 (+ chosen) comparison table and a site distribution map
  (tile per zone: servers × share fraction, squares for holder /
  hypothetical / lost / not eligible, short sites outlined). "Review &
  apply…" opens the existing policy editor prefilled (`initial`), which
  re-runs `placement/plan` before Apply; hypothetical servers are never
  applied. `whatIfModel.test.ts` checks every derived figure against
  `web/src/shares/testdata/placement_whatif.engine.json`, written by
  `internal/placement` `TestWhatIf -update`, so console and engine math
  cannot drift silently.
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
  controller contact (`Agent.Status().LastContact`, kept across restarts;
  when unknown, snapshot `generated_at`) younger than `policy_ttl_seconds` (default 3600, 60s–7d;
  stale → 503), local share folder accepted by `shares.Node` (active or
  paused; else 503). An edge without the agent role serves nothing.
- Taking an edge out (`control/drain.go`, `Agent.InDrainGrace` ->
  `Edge.Grace`): when a drain or maintenance arrives, `ServiceStatus` says
  not serving at once, but new requests are still served for 10 s
  (`DefaultDrainGrace`), because lookups may already have sent clients here.
  A lookup knows from its own snapshot in about 1 s; one that lost the
  controller from the status probe within 6.5 s (5 s ±10% on a 1 s tick)
  plus the round trip; the rest is for clients following a redirect. The
  grace runs once from the arrival, needs a node that was serving and
  connected in this process (a node restarted while drained refuses at
  once), and does not extend the policy lifetime. **Hold is an immediate
  stop**: new requests get 503 as soon as it arrives, also from clients a
  lookup just redirected; so are revocation and suspension (403). To take
  an edge out without failed requests, drain first, then hold. Requests in
  progress always finish.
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

## Site delivery mode (v51, `api/v1/site_delivery.go`)

Design, limits, error codes and package ownership: `docs/site-mode-contract.md`.
Status: types, validation and gating (package S0); the edge step (S1) is not
built, so the controller refuses `delivery.mode: site` (`feature_not_built`).

- Setting: `delivery {mode files|site, max_body_bytes, dns}` on
  `ServiceRequest`, `Service`, `NodeService` (outside `EdgeFeatures`). Absent,
  `{}` and `{mode: files}` are stored as absent: the v50 service, byte for byte.
  Endpoint flag `host_from_client` (site only).
- Site mode: proxy origin with upstream endpoints; methods GET, HEAD, POST, PUT,
  PATCH, DELETE, OPTIONS with the body, `Cookie` and `Authorization` to the
  origin, `Set-Cookie` back. The cache holds only cookie-free GET/HEAD answers
  without `Set-Cookie`, `private`, `no-store`, `Vary: Cookie` and with their own
  freshness or a path rule ttl; `cache.default_ttl_seconds` must be 0,
  `cache.share` is refused. `Upgrade` answers 501.
- Served directly on the service's domains by every edge that has it; no zone
  route, no lookup. Optional `delivery.dns` (type `ZoneDNS`) keeps one A/AAAA
  set per domain with the edges serving now (S3; `dns_managed_records` rows
  with `owner_kind = 'service'`, migration 19).
- Versions: feature `site_delivery` is required, not a protection.
  `EdgePolicy.Requires` and `ClusterSnapshot.MarshalJSON` put it in the wire
  `requires`; `NodeService.Needs` derives it from `delivery`; so the service is
  in `guarded_services` and every edge without the step answers 503, never
  files. Migration 19 keeps controllers before v51 off the database.
## Edge features (v47, `internal/publish/pipeline.go`)

Design, limits and reasons: `docs/edge-features-contract.md`; for operators:
`docs/operator-guide.md` sections 4g to 4i and `docs/signed-links.md`. End-to-end
tests: flows 13 to 17 of `tools/flowtest`, flow 18 of `tools/flowtestnet`.

- Settings: `apiv1.EdgeFeatures`, embedded in `ServiceRequest`, `Service` and
  `NodeService`; plus `cache.negative`. Absent = as before v47, with the same
  snapshot hash and bytes.
- Registry: `publish/features.go`. One file per feature with one constant
  (`signedURLsBuilt`, ...) that says whether its step is built.
- Protecting features (`signed_urls`, `access_rules`, `country_rules`,
  `guarded_prefixes`): an edge without one must not serve the service.
  `ClusterSnapshot.MarshalJSON` writes such services as `guarded_services`,
  which older builds do not read, neither from the controller nor from their
  own `snapshot.json` after a downgrade. In memory `Services` is complete.
- `publish.EdgePolicy` (guarded prefixes + edge reports) decides which edge may
  have which service, for snapshots, zone routes, cache sync, placement
  (target state `unsupported`), previews and rollouts. A node never heard from
  counts as supporting everything; the wire form keeps that safe.
- Guarded prefixes (`ComputeGuards`): a service whose prefix covers a protected
  service on the same domain refuses those paths (403 `path_protected`), in any
  letter case and encoding, also when the protected service is held, only on
  the other listener or not on this edge.
- Edges report `heartbeat.edge`; the last report is kept in
  `control_node_edge` (migration 14, `control/edgereport.go`). A controller
  build before v47 cannot open such a database; it would deliver protected
  services openly.
- An edge answers 503 for a service whose protection it does not know, cannot
  read or has no keys or country database for; `ServiceStatus` says so, so
  lookups choose another edge. The drain grace does not change that.
- Lookups: `NodeRoute.edge_decides` makes a lookup send requests for missing
  files to an edge instead of answering 404.
- Writes (`edgeproblems.go`, `unknownfields.go`): taking protection from a
  service by PUT, DELETE, rollout or rollback needs `?allow_unprotect=1` (422,
  reason `unprotect`) and is audited as `service.protection_removed`. Unknown
  request fields come back in `unknown_fields` and the header
  `Eridian-Unknown-Fields`; `?strict=1` refuses them; names such as `deny_ips`
  are always refused with the right name.
- Permission `service_log.read` (for access logs): owners and operators, a
  customer's operator for its own services, never a default grant.

The features, one file each in `internal/publish`:

- Compression (`compress.go`, `variants.go`): variants of share files and cache
  entries in `<data_dir>/edge/variants`, made by one worker after the first
  request and found by the identity of the body, so a purged or changed body never
  meets an old variant. Cache sync and cache shares carry the plain body. Fills ask
  the origin for the plain body, so `no-store` answers of a service with a cache
  policy stay uncompressed; requests that pass the cache by offer `br, gzip`.
  Bodies the origin encoded are decoded for some clients, for every proxy service
  (contract 6.4).
- Headers and CORS (`headers.go`, `cors.go`, `internal/routing/cors.go`): applied
  when the status is written, in the order of contract 7.1. The origin's security
  headers are stored with new entries and sent with `origin_security: pass`.
  Lookups add CORS headers to their redirects and answer preflights.
- Negative cache (`negcache.go`): 404, 410, 301 and 308 in memory, keyed by cache key,
  host and scheme; purged like entries, not synced, not shared.
- Signed links (`signedurl.go`, `signedlink_http.go`, `internal/urlsign`): keys are
  stored credentials, referenced by `url_keys` in snapshots and fetched with
  `POST /node/v1/url-keys` (`control/urlkeys.go`, `nodesettings/urlkeys.go`), in memory
  only. The signature is taken out before cache key, origin request and logs.
- Access rules and rate limits (`access.go`, `ratelimit.go`): the connection's
  address only. One `geoip.Node` per process serves lookup and edge; drafts with
  country rules make edges load the database. Buckets are per edge and survive
  snapshots, not restarts.
- Path rules and request check (`rules.go`, `edgecheck.go`): the check runs the
  edge's own steps on the controller. The HTTP server cleans `//` and `..` in a path
  with a 307 before the pipeline; the check does not show that.
- Access logs (`accesslog*.go`, `control/edgelogs.go`): a queue and one writer; files
  carry the owner in their name, and a change of customer starts a new file. Read
  live through `edge_log_ops`.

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
- Credentials (card 26, REVISED by card ST3 — USER DECISION 2026-12-20,
  reversing "secrets never on the controller"): a `credential_ref` names
  either a stored credential (`scred_...`, kind `origin.s3`, stored
  encrypted by `internal/secrets`) or a name. A name resolves to the stored
  origin.s3 credential with that name when one exists (imported), else to
  the edge's own `edge.origin_credentials[] {name, file}` (file JSON
  `access_key_id`, `secret_access_key`, `session_token`; re-read on
  mtime/size change; legacy, import-only). Unknown ref fails the endpoint
  (502). See "Stored origin credentials" below.
- Stored origin credentials (card ST3, `internal/origincreds`,
  `internal/control/node_settings.go`, contract `api/v1/origin_credentials.go`):
  - Storage: `secrets.Service` (AES-256-GCM, owner-only files, write-only
    API). Kind `origin.s3` registered by `origincreds.Register` (after
    `clustersettings.RegisterKinds`): fields `access_key_id`,
    `secret_access_key`, optional `session_token`; `UsedBy` = services
    whose endpoints name it by ID or name (delete refused while used).
    Create/rotate/delete via `/api/v1/credentials` (re-auth: password + MFA).
  - Scoping: snapshots never carry keys (snapshots are persisted on nodes).
    `ClusterSnapshot.origin_credentials[] {id,name,revision}` lists only the
    stored credentials the node's delivered services reference
    (`control.originRefs`). The edge fetches keys with
    `POST /node/v1/origin-credentials` (mTLS, `OriginCredentialFetch` →
    `OriginCredentialBundle`); the controller answers only IDs in that
    (`control.FetchOriginCredentials`). Edges not serving the service never
    get it: agent/lookup-only nodes, edges outside the placement or
    excluded, pending/revoked nodes and (card ST6) edges whose delivery is
    `held` get no reference, so their fetches are refused; releasing a held
    edge rebuilds its snapshot with the reference
    (`TestOriginCredentialSnapshotsOnlyServingEdges`).
    get it.
  - Edge: `nodesettings.Applier.syncCredentials` refetches when the
    referenced set or a revision changes (rotation), holds keys in memory
    only (`publish.Proxy.SetStoredCredentials`; never written to disk) and
    releases them when the reference leaves the snapshot (service or
    membership removed, node revoked). After an edge restart keys return
    with the first fetch once the controller is reachable.
  - Ownership (card 26b): an ID ref is bound to the customers of its name
    (`control.expandRegistry`, `publish.checkStoredCredentials`); the ref
    must exist and be of kind origin.s3.
  - Import from edge: edges report file credential names
    (`Heartbeat.config.origin_credential_names`, never keys).
    `POST /api/v1/origin-credentials/import {node_id,name,password,code}`
    (cluster.edit + re-auth) queues an upload; the edge's snapshot lists
    the name in `credential_uploads`; the edge posts the file's keys to
    `POST /node/v1/origin-credentials/upload`; the controller stores them
    as origin.s3 under that name as the requesting user. Import requests
    persist in `control_origin_imports` (migration 12; metadata only:
    requester actor + re-auth factor, state, credential ID, error), so a
    pending import survives a controller restart and the edge is asked
    again. A pending request older than 24h (`control.OriginImportTTL`)
    reports failed (`deadline_exceeded`) and is no longer asked for.
    Browser fixture: `tools/fleetfixture -origin-credential-edges N` (default
    2) gives the first live edges `media-ro`/`logs-archive` file
    credentials (fake keys) answered by the real node.settings applier.
  - Listing (metadata only): `GET /api/v1/origin-credentials/stored`
    (`eridian.origin_credential_list/v1`: stored entries with services and
    edges holding them, file names per edge, import requests); MCP
    `eridian_origin_credentials`. Console: Delivery → Origins → Origin
    credentials; service form credential picker lists stored entries.
  - Threat notes: a controller compromise now exposes origin keys (sealed
    under the controller master key, co-located with the files — same
    caveat as other stored credentials; backups carry them only in the
    passphrase-sealed full backup). A compromised edge exposes only keys of
    services it serves, as before. Keys transit only over the node mTLS
    listener, are never logged, never in events, snapshots, MCP or API
    responses; fetches are logged with counts only. Use read-only,
    bucket-scoped keys.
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
  only on uncached passthrough. Paths (`proxy_path.go`) are checked fully
  decoded (no empty, `.` or `..` segments, backslash or control character,
  however encoded) and re-encoded strictly, so equivalent encodings are one
  path; only an encoded slash (`%2F`) is kept for upstream endpoints, as
  its own path and cache entry. Object keys have plain slashes. Never Authorization/Cookie. Responses:
  header allowlist (no Set-Cookie, no x-amz-*; security headers only with
  `headers.origin_security: pass`); object 403/404 → 404, other object
  errors → 502. `Accept-Encoding` is sent only for requests that pass the
  cache by, on services with compression.
- Fallback/health (`health.go`): request order = healthy endpoints in
  configured order, then down ones as last resort. Connection error,
  timeout (`timeout_seconds`, connect → headers) or 5xx fails over and
  counts a failure. Success counts when the body ended, not at the headers:
  a body the origin breaks off is a failure, a client that leaves neither.
  Cut bodies are counted apart, and only a whole body resets them: HEAD,
  304, empty answers and probes reset the other failures. They do bring a
  down endpoint back (with an active check only probes do, if it cut
  bodies), but one down for cut bodies is then on trial: its next cut body
  takes it down at once, and each relapse doubles the good answers needed,
  up to 8 times `healthy_threshold`, until a whole body arrives. A cache fill also fails over on a broken body and
  when no byte arrives for `timeout_seconds` (at least 10 s); once an
  uncached answer is being streamed, a broken body, or 10 minutes without a
  byte from the origin (slow clients do not count), aborts the client's
  response (connection closed or stream reset). An HTTP/1.1 client may
  close its sending side and still gets the whole body; one that is gone is
  noticed when a write to it fails. `unhealthy_threshold` consecutive failures mark down,
  `healthy_threshold` successes mark up. With `health_check.path`,
  `Proxy.Run` (service `edge.origins`) probes each endpoint every
  `interval_seconds` (2xx/3xx with a whole body healthy); without it a down endpoint gets one
  half-open request per interval. All failed → 502 (504 on timeout) with
  Retry-After, unless a stale entry may be served.
- Cache (`cache.go`, `<data_dir>/edge/cache`, `edge.cache_max_bytes`
  default 10 GiB, LRU to 90%): body `<key>-<rand>.body` + atomic
  `<key>.meta`, written via `tmp/`; open removes temp files, bad metadata
  and orphan bodies, so restarts keep the cache. Key = SHA-256(service ID,
  digest(endpoints, index, key policy), path, normalized query per
  `cache.query` all/ignore/allowlist — empty for object-only services, key
  header values). Only GET 200s stored (404, 410, 301, 308 in memory
  with `cache.negative`); never no-store/private/Set-Cookie/
  Vary outside key headers (`Accept-Encoding` and `Origin` aside)/over `max_object_bytes` (or half the cache).
  TTL: s-maxage > max-age > Expires−Date > `default_ttl_seconds`
  (`override_origin` forces default), capped by `max_ttl_seconds`;
  no-cache = revalidate always. Misses download the full object once
  (single flight per key, detached from the client, 10 min cap), then serve
  from disk with `http.ServeContent` (Range, If-Range, If-None-Match, HEAD).
  Unknown-length bodies over the limit are spilled and streamed uncached.
  Objects that turn out too large or not cacheable (`proxy_large.go`): a
  range request is sent to the origin as the client made it (206, 416 and
  If-Range are the origin's answers), a matching If-None-Match or
  If-Modified-Since answers 304. Too large objects are remembered for 10
  minutes and skip the fill, until purged, seen within the limit or the
  limit changes; not cacheable ones do so for range requests only.
  An answer that may not be stored (200, or a 304 that says so) also removes
  the expired entry and the share's copy, and older copies from peers are
  refused, so stale-if-error never serves it.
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
  request path — no clock dependence. `/dir/` and `/dir/<index_document>`
  are one entry and either purges it (also synced and shared copies).
  Purge paths may be decoded or percent-encoded; `%2F` and `/` count as
  equal. A request that knows of a purge does not join a fill that began
  before it: it starts a new one that later requests share. Lookups drop entries lazily; Run
  sweeps disk on purge-seq change and every 30 s (also entries of services
  no longer delivered). Partitioned edges stop serving at policy TTL.
  Deleting a service deletes its `service_cache`.
- Purge dry run (card PG4): `POST /api/v1/services/{id}/purges?dry_run=1`
  (same request body and permission, `dry_run` 1/true or 0/false, other
  values 400) answers 200 `eridian.cache_purge_preview/v1` and writes
  nothing: `applies` (false for share services and proxies without a cache
  policy, with a warning), `scope` all/paths/prefixes/mixed, sorted
  paths/prefixes, `current_seq`, `next_seq`, `folded` (retained purges the
  purge would fold into the floor), `summary`, `warnings`.
  `publish.PreviewPurge` is the one source: the console purge form
  (Origins: Preview purge -> Confirm purge N, then a link to re-run the
  route test expecting MISS) and the MCP `eridian_delivery_purge` preview
  (`effect` field, impact summary/warnings) both call the dry run.
- Route tests report the edge's `X-Cache` and `Age` (`routing.probeHeaders`).
  The console shows an X-Cache badge on the final response of proxy
  services or "Served from local share copy" for share services, and
  "Send again" (`web/src/delivery/CacheSession.tsx`) repeats the last
  request keeping a browser-session tally (requests, cache hits =
  HIT/STALE, origin fetches = MISS/REVALIDATED/BYPASS, local share serves)
  and the edge -> origin path of the last answer. The lookup step is a dry
  trace, but edge hops are real GET/HEAD requests: they fill the cache and
  reach the origin.
- Zone routing of proxy services (card PG4): `routing.Build` delivers a
  zone of a proxy service as `NodeRoute.proxy=true` (no `share_id`,
  `origin_path` or exclusions; validated) listing every edge whose
  effective spec is a proxy spec of the service (mid-rollout edges still on
  a share spec are left out). Lookups skip resolve, replica index and index
  sync for proxy routes: the key is the request path and every serving,
  healthy edge is eligible (same strategy, health, fail-fast, simulations
  except index staleness); none left = 503 "no edge serving this proxy
  service is available". Edges already accept their `edge_hosts` for proxy
  services. Console: the URL tester shows a plain path field instead of the
  replica file picker for proxy zones. Fixture: `go run ./tools/routefixture
  -publish -proxy` adds a local origin, proxy service `media` and zone
  `media.sfo.route.test` (edge domain `media-cdn.route.test`).
- Not done here: HTTP/2-specific tuning, per-edge origin
  health in heartbeats/console.

## Cache sync (v42, `internal/publish/cachesync.go`)

Push on fill: when an edge fills a cacheable object of a proxy service from
the origin, the service's other edges (other sites first) get the same
object, so their first visitor is a HIT.

- Contract (`api/v1/cachesync.go`, goldens `cache_announce.json`,
  `cache_announce_result.json`): `CachePolicy.sync`
  {`mode` off (default) | push, `max_object_bytes` (0: 64 MiB, capped at
  the policy's `max_object_bytes`; at most that), `min_ttl_seconds` (0:
  60; 1-30 days)}. Only inside a cache policy, so only for proxy services.
  `NodeService.cache_sync_peers` [{`node_id`, `name`, `site_id`,
  `address`}] (at most 64; only with sync push) and the peer messages
  `eridian.cache_announce/v1` / `eridian.cache_announce_result/v1`.
  `CacheCounters` gained `cache_sync_out`, `cache_sync_in`,
  `cache_sync_dropped`, `peer_hits` (omitempty; heartbeat telemetry).
- Controller (`control.readState` -> `publish.CacheSyncCandidates`,
  `buildMode` -> `publish.DecorateCacheSync`): candidates are the nodes a
  syncing service is delivered to that run the agent role (peer
  listener). Each such edge gets the others ordered one per other site
  first, then the rest; the order inside is a hash of both node IDs, so
  edges pick different representatives. Edges without the agent role get
  no peers. `peerLinks` adds cache sync peers in both directions (PD3:
  reversed or no-path links apply like replication). Draft previews warn
  (`publish.CacheSyncWarnings`, field `cache.sync`) per delivering edge
  without the agent role and when fewer than two have it.
- Announcer: `Proxy.fetchAndStore` hashes the body (SHA-256) while it
  stores a 200 answer of a syncing service and, after commit, calls
  `CacheSync.filled`. Never synced: requests with `Authorization`,
  `Set-Cookie`, `Cache-Control` private/no-store, `Vary` beyond key headers
  (Accept-Encoding and Origin aside), size over `sync.max_object_bytes`, less than
  `min_ttl_seconds` freshness left, entries received by sync (no echo).
  Dedupe by key + ETag while the announced copy is fresh (8192 remembered).
  One queue per peer (256, drop-oldest, counted as dropped), one worker per
  peer; revalidations (304) are not announced.
- Peer protocol on the agent peer listener (mutual TLS, node certificates;
  `CacheSync.Routes` joins the `agent.transfer` mux via roles.Build):
  `POST /peer/v1/cache/announce` {service_id, key (the cache key, hex
  SHA-256, also the object name), path, object_path, query, key_headers,
  size, sha256, header (stored headers), etag, last_modified, stored_at,
  expires_at, purge_mark} -> 202 {decision pull|skip, reason}. The caller
  must be in the service's `cache_sync_peers` in the receiver's own
  snapshot and the receiver must serve the service (`Edge.ServiceStatus`),
  else 403/503. The receiver recomputes the key from object_path, query and
  key_headers under its copy of the service (a different spec skips) and
  skips when: sync off, too large, too little freshness, path outside the
  prefix, private/no-store, purged (floor or later purge against
  `purge_mark`), same ETag with expiry >= announced, a newer fresh local
  copy, a fill in flight, or a pull already queued. Pulls: one queue per
  announcer, `GET /peer/v1/cache/objects/{service}/{key}` (same
  authorization on the announcer; fresh, unpurged entries of that service
  only), streamed into the cache's tmp/ through the node transfer cap
  (`snapshot.agent.transfer_cap_mib_per_second`), size and SHA-256
  verified, purges and spec re-checked under the snapshot applied after
  the download, then committed with the announced headers,
  `fresh_till = expires_at` (never extended), mark = purge_mark and
  `synced: true`. Peers are reached like replication: direct at the
  peer_links/`address`, reversed over `transfer.Reverse` connections, none
  = dropped.
- Serving: synced entries answer `X-Cache: HIT` plus `X-Cache-Fill: peer`
  (also on STALE) and count `peer_hits`; a 304 revalidation from the
  origin clears `synced`. Later purges reach synced entries like local
  ones (purge fan-out, serve-time check and sweep).
- Lifecycle: `edge.cache_sync` (agent + edge with `agent.listen`), after
  `edge.origins`. Announcements arriving before it runs are skipped.
- Telemetry and console (card W7): `internal/telemetry` keeps the four
  counters in its node series (appended to `counters`; rows persisted
  before them carry `nc`-less baselines, so the first report after the
  upgrade only sets the baseline). Additive API fields (omitted while
  zero): `cache_sync_out`, `cache_sync_in`, `cache_sync_dropped`,
  `peer_hits` on `NodePoint` (node and fleet history) and `SiteTelemetry`;
  `GET /api/v1/telemetry/services` gained `cache_sync` {`window_seconds`
  (3600), `nodes` [{`node_id`, the four counters, `cache_hits`}]}: per-edge
  sums over the last hour, omitted when no edge reported cache activity.
  The counters are per edge, not per service (one `CacheCounters` per
  heartbeat), so the console's service figures are the sum over the
  service's target edges (`web/src/delivery/cacheSync.ts`), exact while
  those edges sync no other service. Console: the service editor's "Sync
  cached objects to other zones" section (mode, size limit, minimum
  freshness, the saved draft's `cache.sync` preview warnings) and the
  service detail's "Cache sync" card. Fixture: `go run ./tools/routefixture
  -cachesync` (sync on for `media`, edge-only `lax-edge-02`, a loop that
  fills and reads objects).
- Not done here: per-service sync counters, excluding held/maintenance
  edges from peer lists (they answer 503, the announcer counts a drop).

## Cache to share (v43, `internal/publish/sharecache.go`)

A proxy service whose cache policy sets `share` {`share_id`,
`max_object_bytes` (0: min(64 MiB, the policy's)), `max_total_bytes`
(0: 4 GiB, at least `max_object_bytes`, at most 1 TiB)} writes its edges'
fresh origin fills into that share as plain files. The share replicates
them like any other content, so an edge in another site that is a member
of the share serves its first miss from its local copy: `X-Cache: HIT`,
`X-Cache-Fill: share`, no origin request. Contract: `api/v1/cacheshare.go`.

- Controller: the share must exist (`checkRefs`, field
  `cache.share.share_id`). `DecorateCacheShare` gives each delivered proxy
  service `cache_share` {`share_id`, `path` (this node's member folder),
  `write` (the membership's role sends: read_write or send_only)} from the
  node's snapshot shares; absent when the edge is not a member (feature
  off there). Draft previews warn (field `cache.share`) about delivering
  edges that are not members, members without the agent role (the share
  is not replicated there) and receive-only members (read, never write).
- Layout in the member folder: the body at the request path (full path,
  service prefix included), metadata in
  `.eridian-cache/<cache key>.json` (`eridian.cache_share_meta/v1`:
  service, key, path, query, file, status 200, stored headers, etag,
  last_modified, stored_at, expires_at, purge_mark, size, sha256,
  writer_node_id, accessed_at). Mapping (`shareFile`): a path ending in
  `/` gets the index document (or `index.html`); a non-empty key query
  adds `@q-<first 12 hex of its SHA-256>` before the extension (suffix
  when there is none, dotfiles included); key header values add
  `@h-<12 hex>` likewise. Paths with `.`/`..`/empty segments, `.eridian*`
  names, an encoded slash or not portable as share paths
  (`apiv1.ValidatePath`) are not written. Symbolic links on the way are refused for reads and writes.
  Services sharing one share should use distinct path prefixes: equal
  request paths of two services map to one file
  (each key's metadata and the SHA-256 check keep answers correct; the
  file churns).
- Writing: after a fresh origin fill passes `fillShareable` (the filter
  cache sync's announcer uses: 200, no Authorization on the request, no
  Set-Cookie, not private/no-store, Vary only on key headers, within
  `share.max_object_bytes`, at least 60 s of freshness; never entries
  that came from the share or a peer) the edge queues a write (bounded,
  256, oldest dropped and counted). The worker copies the cache body to a
  `.eridian-partial-cache-*` temporary in the target directory (the
  inventory never indexes `.eridian-partial-` names, so nothing is
  replicated mid-write), fsyncs and renames it in, then writes the
  metadata the same way. `.eridian-cache/` itself is ordinary share
  content and replicates.
- Serving: on a miss (inside the per-key fill flight, so never while an
  origin fill for the key runs) the edge reads the metadata, checks key,
  service, query, the path/object relation (as cache sync), the mapped
  file name, the purge mark, size and finally SHA-256 while copying into
  its cache. Fresh: stored with the share's expiry (never extended) and
  `from_share`. Stale: a conditional origin request with the share's
  ETag/Last-Modified; 304 loads the copy with the new expiry and rewrites
  the metadata (writers only), 200 is a normal fill that replaces file and
  metadata. Share content is never served past its expiry without
  revalidation. Entries loaded from the share are not announced by cache
  sync.
- Purges: copies stored below the floor or matched by a later purge are
  ignored at lookup and deleted (also on read-only members); the proxy's
  purge sweep (on purge sequence changes and every 30 s) scans each
  service's metadata and deletes purged files, so deletions replicate and
  late replicated copies from before a purge are removed where they land.
  A copy marked above the edge's own purge sequence (its writer saw a
  newer snapshot) is ignored, never deleted.
- Cap: each edge tracks the files it wrote (`writer_node_id`) per service
  and, over `max_total_bytes`, deletes its least recently accessed ones
  (access = written or loaded by it; `accessed_at` is persisted at most
  hourly), re-checking the metadata so another edge's newer copy is never
  removed. The sweep rebuilds this index from the metadata.
- Telemetry: `CacheCounters` `cache_share_written`, `cache_share_hits`
  (HITs on entries loaded from the share, part of hits),
  `cache_share_dropped` and `cache_share_evicted` (omitempty), stored like
  the v42 counters (appended to the counter series) and exposed on
  `NodePoint`, `SiteTelemetry` and the `cache_sync.nodes` entries of
  `GET /api/v1/telemetry/services`.
- Trust: whoever can write the share folder can place content the edges
  serve for the service (as with share origins). Leftover temporaries in
  content directories after a crash are not swept (only in
  `.eridian-cache/`); the inventory ignores them.

## Domains, certificates and listeners (`internal/certs`)

Contract `api/v1/certificate.go` (goldens `certificate.json`,
`certificate_request.json`, `service_tls.json`). Resource `certificate`
(`crt_…`), `certificate_key` (`<id>.<version>`: chain + AES-256-GCM sealed
PKCS#8 key, key = HKDF of the cluster CA key via `enroll.CA.DeriveKey`,
AAD = record ID), `acme_account` (`default`, sealed key + KID),
`acme_challenge` (ID = token). Keys never appear in API documents or audit
events.

- Sources: `managed` (ACME; HTTP-01 for exact host names, DNS-01 through a DNS
  provider also for wildcards, chosen per domain: "ACME challenges" above) and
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
- Not here: console UI, OCSP stapling. DNS-01 is `internal/acmedns`; lookup
  HTTPS is in "Zone routing and lookups".
- Zone hostnames: a server with both the edge and lookup roles also gets the
  challenges of the zone hostnames it answers (`Delivery.ChallengesForRoutes`),
  and `routing.Colocated` leaves the pending one on the plain HTTP listener to
  the edge; every other request goes to the lookup. Lookup-only servers get
  none: readiness blocks when only they answer the hostname and warns when some
  do. Use DNS-01 there.

## Service revisions and staged rollout (`internal/publish`)

Contract `api/v1/rollout.go` (goldens `service_draft.json`,
`service_rollout.json`, `service_drift.json`, `rollout_plan.json`). Code: `draft.go`,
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
- Which services have a rollout: `GET /api/v1/services` carries
  `rollouts` (service ID → ID of its latest rollout, `Service.RolloutIDs`;
  always an object, additive). A listed service missing from it was never
  rolled out, so `GET /api/v1/services/{id}/rollout` would be 404; the
  console then skips that request (`neverRolledOut` in
  `web/src/delivery/api.ts`) and asks only when the field is absent
  (older controller).
- Rollout dry run (card PG5, `POST /api/v1/drafts/{id}/rollout/preview`,
  `eridian.rollout_request/v1` → `eridian.rollout_plan/v1`, service.read,
  `Cache-Control: no-store`): `PreviewRollout` runs `s.plan` + the same
  `rolloutNodes` helper `StartRollout` uses (`planNodes` + the 5000-node
  cap) in a read transaction, so its `nodes` (plan order, stage, name,
  site, `named` = listed in a stage's `node_ids`) equal the frozen plan
  a start from the same snapshot gets. `stages[]` counts nodes per stage
  and cumulative; `strategy` is normalized. Invalid strategy = 400; a
  draft the start would refuse still gets the plan with `valid: false`
  and `blocked` = the first error. Nothing is written (no If-Match).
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
  `TestRolloutCustomerScope`. `TestPreviewRolloutIsThePlan` checks the
  dry run equals the started plan for the console presets (canary
  10/50/100 with a named canary, two stage 25/100, all at once, custom),
  stores nothing, and reports blocked drafts; `TestRolloutEndToEnd`
  checks the same over HTTP.
- Console (card 29 + PG5, `web/src/delivery/Rollouts.tsx`, `StageLine.tsx`,
  `rolloutPlan.ts`, `rollouts.css`): before the start the strategy form
  offers a plan select (canary 10/50/100, two stage 25/100, all at once,
  custom stages), release select (automatic after bake / manual), tolerated
  failures, optional canary servers per stage, and under a disclosure the
  stage timeout and disconnected policy. Each change (250 ms debounce)
  calls the dry run and draws the edge line cut into stages, a summary
  ("releases revision N to 2, 6 and then 12 of 12 servers"), what happens
  past the tolerance (pause; released servers keep the new revision, the
  others the old) and that rollback writes the previous spec as a new
  revision to every server at once. The live card adds current stage,
  failures used of tolerated, release mode, a "Next:" line (`nextAction`:
  waiting for N to apply / baking, releases in ~Ts / advance to release
  stage k / paused, resume or roll back / completed / rolled back) and the
  same edge line with each server's state (pending, applying, applied,
  failed, disconnected, skipped, as text plus a mark); the per-server
  revision table moved into a "Revisions per server" disclosure. Lines
  show 48 servers per stage, then "+N more". Unit tests
  `web/src/delivery/rolloutPlan.test.ts`.
- Not here: per-service apply results from edges
  (acks are per snapshot); lookup route fields switching per edge
  mid-rollout; an MCP tool for the dry run.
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
service to a zone hostname. A site zone belongs to one site and its lookups
answer; a global zone (contract v44, below) has lookups in any site and covers
every site. For site zones, writes check: service and sites exist, lookups have the lookup role,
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
  third site (site zones; global zones rank all their sites by distance, see
  "Global zones and nearest-site routing"). Strategies: least utilization (bytes/s ÷ capacity), least
  connections (reported in_flight + redirects issued since that report),
  smooth weighted round robin (weight = capacity MiB/s), consistent hash.
  Answer: `307` to the edge URL with
  `Cache-Control: no-store`. No candidate: 503 when any index (even
  expired) lists the file, no index is fresh yet, or a live
  edge — state serving, fresh status serving the service — has an
  unknown/expired index (it may hold the file); else 404. Edges with
  expired health or not serving do not hold back a 404.
- Colocated roles (`routing.Colocated`): on a server that also runs the edge
  role, the edge's HTTP and HTTPS listeners hand requests for the lookup's
  zone hostnames to the lookup, so 80 and 443 serve both.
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
  views up to the policy TTL. Route configuration UI: console Zones.
- Probe pool: probes and index syncs share a worker pool sized
  `probeWorkers(edges + indexes)` = items/4 within [8, 256], resized each
  step, so a lookup covering 500 edges keeps every health fresh at up to
  ~1 s round trip (a fixed 8 expired health at 200 ms). Measurements and
  limits: `docs/fleet-scale.md`.

## Managed zone DNS records (v41, `internal/dnsrecords`)

- Contract `api/v1/zone_dns.go`: `ZoneRoute.dns` (`provider_id`, `ttl`,
  `adopt`, `families` dual|ipv4). Zone writes (`internal/routing`) check
  that the DNS provider exists and its zones cover the hostname and edge
  domain (`invalid_argument`, field `dns.provider_id`). A provider used by
  a zone counts it in `used_by` (+ `used_by_zones`) and cannot be deleted.
- Desired set (controller only): zone hostname -> public addresses of
  the zone's approved lookup nodes (role `zone`); `EdgeHost(edge,
  edge_domain)` -> each approved edge of the site (`edge`) and fallback
  site (`fallback_edge`). Held, draining and maintenance nodes keep their
  record. Addresses: the host of each node's reach record `public`
  addresses (`internal/reach`, role lookup_http / edge_http first, then
  any role); IPv6 -> AAAA unless `families=ipv4`. A name wanted by several
  zones gets the union. No address: state `no_address`, nothing written.
  Servers whose exposure is internal (`apiv1.ResolveExposure`: own or
  group reach record, else site) are left out: their addresses never go
  into public DNS.
- Provider side: `acmedns.Service.AddressRecords` / `SetAddressRecords`
  (whole A/AAAA set replaced; empty deletes) / `Covers` on every provider
  kind: Cloudflare (one record per value, `proxied=false`, comment
  `eridian-managed`), Route 53 (UPSERT/DELETE rrset), Azure DNS (A/AAAA
  record set, metadata `eridian=managed`), Google Cloud DNS (change with
  deletion + addition), RFC 2136 (TSIG update: delete RRset, add values;
  reads by TCP query to the primary). DNS-01 TXT handling is unchanged.
- Ownership: store table `dns_managed_records` (migration 13; zone, name,
  type, provider, role, wanted, found, managed, adopt, state, reason,
  times). Absent -> create (managed). Equal values -> adopted silently.
  Other values -> `conflict` unless the record is managed, the zone has
  `adopt` or the operator adopted it (`POST /zones/{id}/dns/adopt`, audit
  event `zone.dns_record_adopted`). Managed records no longer wanted
  (node gone, family dropped, `dns` cleared, zone deleted) are deleted
  (role `stale`, state `removing`/`error` until gone); unmanaged rows are
  forgotten, records left alone.
- Runs: lifecycle service `zone_dns`; a pass on every control rebuild
  that read a new event-log position (`control.Options.Rebuilt` -> `Kick`;
  skipped when wanted records and ownership are unchanged and no retry is
  due), every `ZoneDNSInterval` (5 min, repairs drift), and on demand
  (`POST /zones/{id}/dns/sync`, adopt; backoff ignored). One pass at a
  time. Provider errors: state `error`, retry per record after 30 s
  doubling up to the interval. Ops inbox alerts per zone (source
  `zone_dns`, condition and key prefix `zone_dns_conflict` /
  `zone_dns_error`, `ops.Service.RaiseAlert` / `ResolveAlert`), resolved
  when the zone is clean. `GET /zones/{id}/dns` (cluster.read) merges the
  desired set with the stored rows, so it answers after a restart; sync
  and adopt need cluster.edit.
- Bounds: TTL changes apply on the next write of a set (equal values are
  not rewritten); records are compared as value sets only.

## DNS domains and nameservers (v48, `internal/dnshost`, `internal/nameserver`, `internal/mcpdns`)

Release 1.3.0. Binding contract: `docs/dns-contract.md` (types in
`api/v1/dns.go`, `api/v1/dns_names.go`, `api/v1/dns_move.go`).

- **Two backends, one resource.** `dns_domain` (`dnsd_`) is `eridian`
  (hosted: records in the controller store, served by Eridian servers acting
  as authoritative nameservers) or `provider` (records stay at Cloudflare,
  Route 53, Azure DNS, Google Cloud DNS or RFC 2136 and are read and written
  live through `internal/acmedns` adapters). Name and backend never change;
  moving is a new domain plus an import.
- **Record sets** keyed by relative name + type; values canonical
  (`NormalizeRecordValue`). Owners `user` (editable), `zone` (managed zone
  records), `acme` (DNS-01), `system` (derived apex SOA/NS and in-domain
  nameserver addresses; never stored). Rules between sets:
  `CheckRecordSets`.
- **One write path.** Every change is a change set: preview (before/after,
  problems, warnings) then apply with `expected_revision` (hosted) and
  optional per-set `version`. Import (zone file or provider zone) and undo
  produce a change set applied the same way. Hosted apply is one store
  transaction: `dns_records`, domain revision + serial
  (`max(prev+1, YYYYMMDD00)`), `dns_zone_content` (the `NameserverZone`
  document and its SHA-256), `dns_history` (1000 entries kept) and the
  audit event; then `control.Service.Notify` rebuilds the nameservers'
  snapshots. Provider apply runs change by change and stops at the first
  failure; no history.
- **Delivery.** Nameserver settings are node settings `nameserver.enabled`,
  `nameserver.public_name`, `nameserver.listen` (default `:53`), resolved
  server → group → cluster → built-in, but never sent in
  `node_settings` (1.2.x nodes refuse unknown keys): the snapshot field
  `nameserver` carries the resolved values and per domain only ID, serial,
  digest and size, and only to servers whose heartbeat reports feature
  `nameserver`. The node fetches each content over its control connection
  (`GET /node/v1/dns/zones/{id}/{sha256}`, works for node-dialed and
  controller-dialed servers), checks the digest, keeps it under
  `<data_dir>/node/dns/` and answers from it after a restart without the
  controller; after SOA `expire` without contact it answers SERVFAIL.
- **Answering** (`internal/nameserver`, every node process): authoritative
  only, never recursive; UDP + TCP; EDNS 1232; truncation; AXFR/IXFR and
  names outside delivered domains REFUSED; minimal ANY; wildcards, CNAME
  chains inside the domain, delegations with glue; ALIAS from the node's own
  data or the system resolver (cached); rate limit 200 answers/s per /24
  (IPv4) or /56 (IPv6). Reports `Heartbeat.nameserver` (features,
  listening, per-domain state and serial, counters, `last_error`).
- **Controller views and checks.** Domain status per assigned server
  (`serving`, `loading`, `stale`, `expired`, `error`, `not_serving`,
  `offline`, `unsupported`); nameserver list with problems (no public name,
  internal exposure, port 53 checks from `internal/dnsports`, "address
  already in use"). Delegation check and move check send DNS queries out
  only (parent without recursion, then each nameserver; `dnshost.Resolver`);
  delegation checks run every 6 h and 10 min after a nameserver change.
  Glue addresses come from the reach role `dns` (else the other roles'
  public host). Alerts (source `dns`): `dns_nameserver_down`,
  `dns_delegation`, `dns_provider_error`, `dns_copy_stale`,
  `dns_nameserver_address`, `dns_nameserver_clash`, `dns_nameserver_record`.
- **Automatic nameserver names** (contract v50, section 22): cluster setting
  `dns.nameserver_domain` names a domain; servers with the nameserver on get
  stored numbers and the names `ns<N>.<domain>`. `internal/nsauto` is the one
  name lookup (`Names.Effective`: the server's own name, else the automatic
  one, never a name typed on another server: `Names.Reserve`) for the snapshot, `dnshost` and `dnsports`. `dnshost.Refresh` assigns
  numbers (`autonames.go`) and derives the addresses in a hosted domain;
  `dnshost.SyncNameRecords` (`autorecords.go`) keeps them at a DNS provider
  with ownership rows in `dns_nameserver_records` (owner `nameserver`) and
  versioned writes (`acmedns.WriteNameserverSet`). Records it does not own
  are a clash until `POST /api/v1/dns/nameservers/{node_id}/take-over`.
  What is about to be written is stored first (migration 18,
  `pending_values`), so a crash after the write loses no ownership.
  Sets adopted because they already matched are marked (migration 17;
  `adopted.go` for hosted domains) and stay when the name is not needed.
  `KickNames` runs it after every rebuild and settings change; it works only
  when names, switches or addresses changed. Changing the setting needs
  `dns.edit` (`clustersettings`, checked in the write transaction) and, when
  it renames a nameserver, `?confirm_nameserver=true` (`rename.go`, in
  `dnshost.Guard`); so does typing a name another server has automatically.
- **Taking a nameserver out of service** (decommission, revoke, drain,
  `nameserver.enabled` resolving to off) is refused while it is assigned to
  a hosted domain unless the request carries `?confirm_nameserver=true`
  (`dnshost.Guard` in front of the API handler; the console asks first).
- **API and permissions.** `/api/v1/dns/...` (contract 8.1 plus
  `POST .../move-check`); `dns.read` (viewers, operators, owners) and
  `dns.edit` (operators, owners); not customer-scopable in v48.
- **MCP** (`internal/mcpdns`, 11 tools, group delivery):
  `eridian_dns_domains`, `eridian_dns_domain_change`, `eridian_dns_records`
  (paged locally), `eridian_dns_changes` (preview → confirmation code →
  apply with the previewed revision; `undo_of` applies an undo),
  `eridian_dns_history`, `eridian_dns_import`, `eridian_dns_zonefile` (in
  parts), `eridian_dns_delegation`, `eridian_dns_delegation_check` (check,
  move_check), `eridian_dns_nameservers`, `eridian_dns_nameserver_change`
  (node settings of one server; sends `confirm_nameserver=true` only after
  the user confirmed). Deletes, replacements, dropping a nameserver and
  taking one out of service need a confirmation code as in the console.
  Record values are returned with an untrusted-data notice. Guide topics
  `dns-hosting`, `dns-editor`, `troubleshoot-dns`; keys
  `node_settings.nameserver.*`.
- **Not supported in 1.3.0** (room left in the types): DNSSEC signing,
  secondaries and zone transfers, location-aware answers, DDoS protection
  beyond the rate limit, PTR/reverse zones and other record types
  (read-only), customer-owned domains. A hosted domain needs at least two
  nameservers with fixed public addresses on port 53; delegating a
  subdomain first is the recommended start.

## Global zones and nearest-site routing (v44, `internal/routing/geo.go`, `internal/geoip`)

IP geolocation by DB-IP (https://db-ip.com), CC BY 4.0.

- Contract: `ZoneRoute.scope` is `site` (default; records before v44 have
  no scope and are read as site, `ZoneRoute.Normalize`) or `global`. A
  global zone has no `site_id` and no `fallback_site_id`; optional
  `site_ids` restricts it, otherwise it covers every site with an eligible
  edge. Its lookups may be in any site. One global zone per service (site
  zones of the same service stay allowed); hostname/prefix uniqueness is
  as before.
- Delivery: `routing.Build` lists the edges of every covered site
  (`MaxRouteEdges` overall) and `NodeRoute.sites` (`RouteSite`: ID, name,
  latitude/longitude from the site override, else the built-in table by
  name) for the edges' and the lookups' sites. `NodeRoute.scope=global`,
  `site_id` empty. Lookups before v44 refuse such snapshots, so upgrade
  lookups before assigning them to a global zone.
- Selection (`Lookup.siteOrder` + `chooseFor`): the lookup locates the
  client address (`GeoLocator`, `geoip.Node`) and orders the route's sites
  by great-circle distance (haversine, km); sites without a location come
  last, ties by ID. Each site is then tried exactly like a site zone's own
  site (delivery active, not maintenance, health, replica index, PD3
  internal-only vs public client, fail fast), and the route's strategy
  picks inside the first site with an eligible edge. Unknown location
  (private address, not in the database, no database loaded): the
  lookup's own site first, then the sites nearest to it. The 307 carries
  `X-Eridian-Site: <site name>`. Simulations apply: `site_unavailable`
  fails the nearest site, combined `down_site_ids` any site.
- Traces: `RouteTrace.geo` (`GeoTrace`): reason `nearest_to_client` or
  `lookup_site` with a detail, client location (source `ip` with
  country/city/lat/long, or `request`), every site with its distance in
  the order tried, the selected site and the database version.
  Candidates of sites after the selected one are listed as
  `fallback_not_needed`. Untraced redirects are counted per site
  (`Lookup.GeoDecisions`, in memory).
- Route tests: `RouteTestRequest.client_ip` (located by the lookup; also
  classifies the client network unless `client_network` is set) or
  `client_location` {latitude, longitude}, signed into the trace token
  (claim `g`). A lookup that returns no `geo` for a global zone is
  reported as not supporting it.
- Database on the controller (`geoip.Controller`, service
  `controller.geoip`): settings `geoip.enabled` (default on),
  `geoip.url_template` (default DB-IP City Lite,
  `https://download.db-ip.com/free/dbip-city-lite-{year}-{month}.mmdb.gz`;
  the previous month is tried when the current one is not published),
  `geoip.refresh_interval` (default 168h). Downloads only while a global
  zone exists, through the standard HTTP proxy environment like the
  controller's other downloads. The file is gunzipped while hashed into
  `<data_dir>/controller/geoip/download-*.tmp`, opened and checked (MMDB,
  City type) and renamed to `<sha256>.mmdb`; a failed or bad download
  keeps the last good copy (the current and previous files are kept). The
  record is resource `geoip/current` (`GeoIPRecord`). Backups do not
  include the file: after a restore it is downloaded again.
- Database on lookups: snapshots of lookups with a global route carry
  only `ClusterSnapshot.geoip` {sha256, size, version}. `geoip.Node`
  (service `lookup.geoip`) fetches `GET /node/v1/geoip/{sha256}` over the
  agent's control transport (node- or controller-dialed, so a private
  controller works), resuming `<sha>.mmdb.part` with Range, verifies size
  and digest, renames, opens and swaps under a lock; the node listener
  serves only the digest the node's current snapshot names. Failures back
  off (30 s doubling to 30 min) and keep the previous database.
- Reader (`internal/geoip/mmdb.go`): a minimal pure-Go MaxMind DB reader
  (record sizes 24/28/32, IPv4 and IPv6 trees, pointers, maps, arrays,
  strings, doubles, floats, unsigned/signed ints) decoding only country
  ISO code, English city name and latitude/longitude. No new module
  dependency (the build stays pure Go). The file is `mmap`ed read-only
  (`MADV_RANDOM`) on unix: about 130 MB of reclaimable page cache, not
  heap, so lookups on 0.5 GiB servers stay within memory; a lookup touches
  a few tree nodes and one record. Non-unix builds read the file into
  memory. A corrupt file fails `Open` or yields "not found", never a panic.
- Status and ops: `GET /api/v1/geoip` (cluster.read, `eridian.geoip_status/v1`:
  state ok/missing/stale/disabled/not_needed, version, digest, size,
  source, build/download/check times, error, age, next check,
  attribution), `POST /api/v1/geoip/refresh` (cluster.edit, 202, runs in
  the background). Alerts (source `geoip`): `geoip_missing` while needed
  and none is held, `geoip_stale` when older than 60 days (build time,
  else download time). MCP `eridian_geoip`, `eridian_geoip_refresh`.
- Managed DNS: a global zone's hostname gets every lookup's public
  address (any site); edge host records cover every edge of its sites.
- Certificates: nothing new. The 1.1.4 colocated handoff (edge listeners
  hand zone hostnames to the node's lookup) is scope-agnostic and covers
  the global hostname on 443.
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
- Combined failure sets (card PG2, `internal/routing/combined.go`):
  `simulate.scenario = "combined"` with `down_site_ids`, `offline_edge_ids`,
  `stale_edge_ids`, `offline_lookup_ids` (explicit, no defaults, `node_ids`
  refused; additive to `route_test_request/v1`). Sites and edges travel as
  version-2 sim claims (`simClaims{v:2, ds:[sites], o, x}`) signed in the
  trace token; the lookup fails every edge of a down site (any site; one
  the route does not consult changes nothing — a lookup tries its own site
  and one fallback only) and echoes `RouteTrace.sim_version`
  (`apiv1.RouteSimVersion` = 2). The controller requires
  `sim_version >= claims.v` (`simHonored`), so a card-29 lookup (simulated
  but no version) gets failed_precondition for combined sets while single
  scenarios keep working on it. Offline lookups are skipped controller-side
  (all down: `lookup_unreachable`, `baseline_node_id` = the skipped lookup).
- Zone resilience panel (`/zones#resilience`, `web/src/delivery/Resilience.tsx`
  + `resilienceModel.ts`): zone site, fallback site and other sites with
  their edges (from a dry baseline trace), site and lookup switches, per-edge
  Up / Offline / Index stale select; "Send request" runs one real route test
  with the combined simulation (served locally / fallback / 503 with the
  307 Location and the one-fallback rule); the failure matrix loops dry
  `trace_only` tests over every single site, single edge (offline) and site
  pairs when the zone shows ≤ 6 sites (3 in flight). Reset clears failures.
- Traced requests are dry: `Lookup.pickEdge` uses `wrrState.peek` and does
  not count a redirect, so tests (and the console's 3 s live candidate
  refresh) never shift production balancing.
- File choices: `GET /api/v1/zones/{id}/files?dir=/prefix/sub/` (cluster.read)
  signs a listing token (`traceClaims.List`); the lookup answers
  `eridian.route_files/v1` from its replica index (`replicaIndex.children`,
  direct children, edge counts, hidden/excluded left out, at most 500).
- Route previews / traffic replay (card PG1, `internal/routing/preview.go`,
  `api/v1/routepreview.go`): `POST /api/v1/zones/{id}/route-preview`
  (cluster.read; customer-scoped callers additionally `CheckCustomer` on the
  zone's service owner) takes `eridian.route_preview_request/v1`
  {`strategy` override | `strategies[]` compare (≤ 4, not both; neither =
  zone strategy), `paths[]` burst (1..100, route-test path rules),
  `drained_node_ids[]` (edges), `lookup_node_id`} and answers
  `eridian.route_preview/v1`: per strategy a run of steps (status, message,
  selected edge, fallback, candidates with reject reasons, `drained`, and for
  eligible ones `metrics` {in_flight, utilization, bytes/capacity, weight,
  wrr_current, hash_score = first 8 bytes of SHA-256(key NUL node) hex}),
  per-edge totals and unrouted count; candidate rows capped at 20000
  (`candidates_truncated`). The controller POSTs the resolved body to one
  lookup with a trace token whose `traceClaims.Preview` is the body's
  SHA-256 (tokens stay < 4 KiB; the body is bound by the signature). The
  lookup replays each path through `answer`/`choose` as a traced request
  with `traceRec.pv` (`previewRun`): drained edges are rejected as
  `draining` (simulated), and `pickTraced` picks on a private `wrrState`
  seeded from the route's live counters plus the redirects this burst
  already issued (least_connections spreads like real traffic). The
  lookup's own `wrr` and `edgeHealth.sent` are never written and no edge is
  contacted (`TestLookupPreview`, `TestPreviewRunPrivate`). Older lookups
  answer the POST normally (405) → failed_precondition. Console: Zones →
  Test URL tab, `web/src/delivery/RoutePreview.tsx` + `routePreview.ts`
  (hot / mixed bursts from the zone's file listing or custom paths, step /
  play / scrub replay, strategy columns with per-edge share bars, drain
  toggles (searchable picker above 8 edges, each change re-runs the
  preview), "Why this edge" table of compared values).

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
  and were not refused (access rules, rate limit, signature)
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
wired in the controller; from 1.4.0 also the budget adapters registered
through the provider registry `api/v1/cloud_providers.go` and
`internal/roles/controller/cloud_<id>.go`: `internal/cloud/{hetzner,
digitalocean,vultr,linode,ovh}` over the shared HTTP client
`internal/cloud/restapi`, contract v49 `docs/budget-clouds-contract.md`).
Budget adapters are Linux only, price in the offer's currency (EUR for
Hetzner Cloud and OVHcloud; USD via the `currency_rates` cloud setting),
mark plan-sized disks (`included_disk_gib`) and included traffic, and use
host key mode `generated` (controller-made first host key, replaced over the
pinned connection before bootstrap revoke) except OVHcloud (Nova console
log). Their mocks (`<id>/<id>mock`) are served by `tools/cloudfixture
-mock-apis` and driven end to end by
`tools/cloudfixture/budget_e2e_test.go`.
wired in the controller). Sizes may carry `os` (license-included price):
estimate refuses an image of another OS. Disks may list billing `tiers`
(`{name, max_gib, monthly_usd_micros}`): the estimate then prices the
smallest tier holding `disk_gib` instead of `disk_gib × per-GiB`.
refuses an image of another OS.
`internal/cloud/fake` is an in-memory provider with failure injection for
tests and fixtures. Nothing contacts a real provider in tests.

```json
"controller": { "cloud": {
  "enroll_timeout": "30m", "concurrency": 4,
  "credentials": [{"name": "aws-prod", "provider": "aws", "file": "/etc/eridian/cloud/aws-prod.json"}]}}
```
- Private controller (card PD2, v37): nothing connects to the controller.
  The worker dials each new server over SSH 22 (Linux) or WinRM 5986
  (Windows) from the controller's egress address (`cloud.egress_addresses`
  or the `cloud.egress_probe_url` probe; unknown = `reason=no_egress`),
  copies a verified package from the controller's package store, installs
  Eridian and enrolls it over its control listener (7405). The managed
  firewall opens SSH/WinRM and 7405 only to the egress CIDRs. A controller
  without installer/reach/control CA refuses with `reason=no_installer`.
  Bring-up per server (`internal/cloud/run.go`): `booting` (wait for the
  public IP) → `connecting` (dial test, host key pin) → `installing` →
  `enrolling` (reach enrollment, `controller_dials` at the public control
  address) → `enrolled`; then advertise role addresses, approve per
  policy, revoke the bootstrap credential and clear first-boot metadata
  where the adapter can (`BootstrapClearer`, GCP). Host key sources:
  `console_output` (fingerprints printed between markers on the serial
  console: AWS `GetConsoleOutput`, GCP `getSerialPortOutput`),
  `generated` (Windows: the controller generates the WinRM certificate and
  pins its DER sha256), `first_use` (Azure, or no console keys before the
  timeout; recorded and shown). A mismatch fails the server permanently
  (`cloud_provision.host_key_mismatch`) and nothing is sent. Guardrail:
  a server not reachable within `cloud.reach_timeout` (default 5m) fails
  fast with the egress address in the reason and is deleted. Bootstrap
  credentials (ed25519 SSH key; Windows password + RSA-2048 cert) live
  0600 under `<controller>/cloud/bootstrap/` until revoked or deleted.
  Packages: the controller downloads each package once into
  `<controller>/cloud/packages/<sha>/` and verifies the sha256 (release
  feed signature for feed packages) before copying it over the
  connection; readiness HEADs each package URL. Approval policy:
  `approval=manual` (default) leaves nodes pending; `approval=auto`
  approves with the fingerprint the install reported. `open_web` (edge
  role) adds 80/443 to everyone.
  `controller.cloud.callback_url` is retired: accepted in old files and
  ignored (`config.Cloud.LegacyCallbackURL`), dropped from stored
  settings (`apiv1.RetiredSettingKeys`).
- Secrets: an account stores only `credential_ref`; the file (adapter's
  format, owner-only on Unix, ≤64 KiB) is read per provider call. Nothing
  secret reaches resources, job payloads, events or the API; the
  one-time bootstrap credential goes only to the instance and the
  controller's bootstrap store.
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
  `max_attempts` default 3) creates the instance with
  `Bootstrap{node name, roles, sources, one-time SSH key or WinRM
  credential}` (no token, callback or package URL) and tags
  `eridian-provision|server|account`, then dials in, installs and enrolls
  it over its control listener. Enrolled nodes are pending with delivery
  held: with `approval=manual` the engine never approves
  (`POST /api/v1/nodes/{id}/approve` with the server fingerprint); with
  `approval=auto` it approves the verified fingerprint, delivery still held.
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
- Readiness and preconditions (v28, card CS1; reworked v37, card PD2):
  `GET /api/v1/cloud-providers` is `CloudProviderPage{items, readiness}`;
  `readiness` (`eridian.cloud_readiness/v1`, `cloud.Service.Readiness`)
  reports `egress` (addresses, source setting/detected/none, last probe),
  `control_port` (7405), package availability per linux amd64/arm64
  deb/rpm and windows amd64 msi, and `checks[]` (`egress`, `installer`,
  `packages`, `firewall`) with status ok/warning/blocking, fix text,
  config/setting key and operator-guide anchor. An unknown egress address
  or missing installer blocks. Nothing asks for an inbound port on the
  controller. Estimate and create share
  `checkPackage`: an image without `CloudOption.eridian` (adapters set it
  for the account's own `eridian-image` images) and no package for its
  OS/arch is `failed_precondition reason=no_package field=image`; nothing
  is queued or launched. An unknown egress address adds
  `estimate.warnings[{code: no_egress}]`. Access checks: `Access.Help` /
  `CloudAccessCheck.help` / `CredentialCheck.help` carry per-item help
  (GCP links disabled APIs); `field` carries the credential data field of
  a failure (adapters build parse errors with `cloud.CredentialError`, Azure
  binds subscription and resource group errors); a missing-permission
  failure's `error` names the account reached and the count, the list is
  only in `missing` (`checkError` still names them for API callers).
- Setup guides (v28): `web/src/cloud/guides/{aws,azure,gcp}.ts` (types in
  `types.ts`) hold steps, full permission names, copy blocks (AWS IAM policy
  JSON + CLI, Azure two custom role JSONs + az script, GCP role YAML +
  gcloud) and notes. Drift: each adapter exports `RequiredPermissions()`
  (GCP also `RequiredServices()`); `internal/cloud` test
  `TestGuidePermissionsFixture` keeps `web/src/cloud/guides/permissions.json`
  equal to them (`-args -update-guides` rewrites it) and `guides.test.ts`
  checks each guide's list, copy blocks and step labels against it. The AWS
  test `TestRequiredPermissionsMatchValidate` ties the list to Validate's
  probes.
- Catalog v2 (v29, card CS6; contract `api/v1/cloud_catalog.go`). The v1
  catalog (`GET …/{id}/catalog`, every region at once) stays for old
  clients; the console, estimates and MCP use: `GET …/{id}/catalog/regions`
  (`eridian.cloud_region_list/v1`: every region the credentials see; opt-in
  regions not enabled `available=false reason=opt_in_required`, regions
  outside the account's `allowed_regions` `reason=not_allowed`),
  `GET …/{id}/catalog/regions/{region}` (`eridian.cloud_region_catalog/v1`:
  disk, `prices` known|loading|unavailable, `facets`, and pages of `sizes`
  (sorted by known monthly price, unknown last), `images` (enabled first;
  account, official, shared) and `networks`; `list=` returns one list;
  filters `q`, `arch`, `os`, `family`, `source`, `gpu`, `vcpu_min|max`,
  `memory_min|max_gib`, `price_max_usd`; `cursor` (offset bound to the
  filters by hash; foreign cursors are `invalid_argument`) and `limit`
  1-500, default 100) and `GET …/regions/{region}/image?ref=`
  (`eridian.cloud_image/v1`, validates a typed AMI/URN/self-link through
  the adapter). Adapters implement `cloud.RegionalProvider` (`Regions`,
  `RegionCatalog` → `RegionOffer` with every size/image/network,
  `RegionPrices`, `ResolveImage`); `cloud.Regional(p)` falls back to
  `Provider.Catalog` for adapters without it (not cached by the engine, so
  v1 adapters behave exactly as before). The engine (`catalog2.go`) caches
  region lists and offers per account+credential ref for
  `catalog_ttl_seconds` and prices per region for `price_ttl_seconds`;
  prices load in a background goroutine (`PriceTimeout`, default 5 min;
  failures retried after 1 min, stale prices stay shown while reloading).
  `CloudSize` gains `type`, `family`, `gpus`, `gpu_model`, `accelerated`,
  `price_state`; `CloudOption` gains `family` (`api/v1.CloudImageFamilies`:
  Ubuntu LTS, Debian 11-13, RHEL 8-10, Rocky/Alma 8-9, SLES/openSUSE 15,
  Amazon Linux 2023, Windows Server 2016-2025 Full+Core), `source`,
  `package_format`, `publisher`, `version`, `disabled`+`reason`+`detail`
  (the engine marks `no_package` / `unsupported`; `packageFor` matches the
  image's package format). Estimate/create price from the v2 region view
  (`selection`): region must be available, size inside `allowed_sizes`
  (`reason=not_allowed`), a known size and disk price is required
  (`unavailable reason=price_loading|price_unavailable`; estimates wait up
  to 20 s for a running price load), typed image references resolve via
  `ResolveImage` (`CloudProvisionRequest.image` may hold `/`, up to 1024
  chars). Cost safety: `CloudEstimate.high_cost` above
  `high_cost_threshold_usd_micros`; create then needs
  `confirm_high_cost=true` (`failed_precondition
  reason=high_cost_unconfirmed field=confirm_high_cost`; not part of the
  idempotency hash). Settings (stored on the controller, console + MCP, no
  file): `GET/PUT /api/v1/cloud-settings` (`eridian.cloud_settings/v1`,
  resource `cloud_settings/main`, defaults $1,000, 600 s, 86400 s) and
  `PUT /api/v1/cloud-accounts/{id}/settings`
  (`eridian.cloud_account_settings/v1`, If-Match; `allowed_regions`,
  `allowed_sizes`, `*` patterns; stored as `CloudAccount.settings`; audit
  `cloud_account.settings_changed`). Fake: `fake.NewRegional(secret, n)`
  (opt-in region, every family, GPU sizes, `PriceGate`); fixture
  `tools/cloudfixture -large-catalog N -price-delay D`. CS2-CS4 implement
  `RegionalProvider` in the AWS/Azure/GCP adapters.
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
- Mock provider APIs (card CS8): `internal/cloud/aws/awsmock`,
  `internal/cloud/azure/azuremock`, `internal/cloud/gcp/gcpmock` are the
  in-process EC2/STS/SSM/Price List, Entra ID/ARM/Retail Prices and
  OAuth/Compute/CRM/Billing mocks (signature/JWT/bearer checks, DryRun,
  idempotency, async operations, injected failures). The adapters' tests
  use them through thin `mock_test.go` shims (`*Server` embedded, fields
  exported: `m.Fail`, `m.Denied`, …); `TestMockMatchesAdapter` in each
  package pins the mock's copies of API facts (versions, scopes, owner
  IDs, public image projects, name rule) to the adapter's. Never imported
  by the shipped binary: only `_test.go` and `tools/` (`go list -deps
  ./cmd/eridian` has no `*mock`, `testing` or `net/http/httptest`).
- `go run ./tools/cloudfixture -mock-apis` registers the real adapters
  (`aws.Options.Endpoint`, Azure `LoginURL/ManagementURL/PricesURL`,
  `gcp.Options.Endpoint`) against those mocks, each on its own 127.0.0.1
  listener, with mock-format credential files (aws-sandbox, aws-legacy
  rotated to a wrong secret, azure-dev, gcp-demo, aws-allowlists). An
  instance boots like the fake Boot: the mock's `OnRun`/`OnDeploy`/
  `OnInsert` hook hands the first-boot script from user data / customData
  / startup script (Linux or Windows form) to the `cloudtest` VM
  simulator and sets the console host keys; the controller then dials the
  simulated server, installs and enrolls it (card PD2). Every provider
  call is appended to
  `<dir>/requests.jsonl` (`seq, time, provider, method, path, action,
  status, query, params|body`; headers never; UserData, customData,
  adminPassword, client_secret, JWT assertion, private keys and any value
  holding a one-time bootstrap credential replaced by `[redacted N bytes]`;
  `TestRequestLogRedacts`). No seed provision; the fake-only console
  credential keywords (`limited`, `unverified`, `connectfail`, `wrong`) do
  not apply; not combinable with `-large-catalog`. Walkthrough evidence
  (desktop + mobile per provider, recorded SG/NSG/firewall requests):
  `docs/evidence/cs8-mock-apis/`.
- First boot (`internal/cloud/bootstrap.go`, shared by adapters, card
  PD2): `LinuxUserData` (cloud-init `#!/bin/sh`) / `WindowsUserData`
  (`<powershell>`) hold no token, callback or package URL. Linux creates
  `eridian-bootstrap` with the one-time public key restricted
  `from="<egress CIDRs>"` plus a sudoers rule, and prints the SSH host key
  fingerprints to the serial console between `HostKeysBegin/End`.
  Windows creates the local admin with the one-time password, imports the
  controller-generated certificate, opens a WinRM HTTPS listener (5986,
  Basic) and a firewall rule scoped to the egress CIDRs. The controller
  then connects, installs (`internal/enroll/remote` `CloudInstaller`,
  same SSH/WinRM drivers as remote enrollment) and revokes the account.

### AWS adapter (`internal/cloud/aws`)

No SDK: SigV4-signed EC2/STS query API, SSM `GetParameters` (JSON 1.1)
and the Price List Query API (`api.pricing.us-east-1`, whatever region is
priced; an SCP denying us-east-1 blocks pricing) over HTTPS; commercial
partition only (no China or GovCloud). Credential file (provider `aws`,
owner-only; `AKIA…` IAM user keys, or `ASIA…` temporary keys with
`session_token`):

```json
{"access_key_id": "AKIA…", "secret_access_key": "…", "session_token": "optional"}
```
An account sees every region its provider offers: AWS asks
`DescribeRegions` (from `us-east-1`, the home region for STS,
DescribeRegions and SSM names; opt-in regions not enabled are listed
unavailable). Region names match `aws.RegionPattern`. Legacy credential
keys — region lists (AWS `regions`, Azure `locations`, GCP `zones`) and
size lists (AWS `instance_types`, Azure `vm_sizes`, GCP `machine_types`)
— are never read: the engine strips both before every adapter call
(`cloud.withoutLegacyLists`, also for the Test connection check), so no
key rotation is needed to widen an account. `MigrateLegacyAllowLists`
(controller start and account connect) copies size lists once into empty
`allowed_sizes` and records both lists in `legacy_allow_lists` (console
Settings note); region lists are recorded, not copied. Controllers before
1.1.1 also copied region lists into `allowed_regions`:
`ReleaseLegacyRegions` (controller start, once per account, recorded as
`legacy_allow_lists.regions_released_at`/`regions_cleared`, audit
`cloud_account.legacy_regions_released`) clears such a copy when it still
equals the credential's list; an `allowed_regions` the account had of its
own (`kept`) or changed since is left alone. The v1 catalog passes the
account's `allowed_sizes` back as the size list when every entry is one
of the migrated names (`cloud.withAccountSizes`), so sizes outside the
adapter's default short list stay listed. New console credentials refuse
non-empty `regions`/`locations`/`zones` and Azure `vm_sizes`, and Azure
option patches refuse non-empty `locations`/`vm_sizes`
(`reason=moved_to_account_settings`; `[]` clears a legacy list). The v1
catalog is filtered by `allowed_sizes` too. The only allow-lists are the
account's `allowed_regions` and `allowed_sizes` (card CS6): console Cloud
account → Settings (searchable catalog pickers, plus `*` patterns) and
MCP `eridian_cloud_account_settings`; they work for every provider and
do not require re-entering the secret.
  step by `TestGuidePermissionsFixture` / `guides.test.ts`):
  `ec2:DescribeRegions`, `DescribeImages`, `DescribeInstanceTypes`,
  `DescribeInstanceTypeOfferings`, `DescribeSubnets`, `DescribeRouteTables`,
  `DescribeSecurityGroups`, `CreateSecurityGroup`,
  `AuthorizeSecurityGroupIngress`, `DescribeInstances`, `RunInstances`,
  `CreateTags`, `TerminateInstances`, `ssm:GetParameters`,
  `pricing:GetProducts`. `sts:GetCallerIdentity` needs no permission.
- Validate: `GetCallerIdentity` (the account ID reached is shown), then
  DryRun probes shaped like Create: the SSM Ubuntu 24.04 AMI and its root
  device, the first real subnet, its VPC's `default` security group,
  `TagSpecifications`, an encrypted gp3 disk; `CreateSecurityGroup` in that
  VPC; `AuthorizeSecurityGroupIngress` on the default group. `DryRunOperation`
  → allowed, `UnauthorizedOperation`/`AccessDenied` → `missing`, anything
  else (`VPCIdNotSpecified` without a default VPC, unknown test IDs,
  throttling) → `unverified` (`CloudAccessCheck.unverified`, v30; does not
  fail the check, never shown as passed). `ec2:CreateTags` is judged as
  tag-on-create: RunInstances with tags allowed → allowed (a policy limiting
  CreateTags to `ec2:CreateAction=RunInstances` passes); denied → retried
  without tags to tell RunInstances from CreateTags. SSM and pricing:
  one real read each. Nothing is created.
- Catalog v2 (`cloud.RegionalProvider`, cached by the engine):
  - Regions: `DescribeRegions AllRegions=true`; `not-opted-in` →
    unavailable `opt_in_required` ("enable it in AWS account settings").
    Names from SSM `/aws/service/global-infrastructure/regions/<id>/longName`,
    else the built-in map, else the ID; geography from the prefix. Each
    enabled region is probed (`DescribeInstanceTypeOfferings`, 5 items);
    an auth error marks it unavailable `restricted` with the region and
    code in the detail (SCP / IAM region condition), the rest stay usable.
  - RegionCatalog: every offered type (`DescribeInstanceTypeOfferings`
    + `DescribeInstanceTypes`, both paginated, no filter; Mac types
    excluded) with vCPU, memory, arch, GPUs/model and accelerator flag
    (GPU, FPGA, Inferentia/Trainium, media); a Linux size
    `<type>@<region>` and, for x86, a license-included Windows size
    `<type>@<region>.windows`. Images: latest of each official family and
    arch — Ubuntu 20.04/22.04/24.04 (Canonical `099720109477`), Debian
    11/12/13 (`136693071363`), Amazon Linux 2023 (`amazon`), Windows Server
    2016/2019/2022/2025 Full and Core (`amazon`) through SSM public
    parameters (`/aws/service/canonical/…`, `/aws/service/debian/…`,
    `/aws/service/ami-amazon-linux-latest/…`, `/aws/service/ami-windows-latest/…`),
    with owner + name-pattern `DescribeImages` for architectures SSM does
    not answer (or when SSM fails); RHEL 8/9/10 (`309956199498`, Hourly2,
    not Access2/BYOS), Rocky 8/9 (`792107900819`), AlmaLinux 8/9
    (`764336703387`), SLES 15 (`013907871322`, BYOS/SAP/ECS/CHOST excluded)
    by owner + name pattern. Each carries family, publisher and package
    format (deb/rpm/msi). Plus the account's own AMIs (`Owner=self`, ≤200;
    tagged `eridian-image` = Eridian preinstalled) and AMIs shared with it
    (`ExecutableBy=self`, not public, ≤200). Subnets: name · public|private
    · VPC · AZ · CIDR, from the route table's IPv4 default route (igw →
    public; NAT/TGW/instance/VGW → private with egress; none → private,
    `reason: no_egress`, estimate warning `network_no_egress`), detail with
    `mapPublicIpOnLaunch`; unreadable route tables → labelled by
    `mapPublicIpOnLaunch`. Disk gp3 16–16384 GiB.
  - RegionPrices: `GetProducts` filtered `regionCode`, Compute Instance,
    `operatingSystem` Linux/Windows, `operation` RunInstances /
    RunInstances:0002, `tenancy` Shared, `capacitystatus` Used,
    `preInstalledSw` NA, OnDemand (100 per page, ≤200 pages), plus gp3
    GB-Mo; × 730 h rounded up. Loaded in the background by the engine,
    cached `price_ttl` (24 h).
  - ResolveImage: typed `ami-…` validated by `DescribeImages` (unknown,
    not available or not x86_64/arm64 → `invalid_argument` field
    `image`); Marketplace product codes → detail "needs a subscription".
- v1 `Catalog` (legacy one-shot endpoint, cached 10 min / prices 24 h):
  built from the v2 calls over every available region, sizes limited to
  `instance_types` (default `aws.DefaultInstanceTypes`) with a known price,
  restricted regions skipped, gp3 at the highest region's price.
- Create: `DescribeImages` (root device, minimum size, OS must match the
  size), `DescribeSubnets` + route tables (VPC, public/private), the
  managed security groups, then `RunInstances` with `ClientToken` = engine
  token, `NetworkInterface.1` (subnet, groups, `AssociatePublicIpAddress`
  true on public / false on private subnets, subnet default when routing
  is unknown, deleted with the instance), gp3 encrypted root
  `DeleteOnTermination`, IMDSv2 required, user data, tags `Name`,
  `eridian-token`, `eridian-provision|server|account` on instance and
  volume. `IdempotentParameterMismatch` returns the instance the token
  already launched; `OptInRequired` on a Marketplace AMI → `invalid_argument`
  "subscribe in AWS Marketplace".
- Managed security groups: `eridian-nodes-agent` (TCP 7401),
  `eridian-nodes-lookup` (7402), `eridian-nodes-edge` (7403) per VPC, open
  to `0.0.0.0/0` and `::/0`, attached by the server's roles (none → agent).
  Found by VPC + name, created on first use (tagged `eridian-managed`,
  `eridian-role`; untagged when CreateTags is limited to RunInstances),
  port rule added only when the group has no rule for the port (an
  operator-narrowed source is kept); `InvalidGroup.Duplicate` /
  `InvalidPermission.Duplicate` from concurrent launches are reused.
  Never deleted (Delete terminates the instance only); groups Eridian did
  not create are never touched.
- Find: `DescribeInstances` filter `client-token` (terminated ignored).
  Get: state pending/running; shutting-down/terminated/stopping/stopped →
  terminated, or failed when the state reason is `Server.*`/`Client.*`
  (not user shutdown); not found within 5 min of launch → pending
  (eventual consistency). Delete: `TerminateInstances`, not found = done.
- Errors: throttling/5xx/network retried in-call (4 attempts, jittered
  backoff from 300 ms; all retried calls idempotent); a denied action →
  permanent `permission_denied` naming it (detail `action`, e.g.
  `ec2:CreateSecurityGroup`; AWS's encoded message dropped); catalog and
  price errors name the region (detail `region`); other auth codes →
  permanent `permission_denied`; quota codes → `resource_exhausted`;
  parameter/AMI/subnet codes → `invalid_argument`; unknown → `unavailable`
  for the engine's job retries.
- KMS: with a customer-managed default EBS key the key policy must allow
  the IAM user (CreateGrant, Decrypt, GenerateDataKeyWithoutPlaintext,
  ReEncrypt, DescribeKey), else instances stop at launch (guide note).
- Tests: `internal/cloud/aws` runs against an in-process mock of
  EC2/STS/SSM/Pricing that verifies signatures (plus the AWS SigV4
  `get-vanilla` vector), paginates, honours DryRun, models opt-in and
  SCP-restricted regions, accounts without a default VPC, 850+ instance
  types, every image family, own/shared/Marketplace AMIs, route tables and
  security groups, slow and denied pricing, throttling, lost responses and
  eventual consistency, and drives the engine end to end; nothing reaches
  AWS.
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
 "disk_sku": "Premium_LRS|StandardSSD_LRS|Standard_LRS", "public_ip": true, "ssh_public_key": "optional"}
```
(Legacy `locations` and `vm_sizes` keys are ignored; see the AWS section.)
- Console (CS3 gap): Add cloud account / Rotate credentials (Azure) has a
  "Server options" group: VM size allow-list (validated names, max 256),
  OS disk type select (Premium SSD default, Standard SSD, Standard HDD)
  and a public IPv4 switch; defaults are omitted from the stored data.
  `apiv1.CloudAzureSecret` validates them (`data.vm_sizes|disk_sku`).
  Standard HDD is priced from the "Standard HDD Managed Disks" S tiers.
- Server options without the secret (contract v32): `GET|PATCH
  /api/v1/credentials/{id}/options` (`eridian.credential_options/v1`,
  `eridian.credential_options_update/v1`; If-Match; kind read/edit grant;
  no re-authentication and API credentials allowed, since nothing secret
  passes). `secrets.Kind.Options/MergeOptions/OptionsChanged`; cloud.azure
  returns `apiv1.CloudAzureOptions` (defaults resolved, identity fields
  read-only) and merges `apiv1.CloudAzureOptionsPatch` (strict decode:
  client secret, tenant, client, subscription, resource group refused;
  `disk_sku`, `public_ip`, `ssh_public_key` accepted; `locations` and
  `vm_sizes` only as `[]` to clear a legacy list, anything else refused
  pointing at the account's allowed_regions / allowed_sizes), re-validates, re-seals in place (restored if the metadata
  write fails), bumps the entry revision with `options_updated_at` and a
  "credential options updated" event listing the changed names. The cloud
  hook drops catalog/price caches of every account using the credential
  (`InvalidateCatalog`; rotation now does too) and appends
  `cloud_account.options_changed`. Console: account card "Server options"
  (read-only; Locations reads "every location, limited by account
  Settings (allowed regions)") + "Edit options" (disk select, public IPv4
  switch, SSH key; a legacy location or VM size list is shown as ignored
  and cleared on save). MCP: `eridian_cloud_account_options` (show; with
  fields preview + confirm). Known gap: while an allow-list is set the
  catalog lists only allowed sizes, so further sizes are added by name.
- Selection: `subscription_id` may be omitted when the principal sees
  exactly one enabled subscription (else `failed_precondition` listing
  them); `resource_group` must exist and holds every server resource.
  Account = subscription (`provider_account`).
- Validate: sign-in (a rejected secret names the client secret's Value,
  not its Secret ID), subscription, resource group, then
  `Microsoft.Authorization/permissions` on the resource group
  (deployments, VMs, extensions, disks, NICs, network security groups,
  public IPs) and the subscription (locations, skus, managed/gallery images,
  marketplace publishers/offers/skus/versions, operation polls,
  MarketplaceOrdering agreements read, vnets read, `subnets/join/action`);
  not granted → `missing`. The full list is `azure.RequiredPermissions()`
  (guide fixture `web/src/cloud/guides/permissions.json`); a test checks
  every ARM action the mock sees is in it, and another checks the built-in
  role alternative from the guide against it. (Engine calls never carry a
  location list; adapter-direct callers' listed locations must exist,
  error bound to `data.locations`.) No virtual network with a usable
  subnet in an allowed location → `missing` "a usable subnet" with the
  `az network vnet create` hint; otherwise `subnets/join/action` must be
  granted on the subscription or on one of the vnets' resource groups (a
  vnet in another resource group works). Tenant domains are lowercased
  first. Nothing is created.
- Catalog v2 (card CS3, `RegionalProvider`; the engine caches per
  account): `Regions` = every physical location of the subscription with
  the API's display name and geography; locations outside the account's
  `allowed_regions` → `not_allowed` (engine filter); available locations without a usable subnet carry reason
  `no_network` and the how-to (the console preselects one with a subnet).
  Nothing is fetched per location until one is opened, so there is no
  catalog-wide timeout. `RegionCatalog(location)` = every
  `Microsoft.Compute/skus` VM size of the location (all pages; vCPU,
  memory, arch, GPUs, accelerated networking, Hyper-V generations), Linux
  plus x64 Windows entries; `NotAvailableForSubscription`/location or zone
  restrictions → disabled `unavailable` with the reason; non-Premium-IO
  points to Cloud > Accounts > Server options > Edit options). `vm_sizes` is only an
  optional allow-list (`DefaultVMSizes` limits only the legacy v1 catalog;
  the allow-list is set under Server options or in the credential form). Images = latest version of
  the allow-list is set in the console credential form). Images = latest version of
  every SKU listed through publishers/offers/skus/versions for Canonical
  (Ubuntu LTS), Debian, RedHat, resf (Rocky), almalinux, SUSE and
  MicrosoftWindowsServer 2016–2025 Datacenter/Core/Azure Edition, Gen1/Gen2
  and arm64, tagged family/package format (deb/rpm/msi); plus the
  subscription's managed images and Azure Compute Gallery images (latest
  version replicated to the location); typed URNs/resource IDs via
  `ResolveImage`. Marketplace plan images whose terms the subscription has
  not accepted (MarketplaceOrdering `agreements/current`) are disabled
  `terms_required` with the `az vm image terms accept` command; Eridian
  never accepts terms itself. `RegionPrices` = Retail Prices for the
  location (paginated, run by the engine in the background, cached 24 h).
  The v1 `Catalog` (single response, `DefaultVMSizes`) stays for old
  callers.
- Create: one incremental ARM template deployment per server in the
  resource group, named `mrd-<token>` (VM too; NIC `-nic`, IP `-ip`, NSG
  `-nsg`, disk `-osdisk`): Standard static IP → network security group
  with inbound TCP allow rules for the server's roles only (7401 peer,
  7402 lookup, 7403 edge; agent when no roles) → NIC on the subnet with the
  NSG → VM (image checked: OS must match size, disk ≥ image size;
  marketplace plan images get the `plan` block; osDisk/NIC `deleteOption:
  Delete`, admin `eridianadmin`, Linux SSH key only (throwaway unless
  `ssh_public_key`), Windows random password never stored) → Windows
  `CustomScriptExtension` that runs and deletes
  `C:\AzureData\CustomData.bin`. Before deploying, `subnets/join/action`
  is checked on the chosen network's resource group. Custom data
  (`LinuxUserData` / `WindowsScript`) and the password are `secureString`
  parameters. Tags `eridian-token`, `eridian-provision|server|account` on
  the deployment and every resource. Returns pending at once; a
  running/succeeded deployment for the token is returned as is (lost
  answers → `DeploymentActive` = success); a failed one is rolled back
  (resources incl. the NSG deleted) and redeployed; a synchronous rejection
  (template/quota preflight) rolls back leftovers.
- Find/Get: deployment running → pending, failed/canceled → failed (code
  logged), succeeded → VM state (PowerState running → running with public
  or private address; stopped/deallocated/deleting → terminated; VM gone →
  terminated, nothing left → nil). Delete: cancel a running deployment and
  wait for it to stop, then delete VM, NIC, IP, NSG, OS disk and the
  deployment record, waiting on each `Azure-AsyncOperation`/`Location`;
  missing = done.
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
  behind (tagged `eridian-provision`). No availability zones or spot.
  Windows Server images only on amd64. Marketplace terms are never
  accepted by Eridian (operator runs the shown `az` command).
- Tests: `internal/cloud/azure` runs against an in-process mock of Entra ID,
  ARM (deployments and deletes as asynchronous operations, NSGs, skus with
  restrictions and 700+ paged SKUs, every publisher's offers/skus/versions,
  managed and gallery images, marketplace agreements, vnets in other
  resource groups and none at all) and Retail Prices that injects
  throttling, lost answers, expired tokens, failed and rejected deployments
  and denied permissions, records every ARM action called, and drives the
  engine end to end; nothing reaches Azure.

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
 "project": "optional override", "no_external_ip": false}
```
(Legacy `zones` and `machine_types` keys are ignored; see the AWS section.)
- Validate (card CS4): token, then three probes that always all run, so
  every problem is reported in one pass: `testIamPermissions` on the
  project for every `gcp.RequiredPermissions()` entry (full names in
  `web/src/cloud/guides/permissions.json`), `projects.get` (Compute) and one
  Billing Catalog page. Disabled API → `missing` `service:<api>` with help
  text carrying the console link and `gcloud services enable <api>
  --project <p>` (for the key's own project too when `project` overrides
  it); Resource Manager disabled + Compute 403 → `compute.projects.get`
  missing; `BILLING_DISABLED` → `billing:<project>` with the
  `gcloud billing projects link` command. (Adapter-direct callers' listed
  `zones` are checked against `zones.list` → `failed_precondition` bound
  to `data.zones`; engine calls never carry a list.) Account =
  project ID. Nothing is created.
- Catalog v2 (`RegionalProvider`, card CS4): regions are every zone of the
  project (`zones.list`; zones outside `allowed_regions` → `not_allowed`), named
  geography from the prefix, DOWN/deprecated zones listed unavailable
  (`restricted`). A zone's offer lists every machine type of the zone
  (`zones/<z>/machineTypes`, paginated; deprecated types skipped;
  `machine_types` is an optional allow-list, no default limit): arch from
  the API `architecture` field (no family guess), shared-core flag,
  accelerators (`gpus`, `gpu_model`, `accelerated`), readable names
  (`n2-standard-4 · N2 general purpose · 4 vCPU · 16 GiB`), Linux plus
  Windows for dedicated-core x86 types. Hyperdisk-only families (C4, C4A,
  C4D, N4, N4A, N4D, X4, M4, A4, A4X, H4D, `*-metal`) are listed disabled
  (`unavailable`) because Eridian boots from pd-balanced. Images: the
  latest non-deprecated image of every family in `ubuntu-os-cloud`
  (LTS only), `ubuntu-os-pro-cloud` (Pro LTS), `debian-cloud`,
  `rhel-cloud`, `rocky-linux-cloud`, `almalinux-cloud`, `suse-cloud`,
  `opensuse-cloud` and `windows-cloud` (Server 2016/2019/2022/2025, Core
  included), all arches, tagged with the curated family, `source`
  official, publisher, version (creation date) and `package_format`
  (deb/rpm by project, msi for Windows); plus up to 500 of the project's
  own current images (`source` account, format from licenses or name,
  `eridian` when labelled `eridian-image`). Public images are listed once
  per credential per catalog TTL (global, shared by every zone). Networks:
  the region's subnetworks. Prices load separately (`RegionPrices`): the
  Billing Catalog SKU list is downloaded once per credential, cached 24 h,
  concurrent loads share one download; every family is priced (core + RAM
  + GPUs × per-GPU SKU "Nvidia <model> GPU running in …", C2 "Compute
  optimized" and M1 "Memory-optimized" aliases); a type with any
  component unpriced is left out (price `unavailable`). `ResolveImage`
  accepts `<project>:<image>`, `projects/P/global/images/N`,
  `projects/P/global/images/family/F`, self-links
  (`https://www.googleapis.com/compute/v1/…`,
  `https://compute.googleapis.com/compute/v1/…`) and
  `global/images/[family/]X` in the account's project, validated with
  `images.get` / `images.getFromFamily`; unknown, unshared or
  only-deprecated families → `invalid_argument` on `image`.
- Catalog v1 (`GET …/catalog`, kept for v1 clients; cached 10 min per credential, prices 24 h): catalog "regions"
  are every UP zone of the project, named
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
- Create: image resolved (`<project>:<image>` or any typed reference
  above; OS must match size, disk ≥ image size), then the managed
  firewall (below), then
  `instances.insert` named from the token (`cprv_<id>-<n>[-g<gen>]` →
  `cprv-<id>-<n>[-g<gen>]`; names are unique per zone, so a retry or lost
  answer gets `alreadyExists` and the existing instance is returned when
  its `eridian-token` label matches, else permanent
  `failed_precondition`). Boot disk pd-balanced `autoDelete`, subnetwork
  with ephemeral external IP unless `no_external_ip` (the controller then
  must route to the subnetwork, e.g. VPN/Interconnect, since it dials the VM), no service account, network
  tags `eridian-node` plus `eridian-agent|eridian-lookup|eridian-edge`
  per role, labels `eridian-token|provision|server|account|name` on
  instance and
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
- Managed inbound firewall (card CS4): before the insert, the
  subnetwork's network is read (`subnetworks.get`) and, for each role the
  server runs, the rule `eridian-peer-<network>` (tcp 7401, target tag
  `eridian-agent`), `eridian-lookup-<network>` (tcp 7402,
  `eridian-lookup`) or `eridian-edge-<network>` (tcp 7403, `eridian-edge`)
  is looked up by name (`firewalls.get`) and created when missing
  (`firewalls.insert`: INGRESS, priority 1000, source 0.0.0.0/0,
  description "Managed by Eridian…"; needs `compute.firewalls.create` and
  `compute.networks.updatePolicy`). Names longer than 63 characters are
  shortened with a hash. Existing rules (ours or a same-named one) are
  reused untouched; Eridian never updates or deletes a firewall rule, so
  operator rules (80/443 forwarding, narrower sources) stay as they are.
  A concurrent create (`alreadyExists`) counts as present; a denied create
  fails the server before any instance exists. Results are remembered for
  the catalog TTL so a batch checks each rule once. Shared VPC networks
  (network in another project) are skipped: the host project's admins own
  that firewall. `compute.firewalls.list` is not needed (lookup by name).
- Limits: SKU matching relies on Google's description wording (checked
  against fixtures, not the live catalog); a family or GPU model without a
  matching SKU stays unpriced. Hyperdisk-only families are listed but not
  provisionable; no Spot, sole-tenant, TPU pricing or OS Login. The
  startup script (with the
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

## Runtime settings (`internal/clustersettings`, contract v31)

Rule "no file-only configuration" (card ST1; ST2-ST4 add keys): every
setting is managed through the console, the API and MCP. Contract
`api/v1/cluster_settings.go`.

- Catalog `apiv1.ClusterSettingKeys()` (`GET /api/v1/settings/catalog`,
  `eridian.settings_catalog/v1`): per key type (int, bool, string, enum,
  url, cidr_list, secret_ref), bounds, default, section, scope (`cluster`
  or `node`), consumer (`controller` or `nodes`) and the configuration-file
  key that seeds it. Adding a key = one catalog entry + `FileSeed` mapping +
  the consumer reading `Service.Value`.
- One versioned document per scope: resource `settings`, ID `cluster`,
  `{current, history <= 20, imported}`; values by key, canonicalized
  (`SettingKey.CheckValue`); absent keys use the default. Endpoints:
  `GET /api/v1/settings/cluster` (cluster.read, ETag; view with effective
  value + source per key, history, per-node delivery),
  `POST .../validate` (writes nothing), `PUT` (cluster.edit, If-Match;
  replaces every value; identical values refused), `POST .../rollback`
  (If-Match; 0 = defaults; stored as a new revision). Node-scope keys
  (per group/server) stay on the agent settings resolver
  (`api/v1/agent_settings.go`: server override → group → file seed) and
  are listed in the catalog for the console; they are refused in the
  cluster document.
- Nil until first write: no document exists until an operator change or a
  file import, so `ClusterSnapshot.settings` (`NodeClusterSettings`:
  revision + node-consumed values) is absent and snapshot hashes do not
  change on upgrade. Delivery: `control.Options.Settings =
  clustersettings.Read`; acks via `snapRevs.settings` /
  `control.Service.SettingsAcks` (shared `revAcks` with transport).
- Upgrade import: `Service.Run` (lifecycle, after `controller.store`)
  imports `FileSeed(cfg)` once per key: keys never imported before are
  recorded in `imported`, non-default values not already set are written as
  one revision by actor `system:import` (`updated_by` `system:import`,
  audited). Idempotent; with no non-default file values nothing is written.
  Afterwards file keys are seeds only: the view marks `file_shadowed`, the
  guide key has `overridden_by: settings.<key>` and `eridian_config_check`
  notes "seed only". File values are never deleted (downgrade fallback).
- Live consumers: `Service.Value(key)` / typed getters (`OriginNetworks`),
  `OnChange(fn)` after load and every write. Sample key wired end to end:
  `origins.allow_networks` (file `controller.allow_origin_networks`) →
  `publish.Options.OriginNetworks` (checked on each service write; no
  restart).
- Secrets: documents hold `scred_` IDs only (`secret_ref` keys, existence
  and kind checked in the write transaction). `RegisterKinds` adds
  `smtp.password`, `remote.ssh_key`, `remote.ssh_password`,
  `remote.winrm_basic`, `origin.s3` to `internal/secrets` (field shapes in
  `secrets.go`; delete refused while a value names the entry).
- MCP (`internal/mcpfleet/settings.go`): `eridian_settings_get`,
  `eridian_settings_validate`, `eridian_settings_set` (values merge into the
  current document, null resets; preview → confirmation → apply, bound to
  the previewed revision). Guide topic `runtime-settings`.
- Console `web/src/settings` (`/settings/<section>`, cluster.read): one page
  per section, listed under Settings in the main rail in five groups
  (Controller, Delivery, Servers, Provisioning, Audit; `settings/layout.ts`,
  unknown catalog sections land in "Other"). `/settings` and the old
  one-page anchors (`/settings#smtp`, the listen confirm URL
  `/settings#listen`) redirect to the section page. Long sections split into
  cards by a web-side key map; unmapped keys go to the first card. A
  section save sends the latest cluster document with only that section's
  keys changed (the document is re-read before validation; If-Match on the
  validated revision). Sticky save bar; leaving with unsaved edits asks
  Stay / Discard / Review and save (router leave guard + beforeunload).
  Per key source badge (Default / File seed / Cluster / Group / Server),
  shadowed-file notice, Override / Use default, review dialog (warnings
  need acknowledging); Rollout status and History pages; node-scope
  sections (Edge, Logging & shutdown, Listeners) edit their own keys in the
  cluster and group node-defaults editors (`NodeSettingsPanel sections`).
- Not in ST1 (follow-ups): nodes reporting local file values in heartbeats
  and the controller creating server overrides where they differ; renaming
  the delivered agent settings type to node settings; keys beyond the
  sample (ST2-ST4; ST2 also migrates the cloud callback_url/packages).
## Node settings (card ST3, contract v33)

Per-node configuration-file settings managed on the controller. Contract
`api/v1/node_settings.go`; catalog `apiv1.NodeSettingKeys()` (part of
`ClusterSettingKeys`, scope `node`).

- Keys: the card 42b typed knobs (`agent.transfer_cap_mib_per_second`,
  `agent.report_interval_seconds`, `agent.scan_interval_minutes`) plus,
  in `AgentSettings.values`: `agent.transfer.concurrency`,
  `agent.transfer.min_free_bytes`, `agent.advertise`,
  `edge.capacity_bytes_per_second`, `edge.cache_max_bytes`,
  `edge.public_https_port`, `edge.allow_origin_networks`, `log.level`,
  `log.format`, `shutdown_timeout_seconds`.
- Records: resource `agent_settings` — one per group, one per node, and
  the cluster default record ID `cluster` (`apiv1.NodeDefaultsID`;
  `GET/PUT /api/v1/settings/node`, `POST .../validate`, view
  `eridian.node_defaults/v1`). Resolution (`apiv1.ResolveNode`), per key:
  server → defaults group → cluster default → the node's file → built-in.
  Node view `eridian.node_agent_settings/v1` adds `cluster`, `values`,
  `value_sources`, `file` (reported file values, shadowed keys, local
  certificate files in use, legacy roots, file credential names).
- Delivery: `ClusterSnapshot.node_settings {values}` (keys some record
  sets; absent while none), approved nodes only. Acks: hash per snapshot
  revision (`snapRevs.values`, `AgentAck.DesiredValues/AppliedValues`);
  state `applied` needs both typed knobs and values acknowledged.
- Live apply (`internal/nodesettings.Applier`, service `node.settings`,
  last in `roles.Build`): log level/format (`internal/logx` switch; derived
  loggers follow), shutdown timeout (`lifecycle.Group.Timeout`), advertise
  (`control.Agent.SetPeerAddress` + nudge), edge cache size
  (`Proxy.SetCacheMax`: resize + immediate LRU eviction), origin networks
  (`Proxy.SetAllow`: new origin transport, idle connections closed),
  public HTTPS port (`Edge.SetPublicHTTPSPort`: redirects and Alt-Svc),
  capacity (`routing.EdgeServer.SetCapacity`); replicator applies
  concurrency (over transport settings and the file) and min free bytes
  each poll (`Replicator.applyNode`). Unset keys return to the file value.
- File values are seeds: nodes send `Heartbeat.config`
  (`nodesettings.Report`: non-default file values by catalog key, legacy
  `agent.roots`, local certificate file count/names, origin credential
  names). On change the controller (`controller.ConfigImporter`) runs
  `agentsettings.Service.Import`: each key once (recorded in
  `AgentSettings.imported`), written to the node's record only when it
  differs from what the node would otherwise resolve to (actor
  `system:import`). Later file edits show as shadowed and are never
  re-imported.
- Legacy `agent.roots[]` (deprecated): imported once as `send_only` share
  memberships (actor `system:import`; existing memberships and missing
  shares left alone). On the node a membership of the same share and folder
  takes the static root over (`shares.Node`), so no restart is needed.
- `edge.certificates[]` / `lookup.certificates[]` stay as emergency
  fallback; the console shows a warning on the server when files are in use.
- Console: server detail "Node settings" panel (values in use with source,
  file seed notes, override form), group panel in Sites and groups and in
  Settings, cluster defaults in Settings → Agents. MCP: `eridian_settings_*`
  documents `node_defaults`, `group`, `server` (card ST4).


## Settings integration and upgrade drill (card ST6)

- Package drill `scripts/test-packages/systemd/host-settings.sh` (suite
  `settings` of `run.sh`, amd64; API checks by `tools/settingsdrill`, a
  static helper mounted at `/d`): install a release before runtime settings
  (1.0.1) with a fully populated `eridian.json` (cloud, smtp, acme, mcp,
  remote_enroll, edge, agent, origin credentials, log, shutdown; aux files
  under `/etc/eridian/drill`), single-host setup, backup, upgrade. Checks:
  cluster document revision 1 by `system:import` with every file key
  (`file_value` == effective, not shadowed), the server override imports
  every node key once and applies it, listen document == file, file
  credentials (smtp password, ssh key, cloud) and the edge file credential
  listed for import, remote MCP still on, file untouched. Console changes
  (cluster `smtp.timeout`, server `log.level`) flag the file values
  shadowed and survive a restart. Downgrade: the older package alone
  refuses the newer database (`schema version ... newer than this build
  supports`); restoring the pre-upgrade backup plus the older package serve
  from the file. Node side: 1.0.1 also refuses the agent's `transfer.db`
  (schema 6 > 3, PG3/PG7); it is outside the controller backup. Before
  migrating, the agent writes `transfer.db.pre-upgrade-v<old>` (VACUUM INTO,
  0600; a failed copy aborts the migration); the drill checks the copy after
  the upgrade and restores it per docs/backup-upgrade-recovery.md (Node
  rollback), then checks 1.0.1's agent opens it. `eridian upgrade check`
  reports the state schema and copies (NodeUpgrade.transfer_state_*). Roll
  forward imports again. A file value equal to the built-in default is
  recorded in `imported` but not stored (effective value unchanged).
- Run: `ERIDIAN_SETTINGS_DRILL=<static settingsdrill> SUITES=settings
  V1_VERSION=1.0.1 V2_VERSION=<rc> run.sh <1.0.1 pkgdir> <rc pkgdir> all amd64`.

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
Golden files in `api/v1/testdata/` pin encodings. The current contract is
**v51** (site delivery mode, `docs/site-mode-contract.md`; v50 was
automatic nameserver names, `docs/dns-contract.md` section 22; v49 budget
clouds, v48 the DNS editor and nameservers, v47 edge features);
`api/v1/testdata/v46` is the decoder of release 1.1.14,
`api/v1/testdata/v47` of release 1.2.1, `api/v1/testdata/v49` of release
1.4.3 and `api/v1/testdata/v50` of release 1.5.0 (the last three generated
by `tools/apicopy`), which tests use as old nodes, controllers and clients.

v51 adds `delivery` (`ServiceDelivery`: `mode`, `max_body_bytes`, `dns`) to
`service`, `service_request` and `cluster_snapshot.services[]`, endpoint flag
`host_from_client`, edge feature name `site_delivery` (in `requires`),
`eridian.service_dns_status/v1`, record owner `service`, zone DNS role
`site` and state `kept`, and store migration 19 `site_delivery`.
v48 adds `eridian.dns_domain/v1` and its request, record list, change set,
preview, result, history entry, import request, delegation, domain status,
nameserver list and `eridian.nameserver_zone/v1` (types in `api/v1/dns.go`,
name and value helpers in `api/v1/dns_names.go`), `Heartbeat.nameserver`,
`ClusterSnapshot.nameserver`, DNS provider kind `eridian` (behind
`DNSEridianBuilt`), reach role `dns`, and store migration 15 `dns_hosted`.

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
| (service fields, v47) | `EdgeFeatures`: `Compression`, `HeaderRules`, `CORS`, `SignedURLs`, `AccessRules`, `RateLimit`, `PathRule`, `AccessLog`; `NegativeCache` | optional on `service`, `service_request`, `cluster_snapshot.services[]`: `compression`, `headers`, `cors`, `signed_urls`, `access`, `rate_limit`, `rules`, `access_log`, and `cache.negative`; ≤64 KiB together |
| (snapshot fields, v47) | `ClusterSnapshot`, `NodeService`, `NodeURLKey`, `NodeRoute` | `guarded_services` (wire form of the services that need a protecting feature; same type as `services`), `services[].requires`, `services[].guarded_prefixes`, `url_keys[]` (`id`, `revision`, never keys), `geoip` also for edges with country rules, `routes[].edge_decides`, `routes[].cors` |
| (heartbeat field, v47) | `EdgeReport` | `heartbeat.edge`: `features` (≤64, unknown names allowed), `geoip_sha256`, `log_dropped`; absent = an edge before v47, which has none of the features |
| (service and draft writes, v47) | `UnknownFields`, `ProtectionChange` | `unknown_fields` in answers and drafts, header `Eridian-Unknown-Fields`; query `strict=1`, `allow_unprotect=1`; `service_preview.protection` (`added`, `removed`), `rollout_plan.warnings`, rollout node status and count `unsupported` |
| (service fields, v51) | `ServiceDelivery`, `OriginEndpoint.HostFromClient` | optional `delivery` on `service`, `service_request`, `cluster_snapshot.services[]`: `mode` files/site (absent, `{}` and files stored as absent), `max_body_bytes` (site; default 32 MiB, 1 KiB–1 GiB), `dns` (site; `ZoneDNS`, ttl default 60); `origin.endpoints[].host_from_client` (site, upstream, not with `host_header`); a site service needs `site_delivery` in `requires` and travels in `guarded_services` |
| `eridian.service_dns_status/v1` | `ServiceDNSStatus` | `GET /api/v1/services/{id}/dns`: `dns`, `provider_name`, `provider_kind`, `records[]` (`ZoneDNSRecord`, role `site`, state also `kept`), counts, `last_sync`, `next_sync`, `last_error`; adopt takes `eridian.zone_dns_adopt/v1` |
| `eridian.service_resolution/v1` | `ServiceResolution`, `ServiceTarget` | selected nodes in ID order with `state` (v47 adds `unsupported` with `missing` and `message`), `delivered`, member `path`; `serving` count |
| `eridian.share_placement/v1`, `eridian.placement_plan_request/v1` | `SharePlacementStatus`, `PlacementZone`, `PlacementNode`, `PlacementPlanRequest` | placement status / dry-run plan; policy `SharePlacement` in `share.policy.placement` (copies 0–16, ≤64 site/group IDs) |
| `eridian.placement_whatif_request/v1`, `eridian.placement_whatif/v1` | `PlacementWhatIfRequest`, `PlacementExtraServers`, `PlacementWhatIf`, `PlacementScenario`, `PlacementScenarioZone` | PG6 what-if dry run: hypothetical servers per site (≤1024), copies comparison |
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
| (estimate / provision field, v34) | `CloudFirewallPlan`, `CloudFirewallEntry` | `cloud_estimate.firewall` and `cloud_provision.firewall` (recorded at create; not repeated in its estimate): `entries[]` name, kind `security_group`/`nsg`/`firewall_rule`, optional `rule`, action `create`/`reuse`/`unknown`, protocol, `ports`, `sources` (a reused rule's current ones), `public` (0.0.0.0/0, ::/0 or *), roles, scope, targets, note; plan `note` (Shared VPC, lookup failed), `lifetime` `kept`/`deleted_with_server`. Adapters implement optional `cloud.FirewallPlanner` (read-only calls; AWS DescribeSubnets+DescribeSecurityGroups, Azure static from the template's `securityRules`, GCP subnetwork + firewalls.get); the engine bounds it to 15 s and turns errors into a note, never failing the estimate (card CS7) |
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
| `internal/clustersettings`, `web/src/settings` | runtime settings framework (card ST1) |
| `internal/fleet`, `web/src/servers`, `tools/fleetfixture` | fleet management |
| `internal/setup` | first-install wizard |
| `internal/mcp*` | MCP server, remote transport, guide, fleet and delivery tools |
| `internal/e2e` (end-to-end tests driving real `eridian` processes; `docs/milestone-18.md`) | install-to-delivery and MCP checks |
| `internal/mcp*` | MCP server, remote transport, guide, fleet, delivery and DNS tools (`internal/mcpdns`) |
| `internal/listenctl`, `internal/listenslot` | controller listen addresses with trial and revert; listeners that can move |
| `internal/nodesettings`, `internal/nodeactions` | server side of node settings and automation actions |
| `internal/transport` | cluster-wide peer transport settings |
| `internal/linkpolicy` | per-link replication policies |
| `internal/secrets`, `internal/origincreds` | stored credentials; object-storage keys for proxy origins |
| `internal/acmedns`, `internal/dnsrecords` | DNS providers and DNS-01 records; managed zone address records |
| `internal/geoip` | IP geolocation database for global zones |
| `internal/acmedns`, `internal/dnsrecords` | DNS providers and DNS-01 records; managed zone address records |
| `internal/dnshost`, `internal/nameserver`, `internal/dnsports` | DNS domains on the controller (records, history, import/export, delegation and move checks); the authoritative nameserver on nodes; port 53 checks |

Role wiring lives in `internal/roles/<role>`; each feature adds its services there.
The controller never serves published content; content moves edge↔client and
node↔node only.
