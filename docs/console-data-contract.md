# Console data contract (v25 redesign)

Backend data added for the redesigned console (gap list:
`console-design-gaps.md`, "Data the API lacks"). Every addition is
additive and optional: absent fields mean "not reported / not known",
never zero. Nodes on older agent versions report nothing new, so their
fields are omitted. TS types: `web/src/api/types.ts` (all optional).

## 1. Telemetry: p95 latency and the 15m range

`GET /api/v1/telemetry?range=15m|1h|6h|24h` (fleet, `eridian.fleet_telemetry/v1`)
and `GET /api/v1/nodes/{id}/telemetry?range=...` (`eridian.node_telemetry/v1`).

- New range `15m`: `bucket_seconds: 60`, 15 points. `1h`/`6h`/`24h` keep
  their 300 s buckets. 15m history is in controller memory only (lost on
  controller restart; refills in 15 minutes).
- `points[].latency_p95_ms?: number` — p95 request duration in the bucket,
  from the agents' latency histograms summed over the bucket (fleet: over
  every reporting node). Omitted when no node in the bucket sent a
  histogram or it had no requests.
- `sites[].latency_p95_ms?: number` — per site over the whole range.
- Agents report `telemetry.edge.latency_buckets: number[]` (cumulative
  counts per bound of `LatencyBoundsMs` = 1, 2, 5, 10, 25, 50, 100, 250,
  500, 1000, 2500, 5000, 10000 ms, plus one overflow slot). p95 is
  linearly interpolated inside the bucket that holds it; overflow reports
  the last bound.

## 2. Node CPU and memory

- Heartbeat: `telemetry.host?: { cpu_ratio?: number, mem_ratio?: number }`
  (0–1). Linux: `/proc/stat` (delta between heartbeats) and
  `/proc/meminfo` (`1 - MemAvailable/MemTotal`). Windows: memory via
  `GlobalMemoryStatusEx`, CPU via `GetSystemTimes` deltas. Other
  platforms / first sample (CPU needs two) omit the field.
- `NodeHealth` (`GET /api/v1/nodes/{id}/health`, `GET /api/v1/node-health`,
  `GET /api/v1/fleet` → `items[].health`): `cpu_ratio?`, `mem_ratio?`
  (last heartbeat that carried them).
- Node telemetry `points[].cpu_ratio?`, `points[].mem_ratio?` (last gauge
  in the bucket; fleet points: mean over nodes that reported one).

## 3. Per-service request rate and egress

- `GET /api/v1/services` page gains `rates?: { [service_id]: ServiceRate }`.
- `GET /api/v1/services/{id}/targets` (`eridian.service_resolution/v1`)
  gains `rate?: ServiceRate`.
- `GET /api/v1/telemetry/services` → `eridian.service_rates/v1`
  `{ schema, window_seconds, items: ServiceRate[] }` (cluster.read).
- `ServiceRate = { service_id, rps: number, egress_bps: number,
  window_seconds: number }`: requests per second and response bytes per
  second (bytes, not bits) over the last 5 complete minutes, from the edge
  usage counters in heartbeats. Services no edge reported usage for in
  the window are absent (unknown), not 0.
- Cache sync (v42): the same document gains `cache_sync?: { window_seconds,
  nodes: [{ node_id, cache_sync_out, cache_sync_in, cache_sync_dropped,
  peer_hits, cache_hits }] }`: each edge's sync counters and cache hits
  summed over the last hour (node ID order; edges without cache activity
  and the whole object when there is none are absent). Edges count sync
  over all their services, so a service's figures are the sum over its
  target edges. Node and fleet telemetry points and fleet `sites[]` gain
  `cache_sync_out?`, `cache_sync_in?`, `cache_sync_dropped?`, `peer_hits?`
  (omitted while zero; `peer_hits` is part of `cache_hits`).
- Cache to share (v43): `cache_sync.nodes[]` entries, telemetry points and
  fleet `sites[]` gain `cache_share_written?`, `cache_share_hits?`,
  `cache_share_dropped?`, `cache_share_evicted?` (omitted while zero;
  `cache_share_hits` is part of `cache_hits`); a node with only share
  activity is listed. The service spec gains `cache.share?: { share_id,
  max_object_bytes, max_total_bytes }`.

## 4. Share transfer rate, conflicts and stalled transfers

