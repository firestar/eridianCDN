---
id: publishing
title: Publishing services on edges
category: feature
summary: Services publish a share (or a proxy origin) on chosen edges under domains and path prefixes, with gates, staged rollout and rollback.
keywords: publish, service, delivery, edge, domain, path prefix, unpublish, rollout, canary, rollback, draft, preview, policy_ttl_seconds, http, https, http3
related: edge.listen, edge.tls_listen, edge.quic_listen, edge.public_https_port, certificates, zones-routing, proxy-origins, troubleshoot-delivery
sources: docs/architecture.md, docs/operator-guide.md, internal/roles/edge/edge.go
---
Publication is explicit: content leaves only through a **service**. A service
names its origin (a share, or proxy endpoints), the sites, groups or servers
that deliver it (minus exclusions), and bindings of (domain, path prefix,
listener `http`/`https`). A binding belongs to one service.

A server delivers a share service only if it is approved, has the edge role
and holds a delivered membership of that share; edge-only servers (no agent
role) serve proxy services only.

## Request handling on the edge

Routes by listener, `Host` (on HTTPS it must equal SNI, else `421`) and
longest path prefix. Gates in order: GET/HEAD only (`405`); node approved and
not in maintenance; delivery active (held or draining → `503` with
Retry-After); last controller contact within the service's
`policy_ttl_seconds` (default 3600, 60 s–7 d; stale → `503`); local share
folder accepted. Files are served with Range and conditional requests;
directories serve the index document or `404` (never listings); symlinks,
hidden `.eridian*` names and share exclusions are `404`.

## Changing a published service

Edits go draft → preview → staged rollout (canary stages, bake time, max
failures). Rollback restores the previous spec on every node at once; for a
new service it unpublishes it. Console: **Delivery**.
