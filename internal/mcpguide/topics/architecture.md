---
id: architecture
title: Architecture and data flow
category: architecture
summary: How the four roles, the controller store, node indexes and the control stream fit together, and where content flows.
keywords: roles, controller, agent, lookup, edge, control stream, snapshot, sqlite, mtls, design, components
related: overview, ports, reachability, storage-layout, shares-replication, publishing, edge-access, edge-content, zones-routing, roles
sources: docs/architecture.md, docs/operator-guide.md, docs/edge-features-contract.md, internal/config/config.go, internal/publish/pipeline.go, api/v1/reach.go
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
- Nodes **enroll** with an invitation, then hold a long-lived **control
  stream** over mutual TLS. Either the node dials `controller.node_listen`
  (`node_dials`, for the controller's own network) or the controller dials the
  node's `control_listener` (`controller_dials`, for cloud servers and other
  sites). The controller therefore needs no inbound access from outside. See
  `reachability`.
- Approved nodes receive a *cluster snapshot* with their shares, peers, services,
  routes, certificates and settings, and report heartbeats, health and
  telemetry back.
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
- For each request an edge checks, in this order: domain and path, paths protected
  by other services, method, server state, access rules, rate limit, redirect to
  HTTPS, signature, path rules, then the content. Lookups check none of these
  protections. See `edge-access` and `edge-content`.
- **Access logs** stay on the edges; the controller stores none and only passes them
  on when someone reads them (`access-logs`).

## Resilience

Lookups and edges keep serving through a controller outage for the service's
`policy_ttl_seconds` (default 3600 s) after the last contact, then answer `503`.
A node restarted during the outage remembers that contact and goes on. Node
indexes are caches: delete them to rescan.

Signing keys and origin keys are only in an edge's memory. An edge that restarts
during the outage answers `503` for services with signed links until it reaches the
controller again.

## Mixed versions

Upgrade in this order: controller, lookups, edges. Then turn on protection (signed
links, IP or country rules). A protected service is sent in a form that older edges
cannot read, so they never serve it unprotected: they stop serving it, and also the
parent service on the same domain. The other settings (compression, headers, path
rules, rate limits, access logs) are ignored by older edges.