- `GET /api/v1/shares` page gains
  `stats?: { [share_id]: { transfer_bps?: number, conflicts: number, stalled_members?: number } }`
  and `conflicts?: number` (fleet-wide open conflicts over every share,
  not only this page), `shares_with_conflicts?: number` and
  `stalled_transfers?: number` (fleet-wide stalled members over every
  share).
- `GET /api/v1/shares/{id}` is unchanged; use
  `GET /api/v1/telemetry/shares` → `eridian.share_rates/v1`
  `{ schema, window_seconds, items: [{ share_id, transfer_bps }] }`.
- `transfer_bps`: bytes received per second by the share's members over
  the last 5 complete minutes, from per-share counters agents add to
  heartbeat share reports (`shares[].received_bytes`, cumulative). Absent
  when no member reported the counter.
- `conflicts`: sum of the members' last reported `conflict_count` (same as
  `GET /api/v1/shares/{id}/conflicts` `total`).
- `stalled_members` / `stalled_transfers`: members that are `active`,
  report pending replication work (`pending > 0`) and have received no
  bytes for that share for more than 5 minutes (since their last progress,
  or since the controller first saw the counter). Absent when the
  controller has no telemetry wired. Progress times are controller memory:
  after a controller restart no member counts as stalled for 5 minutes.
  Link lists (`/api/v1/telemetry/links`) carry no stalled count: a link has
  no pending-work figure; use `state` (`degraded` / `failing`) there.

## 5. Sites: location and shares affected

`eridian.site/v1` (`GET/POST/PUT /api/v1/sites[/{id}]`) gains:

- `city?: string`, `latitude?: number`, `longitude?: number`,
  `location_source?: "override" | "builtin"`.
- Override: `eridian.site_request/v1` accepts optional `city`,
  `latitude`, `longitude` (both coordinates or neither; −90..90 /
  −180..180). Stored on the site.
- Built-in: when no override is stored, a site whose name is (or starts
  with) a known 3-letter code gets the city and coordinates from a
  built-in table (`apiv1.LookupSiteLocation`): IATA airport codes (`SFO`,
  `FRA`, `NRT` …) and IATA metropolitan codes (`LON`, `NYC`, `TYO`, `PAR`,
  `SAO`, `RIO`, `MIL`, `ROM`, `BER`, `MOW`, `STO`, `CHI`, `WAS`, `YTO`,
  `YMQ`, `BUE`, `SEL`, `OSA`, `BJS`, `SHA`, `JKT`, `BUH`, `REK`, `DTT`).
  Matches `SFO`, `sfo-1`, `FRA edge`; unknown codes: fields omitted. Every
  `tools/fleetfixture` site resolves (tested).
- `shares_affected?: number` (responses only): distinct shares with a
  membership on a node of this site that is stale or offline. Omitted
  when 0. Per offline server: `GET /api/v1/fleet` `items[].shares` already
  counts that node's memberships.

## 6. Users: last_active

`eridian.user/v1` (`GET /api/v1/users`, `/users/{id}`, `/me`) gains
`last_active?: string` (RFC3339): the latest authenticated request of
the user, i.e. the newest `last_seen_at` of the user's sessions or
`last_used_at` of the user's API credentials. Those are already written
at most once per minute per session / credential, so last_active is up
to a minute stale and adds no writes (the user document and its ETag do
not change). Absent for users with no session or credential use on
record. It is a response field only; it is ignored in requests.

## 7. CDN events feed (latency incidents)

`GET /api/v1/telemetry/events?after=<cursor>&limit=<n>` (cluster.read) →
`eridian.cdn_event_page/v1`:

```
{ schema, items: CDNEvent[], next_cursor? }
CDNEvent = { id: string, at: string (RFC3339), site_id: string,
  kind: "latency.open" | "latency.escalate" | "latency.recover",
  severity: "warning" | "critical" | "info",
  latency_ms: number, latency_p95_ms?: number, threshold_ms: number,
  requests: number }
```

Newest first; `after` is the `id` of the last item of the previous page;
`limit` default 50, max 500. Evaluated per site on each complete 60 s
bucket: p95 (mean when no node sent a histogram) at or above the
degraded latency (500 ms default) opens a warning, at or above twice that
escalates to critical, below it recovers. Sites with no requests in the
minute keep their state. The feed is kept in controller memory (last 1000
events).

## 8. Retry reachable (pending configuration)

