---
id: config-precedence
title: Defaults, overrides and effective values
category: configuration
summary: Which value wins when a setting exists in the configuration file, the cluster settings, a group or a server, and why editing the file often does nothing.
keywords: precedence, override, inherit, default, effective, layering, priority, which wins, group, server, cluster, file ignored, imported once, seed, shadowed, node_defaults
related: config-file, runtime-settings, transport-settings, agent-settings, listen-recovery, agent.scan_interval, agent.transfer.concurrency, flag.--role, flag.--config
sources: api/v1/cluster_settings.go, api/v1/node_settings.go, api/v1/agent_settings.go, api/v1/transport.go, api/v1/listen.go, internal/config/config.go, internal/cli/cli.go, docs/architecture.md
---
**In short:** change settings with `eridian_settings_set` or in the console, not
in the file. Eridian imports a file value **once**. After that the stored value
wins, and editing the file does nothing.

To see what is in effect, call `eridian_settings_get`. It shows each value, where
it comes from, and file values that are ignored (shadowed).

## Which value wins

Highest first:

| Setting | Order |
| --- | --- |
| **Controller settings** (`settings.*`: SMTP, ACME, cloud, remote enrollment, MCP, origins, geolocation, uploads) | cluster settings document → file value not imported yet → built-in default |
| **Server settings** (log, edge, agent, listeners) | server record → its defaults group → cluster default (`node_defaults`) → the server's own file → built-in default |
| **Transport** (`transport.*`) | saved cluster document → built-in default. For concurrency, the server setting `agent.transfer.concurrency` wins over both |
| **Controller listen addresses** (`listen`, `node_listen`, `public_url`, `node_url`) | the `listen_override` file → stored value → file value, used on the first start |
| **File-only keys** (`roles`, `data_dir`, `controller_url`, `control_listener`, local certificate files) | flag → file → built-in default |

A server's *defaults group* is the group named in its `defaults_group_id`, else
its first group with settings, by name. Values come from one group only, never a
mix.

`eridian_help` with a `key` says which live setting replaces a file key.

## When a change takes effect

- Settings in the console, API or MCP: at once, without a restart. Servers get
  theirs with the next update; offline servers when they return.
- Listen addresses: as a trial that undoes itself (`listen-recovery`).
- File-only keys: after a restart of that server.

## Check a file

`eridian_config_check` explains a configuration file key by key: `file`,
`default`, `derived`, `unset`, `disabled` (section missing) or `inactive` (role
not enabled). It looks only at the file, not at stored settings.
On a server: `eridian config validate`.
