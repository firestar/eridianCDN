---
id: agent-settings
title: Agent settings per group and server
category: feature
summary: Per-group defaults and per-server overrides for the transfer cap, heartbeat interval and inventory scan interval, with inheritance and sources.
keywords: agent settings, group, server, override, inherit, transfer cap, bandwidth, heartbeat, report interval, scan interval, defaults group
related: agent_settings.transfer_cap_mib_per_second, agent_settings.report_interval_seconds, agent_settings.scan_interval_minutes, agent_settings.defaults_group_id, config-precedence, agent.scan_interval
sources: api/v1/agent_settings.go, docs/architecture.md
---
Three knobs, set per server group (defaults) or per server (override). An
unset knob inherits.

| Knob | Range | Unit | When nothing is set |
| --- | --- | --- | --- |
| `transfer_cap_mib_per_second` | 1–10000 | MiB/s per incoming transfer | no agent-level cap |
| `report_interval_seconds` | 2–60 | seconds between heartbeats | controller heartbeat |
| `scan_interval_minutes` | 1–1440 | minutes between full reconciles | `agent.scan_interval` |

**Resolution:** server override → its defaults group → the server's local
configuration. The defaults group is `defaults_group_id` when the server is
a member, else its first group with settings by name (then ID). One group
supplies every inherited knob; values are not mixed across groups.

**Interactions:** the transfer cap combines with a share's per-transfer
bandwidth (the lower applies). A report interval above the controller's
heartbeat has no effect (warned). Scans below 5 minutes and reports below
5 s are warned.

**Workflow:** console server detail → *Agent settings* (defaults-group
select, *Inherit all defaults*), or Sites and groups → group row → *Agent
defaults*. Review → validate → apply with If-Match; warnings need explicit
acknowledgment. The view shows each effective value with its source and
the delivery state (applied, pending, offline, failed, not delivered).

**API:** `GET /api/v1/agent-settings`,
`GET|PUT /api/v1/{groups|nodes}/{id}/agent-settings`,
`POST .../agent-settings/validate` (cluster.read / cluster.edit).

**Takes effect live** on approved servers: the cap from each transfer's
next chunk, the report interval at the next heartbeat wait, the scan
interval by re-arming each share from its last full scan.