`POST /api/v1/config/retry-reachable` (cluster.edit; session + CSRF like
every write) with optional body `eridian.config_retry_request/v1`
`{ schema, node_ids?: string[] }` (empty: every node) →
`eridian.config_retry_result/v1`:

```
{ schema, revision: number,            // snapshot revision targeted (max desired)
  retried: string[],                   // online nodes not in sync: woken to fetch now
  skipped: [{ node_id, reason: "offline" | "stale" | "unknown" | "in_sync" }] }
```

Rebuilds snapshots, then wakes the parked control polls of online,
out-of-sync nodes so they fetch their snapshot at once. Audited as event
`config.retry_reachable` (data: retried, skipped counts). No If-Match
(nothing versioned to match); a stale `If-Match` is ignored.

## 9. Enrollment direction

`eridian.node/v1` gains `enrollment_direction?: "incoming" | "outgoing" |
"cloud"`: incoming = the node enrolled with an invitation token (server →
Eridian); outgoing = the controller enrolled it via a remote target
(Eridian → server); cloud = provisioned by a cloud provision. Nodes
enrolled before this change omit it.

## 10. Share file upload and delete (v45)

Used by the upload area of the share Files tab (`web/src/shares/Upload.tsx`,
`uploads.ts`: XMLHttpRequest for upload progress, one file at a time).
Both routes need `cluster.edit` (session + CSRF header like every write).

`PUT /api/v1/shares/{id}/files/{path...}` — body: the raw file bytes
(`fetch(url, {method: "PUT", body: file})`; the browser sets
Content-Length from a `File`/`Blob`; chunked bodies get 411). Path:
share-relative with `/`, each segment URI-encoded; same rules as file names
shown in the Files tab (no `..`, `.eridian*`, Windows-reserved names).
Optional: `?member=<node_id>` (a combobox of the share's
`read_write`/`send_only` members; default: the controller picks),
`If-None-Match: *` ("don't overwrite"), `X-Eridian-Mtime` (RFC 3339, e.g.
the File's `lastModified`), `X-Eridian-Sha256` (hex; optional integrity
check). Answer `eridian.share_file_upload/v1`:

```
{ schema, share_id, path, member_node_id, size: number, sha256: string, replaced: boolean }
```

201 created, 200 replaced. Errors (standard envelope): 400
invalid_argument (path, headers, SHA-256 mismatch), 409 already_exists
(If-None-Match), 411 (no Content-Length), 413 invalid_argument with
`details.max_bytes` (above `shares.upload_max_bytes`; read the limit from
`GET /api/v1/settings/cluster` values or the catalog default to refuse
big files before sending), 422 failed_precondition (no member can write:
the message lists each member's reason — receive_only, paused, offline,
old agent, folder not active; share paused; path excluded; read-only
mount), 503 unavailable (member did not pick it up within 30 s, stream
broke). Uploads are synchronous: the answer comes after the member
fsynced and verified the file; show progress from the browser's upload
progress. The file reaches the other members by normal replication (the
Files tab shows it once members report it).

`DELETE /api/v1/shares/{id}/files/{path...}` (`?member=` optional) →
`eridian.share_file_delete/v1` `{ schema, share_id, path, member_node_id,
size }`; 404 when that member has no such file, 422 for folders.

Setting `shares.upload_max_bytes` (section `shares`, int bytes, default
536870912, 1..4294967296) appears in the settings catalog; the rail lists
section `shares` under Controller and `geoip` under Delivery
(`settings/layout.ts`).
Audit events: `share.file_uploaded`, `share.file_deleted` (subject the
share; data path, node_id, size, sha256, replaced).

## 11. Edge features (v47)

Types: `web/src/delivery/edge/types.ts`; design: `edge-features-contract.md`.

- `service`, `service_request` and draft `spec` have the optional fields `compression`,
  `headers`, `cors`, `signed_urls`, `access`, `rate_limit`, `rules`, `access_log` and
  `cache.negative`. Absent means off. Do not add defaults to a service that is edited.
- Service and draft writes: always send `?strict=1`. The answer may have
  `unknown_fields: string[]` (also in the header `Eridian-Unknown-Fields`). Errors carry
  the JSON path in `field`, such as `access.deny_ips[2]`.
- `failed_precondition` (422) with `details.reason: "unprotect"` and `details.fields`:
  the change takes protection away. Ask, then repeat with `?allow_unprotect=1`. This
  holds for PUT and DELETE of services, rollout start and rollback.
