# Security and tenant boundary review

Scope: authorization, certificate trust, invitation lifecycle, secrets
handling, filesystem boundaries, audit redaction, customer isolation.
Reviewed 2026-12-18 against the Go controller/node code; the console only
reflects server decisions (`web/src/access.ts`), so enforcement was checked
server-side.

## Fixed (release-blocking)

1. **Cross-tenant origin credentials.** `credential_ref` names an access key
   configured on every edge (`edge.origin_credentials`); it belongs to no
   customer. A customer-scoped `service.edit` member could set any ref (or
   point an inherited ref at another bucket) and publish another customer's
   private objects under its own domain. Now scoped callers may only keep
   credential endpoints their service/draft already has, unchanged
   (`internal/publish/scope.go`, used by `POST/PUT /api/v1/services`,
   `POST/PUT /api/v1/drafts`). Denials are audited (`access.denied`,
   `needs_infrastructure_scope`).
   Refs are bound to customers (`controller.origin_credentials`,
   `internal/publish/credentials.go`): a service may use only its
   customer's refs whoever writes it, unowned services only operator refs;
   refusals are `failed_precondition` and audited
   (`service.credential_refused`). Stored services are re-checked on
   every snapshot rebuild against the current registry
   (`publish.HoldRefusedCredentials`): refused specs never reach edges,
   audited once (`delivery: held`).
2. **Self-lifted suspension.** A customer-scoped `customer.edit` member could
   resume a customer an operator suspended (billing/abuse). Lifting or
   rewording a suspension now needs `customer.manage` with infrastructure
   scope; scoped members may still suspend. The scoped check is pinned to
   the If-Match revision (`internal/tenancy/http.go`).
3. **Invitations outliving the inviter.** Pending invitations of a disabled,
   removed or demoted owner kept working, so revoking a compromised owner
   did not revoke what it handed out. `pendingInvite` now requires the
   creator to still hold `team.manage` (lookup and accept; audited reason
   `inviter_inactive`) (`internal/auth/team.go`).
4. **Node invitation tokens in audit data.** Redaction matched secrets by
   key name; an `erdn1.` token under an innocent key or inside a join
   command was kept. Values containing `erdn1.` are now redacted
   (`internal/store/events.go`).

Regression tests: `internal/roles/controller/security_routes_test.go`
(`TestScopedOriginCredentials`, `TestScopedSuspension`,
`TestInvitationNeedsActiveInviter`, `TestEventRedactsNodeInvitationTokens`).

## Checked, no change needed

- `/api/` is wrapped by `auth.Protect` (session + CSRF + same-origin; public
  list: version, setup, session, invitation lookup/accept). Every feature
  route uses `a.Require`; customer-scopable routes (services, drafts,
  rollouts, drift, purges, certificates, customers) call `CheckCustomer` /
  list through `ScopeFrom`, and body owners go through `assignable`.
- Ownership in write transactions: service domains/share
  (`tenancy.CheckService`), certificate domains (`tenancy.CheckDomains`),
  certificate/service owner match (`certs.checkUse`).
- Only owners hold `team.manage`, so no role escalation by operators; last
  owner protection is inside the write transaction.
- Node mTLS: controller checks CA chain, issued-cert table, revocation and
  rotation grace on every request (`enroll.verifyCert`); agents pin the CA
  from the invitation token. Peers check CA chain + node CN and share
  membership/role per request (`transfer.Server.authorize`).
- Filesystem: share I/O on nodes and edges goes through `os.Root`
  (transfer, retain, conflicts, actions, edge); inventory refuses symlinks
  leaving the share; paths pass `apiv1.ValidatePath`.
- Secrets: API documents carry credential references, never secrets;
  certificate responses omit private keys; tokens stored as SHA-256 hashes.
- Proxy origins: dial-time address check blocks loopback/private/metadata
  unless allow-listed (`publish/originnet.go`).

## Residual risks (accepted, not fixed here)

- `controller.allow_origin_networks` is cluster-wide: once an operator
  allow-lists a private range, customer-scoped members can also point proxy
  origins into it. Keep the list minimal; a per-customer allow list would be
  a contract change.
- Every edge holds every service's certificate private key and every
  origin credential it may need; a compromised edge exposes all tenants
  served by it. Mitigation: revoke the node (takes effect on the next call)
  and rotate keys.
- TOTP seeds are stored in plaintext in `auth_mfa`; database and backups
  must stay protected.
- Infrastructure-scope viewers hold `audit.read` for the whole cluster,
  including team and customer events of every tenant (by design).
- Peers do not consult the controller's revocation list; they rely on CA
  chain plus share membership pushed by the controller, so a revoked node
  is refused by peers only once their membership view drops it.
- Pending invitations of a disabled inviter become usable again if that
  user is re-enabled with `team.manage` before they expire.
- The console still offers Resume and credential fields to scoped members;
  the API refuses them with a clear `permission_denied` message. Hiding
  them is a UI follow-up.
- API credentials (`docs/api-credentials.md`): a bearer secret
  is as strong as where it is stored; anyone holding it acts as the owner
  within its grants until expiry, revocation or the owner's disablement.
  Password changes and logout deliberately leave credentials alive (they
  serve unattended clients); after a suspected account compromise revoke
  them from My account or `DELETE /api/v1/users/{id}/api-credentials/{cid}`.
  Bearer requests skip CSRF (browsers never attach the header on their
  own) and are not rate limited (256-bit secrets). Read-only credentials
  can still mark the owner's notifications read and run dry-runs.

## Budget cloud providers (1.4.0, card B7)

Review of the r17 diff (Hetzner Cloud, DigitalOcean, Vultr, Akamai Linode,
OVHcloud adapters, shared `restapi` client, generated SSH host keys,
currency rates, console). Fixed, checked and residual items with evidence:
`docs/evidence/b7-integration/README.md` section 6. In short: tokens only
to fixed https provider hosts with no redirects and redacted errors; OVH
password only to allow-listed OVHcloud Keystone hosts; controller-made host
key pinned before the first dial and replaced before bootstrap revoke;
firewalls in place before traffic except DigitalOcean's asynchronous
firewall-by-tag (accepted, key-only sshd from the controller during the
window); IPv6 covered by the same rules; cleanup only by recorded IDs and
Eridian-labelled resources. All tested against mocks only.
