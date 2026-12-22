---
id: agent-settings
title: Server settings per group and server
category: feature
summary: Settings of agents, edges, logging and listeners for all servers, a group or one server, with inheritance, sources and live delivery.
keywords: agent settings, node settings, server settings, group, server, override, inherit, transfer cap, bandwidth, heartbeat, report interval, scan interval, defaults group, node_defaults, log level, cache size
related: agent_settings.transfer_cap_mib_per_second, agent_settings.report_interval_seconds, agent_settings.scan_interval_minutes, agent_settings.defaults_group_id, agent_settings.values, config-precedence, listen-recovery
sources: api/v1/agent_settings.go, api/v1/node_settings.go, docs/architecture.md
---
## Change one over MCP

1. `eridian_settings_get` with `document: "server"` and a `node_id`: every key,
   its value and where it comes from.
2. `eridian_settings_set` with the document that should hold the value:
   `node_defaults` (all servers), `group` (with `group_id`) or `server` (with
   `node_id`). Preview, ask the user, apply. `null` removes a value, so the
   server inherits again.
3. `eridian_settings_get` again: applied, pending, offline or failed.

Changes apply without a restart, on approved servers only.

Groups: `eridian_groups` lists them, `eridian_group_change` creates, renames or
deletes one, and `eridian_fleet_action` (`add_group`, `remove_group`) moves
servers.

## Keys

| Key | Meaning |
| --- | --- |
| `agent.transfer_cap_mib_per_second` | limit per incoming transfer, 1–10000 MiB/s; a share's own limit also applies |
| `agent.report_interval_seconds` | time between heartbeats, 2–60 s |
| `agent.scan_interval_minutes` | time between full scans, 1–1440 min |
| `agent.transfer.concurrency` | downloads at once, 1–64 |
| `agent.transfer.min_free_bytes` | disk space to keep free |
| `agent.advertise` | address other servers use for the peer listener |
| `edge.capacity_bytes_per_second` | outbound capacity, used for routing |
| `edge.cache_max_bytes` | size of the proxy cache |
| `edge.public_https_port` | HTTPS port clients use |
| `edge.allow_origin_networks` | private networks this edge may fetch from |
| `log.level`, `log.format` | logging |
| `shutdown_timeout_seconds` | how long a stop waits for running requests |
| `listen.*` | listener addresses, tried first and undone if unreachable (`listen-recovery`) |

`eridian_settings_get` with `document: "node_defaults"` returns the current list
with limits and defaults.

## Which value wins

Server → its defaults group → `node_defaults` → the server's own file →
built-in. The defaults group is `defaults_group_id` when the server is a member,
else its first group with settings by name (then ID). One group supplies every
inherited value; values are not mixed across groups.

Very short intervals and a report interval above the controller's heartbeat give
a warning.

Console: a server's page → *Agent settings*, or Sites and groups → a group →
*Agent defaults*. API: `/api/v1/settings/node` and
`/api/v1/{groups|nodes}/{id}/agent-settings`. Earlier versions:
`eridian_settings_history` and `eridian_settings_rollback`.
