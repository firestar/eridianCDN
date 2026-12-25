# Eridian MCP delivery tools

Source: `internal/mcpdelivery/` (module `mcpdelivery.Tools`,
tool list `mcpdelivery.ToolNames`). Builds on the MCP core
(`docs/mcp.md`). Group `delivery` in `eridian_discover`.

## Wiring

`mcpdelivery.Tools` is listed in `internal/mcpmodules/modules.go`, which both
`eridian mcp stdio` and the controller's remote endpoint serve (see
`docs/mcp-guide.md`). `mcpdelivery.Module(Options{Now, ConfirmTTL, Key})` is the
test seam.

## Tools

| Tool | Needs | Controller route(s) | Confirm |
| --- | --- | --- | --- |
| `eridian_delivery_services` | service.read | `GET /api/v1/services` (paged) | — |
| `eridian_delivery_service` | service.read | `GET /services/{id}`, `/targets`, `/rollout`, `/drift` (opt), `/purges` (opt `purges`, card W4: cache policy, purge sequence, history), `GET /zones?service_id` (with cluster.read) | — |
| `eridian_delivery_drafts` | service.read | `GET /api/v1/drafts` (paged, `service_id`) | — |
| `eridian_delivery_draft_preview` | service.read | `GET /drafts/{id}`, `/preview` | — |
| `eridian_delivery_draft_save` | service.edit | `GET /services/{id}` or `/drafts/{id}`, `POST /drafts` or `PUT /drafts/{id}` (If-Match), `/preview` | no (drafts serve nothing) |
| `eridian_delivery_draft_delete` | service.edit | `DELETE /drafts/{id}` (If-Match) | no (applies at once; the published service is not affected) |
| `eridian_delivery_rollout_preview` | service.read | `POST /drafts/{id}/rollout/preview` (eridian.rollout_request/v1 → eridian.rollout_plan/v1, nothing stored) | — |
| `eridian_delivery_publish` | service.edit | `/drafts/{id}`, `/preview`, `POST /drafts/{id}/rollout/preview` (stage cuts in the impact), `POST /drafts/{id}/rollout` (If-Match draft rev; `allow_unprotect`) | yes |
| `eridian_delivery_rollout_action` | service.edit | `GET/POST /services/{id}/rollout/{advance,pause,resume,rollback}` (If-Match; rollback: `allow_unprotect`) | all but pause |
| `eridian_delivery_unpublish` | service.edit | `/services/{id}`, `/targets`, zones, `DELETE /services/{id}` (If-Match; `allow_unprotect`) | yes |
| `eridian_delivery_purge` | service.edit | `POST /services/{id}/purges?dry_run=1` (preview), `POST /services/{id}/purges` | yes |
| `eridian_delivery_drift_reconcile` | service.edit | `GET /services/{id}/drift` (preview), `POST /services/{id}/drift/reconcile` (card W4: redelivers to drifted nodes; the code binds revision + drifted set) | yes (not disruptive) |
| `eridian_delivery_edge_check` | service.read | `POST /services/{id}/edge-check` (eridian.edge_check_request/v1 → eridian.edge_check/v1; asks no edge) | — |
| `eridian_delivery_access_log` | service_log.read (never a default grant) | `GET /services/{id}/access-log` (files per server), `GET /services/{id}/access-log/content?node_id=&tail=` (at most 200 lines; audited) | — |
| `eridian_delivery_signed_link` | service.edit | `POST /services/{id}/signed-links` (eridian.signed_link_request/v1; audited without the URL) | no |
| `eridian_zones`, `eridian_zone` | cluster.read | `GET /api/v1/zones[/{id}]` | — |
| `eridian_zone_save` | cluster.edit | `POST /zones` (create) / `PUT /zones/{id}` (If-Match); `dns` (provider_id, ttl, adopt, families) / `clear_dns` for managed DNS records (v41); `scope` `global` with optional `site_ids` / `clear_site_ids` for global zones (v44: no `site_id`, lookups in any site, nearest site per client) | update only |
| `eridian_zone_delete` | cluster.edit | `DELETE /zones/{id}` (If-Match) | yes |
| `eridian_zone_test` | cluster.read | `POST /zones/{id}/test` (real lookup + edge requests, optional simulation incl. `combined`; global zones: `client_ip` or `client_latitude`+`client_longitude`, trace `geo` with the client location, sites by distance and reason) | — |
| `eridian_zone_route_preview` | cluster.read | `POST /zones/{id}/route-preview` (eridian.route_preview_request/v1 → eridian.route_preview/v1; lookup computes on a private copy, no edge request) | — |
| `eridian_zone_files` | cluster.read | `GET /zones/{id}/files?dir=&lookup_node_id=` (card W4; one lookup's replica index, live) | — |
| `eridian_zone_dns` | cluster.read | `GET /zones/{id}/dns` (eridian.zone_dns_status/v1: records, states, counts) | — |
| `eridian_zone_dns_change` | cluster.edit | `POST /zones/{id}/dns/sync` (action `sync`), `POST /zones/{id}/dns/adopt` (action `adopt`, eridian.zone_dns_adopt/v1), `POST /zones/{id}/dns/sync?remove_previous=true` (action `remove_previous`: records kept at the previous DNS provider; refused with details `reason=not_in_sync` while a replacement is not in sync) | adopt, remove_previous |
| `eridian_geoip` | cluster.read | `GET /geoip` (eridian.geoip_status/v1: state, version, digest, age, last error, next check; "IP geolocation by DB-IP (https://db-ip.com), CC BY 4.0") | — |
| `eridian_geoip_refresh` | cluster.edit | `POST /geoip/refresh` (eridian.geoip_refresh/v1 → 202; background download, last good copy kept) | no (applies at once) |
| `eridian_customers`, `eridian_customer` | customer.read | `GET /customers[/{id}]`, `/usage?period=` | — |
| `eridian_customer_create` | customer.manage | `POST /customers` (infrastructure scope) | no |
| `eridian_customer_update` | customer.edit | `PUT /customers/{id}` (If-Match) | when removing claims/links, tightening quota or switching to suspend |
| `eridian_customer_suspension` | customer.edit | `POST /customers/{id}/suspension` (If-Match) | yes |
| `eridian_customer_delete` | customer.manage | `DELETE /customers/{id}` (If-Match; refused while it owns services) | yes |
| `eridian_cloud_accounts`, `eridian_cloud_account` | cluster.read | `GET /cloud-providers` (with `readiness`, v28), `/cloud-settings`, `/cloud-accounts[/{id}]`, `/catalog` (v1, every region), `/catalog/regions` (`regions=true`), `/dependents` | — |
| `eridian_cloud_account_connect` | cluster.edit | `GET /cloud-providers`, `/cloud-accounts` (preview), `POST /cloud-accounts`: `provider`, `name`, `auth_ref` (a stored `cloud.<provider>` credential or a configured name). The controller checks the access first and stores nothing when it fails | yes (not billable) |
| `eridian_cloud_catalog` | cluster.read | catalog v2: `GET /cloud-accounts/{id}/catalog/regions`, `/catalog/regions/{region}` (filters `q`, `arch`, `os`, `family`, `source`, `gpu`, `vcpu_*`, `memory_*_gib`, `price_max_usd`; `cursor`, `limit`), `/catalog/regions/{region}/image?ref=` (`image_ref`) | — |
| `eridian_cloud_account_action` | cluster.edit | `POST /cloud-accounts/{id}/{check,reconnect,disconnect}`, `DELETE` | disconnect, delete |
| `eridian_cloud_account_settings` | cluster.edit | `PUT /cloud-accounts/{id}/settings` (If-Match; `allowed_regions`, `allowed_sizes`) | yes |
| `eridian_cloud_account_options` | cluster.edit | `GET /credentials/{ref}/options`; with fields `PATCH /credentials/{ref}/options` (v32, If-Match; Azure `vm_sizes`, `disk_sku`, `public_ip`, `locations`, `ssh_public_key`; the client secret never passes and is kept) | yes (when changing) |
| `eridian_cloud_settings` | cluster.edit | `GET /cloud-settings`; with fields `PUT /cloud-settings` (If-Match; high-cost threshold, catalog/price TTLs, v49 `currency_rates` merged per currency, `""` removes one) | yes (when changing) |
| `eridian_cloud_provision` | cluster.edit | `POST /cloud-provisions/estimate`, `POST /cloud-provisions` (`confirm_high_cost=true` needed above the high-cost threshold). The preview lists the inbound firewall (v34 `estimate.firewall`; `impact.summary` lines `inbound firewall: <create\|reuse\|unknown> <security_group\|nsg\|firewall_rule\|cloud_firewall> <name>: tcp <port> from <sources> (open to the internet)`; a planning note becomes a warning). v49: summary lines `provider price <n> EUR per month in total (converted at <rate> USD per EUR)` or `no USD rate set … cannot provision yet`, `the size includes its <n> GiB disk`, `includes <n> TiB of traffic per server per month` | yes (billable) |
| `eridian_cloud_provisions`, `eridian_cloud_provision_status` | cluster.read | `GET /cloud-provisions[/{id}]`; `firewall` is the plan reviewed at creation (v34) | — |
| `eridian_cloud_provision_action` | cluster.edit | `POST /cloud-provisions/{id}/{cancel,retry}`, `/servers/{n}/remove` (If-Match) | yes |
| `eridian_origin_credentials` | cluster.read | `GET /origin-credentials`: stored `origin.s3` credentials (metadata, services and edges using each), names edges still hold in local files, import requests. Create, rotate and import with `eridian_credential_change` ([mcp-fleet.md](mcp-fleet.md)) | — |

Draft origins (card W4): `origin_kind` share|proxy switches the origin explicitly (default: the base's kind, share for a new service); share fields (`share_id`, `origin_path`) on a proxy draft and proxy fields (`endpoints`, `health_check`, `cache`) on a share draft are refused. `endpoints` (name, kind upstream|object, url, host_header, bucket, region, key_prefix, `auth_ref`, timeout_seconds) replace the list; `health_check`, `cache` (every `CachePolicy` field) and `tls` (certificate_id, redirect_http, http2, http3) change only the fields given; `clear` takes `health_check`, `cache`, `tls`.

Cache sync (v42): `cache.sync` {`mode` off|push (schema enum), `max_object_bytes` (0: 64 MiB, at most the policy's), `min_ttl_seconds` (0: 60)} is partial like the rest of `cache`; with push, edges that fill an object from the origin push it to the service's other agent-role edges (one per other site first). The draft preview (`problems`, severity warning, field `cache.sync`) names delivering edges without the agent role and warns when fewer than two can sync. Reads (`eridian_delivery_service`, drafts) show `cache.sync` in the spec; edges report `cache_sync_out`, `cache_sync_in`, `cache_sync_dropped`, `peer_hits` in telemetry. No `/api/v1` route was added (peer routes are `/peer/v1/cache/...`).

Cache to share (v43): `cache.share` {`share_id`, `max_object_bytes` (0: 64 MiB, at most the policy's), `max_total_bytes` (0: 4 GiB per edge)} is partial like the rest of `cache`; `clear` takes `cache.share` to turn it off and keep the other cache settings. Edges that are members of the share write fresh origin fills there (`<folder>/<request path>`, metadata in `.eridian-cache/`) and serve misses from their local copy (`X-Cache-Fill: share`). Saving with a share that does not exist is an error problem (field `cache.share.share_id`); the preview warns (field `cache.share`) about delivering edges that are not members, have no agent role, or receive only. Edges report `cache_share_written`, `cache_share_hits`, `cache_share_dropped`, `cache_share_evicted`. No `/api/v1` route was added.

Edge features (v47, `edge_features.go`): `compression`, `headers` (with `hsts`), `cors`, `signed_urls`, `access`, `rate_limit`, `rules`, `access_log` and `cache.negative`, with the field names of the API.

- **Partial.** Only the fields given change; lists replace the whole list. `clear` takes each setting and the parts `headers.hsts`, `access.deny_ips`, `access.allow_ips`, `access.allow_countries`, `access.deny_countries`. A setting both given and cleared is refused, as is an empty allow list. `unknown_country` goes with the last country list.
- **Nothing is dropped.** The tool works out the change on the typed document and carries it over to the JSON the controller sent, so fields of a newer controller survive, also inside a changed setting or a rule or endpoint of the same name. `notes` lists such fields.
- **Strict.** Draft writes send `?strict=1`. A controller before v47 ignores that and the settings; the tool compares the answer and fails with `setting_not_stored`.
- **Losing protection.** `eridian_delivery_draft_save` and `_draft_preview` return `becomes_public`. `eridian_delivery_publish`, `_rollout_action` (rollback) and `_unpublish` fail with `failed_precondition`, field `allow_unprotect`, `details.reason: unprotect` and a message that says what becomes public. With `allow_unprotect: true` they return the preview (`impact.becomes_public`) and a confirmation code; only then is `?allow_unprotect=1` sent. If the controller finds something that the preview did not show, for example a service the caller may not see, the change is refused.
- **Untrusted lines.** Access log lines come with a notice. Text that looks like an API credential is replaced by `[removed]`; otherwise one request by a visitor would make the server withhold the whole result.
- Signing keys never pass through MCP: `eridian_credential_change` refuses the kind `edge.url_signing`.

Enums are schema enums: listeners (`http`, `https`), routing strategy (also
the items of route preview `strategies`), route-test method and simulation
scenario, rollout action and `disconnected` policy, quota action, cloud roles
(`agent`, `edge`, `lookup`; never `controller`) and share roles.

## Playground tools (card MCP-PG-D)

- **Route preview (PG1)** `eridian_zone_route_preview`: `paths` (1-100,
  replayed in order), `count` (burst length: paths repeat cyclically, at most
  100), `strategy` (instead of the zone's) or `strategies` (side by side) or
  `compare_all` (every strategy; at most one of the three, none = the zone's
  own), `drained_node_ids` (edges drained for the preview only; the controller
  refuses non-edges), `lookup_node_id` (default: first lookup with a listener).
  Returns `eridian.route_preview/v1`: per strategy each step's status and
  selected edge plus per-edge totals and unrouted count. Step `candidates` are
  emptied unless `include_candidates=true` (metrics, rejection reasons).
  `unavailable` when no lookup reported a listener; `failed_precondition`
  from an older lookup.
- **Combined outages (PG2)** `eridian_zone_test`: `down_site_ids`,
  `offline_edge_ids`, `stale_edge_ids`, `offline_lookup_ids` apply at once
  with `simulate=combined` (implied when any list is set and `simulate` is
  omitted). API rules: lists need `combined`, `combined` needs at least one
  list and no `simulate_node_ids`, prefixes and duplicates checked, at most
  64 entries each. The result's `simulation` echoes the sets; every lookup
  offline answers `lookup_unreachable` without asking.
- **Rollout stage preview (PG5)** `eridian_delivery_rollout_preview`: the
  publish strategy fields (`stages` with `percent` and canary `node_ids`,
  `manual`, `bake_seconds`, `stage_timeout_seconds`, `max_failed_nodes`,
  `disconnected`), validated locally like publish. Returns
  `eridian.rollout_plan/v1` (normalized strategy, per-stage `nodes` and
  `cumulative`, each node's stage with `named` canaries, `valid`/`blocked`).
  `eridian_delivery_publish` already takes the same strategy; its preview now
  carries the same plan (`preview.plan`, impact line `stages: 50% releases N
  nodes (N of M) -> ...`, `blocked` as a warning) and binds the per-stage
  counts into the confirmation code (a fleet change between preview and
  confirm gives `impact_changed`).
- Proxy purge preview (PG4) is `eridian_delivery_purge` without confirm;
  X-Cache/Age reach clients through `eridian_zone_test` edge headers.

## Impact preview and confirmation

Confirm-gated tools return

```json
{"applied": false,
 "impact": {"action": "...", "disruptive": true, "billable": false, "summary": ["..."], "warnings": ["..."]},
 "preview": {...},
 "confirmation": {"code": "mcf1....", "expires_at": "...", "instructions": "..."}}
```

and change nothing. Calling again with the same arguments plus
`confirm=<code>` (or `mode: "apply"` with `confirmation`, the fleet tools'
spelling; see [mcp-fleet.md](mcp-fleet.md)) re-reads the state, rebuilds the plan and applies it only
if the code verifies; the answer is `applied: true` with `result`.

- The code is `HMAC-SHA256(process key, tool, credential ID, expiry,
  binding)`; the binding is exactly what will be sent plus the revisions and
  impact figures it was based on (draft revision, service revision, target
  changes, strategy; zone revision and next route; customer revision and
  request; provision request and estimate).
- Refusals are `failed_precondition`, field `confirm`, `details.reason`:
  `confirmation_invalid` (not issued here), `confirmation_expired` (default
  10 minutes), `impact_changed` (other arguments, other credential, or the
  state changed since the preview), `confirmation_used` (single use; released
  again if the apply failed).
- Codes are per process: a restarted server or another replica asks for a new
  preview.
- Cloud provisioning also sends `confirm_monthly_usd_micros` = the previewed
  estimate (the controller refuses with `cost_changed` if prices moved),
  `confirm_currency_rate` = the previewed USD rate of a non-USD provider
  (`currency_rate_changed` if the rate setting moved; v49) and an
  `idempotency_key` derived from the code.

## Versions and tenancy

- Every write is conditional: the tool reads the resource and sends
  `If-Match` with the revision read; `expected_revision` (optional) must
  still be current (`revision_mismatch` otherwise).
- Customer-scoped owners are refused early, with the controller's wording,
  when a draft names a customer outside their scope (`out_of_scope`), when
  they change a customer's claims, links or quota, delete or create
  customers, or lift/reword a suspension (`needs_infrastructure_scope`). The
  controller enforces the same rules on every request; tools needing
  cluster.* or customer.manage are hidden from scoped owners anyway.

## Secrets

No delivery tool takes a secret (the registry refuses secret-like names; see
[mcp.md](mcp.md) for the two exceptions, both fleet tools).
`eridian_cloud_account_connect` names a stored credential by `auth_ref`; store its
secret first with `eridian_credential_change`. Proxy origin endpoints name their stored
origin credential by `auth_ref` (the spec's `credential_ref`; card W4), never
the secret. Outputs pass through the core's credential screening.

## Tests

`internal/mcpdelivery/edge_features_test.go` covers the edge features: partial edits
and `clear`, unknown settings of a newer controller, an older controller that drops a
setting, `allow_unprotect` for publish, rollback and unpublish, edge check, access
logs (permission, untrusted lines, bounds) and signed links (real route, each link
verified by the edge check).

`internal/mcpdelivery/delivery_test.go` drives the SDK client against a real
controller handler (auth, team, publish + rollout + purge, tenancy, routing,
enrollment, cloud with the in-process fake provider) seeded with a site,
lookup, edge and share in a temp store:

- registration order/group, read-only vs write discovery by grant;
- draft → preview → publish (manual 2 stages) with invalid, other-argument,
  other-credential and replayed codes refused; pause (direct), rollback
  (confirmed); unpublish with stale code after a concurrent change and
  `expected_revision` mismatch;
- confirmation expiry (clock seam);
- zones: create, schema enum refusal, no-op refusal, update preview with a
  concurrent change refused, route test with simulation, delete;
- `playground_test.go`: route preview against an in-process fake lookup
  (listener seeded in the store) checking the forwarded burst (count
  repetition, compare_all, single strategy, two strategies, zone default,
  drains, zone host name), candidate trimming, `unavailable` before a
  listener, and 11 argument refusals that never reach the lookup; combined
  route tests (explicit and implied scenario, every lookup offline) and 8
  combined refusals; rollout preview (strategy echo with defaults, stage
  counts, invalid strategies, not found, nothing stored) and publish showing
  and binding the stage plan;
- customers: create, safe rename (direct), claim removal naming the affected
  service, quota tightening (confirmed), usage period validation, suspend and
  resume, delete refused while owning services; a customer-scoped operator's
  tool list, scoped listing and scope refusals;
- cloud: overview without secrets, catalog, estimate-only preview creates
  nothing, changed quantity refused, confirmed provision (idempotency key,
  placement), single use, cancel, check, disconnect, provisioning refused on a
  disconnected account.
