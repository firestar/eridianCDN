---
id: troubleshoot-enrollment
title: "Troubleshooting: a node will not enroll or stays pending"
category: troubleshooting
summary: Token, controller URL, node listener and approval problems when joining a server.
keywords: enroll fails, pending approval, held, token required, controller_url, node_listen, cannot connect, fingerprint mismatch, not approved, node status
related: workflow-enroll-node, controller_url, controller.node_listen, env.ERIDIAN_ENROLL_TOKEN, remote-enrollment
sources: internal/cli/cli.go, docs/operator-guide.md, internal/config/config.go
---
Start with `eridian_enrollment_status` (servers waiting for approval, with their
fingerprints, and remote enrollments with errors). `eridian_invitations` says
whether the token was used, expired or revoked; `eridian_reach_enrollments` shows
dial errors for servers the controller dials.

Messages from `eridian enroll` and the server:

- `eridian enroll: an invitation token is required (--token, --token-file or
  $ERIDIAN_ENROLL_TOKEN)` — pass the token by environment or file. Tokens
  are trimmed of whitespace.
- `eridian enroll: configuration has no node role (agent, lookup or edge)` —
  the file (or `--role`) lists only the controller.
- `eridian enroll: set controller_url (or controller.node_listen when the
  controller runs in this process)` — the node has no controller address.
- Connection errors (LAN node that dials the controller) — `controller_url`
  must be the https URL of `controller.node_listen` (default port 7404)
  reachable from the node; the listener always uses mutual TLS, even on
  loopback. A server outside the controller's network never dials it: use
  Add server → "Elsewhere (cloud, another site)" (or `--control-listen`), so it runs a
  `control_listener` and the controller dials it (see remote-enrollment).
- Node already has an identity — enroll again with `--force` only if you
  mean to discard it (the node then needs approval again).
- `eridian node status` says pending approval — expected: enrolled nodes are
  held until an operator approves them in the console after matching the
  fingerprint. It exits 0 only when approved and ready.
- Remote enrollment of a preinstalled agent — the node needs
  `accept_enrollment.listen` and `accept_enrollment.controller_ca` matching
  the cluster CA pin; the target's `host_key` must be the node key from
  `eridian identity`.