- `service_preview.protection?: {added?: string[], removed?: string[]}` and
  `rollout_plan.warnings?: string[]`. With `added`, preselect one stage.
- Preview problems have `details.reason`; new ones include `unsupported` (with
  `details.feature`), `country_database_loading` (error until the servers have it; poll
  the preview), `country_database_traffic` (`servers`, `database_bytes`, `total_bytes`,
  `attribution`: show it), `client_address`, `cors_zone`, `lookup_unsupported`,
  `signed_over_http`, `cached_with_old_ttl`.
- `service_resolution.targets[].state` can be `unsupported`, with `missing: string[]` and
  `message`. Rollout nodes and `progress` have `unsupported`, too; it does not hold a
  stage.
- Signing keys are stored credentials of kind `edge.url_signing`, data `{"key"}`. The
  browser makes the key and shows it once. A key in use can be neither replaced nor
  deleted (422, `credential_in_use`).

| Route | Permission | Answer |
| --- | --- | --- |
| `POST /api/v1/services/{id}/signed-links` | `service.edit` | 201 `eridian.signed_link/v1` {`url`, `expires_at`}, `no-store`; unknown request fields are refused |
| `POST /api/v1/services/{id}/edge-check` | `service.read` | `eridian.edge_check/v1`: `status`, `complete`, `location?`, `steps[]` {`step`, `result` pass/stop/not_used/not_checked, `reason?`, `message?`}, `rule?`, `cache?`, `headers[]`, `notes[]` |
| `GET /api/v1/services/{id}/access-log` (`node_id`, `limit`) | `service_log.read` | `eridian.access_log_list/v1`: per server `state` (ok, offline, unsupported, error) and `log` {`files[]`, `total_bytes`, `oldest_at?`, `paused?`, `dropped?`} |
| `GET /api/v1/services/{id}/access-log/content?node_id=` with `file=` or `tail=` (1 to 1000) | `service_log.read` | JSON lines (`eridian` type `AccessLogLine`), as a download; lines are untrusted text |

`complete: false` in an edge check means that a step was `not_checked`; say which.
Events: `service.updated` has `changed_fields` and `protection`; new are
`service.protection_removed`, `service.link_created` and `service.access_log_read`.

## Not covered

Gap items 9, 10, 14, 15, 18 (storage price, files served per zone, ad-hoc outgoing enrollment, setup preflight, link replay) are
out of scope of this change.

## Global zones and IP geolocation (contract v44)

- Zones: `scope?: "site" | "global"` (absent on records before v44 means
  site; responses normalize to `site`), `site_ids?: string[]` (global
  only), `site_id` empty for global zones. Show global zones without a
  site; offer scope as a dropdown (site, global) and `site_ids` as a
  searchable multi-select of sites.
- Route tests: `client_ip?: string` or `client_location?: {latitude,
  longitude}`; trace `geo?: { reason: "nearest_to_client" | "lookup_site",
  detail?, client_location?: { source: "ip" | "request", ip?, country?,
  city?, latitude, longitude }, sites: [{ site_id, name?, distance_km
  (-1: unknown), selected? }], selected_site_id?, database? }`. Lookups
  add `X-Eridian-Site: <site name>` to global redirects.
- `GET /api/v1/geoip` → `eridian.geoip_status/v1`: `state` (ok, missing,
  stale, disabled, not_needed), `enabled`, `needed`, `version?`,
  `sha256?`, `size?`, `source_url?`, `built_at?`, `downloaded_at?`,
  `checked_at?`, `error?`, `age_days?`, `next_check?`, `attribution`.
  `POST /api/v1/geoip/refresh` (`eridian.geoip_refresh/v1`) → 202 with the
  status. Settings section `geoip` (keys `geoip.enabled`,
  `geoip.url_template`, `geoip.refresh_interval`).
