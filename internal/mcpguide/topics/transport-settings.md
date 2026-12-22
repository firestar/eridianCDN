---
id: transport-settings
title: Peer transport settings
category: feature
summary: Cluster-wide replication transport knobs (concurrency, poll interval, peer timeouts, connection pool) with validation, warnings, history and rollback.
keywords: transport, protocols, concurrency, poll, timeout, handshake, idle, pool, rollback, history, replication tuning
related: transport.concurrency, transport.poll_interval_seconds, transport.handshake_timeout_seconds, transport.response_timeout_seconds, transport.idle_timeout_seconds, transport.max_idle_per_peer, config-precedence, shares-replication
sources: api/v1/transport.go, internal/transfer/replicator.go, docs/architecture.md
---
Change them with `eridian_settings_set` and `document: "transport"` (preview,
ask the user, apply). `eridian_settings_get` shows them and
`eridian_settings_rollback` restores an earlier version.

One versioned document, stored by the controller and delivered to every
approved node in its cluster snapshot.

| Knob | Range | Built-in |
| --- | --- | --- |
| `concurrency` | 1–64 | 4 |
| `poll_interval_seconds` | 2–3600 | 10 |
| `handshake_timeout_seconds` | 1–120 | 15 |
| `response_timeout_seconds` | 5–600 | 60 |
| `idle_timeout_seconds` | 5–3600 | 90 |
| `max_idle_per_peer` | 1–64 | 4 |

Until the first save nothing is delivered and nodes use their own values
(`agent.transfer.concurrency` and the built-ins).

**Concurrency has two settings.** The server setting
`agent.transfer.concurrency` (`agent-settings`) wins over `concurrency` here. If
one server does not follow the cluster value, look there: a value from its
configuration file may have been imported.

**Workflow (console Network → Protocols):** edit → server validation →
review the diff, warnings and affected nodes → apply (If-Match on the
current revision; a concurrent change is reported) → watch per-node progress
(applied, pending, offline, failed). History keeps 20 earlier versions;
rollback writes the chosen one (or the built-ins) as a new revision.

**API:** `GET /api/v1/transport` (cluster.read),
`POST /api/v1/transport/validate` (writes nothing), `PUT /api/v1/transport`
and `POST /api/v1/transport/rollback` (cluster.edit, If-Match; identical
values are refused).

**Warnings** (accepted after acknowledgment): response timeout not above
the handshake timeout; idle timeout below the poll interval; pool above
concurrency + 1; concurrency above 16; poll interval above 300 s.

**Takes effect:** concurrency and poll interval at once; timeouts for new
peer connections (idle pooled connections are closed).
