---
id: accounts-access
title: Accounts, roles, scopes and MFA
category: feature
summary: Owner, operator and viewer roles, infrastructure versus customer scope, invitations, MFA and sign-in protection.
keywords: user, account, login, sign in, owner, operator, viewer, permission, scope, customer, tenant, mfa, totp, recovery code, invitation, session, cookie, bootstrap token
related: controller.public_url, controller.origin_credentials[].customers, workflow-first-install
sources: docs/operator-guide.md, docs/architecture.md
---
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
