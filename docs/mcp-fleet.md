# Eridian MCP — fleet, shares, replication and operations tools

Source: `internal/mcpfleet/` (separate package; core in
`internal/mcpserver/`, see `docs/mcp.md`). Registration: `mcpfleet.Tools`
(an `mcpserver.Module`) is listed in `internal/mcpmodules`, which both
transports serve (`eridian mcp stdio` and the controller's remote
endpoint). `mcpfleet.Module(mcpfleet.Options{Now: ...})` builds an
instance with its own clock (tests). `mcpfleet.ToolNames` lists the tools.

Every tool calls the controller's own `/api/v1/` routes as the
credential's owner; nothing is simulated and no content flows through the
MCP server.

## Tools

Reads need `cluster.read` (read-only, idempotent). Writes need
`cluster.read` + `cluster.edit`; tools a credential cannot use are not
listed (`eridian_discover` says which permission is missing).

| Tool | Controller routes | Result |
| --- | --- | --- |
| `eridian_fleet_list` | `GET /api/v1/fleet` | servers with membership, delivery, maintenance, connectivity, status, revision, share count; fleet counts, versions. Filters `q`, `site_id` (or `none`), `group_id`, `share_id`, `membership`/`delivery`/`connectivity`/`role`/`os` (enums), `maintenance`, `version`. Paged (`cursor`, `limit` 1-200). |
| `eridian_node_get` | `GET /api/v1/nodes/{id}`, `/health`, `/shares`, `/services` | identity, live health, memberships, published services selecting it. |
| `eridian_enrollment_status` | `GET /api/v1/fleet?membership=pending`, `GET /api/v1/remote-enrollments` | counts, pending nodes with fingerprints, remote enrollments (or `remote_unavailable`). |
| `eridian_share_list` | `GET /api/v1/shares` | shares with policy and revision. Paged. |
| `eridian_share_get` | `GET /api/v1/shares/{id}`, `/members` | share, a page of memberships with reported state, counts by state. |
| `eridian_share_placement` | `GET .../placement`, `POST .../placement/plan` | placement status; `proposed` / `full_replication` = dry run. |
| `eridian_transfer_list` | `GET /api/v1/telemetry/links`, `GET .../placement` | directional replication links (state, requests, failures, bytes, latency, last error), counts per state; with `share_id` each member's backlog (pending, surplus, files, bytes). Paged. |
| `eridian_telemetry` | `GET /api/v1/telemetry`, `/nodes/{id}/telemetry`, `/telemetry/links/{from}/{to}`, `/telemetry/site-links/{from}/{to}` | totals over `1h`/`6h`/`24h`, headline (fleet sites, node clock, link health); buckets with `include_points`. |
| `eridian_alert_list`, `eridian_alert_get` | `GET /api/v1/alerts[/{id}]` | alerts, counts. Filters `state`, `node_id`, `rule_id`, `source`. Paged (`before` cursor). |
| `eridian_alert_acknowledge` | `POST /api/v1/alerts/{id}/acknowledge` | the alert, acknowledged by the owner (direct write; changes nothing else). |
| `eridian_job_list`, `eridian_job_get` | `GET /api/v1/jobs[/{id}]` | jobs without / with payload, result and timeline (redacted). |
| `eridian_share_update` | `GET`/`PUT /api/v1/shares/{id}` (If-Match), placement plan | scoped edit (below). |
| `eridian_share_pause` | `POST .../pause`, `.../members/{node}/pause` (If-Match) | pause/resume a share or one membership. |
| `eridian_share_member` | `PUT`/`DELETE .../members/{node}` (If-Match) | create/change (`set`) or `remove` one membership. |
| `eridian_job_control` | `POST /api/v1/jobs/{id}/retry\|cancel` | retry or cancel an ops job. |
| `eridian_fleet_action` | `GET /api/v1/nodes/{id}` (+health, services, shares), `POST /api/v1/fleet/actions` | bulk node operation on up to 100 nodes. |

Small option sets are schema enums (membership, delivery, connectivity,
role, os, link state, range, scope, alert state/source, job state, share
role, actions, mode); IDs are checked locally (`invalid_argument` naming
the field) and path-escaped.

## Preview, confirmation and concurrency

Write tools (except `eridian_alert_acknowledge`) take `mode` (`preview`,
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
  job cancel. Others apply directly with explicit `revision` (fleet:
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

Job payloads, results and timeline event data are decoded and every value
under a secret-named key (password, secret, token, credential, api_key,
authorization, cookie, private_key, otp, csrf, …) becomes `[redacted]`;
credential-shaped strings (`erdk1_…`) anywhere in job text, remote
enrollment errors and link errors are replaced too, so the core's
whole-result withholding is not triggered by one field. Invitation tokens
are never read. No tool takes a secret argument (the core refuses
secret-named inputs).

## Tests

`go test ./internal/mcpfleet/` — SDK client over in-memory transport,
real controller services (auth, enroll, control, shares, fleet,
telemetry, publish, ops) on httptest with a temp store:

- `TestDiscoveryFollowsGrants` — reader lists only reads, editor all 18;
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
- Unit: confirmation binding/consumption/expiry/bound, redaction,
  share-edit disruption rules.
