# MCP guide, resources and setup

Source: `internal/mcpguide/tools.go` (module `mcpguide.Tools`),
`internal/mcpguide/examples.go` (tool examples), the topic and key catalog in
`internal/mcpguide/`, wiring in `internal/mcpmodules/modules.go`,
`mcpserver.Registry.ToolDocs`/`ValidateArguments`
(`internal/mcpserver/registry.go`). Sample client configurations:
`docs/mcp-clients/`; controller example: `docs/examples/mcp/controller.json`.

## Wiring

`internal/mcpmodules.All()` is the one module list both transports serve:

| Order | Module | Tools |
| --- | --- | --- |
| (always) | core (`mcpserver.Core`) | `eridian_identity`, `eridian_status`, `eridian_discover` |
| 1 | `mcpfleet.Tools` | servers, health, node actions, configuration retry, audit log, shares (create, delete, assign, rename, restore/resolve, file list/read/upload/delete), replication, file versions, catch-up, telemetry, alerts, notifications, test email, automation, jobs, every settings document with history and rollback, link policies, certificates and readiness, ACME DNS providers, remote enrollments, stored credentials, sites, groups, invitations, team (read only), server rename, listen addresses, reachability, site exposure ([mcp-fleet.md](mcp-fleet.md)) |
| 2 | `mcpdelivery.Tools` | services (incl. proxy origins, edge features, site delivery mode and site DNS, drift reconcile, purge history), drafts, publish, rollouts, edge check, access logs, signed links, zones, zone files, zone DNS, IP geolocation, route test/preview, customers, cloud (connect accounts, provision), origin credentials ([mcp-delivery.md](mcp-delivery.md)) |
| 3 | `mcpdns.Tools` | DNS domains (hosted or at a provider), record sets, change sets with preview and confirmation, history and undo, import/export, registrar data, delegation and move checks, nameserver switch ([mcp-dns.md](mcp-dns.md)) |
| 4 | `mcpguide.Tools` | `eridian_help`, `eridian_config_check`, `eridian://guide/…` resources |

135 tools with contract v51: 3 core, 72 fleet, 47 delivery, 11 DNS, 2 guide (the DNS
tools are listed in the delivery group of `eridian_discover`).

`eridian mcp stdio` (`internal/cli/mcp.go`) and the controller's `/mcp`
(`internal/roles/controller/controller.go` → `mcpremote.Options.Modules`)
both call `mcpmodules.All()`. The guide is last because it writes a page for
every tool registered before it. `eridian_discover` lists every tool and counts
them; `internal/mcpmodules/modules_test.go` pins the total, so update that test
when tools are added. Anonymous tools (core and guide) work without a valid
credential.

## `eridian_help`

Anonymous, read-only. Arguments (all optional):

| Argument | Effect |
| --- | --- |
| none | Index: topics by category plus **tool groups** with how many tools this caller may use. |
| `query` | Keyword search over topics, tool pages and configuration keys (`kind`: `topic` or `config`; `category`; `scope`; `limit` 1–50). |
| `topic` | One topic, a configuration key, or a tool name. |
| `key` | One configuration key (file, `transport.*`, `agent_settings.*`, `env.*`, `flag.*`). |
| `tool` | One tool page: description, permissions, effect, argument table from the live input schema, examples, and `available`/`missing`/`reason` for this caller. |
| `node_id` / `group_id` | With an `agent_settings.*` key: that server's effective value and source, or that group's stored value. |

Unknown topics, keys and tools are not errors: `found: false` with
`suggestions`. Bad `kind`/`category`/`scope`/`limit` or `node_id` with a
non-agent key are `invalid_argument`.

**Effective settings.** For `settings.*`, `transport.*`, `cloud_settings.*` and
`agent_settings.*` keys the result has `live`, read from the controller with the caller's own
credential or grant:

- needs `cluster.read`; without it `live.available` is false and the note
  says so (no request is made);
- `transport.*`: `GET /api/v1/transport` → current value, `source`
  (`cluster` once saved, `default` at revision 0), revision and node apply
  counts;
- `settings.*`: `GET /api/v1/settings/cluster` and `cloud_settings.*`:
  `GET /api/v1/cloud-settings` → that document's value and revision;
- `agent_settings.*`: with `node_id` `GET /api/v1/nodes/{id}/agent-settings`
  (effective value, source `node`/`group`/`default`, defaults group, apply
  state); with `group_id` `GET /api/v1/groups/{id}/agent-settings`; neither:
  `GET /api/v1/agent-settings` and how many records set the knob;
- controller refusals (customer-scoped account, unknown ID, unreachable)
  become `live.note`, never a tool error.

