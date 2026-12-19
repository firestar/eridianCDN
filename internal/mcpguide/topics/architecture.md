---
id: architecture
title: Architecture and data flow
category: architecture
summary: How the four roles, the controller store, node indexes and the control stream fit together, and where content flows.
keywords: roles, controller, agent, lookup, edge, control stream, snapshot, sqlite, mtls, design, components
related: overview, ports, storage-layout, shares-replication, publishing, zones-routing, roles
sources: docs/architecture.md, docs/operator-guide.md, internal/config/config.go
---
## One binary, four roles

A process runs the roles listed in `roles` (or `--role`). Single-host setups
run all four; production usually runs the controller alone and node roles on
site servers. Services start in role order controller → agent → lookup → edge
and stop in reverse, each fully stopped before the next (bounded by
`shutdown_timeout`).

## Control plane

- The **controller** keeps cluster state in `<data_dir>/controller/eridian.db`
  (SQLite, append-only migrations, revisioned resources, audit events,
  leased jobs) and owns the cluster CA.
- Nodes **enroll** with an invitation over `controller.node_listen`
  (mutual TLS, controller name `eridian-controller` regardless of DNS),
  then hold a long-lived **control stream**. Approved nodes receive a
  *cluster snapshot* with their shares, peers, services, routes,
  certificates, transport settings and agent settings, and report
  heartbeats, health and telemetry back.
- The console (embedded React app) and API share `controller.listen`
  (plain HTTP; front it with TLS).

## Data plane

- **Agents** index each share folder into `<data_dir>/node/inventory.db` and
  pull changed files from share peers over the peer listener
  (`agent.listen`, TLS 1.3, mutual authentication with CA-issued node
  certificates). The controller only tells members who their peers are.
- **Edges** serve files from the local share folder for published services,
  or proxy upstream / object-storage origins with a disk cache.
- **Lookups** keep a replica index of which edge holds which file
  (`<data_dir>/node/routing.db`), probe edge status every 5 s, and redirect
  clients to the best healthy edge.

## Resilience

Lookups and edges keep serving through a controller outage for the service's
`policy_ttl_seconds` (default 3600 s), then answer `503`. Node indexes are
caches: delete them to rescan.
