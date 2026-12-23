---
id: accounts-access
title: Accounts, roles, scopes and MFA
category: feature
summary: Owner, operator and viewer roles, infrastructure versus customer scope, invitations, MFA and sign-in protection.
keywords: user, account, team, member, login, sign in, owner, operator, viewer, permission, share_content.read, service_log.read, credentials.secret_write, scope, customer, tenant, mfa, totp, recovery code, invitation, session, cookie, bootstrap token
related: controller.public_url, controller.origin_credentials[].customers, workflow-first-install
sources: docs/operator-guide.md, docs/architecture.md
---
**Over MCP:** `eridian_identity` shows whose rights you act with, and
`eridian_discover` which tools they allow. `eridian_team` (needs `team.read`)
lists the people: role, status, scope, MFA, last activity, effective permissions
and pending invitations. Inviting, changing or removing people, sign-in and MFA
are managed only in the console, by a signed-in owner.

**Permissions that are never a default** for an API credential or MCP client; the
user must grant them:

- `share_content.read`: read the contents of share files
  (`eridian_share_file_read`). Listing files needs only `cluster.read`.
- `service_log.read`: read the access logs of services
  (`eridian_delivery_access_log`). They hold personal data of visitors. Owners and
  operators hold it, viewers do not; a customer's operator reads only the logs of
  that customer's services. Every read is in the audit log. See `access-logs`.
- `credentials.secret_write`: store secrets and change the settings that ask for
  a password in the console, including turning remote MCP off.

**Customers** group services, domains and quotas:
`eridian_customers` and `eridian_customer` (usage) to look,
`eridian_customer_create`, `eridian_customer_update` and
`eridian_customer_delete` to change, `eridian_customer_suspension` to stop or
resume every service of one customer.

**Roles:** `owner` (everything, including setup), `operator` (cluster,
customers, services, audit; no team management), `viewer` (read only).

**Scope**, independent of role:

- `infrastructure` (default; owners always) — everything the role grants.
- `customers` plus a customer list — only customer and service read/edit,
  only for those customers' services and domains; anything else answers
  `404`. Such users cannot touch nodes, shares, certificates they do not
  own, team, audit or proxy `credential_ref`, and may suspend but not lift a
  suspension.

The last active owner cannot be demoted, disabled or deleted. Members join by
invitation (valid 7 days by default). Optional TOTP MFA with 10 recovery
codes; an owner can reset a member's MFA. Sign-in is throttled after 5
failures. Passwords need at least 12 characters.

**First owner:** the controller writes a one-time bootstrap token to
`<data_dir>/controller/bootstrap-token` (root only, valid 24 h, single use;
a lost or expired token is rotated within a minute). `eridian setup-url`
prints the console URL.

**Sessions:** with an https `controller.public_url` the session cookie is
`__Host-eridian_session` with `Secure`.
