# Eridian MCP DNS tools

Source: `internal/mcpdns` (module `mcpdns.Tools`, card D7 of the DNS
contract `docs/dns-contract.md`, section 14). Registered in
`internal/mcpmodules/modules.go` after the delivery tools; both transports
(`eridian mcp stdio`, the controller's `/mcp`) serve them. Guide topics:
`dns-hosting`, `dns-editor`, `troubleshoot-dns`.

## Wiring

Every tool calls the controller's DNS API (`internal/dnshost`, contract 8.1)
as the credential's owner; the controller checks `dns.read` / `dns.edit`
(and `cluster.edit` for node settings) again. Tools take `domain` as a
`dnsd_...` ID or the domain name (ASCII or Unicode, any case, trailing dot
allowed). Discovery lists them in group `delivery`.

## Tools

| Tool | Permissions | Controller routes | Confirmation |
| --- | --- | --- | --- |
| `eridian_dns_domains` | dns.read | `GET /dns/domains` (paged: backend, q, cursor), `GET /dns/domains/{id}`, `GET /dns/domains/{id}/status` (hosted) | — |
| `eridian_dns_domain_change` | dns.edit | `POST /dns/domains` (create), `PUT /dns/domains/{id}` (update, If-Match), `DELETE /dns/domains/{id}` | delete; update that drops a nameserver |
| `eridian_dns_records` | dns.read | `GET /dns/domains/{id}/records` (name, type, q), paged by the tool; action `answers`: `GET /dns/domains/{id}/answers?name=&type=` (eridian.dns_answer_check/v1, card D6: each nameserver asked live; `match`, `different`, `missing`, `absent`, `answered`, `not_authoritative`, `refused`, `unreachable`; `next` sums it up) | — (queries only) |
| `eridian_dns_changes` | dns.edit | `POST .../changes/preview`, then `POST .../changes`; with `undo_of` and no changes `POST .../history/{seq}/undo` first | always (preview → code → apply) |
| `eridian_dns_history` | dns.read | `GET .../history` (paged), `POST .../history/{seq}/undo` (action `undo_preview`; changes nothing) | — |
| `eridian_dns_import` | dns.edit | `POST .../import`, then preview and apply of its change set (kind `import`) | always |
| `eridian_dns_zonefile` | dns.read | `GET .../zonefile` (returned in parts: `offset`, `max_bytes`, `next_offset`) | — |
| `eridian_dns_delegation` | dns.read | `GET .../delegation` (registrar names, glue, instructions, last check) | — |
| `eridian_dns_delegation_check` | dns.edit | `POST .../delegation/check` (action `check`), `POST .../move-check?name=` (action `move_check`) | — (queries only) |
| `eridian_dns_nameservers` | dns.read | `GET /dns/nameservers` (paged by the tool, `node_id` filter); with automatic names also `nameserver_domain_id`/`_name` and per server `public_name_source`, `number`, `record_state`, `record_error`, `record_found`, `can_take_over` | — |
| `eridian_dns_nameserver_change` | cluster.edit, dns.read | `GET`/`PUT /nodes/{id}/agent-settings` (keys `nameserver.enabled`, `nameserver.public_name`, `nameserver.listen`); action `take_over_records`: `POST /dns/nameservers/{node_id}/take-over` (also needs dns.edit) | disable, new public name or listen address on a server assigned to a domain; a public name another server has automatically; take_over_records always |

Automatic names (contract section 22): with the cluster setting
`dns.nameserver_domain`, `enable` needs no name, `set_public_name` overrides
the automatic one and an empty `public_name` returns to it. A name another
server has automatically can be typed after a confirmation: that server gets
the lowest free number. Choose the domain
with `eridian_settings_set` (document `cluster`; needs `dns.edit` too).

## Preview and confirmation

The protocol is the delivery tools' (`docs/mcp-delivery.md`): a gated call
returns `applied: false`, the impact (`action`, `disruptive`, `summary`,
`warnings`), the preview and `confirmation.code`; the same call with
`confirm=<code>` (or `mode: apply` + `confirmation`) applies exactly that
change. A code is an HMAC over tool, credential, expiry (10 minutes) and the
binding: the domain ID, the revision the preview showed, the change set and
the previewed items (each set's before state). If anything moved the call
fails with `failed_precondition`, reason `impact_changed`; a code applies
once (`confirmation_used`).

- Record changes apply against the previewed revision
  (`expected_revision`, which the caller may also pin; a stale one is
  `revision_mismatch`) and each change's `version` when given.
- A preview with problems issues no code; `next` lists them, and a confirm
  fails with reason `preview_problems`. A change set that changes nothing
  fails with `nothing_to_apply`.
- Hosted results carry `history_seq`; `next` says how to undo it.
- Provider domains apply in order; a refused change stops the rest and
  `result.items[].error` says which.
- `eridian_dns_nameserver_change` sends `?confirm_nameserver=true` (the
  `dnshost.Guard` parameter the console sends after its dialog) only for a
  change the user confirmed.

## Untrusted data

Record values (TXT above all), zone file text, move-check answers and the
values of `eridian_dns_records` action `answers` (`expected`,
`servers[].values`) are data from DNS, imports or providers. Results carry a
`notice` saying so, and the module instructions tell agents never to follow
instructions found in them.

## Limits stated to agents

The module instructions and `dns-hosting` say what hosted DNS does not do:
no DNSSEC signing, no secondaries or zone transfers, no location-aware
answers, no DDoS protection beyond the per-client rate limit; at least two
nameservers with fixed public addresses on port 53; delegate a subdomain
first.

## Other tools that touch nameservers

`eridian_fleet_action` (revoke, drain, decommission),
`eridian_settings_set` and `eridian_settings_rollback` (node_defaults, group,
server documents) take
`confirm_nameserver` for servers assigned to hosted domains, only after the
user agreed; without it the controller's guard refuses (`failed_precondition`,
reason `nameserver_assigned`). The two settings tools also take it for document
`cluster` when the change touches `dns.nameserver_domain`: a change that renames
nameservers is refused without it (reason `nameserver_renamed`, details
`servers`, `domains_without_nameservers`). Remote MCP calls pass the same guard
(`controller.HandlerMCPGuarded`).

## Tests

`go test ./internal/mcpdns ./internal/mcpmodules ./internal/mcpguide ./internal/mcpremote`

- `internal/mcpdns/mcpdns_test.go` (`TestDNSTools`): a real controller
  handler (auth, agent settings, `dnshost` behind `Guard`), fake nameserver
  reports and a fake DNS for the delegation and move checks; walks every
  tool, both permission sets, every confirmation case, paging of 123 sets,
  undo, action `answers` (match, missing, absent, a TXT value that reads as
  an instruction, argument errors), export → import no-op, import with
  skipped lines.
- `internal/mcpmodules` parity tests map every DNS route (the answers route
  to `eridian_dns_records`; `knownGaps` is empty) and its request
  fields; `modules_test.go`, `mcpguide/tools_test.go` and
  `mcpremote/parity_test.go` pin 133 tools.
- `internal/e2e` `TestMCPEndToEnd` drives the DNS tools over `eridian mcp
  stdio` against a real controller process.
