---
id: config-precedence
title: Defaults, overrides and effective values
category: configuration
summary: How built-in defaults, the configuration file, flags, cluster transport settings and per-group or per-server agent settings combine into the values a node runs with.
keywords: precedence, override, inherit, default, effective, layering, priority, which wins, group, server, cluster
related: config-file, transport-settings, agent-settings, agent.scan_interval, agent.transfer.concurrency, flag.--role, flag.--config
sources: api/v1/agent_settings.go, api/v1/transport.go, internal/transfer/replicator.go, internal/config/config.go, internal/cli/cli.go, docs/architecture.md
---
A **default** is the built-in value used when a key is unset (or zero where
the key says "0 = default"). The **effective** value is what the process
actually runs with after every layer is applied. The guide reports both;
they differ whenever a file value, flag or controller setting applies.

## Layers, lowest to highest

1. **Built-in defaults** — e.g. `shutdown_timeout` 30s, `agent.scan_interval`
   10m, `agent.transfer.concurrency` 4.
2. **Configuration file** — per host. `eridian config validate` checks it.
3. **Flags** — `--config` picks the file (over `$ERIDIAN_CONFIG`);
   `--role` replaces the file's `roles`.
4. **Cluster transport settings** (`transport.*`, console Network →
   Protocols) — once saved, every approved node uses them instead of its local
   replicator values: `transport.concurrency` replaces
   `agent.transfer.concurrency`, and the poll interval and peer timeouts
   replace the built-ins. An invalid delivered copy falls back to local
   configuration.
5. **Agent settings** (`agent_settings.*`) — per server group and per server.
   For each knob: the server's own override, else its *defaults group*
   (`defaults_group_id` if the server is in it, else its first group with
   settings by name), else the server's local configuration.
   `agent_settings.scan_interval_minutes` replaces `agent.scan_interval`;
   clearing it restores the file value.

## Scope of each layer

- File keys affect one host and need a restart.
- `transport.*` is one cluster-wide document with history and rollback
  (rollback writes an earlier version as a new revision).
- `agent_settings.*` records apply only to approved servers and reach them
  live; the server detail page shows each value with its source
  (`node`, `group` or `default`) and delivery state.

## Checking effective values

- File: `eridian config validate` (problems), and the guide's effective
  report, which marks each key as `file`, `default`, `derived`, `unset`,
  `disabled` (optional section absent) or `inactive` (role not enabled).
- Cluster: `GET /api/v1/transport`, `GET /api/v1/nodes/{id}/agent-settings`.
