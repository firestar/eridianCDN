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
| `eridian_delivery_service` | service.read | `GET /services/{id}`, `/targets`, `/rollout`, `/drift` (opt), `GET /zones?service_id` (with cluster.read) | — |
| `eridian_delivery_drafts` | service.read | `GET /api/v1/drafts` (paged, `service_id`) | — |
| `eridian_delivery_draft_preview` | service.read | `GET /drafts/{id}`, `/preview` | — |
| `eridian_delivery_draft_save` | service.edit | `GET /services/{id}` or `/drafts/{id}`, `POST /drafts` or `PUT /drafts/{id}` (If-Match), `/preview` | no (drafts serve nothing) |
| `eridian_delivery_draft_delete` | service.edit | `DELETE /drafts/{id}` (If-Match) | no |
| `eridian_delivery_publish` | service.edit | `/drafts/{id}`, `/preview`, `POST /drafts/{id}/rollout` (If-Match draft rev) | yes |
| `eridian_delivery_rollout_action` | service.edit | `GET/POST /services/{id}/rollout/{advance,pause,resume,rollback}` (If-Match) | all but pause |
| `eridian_delivery_unpublish` | service.edit | `/services/{id}`, `/targets`, zones, `DELETE /services/{id}` (If-Match) | yes |
| `eridian_delivery_purge` | service.edit | `POST /services/{id}/purges` | yes |
| `eridian_zones`, `eridian_zone` | cluster.read | `GET /api/v1/zones[/{id}]` | — |
| `eridian_zone_save` | cluster.edit | `POST /zones` (create) / `PUT /zones/{id}` (If-Match) | update only |
| `eridian_zone_delete` | cluster.edit | `DELETE /zones/{id}` (If-Match) | yes |
| `eridian_zone_test` | cluster.read | `POST /zones/{id}/test` (real lookup + edge requests, optional simulation) | — |
| `eridian_customers`, `eridian_customer` | customer.read | `GET /customers[/{id}]`, `/usage?period=` | — |
| `eridian_customer_create` | customer.manage | `POST /customers` (infrastructure scope) | no |
| `eridian_customer_update` | customer.edit | `PUT /customers/{id}` (If-Match) | when removing claims/links, tightening quota or switching to suspend |
| `eridian_customer_suspension` | customer.edit | `POST /customers/{id}/suspension` (If-Match) | yes |
| `eridian_customer_delete` | customer.manage | `DELETE /customers/{id}` (If-Match; refused while it owns services) | yes |
| `eridian_cloud_accounts`, `eridian_cloud_account` | cluster.read | `GET /cloud-providers`, `/cloud-accounts[/{id}]`, `/catalog`, `/dependents` | — |
| `eridian_cloud_account_action` | cluster.edit | `POST /cloud-accounts/{id}/{check,reconnect,disconnect}`, `DELETE` | disconnect, delete |
| `eridian_cloud_provision` | cluster.edit | `POST /cloud-provisions/estimate`, `POST /cloud-provisions` | yes (billable) |
| `eridian_cloud_provisions`, `eridian_cloud_provision_status` | cluster.read | `GET /cloud-provisions[/{id}]` | — |
| `eridian_cloud_provision_action` | cluster.edit | `POST /cloud-provisions/{id}/{cancel,retry}`, `/servers/{n}/remove` (If-Match) | yes |

Enums are schema enums: listeners (`http`, `https`), routing strategy,
route-test method and simulation scenario, rollout action and `disconnected`
policy, quota action, cloud roles (`agent`, `edge`, `lookup`; never
`controller`) and share roles.

## Impact preview and confirmation

Confirm-gated tools return

```json
{"applied": false,
 "impact": {"action": "...", "disruptive": true, "billable": false, "summary": ["..."], "warnings": ["..."]},
 "preview": {...},
 "confirmation": {"code": "mcf1....", "expires_at": "...", "instructions": "..."}}
```

and change nothing. Calling again with the same arguments plus
`confirm=<code>` re-reads the state, rebuilds the plan and applies it only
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
  estimate (the controller refuses with `cost_changed` if prices moved) and an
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

No input takes a secret (the registry refuses secret-like names). Cloud
accounts are connected in the console (credential references name controller
configuration, never contents); proxy origin endpoints, cache and TLS are
kept from the base spec by `eridian_delivery_draft_save` and edited in the
console. Outputs pass through the core's credential screening.

## Tests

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
- customers: create, safe rename (direct), claim removal naming the affected
  service, quota tightening (confirmed), usage period validation, suspend and
  resume, delete refused while owning services; a customer-scoped operator's
  tool list, scoped listing and scope refusals;
- cloud: overview without secrets, catalog, estimate-only preview creates
  nothing, changed quantity refused, confirmed provision (idempotency key,
  placement), single use, cancel, check, disconnect, provisioning refused on a
  disconnected account.

## Gaps

- No tool creates proxy-origin services or edits proxy endpoints, cache
  policy or TLS (credential references); share-origin services only.
- No tool connects cloud accounts (credential references are operator
  configuration).
- Zone file listing (`GET /zones/{id}/files`) and service purge history are
  not exposed.
