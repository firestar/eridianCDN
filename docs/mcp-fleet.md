# Eridian MCP — fleet, shares, replication and operations tools

Source: `internal/mcpfleet/` (separate package; core in
`internal/mcpserver/`, see `docs/mcp.md`). Registration: `mcpfleet.Tools`
(an `mcpserver.Module`) is listed in `internal/mcpmodules`, which both
transports serve (`eridian mcp stdio` and the controller's remote
endpoint). `mcpfleet.Module(mcpfleet.Options{Now: ...})` builds an
instance with its own clock (tests). `mcpfleet.ToolNames` lists the tools.

Every tool calls the controller's own `/api/v1/` routes as the
credential's owner; nothing is simulated and no content flows through the
MCP server, except the small files `eridian_share_file_upload` (base64, at most
8 MiB, sent as the raw body of the upload route) and `eridian_share_file_read`
(at most 1 MiB) carry.

## Tools

Reads need `cluster.read`, except `eridian_events` (`audit.read`),
`eridian_team` (`team.read`) and the certificate and DNS provider reads
(`service.read`). `eridian_share_file_read` also needs `share_content.read`. Certificate changes need
`service.read` + `service.edit`. All other writes need
`cluster.read` + `cluster.edit`; tools a credential cannot use are not
listed (`eridian_discover` says which permission is missing).