File keys are per host and never fetched; use `eridian_config_check`.

## `eridian_config_check`

Anonymous, read-only, local. Input: `document` (the `eridian.json` object),
optional `roles` (as `--role`) and `only_set`. Output is
`mcpguide.EffectiveReport`: per key `set`, `configured`, `default`,
`effective`, `source` (`file`, `default`, `derived`, `unset`, `disabled`,
`inactive`, `flag`), plus `eridian config validate` problems. It never
reads files the document references and withholds values of secret
references (key, password, passphrase and credential files).

## Resources

All anonymous, `text/markdown`:

- `eridian://guide/index` — topics by category;
- `eridian://guide/config` — every configuration key by scope;
- `eridian://guide/topics/{id}` — each topic, including
  `mcp-stdio-setup`, `mcp-remote-setup`, `mcp-tools` (every tool by group)
  and one page per tool (`tool-eridian-fleet-list`, …);
- `eridian://guide/config/{key}` — each key (path-escaped);
- the two templates for the families above.

`eridian_discover`'s `resources` count includes them.

## Tool pages and examples

Pages are generated at registration from `Registry.ToolDocs()` (full
description, permissions, read-only/destructive/idempotent, input schema)
and the hand-written `toolCatalog` in `examples.go` (related topics and
one or more examples). IDs in examples are placeholders.

The topics in `topics/*.md` are written for agents: they say which tools to call
and in which order. `internal/mcpmodules/topics_test.go` fails when a registered
tool is named in no topic. Name a new tool in the topic where an agent would look
for it, with a line on when to use it. Start topics for agents are `overview` and
`workflow-mcp-publish`.

## Setup

Topics `mcp-stdio-setup` and `mcp-remote-setup` (also via `eridian_help`)
carry the full steps. In short:

**Local (stdio, API credential).** Create a credential on **My account → API
credentials** with only the permissions needed, save it with `umask 077`
to a file, and point the client at it:
`docs/mcp-clients/claude-desktop-stdio.json` (Claude Desktop/Claude Code
`mcpServers`) or `docs/mcp-clients/vscode-stdio.json` (VS Code `servers`).
Placeholders: `https://eridian.example.net` (console URL) and `YOU` (your
user). Optional `ERIDIAN_API_CA_FILE` for a private CA. Never put
`ERIDIAN_API_CREDENTIAL` with the secret in a shared file.

**Remote (Streamable HTTP, OAuth).** Turn on **Settings › Remote MCP** (setting
`mcp.enabled`; it applies at once and needs an https public URL), then add
`https://eridian.example.net/mcp`: `docs/mcp-clients/claude-code-remote.json`
or `docs/mcp-clients/vscode-remote.json`. The client registers, the user
approves scopes on the console consent page, and grants are managed under
**My account → Connected MCP clients**. See [mcp-remote.md](mcp-remote.md).

## Tests

```
go test ./internal/mcpmodules ./internal/mcpguide ./internal/mcpremote ./internal/cli
```

- `internal/mcpmodules/modules_test.go` — every served tool has a catalog
  entry with examples and a guide page, every example passes the tool's
  input schema (`ValidateArguments`), read-only tools need only `*.read`
  permissions and every write tool needs a write permission, tool names are
  unique, every configuration key and topic is a readable resource.
- `internal/mcpdns/mcpdns_test.go` — every DNS tool against a real controller
  handler (auth, agent settings, `dnshost` behind its guard; fake nameserver
  reports and fake DNS for the checks): permissions per tool, preview and
  confirmation, expected revision and set versions, paging, undo, export then
  import as a no-op, registrar data, checks, nameserver off and domain delete
  only after confirmation.
- `internal/mcpmodules/parity_test.go`, `parity_fields_test.go` — every API
  route (the DNS routes included) is mapped to a tool, and each write
  route's request fields are tool inputs.
- `internal/mcpguide/tools_test.go` — index groups follow the caller's
  permissions, search, tool pages with availability, live transport and
  agent values with and without `cluster.read`, `eridian_config_check`
  (secrets withheld, `only_set`, roles, bad documents), resources.
- `internal/mcpremote/parity_test.go` — the remote endpoint lists the same
  tools, resources and templates as a stdio session with the same
  permissions; the remote sample configurations' URL shape is checked.
- `internal/cli/mcp_test.go` (`TestMCPClientSamples`) — runs `eridian mcp
  stdio` with the command, arguments and environment of each stdio sample
  and reads the guide over it.
- `internal/mcpguide/coverage_test.go` — the `ERIDIAN_API_*` variables are
  documented configuration keys; `docs/examples/mcp/controller.json` uses
  only catalogued keys.