- Attribution (required by the database's CC BY 4.0 licence; show it
  wherever client locations or the database status appear, as returned in
  `attribution`): **IP geolocation by DB-IP (https://db-ip.com), CC BY 4.0**.

## DNS domains and nameservers (contract v48, release 1.3.0)

Binding contract: `docs/dns-contract.md` (sections 3-8 and 13). What the
console reads and writes:

- Domains: `GET /api/v1/dns/domains` → `Page[eridian.dns_domain/v1]`
  (`backend`, `q`, `limit`, `cursor`); `name` is ASCII (punycode), show
  `display_name` when present; `backend` `eridian` | `provider` (a select);
  `delegation` (`unchecked`, `ok`, `not_delegated`, `mismatch`, `lame`,
  `stale_serial`, `error`); `serial`, `record_sets`, `revision` (ETag).
  `POST` / `PUT` (If-Match) `eridian.dns_domain_request/v1`; name and
  backend never change. `DELETE` (If-Match) after a confirmation dialog.
- Records: `GET .../records` → `eridian.dns_record_list/v1` (`items` sorted
  by name then type; `owner` `user` | `zone` | `acme` | `system`,
  `owner_ref`, `read_only`, `read_only_reason`, `proxied`, `version`;
  `read_at` and `warnings` for provider domains). Record values, TXT above
  all, are untrusted text: render as text, never as markup.
- Changes: `POST .../changes/preview` then `POST .../changes` with the same
  `eridian.dns_change_set/v1` and `expected_revision` = the previewed
  `revision`; problems block Apply; `revision_mismatch` (412) means preview
  again. Result `history_seq` (hosted).
- History: `GET .../history` (newest first, cursor); Undo = `POST
  .../history/{seq}/undo` (a preview with `change_set` and `undo_of`), then
  apply that change set.
- Import: `POST .../import` (`eridian.dns_import_request/v1`: `source`
  zonefile | provider, `content` up to 4 MiB or `provider_id`, `mode`
  merge | replace) → preview with `change_set` and `skipped`; apply as
  above. Export: `GET .../zonefile` (`text/dns`, download).
- Registrar: `GET .../delegation` (`nameservers[]` with `addresses`, `glue`,
  `problems`; ordered `instructions`; last `check`), `POST
  .../delegation/check` (`dns.edit`), `POST .../move-check?name=` (move
  check, `eridian.dns_move_check/v1`).
- Status: `GET .../status` per assigned server (`serving`, `loading`,
  `stale`, `expired`, `error`, `not_serving`, `offline`, `unsupported`).
- Nameservers: `GET /api/v1/dns/nameservers` (`supported`, `enabled`,
  `public_name`, `listen`, `addresses`, `domain_ids`, `problems`, `report`).
  Writes go to the server's node settings
  (`PUT /api/v1/nodes/{id}/agent-settings`, keys `nameserver.enabled`,
  `nameserver.public_name`, `nameserver.listen`). Turning off (or
  decommissioning, revoking, draining) a server assigned to a hosted domain
  is refused with `failed_precondition`, details `reason`
  `nameserver_assigned` and `domains`, until the console repeats the request
  with `?confirm_nameserver=true` after the user confirmed.
- Permissions: `dns.read` (viewers and up), `dns.edit` (operators and
  owners); nameserver settings need `cluster.edit`.

## Automatic nameserver names (contract v50)

Binding contract: `docs/dns-contract.md` section 22.

- Setting `dns.nameserver_domain` (cluster settings, new section `dns`):
  `type: "string"` with `ref?: "dns_domain"` in the catalog. A key with `ref`
  is never a text input: render a searchable list of `GET
  /api/v1/dns/domains` (`value` the domain's `id`) plus "none" (`""`). Show
  the `warnings` of `POST /api/v1/settings/cluster/validate` before saving a
  change: it renames nameservers. Errors: `invalid_argument`, field
  `values.dns.nameserver_domain`.
- `GET /api/v1/dns/nameservers`: list fields `nameserver_domain_id?`,
  `nameserver_domain_name?` (absent: off); item fields
  `public_name_source?: "manual" | "auto"`, `number?: int`,
  `record_state?: "in_sync" | "pending" | "clash" | "error"`,
  `record_error?: string`, `record_found?: [{type, values, owner?,
  owner_ref?, read_only?, proxied?}]` and `can_take_over?: true` (both with
  `clash`). `public_name` is the effective name. To override it write
  `nameserver.public_name` in the server's node settings; remove the value (or
  write `""`) to return to the automatic name.
- `POST /api/v1/dns/nameservers/{node_id}/take-over` (`dns.edit`, no body)
  → the same list. Offer it only with `can_take_over`, after a confirmation
  that shows `record_found`. `failed_precondition` details `reason`:
  `feature_off`, `no_record_name`, `duplicate_public_name`,
  `no_public_address`, `not_replaceable`.
- Record lists have a new `owner` `nameserver` (`owner_ref` a server ID) on
  provider domains: read-only like `zone`.
- Deleting the chosen domain: `failed_precondition`, details `reason`
  `nameserver_domain`; link to the setting.
- Saving or rolling back `dns.nameserver_domain` so that nameservers are
  renamed or lose their name: `failed_precondition`, field
  `confirm_nameserver`, details `reason` `nameserver_renamed`, `servers` (a JSON
  array in a string: `[{node_id, node_name, from, to}]`, `to` `""` for no
  name), `server_count`, `domains` and `domains_without_nameservers`
  (comma-separated, may be empty). Show them, then repeat the request with
  `?confirm_nameserver=true`. Validate warns in exactly the same cases.
- The same refusal answers `PUT /api/v1/nodes/{id}/agent-settings` (and its
  rollback) when it types a name another server has automatically: that server
  is in `servers` with the name it gets. A name typed on two servers:
  `invalid_argument`, field `values.nameserver.public_name`.
- Changing that key needs `dns.edit` besides `cluster.edit`
  (`permission_denied`, details `permission` `dns.edit`): make it read-only
  without it.
- Alert conditions (source `dns`, subject the server):
  `dns_nameserver_clash` (other records hold the name; link to the
  take-over) and `dns_nameserver_record` (its records cannot be kept).

## Site delivery mode (contract v51)

Binding contract: `docs/site-mode-contract.md` (sections 8 and 10). Until
package S1 is built the controller refuses site mode (below); the console
may build the controls against that answer.

- `service`, `service_request` and draft `spec`: optional `delivery?: { mode:
  "files" | "site", max_body_bytes?: number, dns?: { provider_id, ttl?,
  adopt?, families?: "dual" | "ipv4" } }`. Absent means files; a service read
  back never has `{mode: "files"}` alone (it is stored as absent). Do not add
  `delivery` to a service that is edited in files mode.
- Proxy endpoints: `host_from_client?: boolean` (site mode, upstream
  endpoints, never with `host_header`).
- Controls: mode as a select (two values); body limit as a select of sizes;
  DNS provider as a searchable combobox of `GET /api/v1/dns-providers`; TTL
  and families as selects. In site mode hide `cache.default_ttl_seconds`
  (must be 0), `override_origin` and cache to share.
- Errors: `invalid_argument` with the JSON path in `field`
  (`delivery.mode`, `delivery.max_body_bytes`, `delivery.dns.provider_id`,
  `delivery.dns.ttl`, `delivery.dns.families`, `origin.kind`,
  `origin.endpoints[i].kind`, `origin.endpoints[i].host_from_client`,
  `cache.default_ttl_seconds`, `cache.share`). `failed_precondition` (422)
  `details.reason`: `feature_not_built` (field `delivery.mode`, this version
  cannot serve sites yet), `unsupported` (preview; `details.feature`
  `site_delivery`), `site_mode` (zone route for a site service),
  `site_has_zones` (`details.zone_ids`). `conflict` (409) `details.reason`:
  `zone_hostname`, `site_domain`, `edge_domain`, `domain_dns_owner`.
- Preview reasons: `site_signed`, `site_origin_security`,
  `site_domain_shared`.
- `service_resolution.targets[].state` `unsupported` with `missing:
  ["site_delivery"]`: the server runs a version without site delivery.
- Zones: leave site services out of the zone editor's service picker.

| Route | Permission | Answer |
| --- | --- | --- |
| `GET /api/v1/services/{id}/dns` | `service.read` | `eridian.service_dns_status/v1`: `dns?`, `provider_name?`, `provider_kind?`, `records[]` {`name`, `type`, `role` `site` or `stale`, `node_ids`, `node_names`, `wanted`, `found`, `state` (`in_sync`, `pending`, `creating`, `updating`, `removing`, `conflict`, `error`, `no_address`, `kept`), `reason?`, `managed`, `checked_at?`, `changed_at?`}, `in_sync`, `conflicts`, `errors`, `pending`, `last_sync?`, `next_sync?`, `last_error?` |
| `POST /api/v1/services/{id}/dns/adopt` | `service.edit` (+ `dns.edit` for provider kind `eridian`) | body `eridian.zone_dns_adopt/v1` {`name`, `type`}; answer the status. Offer it on `conflict` after a confirmation |

Alert conditions (source `service_dns`, subject the service):
`service_dns_conflict`, `service_dns_error`, `service_dns_no_edge` (no edge may
serve the site; the records keep their last values, state `kept`). Record
lists show the sets with owner `service` (`owner_ref` the service): read-only
like `zone`.