| Tool | Controller routes | Result |
| --- | --- | --- |
| `eridian_fleet_list` | `GET /api/v1/fleet` | servers with membership, delivery, maintenance, connectivity, status, revision, share count; fleet counts, versions. Filters `q`, `site_id` (or `none`), `group_id`, `share_id`, `membership`/`delivery`/`connectivity`/`role`/`os` (enums), `maintenance`, `version`. Paged (`cursor`, `limit` 1-200). |
| `eridian_node_get` | `GET /api/v1/nodes/{id}`, `/health`, `/shares`, `/services` | identity, live health, memberships, published services selecting it. |
| `eridian_enrollment_status` | `GET /api/v1/fleet?membership=pending`, `GET /api/v1/remote-enrollments` | counts, pending nodes with fingerprints, remote enrollments (or `remote_unavailable`). |
| `eridian_share_list` | `GET /api/v1/shares` | shares with policy and revision; `stats` by share ID (live `transfer_bps`, open conflicts, stalled members) and totals over every share. Paged. |
| `eridian_share_get` | `GET /api/v1/shares/{id}`, `/members` | share, a page of memberships with reported state, counts by state. |
| `eridian_share_placement` | `GET .../placement`, `POST .../placement/plan` | placement status; `proposed` / `full_replication` = dry run. |
| `eridian_share_files` | `GET /api/v1/shares/{id}/files[?path=]` (PG3) | paths members reported versions for, most recently changed first: state (`in_sync`/`behind`/`concurrent`), members, distinct versions, newest vector. With `path`: every member's copy with version, relation (`latest`/`ancestor`/`concurrent`) and `decision` (`rule`, `winner_by`, local/peer/result vectors). `state` filters (`matched` counts the filtered items). Paged (`cursor`, `limit` 1-200, default 50); `total` counts all. |
| `eridian_share_file_list` | `GET /api/v1/shares/{id}/file-list` (v46) | every current file in path order (path, size, mtime, SHA-256), optionally below `folder`, read live from members. `partial` with `skipped`: servers that could not be asked. Paged; a short page is not the last while `has_more`. |
| `eridian_share_file_read` | `GET /api/v1/shares/{id}/files/{path...}` (v46) | `cluster.read` + `share_content.read` (never a default grant): the current version of one file, at most 1 MiB, as `text` or `base64`, SHA-256 verified, with the member it came from. `members_not_asked` counts servers that could not be asked and may hold a newer version. The content is marked as untrusted data. Audited. |
| `eridian_team` | `GET /api/v1/users`, their permissions, team invitations | `team.read`: members (role, status, scope, customers, MFA, last activity, effective permissions) and pending invitations, never their tokens. `user_id` for one. Paged (1-50, default 25). Read-only: `team.manage` is not grantable. |
| `eridian_share_conflicts` | `GET .../conflicts`, `GET .../versions[?node_id&path]` | open conflicts (each `ShareConflict.decision`), with `include_versions` retained versions (each `RetainedVersion.decision`); `node_id` / `path` filter (a conflict matches its path or copy path); `rules` / `winner_by` count the listed decisions (`unrecorded` = older agent). Paged: `cursor` for conflicts, `versions_cursor` for versions. |
| `eridian_share_placement_whatif` | `POST .../placement/whatif` (PG6, `cluster.read`, dry run) | `eridian.placement_whatif/v1`: plan with hypothetical servers (`extra_servers` ≤64 sites, `count` 1-1024, ≤1024 total, `group_ids`) under the current policy (default; read from `GET /api/v1/shares/{id}`), `placement` or `full_replication`; `compare_copies` (0-16 each, once, ≤17) scenarios. Validated locally (`apiv1.PlacementWhatIfRequest.Validate`). |
| `eridian_share_catchup` | `GET .../catchup[?node_id]` (PG7) | `eridian.share_catchup/v1`: totals, source sequences, member rows most behind first (status, remaining files/bytes/chunks, staged, versions behind, will skip, changed since seen, progress). Paged; `total`/`totals` count all. Non-member `node_id` → `not_found`. |
| `eridian_node_catchup` | `GET /api/v1/nodes/{id}/catchup` (PG7) | `eridian.node_catchup/v1`: the server's row per share, connectivity, last seen. |
| `eridian_transfer_list` | `GET /api/v1/telemetry/links`, `GET .../placement` | directional replication links (state, requests, failures, bytes, latency, last error), counts per state; with `share_id` each member's backlog (pending, surplus, files, bytes). Paged. |
| `eridian_telemetry` | `GET /api/v1/telemetry`, `/nodes/{id}/telemetry`, `/telemetry/links/{from}/{to}`, `/telemetry/site-links/{from}/{to}`, `/telemetry/services`, `/telemetry/shares`, `/telemetry/events` | totals over `15m` (one-minute buckets for fleet and node), `1h`, `6h` or `24h`, including p95 latency, CPU, memory, cache bypass, cache sync and cache-to-share counts; headline (fleet sites, node clock, link health); buckets with `include_points`. Card W4 scopes: `services` (live rps/egress per service), `shares` (live receive rate per share), `events` (site latency incidents, paged with `cursor`/`limit`). |
| `eridian_fleet_health` | `GET /api/v1/node-health` | node health with optional `connectivity` filter and paging |
| `eridian_node_actions` | `GET /api/v1/nodes/{id}/actions` | pending and recent agent actions for `node_id`, newest first |
| `eridian_config_retry_reachable` | `POST /api/v1/config/retry-reachable` | preview `node_ids` (empty means all non-decommissioned nodes), then confirm snapshot rebuild and wake online nodes with pending changes. Returns retried IDs and skip reasons. |
| `eridian_events` | `GET /api/v1/events` | redacted audit log. Filter by `type` (exact or prefix ending in a dot), `subject_kind`, `subject_id`, `user` (by or about), exclusive sequence strings `before` and `after`, `order` (asc or desc), `limit`. Exact `actor` ID filters within each page. Follow `next_cursor` even on empty pages. |
| `eridian_automation_rules` | `GET /api/v1/automation/rules[/{id}]`, `POST /api/v1/automation/rules/{id}/dry-run`, `POST /api/v1/automation/dry-run` | `list`, `get`, `dry_run` with `rule_id`, or `dry_run_draft` with `rule`. Both simulations need only read access. |
| `eridian_automation_rule_change` | `POST /api/v1/automation/rules`, `PUT` or `DELETE /api/v1/automation/rules/{id}` | `create`, `update` (full replacement), `delete`. Updates and deletes send the reviewed revision in If-Match. |
| `eridian_automation_approvals` | `GET /api/v1/automation/approvals` | pending, approved, rejected or expired requests by `state`, newest first |
| `eridian_automation_approval_change` | `POST /api/v1/automation/approvals/{id}/approve` or `/reject` | `approve` queues the action, `reject` closes the request. Both accept `note`. Preview shows action, node, peer, reason, expiration and applicable duration and rate. The controller checks `rule_revision` in the enqueue transaction for timed actions. |
| `eridian_alert_list`, `eridian_alert_get` | `GET /api/v1/alerts[/{id}]` | alerts, counts. Filters `state`, `node_id`, `rule_id`, `source` (`heartbeat`, `rule`, `zone_dns`, `geoip`, `access_log`, `dns`). Paged (`before` cursor). |
| `eridian_alert_acknowledge` | `POST /api/v1/alerts/{id}/acknowledge` | the alert, acknowledged by the owner (direct write; changes nothing else). |
| `eridian_job_list`, `eridian_job_get` | `GET /api/v1/jobs[/{id}]` | jobs without / with payload, result and timeline (redacted). |
| `eridian_share_update` | `GET`/`PUT /api/v1/shares/{id}` (If-Match), placement plan | scoped edit (below), including renaming with `name`. |
| `eridian_share_pause` | `POST .../pause`, `.../members/{node}/pause` (If-Match) | pause/resume a share or one membership. |
| `eridian_share_member` | `PUT`/`DELETE .../members/{node}` (If-Match) | create/change (`set`) or `remove` one membership. |
| `eridian_job_control` | `POST /api/v1/jobs/{id}/retry\|cancel` | retry or cancel an ops job. |
| `eridian_fleet_action` | `GET /api/v1/nodes/{id}` (+health, services, shares), `POST /api/v1/fleet/actions` | bulk node operation on up to 100 nodes. |
| `eridian_settings_set` | the document's `GET`, `POST .../validate`, `PUT` (If-Match) | merge changes into one settings document (null resets a key); always preview → confirm → apply (cards ST1, ST4). |
| `eridian_settings_rollback` | `POST /api/v1/settings/cluster/rollback`, `POST /api/v1/transport/rollback`, `POST /api/v1/settings/node/rollback`, `POST /api/v1/{groups,nodes}/{id}/agent-settings/rollback`, `POST /api/v1/ops/settings/rollback` (If-Match) | restore an earlier version of any settings document (0: built-in state) as a new revision; preview → confirm → apply; a version that no longer validates is refused; a node settings version turning the nameserver off on servers assigned to hosted DNS domains needs `confirm_nameserver` (else `nameserver_assigned`). |
| `eridian_link_policy_change` | `POST`/`PUT`/`DELETE /api/v1/link-policies[/{id}]` (If-Match) | create, update, delete a link policy (`fields` = the request document). |
| `eridian_certificate_change` | `POST`/`PUT`/`DELETE /api/v1/certificates[/{id}]`, `POST .../renew`, `.../rollback` | `service.edit`; update takes only the `fields` to change. An imported key goes in the write-only argument `private_key_pem`, never in `fields`, and is never returned. |
| `eridian_certificate_readiness` | `GET /api/v1/certificates/readiness`; with `domains` `POST` the same path | `service.read`: per domain whether its challenge (`http-01`, `dns-01`) can succeed and what blocks it; without `domains`, every managed certificate. Call it before creating a certificate. |
| `eridian_dns_providers` | `GET /api/v1/dns-providers[/{id}]` | `service.read`: DNS providers for ACME DNS-01 and managed zone records, with their last test; the list names each kind's credential fields. Never returns the secret. |
| `eridian_dns_provider_change` | `POST`/`PUT`/`DELETE /api/v1/dns-providers[/{id}]` (If-Match), test | create, update, delete, `test` (signs in and finds every zone). `auth_ref` names a stored credential of kind `dns.<kind>` (store it first with `eridian_credential_change`). |
| `eridian_remote_enrollment_change` | `POST /api/v1/remote-enrollments`, `.../{id}/cancel\|retry` (If-Match) | enroll a configured target by name; cancel or retry. |
| `eridian_credential_change` | `POST /api/v1/credentials`, `POST /api/v1/credentials/{id}/rotate` (If-Match), `POST /api/v1/credentials/test`, `DELETE /api/v1/credentials/{id}` (If-Match), `POST /api/v1/settings/file-credentials/import`, `POST /api/v1/origin-credentials/import` | create (`kind`, `name`, `secret_data`), rotate (`id`, `secret_data`; disruptive when in use), test (`kind`, `secret_data`; stores nothing, no confirmation), delete (`id`), `import_file` (`source`, `name`[, `stored_name`]), `import_origin` (`node_id`, `name`). All but delete need `credentials.secret_write` (replaces the console's password). `secret_data` is write-only: previews list field names, results/errors that would repeat it are withheld. |
| `eridian_listen_change` | `GET /api/v1/settings/listen`, `POST .../validate`, `POST /api/v1/settings/listen`, `.../confirm`, `.../revert` | controller listen addresses (card ST5): `apply` starts a trial (new listeners next to the old, nodes told the new URL first) that reverts unless confirmed; `confirm` once every changed listener saw its client reconnect (API listener: from the new address; new public URL: only from a browser signed in on it, Origin header = new URL, so MCP cannot keep a public URL change — it reverts unless kept from the console); `revert`. Disruptive: always preview → confirm → apply. |
| `eridian_reach` | `GET /api/v1/reach`, `GET /api/v1/{nodes,groups}/{id}/reach` | server reachability (card PD1): who opens the control connection, explicit and guessed addresses, controller URLs, last successful connection per direction; card PD3: edge exposure (and where it comes from), whether the server counts as on the private network, and its reversed / no-path peer links |
| `eridian_reach_change` | `PUT`/`DELETE /api/v1/{nodes,groups}/{id}/reach` | set or clear a server's or group's record (incl. `exposure`: public / internal, card PD3); a mode, control-address or URL change is disruptive (preview + confirmation) |
| `eridian_reach_enrollments` | `GET /api/v1/reach/enrollments[/{id}]` | controller-dialed enrollments and the CA pin for `control_listener.controller_ca` |
| `eridian_reach_enrollment_change` | `POST /api/v1/reach/enrollments`, `DELETE .../{id}` | start (the controller dials and enrolls the server) or cancel |
| `eridian_site_exposure` | `GET`/`PUT /api/v1/sites/{id}` (If-Match) | card PD3: mark a site's edges internal (private-network clients only) or public; the rest of the site is kept |
| `eridian_sites`, `eridian_site_change` | `GET /api/v1/sites[/{id}]`; `POST`, `PUT`/`DELETE /api/v1/sites/{id}` (If-Match) | card W4: list/show; create, update, delete a site (`fields`: `name`, `description`, `city`, `latitude`+`longitude`, `exposure`). Update is partial: the request starts from the stored site (a built-in location is not copied as an override), `fields` overlay it, `null` clears one. Delete is refused while servers are in the site. |
| `eridian_groups`, `eridian_group_change` | `GET /api/v1/groups[/{id}]`; `POST`, `PUT`/`DELETE /api/v1/groups/{id}` (If-Match) | card W4: same for groups (`name`, `description`). |
| `eridian_invitations` | `GET /api/v1/invitations` | card W4: enrollment invitations (label, state, creator, expiry, node that used it); tokens are never listed. Paged. |
| `eridian_invitation_change` | `POST /api/v1/invitations`, `DELETE /api/v1/invitations/{id}` | card W4: `create` (`label`, `expires_in_seconds` 300-604800) returns the token once in `result.token`; it is not stored by the controller (hash only) or logged by the MCP server; `revoke` an unused one (a used invitation is refused: revoke the node instead). The revoke preview binds the invitation's state. |
| `eridian_node_rename` | `GET /api/v1/nodes/{id}` (+health), `PUT /api/v1/nodes/{id}/name` (If-Match, `eridian.node_rename/v1`) | card W4: rename a server (1-128 characters on one line, not another live server's name, case-insensitive, nor its edge label). The edge host label derives from the name, so renaming an edge changes `<name>.<edge domain>`; the preview shows `edge_label_from` → `edge_label_to` and is disruptive for a serving edge whose label changes. Audited `node.renamed`. |
| `eridian_share_change` | `POST /api/v1/shares`, `DELETE /api/v1/shares/{id}` (If-Match), `POST /api/v1/shares/{id}/assignments`, `GET .../members` | card W4: `create` (name, description, optional policy), `delete` (refused while memberships remain), `assign` (`assign` [{node_id, role, path, paused}] + `remove` [node IDs], all-or-nothing). The preview classifies each node (create, replace, unchanged, remove, not_member) and binds the share and membership revisions; delete, replace and remove are disruptive. |
| `eridian_share_actions` | `GET /api/v1/shares/{id}/actions[/{action}]` | card W4: restore/resolve requests newest first, or one by `action_id`. |
| `eridian_share_action` | `GET .../members/{node}`, `POST /api/v1/shares/{id}/actions` | card W4: ask a receiving member to `restore` a retained version (`version_id`) or `resolve` a conflict (`conflict_id`, `resolution` keep_both/keep_current/keep_copy); always disruptive (the result replicates to every member). |
| `eridian_share_file_upload` | `GET /api/v1/shares/{id}/files?path=`, `PUT /api/v1/shares/{id}/files/{path...}` | contract v45: write one file (`content_base64`, ≤ 8 MiB decoded; `member`, `no_replace`, `mtime`) on a writing member; the controller streams it over the member's control link and replication copies it. The preview reports whether members already hold the path and binds the content by its SHA-256 (sent as `X-Eridian-Sha256` on apply); replacing an existing file is disruptive. Result: `eridian.share_file_upload/v1`. |
| `eridian_share_file_delete` | `GET .../files?path=`, `DELETE /api/v1/shares/{id}/files/{path...}` | contract v45: delete one file on a writing member; the deletion replicates (always disruptive). Result: `eridian.share_file_delete/v1`. |
| `eridian_notifications` | `GET /api/v1/notifications` | card W4: the credential owner's inbox (`unread` filter, `before` cursor) with the unread count. |
| `eridian_notifications_mark_read` | `POST /api/v1/notifications/read` | card W4: mark `ids` or `all` read (direct write, own inbox only; needs `cluster.edit` like every MCP write although the API allows readers). |
| `eridian_ops_test_email` | `POST /api/v1/ops/test-email` | card W4: queue a test email to the owner's address; returns the job (`failed_precondition` without SMTP). |

Settings documents (card ST4; `document` argument of `eridian_settings_get`, `_validate`, `_set`, `_history`; values are a flat map):

| Document | API | Keys |
| --- | --- | --- |
| `cluster` (default) | `/api/v1/settings/cluster` + `/catalog` | catalog keys (`origins.allow_networks`, `smtp.host`, ...); keys marked re-auth need `credentials.secret_write` |
| `node_defaults` | `/api/v1/settings/node` | node catalog keys (`log.level`, `agent.transfer_cap_mib_per_second`, ...) |
| `group` (`group_id`) | `/api/v1/groups/{id}/agent-settings` | node catalog keys |
| `server` (`node_id`) | `/api/v1/nodes/{id}/agent-settings` | node catalog keys + `defaults_group_id` |
| `transport` | `/api/v1/transport` | `concurrency`, `poll_interval_seconds`, ... (null: built-in value) |
| `ops` | `/api/v1/ops/settings` | `automation_paused`, `heartbeat.overdue_seconds`, ... (null: built-in value) |

`eridian_settings_history`: the stored versions (at most 20, newest first, with `updated_by` and `note`) of every document: inline in `GET /api/v1/settings/cluster` and `GET /api/v1/transport`; `GET .../history` for `node_defaults`, `group`, `server` (`eridian.agent_settings_history/v1`) and `ops` (`eridian.ops_settings_history/v1`). Imports from a server's configuration file are versions too (`updated_by` `system:import`). Read tools for resources: `eridian_link_policies`, `eridian_certificates` (+ ACME status), `eridian_remote_enrollments` (+ targets), `eridian_credentials` (metadata + kinds, file credentials, stored origin credentials); each takes `id` or a page (`filter`, `cursor`, `limit`).

Read tools added by card ST1: `eridian_settings_get` (`GET /api/v1/settings/cluster` + `/catalog`: catalog, effective values with source and shadowed file seeds, delivery per server) and `eridian_settings_validate` (`POST /api/v1/settings/cluster/validate`, writes nothing).

Small option sets are schema enums (membership, delivery, connectivity,
role, os, link state, range, scope, alert state/source, job state, share
role, actions, mode); IDs are checked locally (`invalid_argument` naming
the field) and path-escaped.

The `fields` of the resource change tools (link policies, certificates, DNS
providers, remote enrollments, sites, groups) are typed: the schema comes from
the API's request type, and a preview checks the document like the controller
does. Errors name the field as passed (`fields.zones[0]`). Updates of
certificates, sites and groups are partial (`null` clears a field); updates of
link policies and DNS providers take the complete request, so read the item
first.

## Preview, confirmation and concurrency

Every confirm-gated tool, here and in [mcp-delivery.md](mcp-delivery.md), accepts
both spellings: `mode` with `confirmation`, or `confirm` alone
(`internal/mcpserver/confirm.go`). A code without `mode` means apply; `mode:
"preview"` with a code, or two different codes, is refused; `mode: "apply"`
without a needed code is refused, never turned into a preview.

Write tools (except `eridian_alert_acknowledge`,
`eridian_notifications_mark_read` and `eridian_ops_test_email`, which apply
directly) take `mode` (`preview`,
the default, or `apply`) and `confirmation`, and return
`ChangeResult{mode, applied, disruptive, disruptive_reasons,
requires_confirmation, impact, warnings, confirmation,
confirmation_expires_at, result, next}`.

- **Preview** reads the current state, computes the impact and changes
  nothing. It returns a confirmation (`mcf1_<32 hex>`) bound to this MCP
  server process, the caller's credential ID, the tool, a SHA-256 of the
  exact arguments (all but mode, confirmation and revisions) and the
  revisions it read (jobs: state and attempt count). Single use; expires
  after 10 minutes (`mcpfleet.ConfirmTTL`); at most 2048 outstanding;
  lost on restart.
- **Apply** with the confirmation uses the previewed revisions: share and
  membership writes send `If-Match`, fleet actions send per-node
  revisions, so the controller answers `revision_mismatch` (fleet: per
  item) when anything changed in between. The MCP server also refuses a
  stale revision before calling. A mismatching confirmation is
  `invalid_argument` (field `confirmation`) and is not consumed; an
  expired one is `failed_precondition`.
- **Disruptive** changes cannot be applied without a confirmation
  (`failed_precondition`, detail `disruptive`): every fleet action except
  `maintenance_off` and `add_group` (approve, revoke, release, hold,
  drain, maintenance_on, decommission, set_site, remove_group); pausing a
  share or membership; changing a membership's role or folder, pausing or
  removing it; share policy edits that tighten the schedule, lower a
  bandwidth limit, shorten retention, add exclusions or change placement;
  job cancel, rule changes, approval decisions and configuration retry. Others apply directly with explicit `revision` (fleet:
  `nodes[].revision`), or with a confirmation.
- Approve needs, per node, the fingerprint the user confirmed with
  `eridian node status` on the host; the preview flags a mismatch and
  the controller refuses it.

Impact detail: fleet actions — per node current membership, delivery,
maintenance, site, connectivity, whether it serves now, the predicted
change or the reason the controller will refuse, whether it stops
serving, delivered services and memberships; totals and distinct
services. Share edits — before/after of each changed field, members
affected, placement summary before and after (dry run) with warnings for
insufficient zones and over-capacity members. Pause — current state,
members affected. Membership — node, current and resulting membership.
Job — the job row and the change.

## Redaction

Job payloads, results, timeline data and audit event data are decoded and every value
under a secret-named key (password, secret, token, credential, api_key,
authorization, cookie, private_key, otp, csrf, …) becomes `[redacted]`;
credential-shaped strings (`erdk1_…`) anywhere in job text, remote
enrollment errors and link errors are replaced too, so the core's
whole-result withholding is not triggered by one field. Invitation tokens are
returned once, by `eridian_invitation_change` `create`, and never listed.

The core refuses inputs named like a secret. The two exceptions
(`ToolSpec.SecretInputs`) are `secret_data` of `eridian_credential_change` and
`private_key_pem` of `eridian_certificate_change`: write-only, never logged, and a
result or error that would repeat one is withheld. The controller accepts
`secret_data` only with `credentials.secret_write`.

## Tests

`go test ./internal/mcpfleet/` — SDK client over in-memory transport,
real controller services (auth, enroll, control, shares, fleet,
telemetry, publish, ops) on httptest with a temp store:

- `TestDiscoveryFollowsGrants` — reader lists only reads, editor all tools;
  hidden write not callable; discover reports `cluster.edit` missing;
  schema enums/bounds, destructive annotation.
- `TestInventoryAndFleetActions` — enrollment status, paged inventory,
  enum and limit errors; approve preview (wrong fingerprint refused),
  apply without/with mismatched/with valid confirmation, single use;
  revision change between preview and apply → `revision_mismatch`;
  non-disruptive apply needs revisions; node detail, bad/missing IDs;
  expiry; no-op previews issue no confirmation.
- `TestSharesReplicationPlacement` — membership create/change/remove with
  disruption rules, share reads, scoped policy edit with placement dry run
  and confirmation, stale revision, validation errors, placement dry run,
  pause/resume, transfers with backlog, telemetry scopes and errors.
- `TestAlertsJobsAndRedaction` — alert from a real automation rule listed,
  read, acknowledged by the owner; job list/get with secrets redacted;
  confirmed cancel, direct retry, refusals for foreign and queued jobs.
- `TestPlaygroundReads` — read-only credential; reports injected per node
  (`reportOverlay` over the control service, standing in for heartbeats):
  file states and limit, one path's copies with relation and conflict
  decision, behind/ancestor; conflicts with and without decisions, rule
  counts, copy-path filter, one member's retained versions with a
  `follows` decision; share catch-up totals, offline row, limit, one
  member, non-member `not_found`, node catch-up; what-if under the current
  policy (set via `eridian_share_update`) with 2 hypothetical servers in a
  site and copies 1/2/0 compared, full replication, another policy, share
  unchanged; local and schema argument errors.
- Unit: confirmation binding/consumption/expiry/bound, redaction,
  share-edit disruption rules.
