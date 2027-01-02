---
id: publishing
title: Publishing services on edges
category: feature
summary: Services publish a share (or a proxy origin) on chosen edges under domains and path prefixes, with gates, staged rollout and rollback.
keywords: publish, service, delivery, edge, domain, path prefix, unpublish, rollout, canary, rollback, draft, preview, policy_ttl_seconds, http, https, http3, allow_unprotect, edge check
related: edge.listen, edge.tls_listen, edge.quic_listen, edge.public_https_port, certificates, zones-routing, proxy-origins, edge-access, edge-content, access-logs, troubleshoot-delivery
sources: docs/architecture.md, docs/operator-guide.md, internal/roles/edge/edge.go
---
## Publish or change a service over MCP

1. `eridian_delivery_services` lists services; `eridian_delivery_service` shows
   one with its servers.
2. `eridian_delivery_draft_save`: with a `service_id` to change it, or without
   for a new one. A draft changes nothing that is served.
   `eridian_delivery_drafts` lists drafts; `eridian_delivery_draft_delete`
   removes one.
3. `eridian_delivery_draft_preview`: problems, and which servers start or stop.
   `eridian_delivery_rollout_preview`: which servers go in which stage.
4. `eridian_delivery_publish`: first the impact, then again with `confirm` after
   the user agrees.
5. `eridian_delivery_rollout_action`: advance, pause, resume or roll back.

`eridian_delivery_unpublish` takes a service offline. From an empty cluster,
follow `workflow-mcp-publish`.

## What a service is

Publication is explicit: content leaves only through a **service**. A service
names its origin (a share, or proxy endpoints), the sites, groups or servers
that deliver it (minus exclusions), and bindings of (domain, path prefix,
listener `http`/`https`). A binding belongs to one service.

A server delivers a share service only if it is approved, released, has the edge
role and is a member of that share; edge-only servers (no agent role) serve
proxy services only.

## Request handling on the edge

Routes by listener, `Host` (on HTTPS it must equal SNI, else `421`) and
longest path prefix. Gates in order: GET/HEAD only (`405`); node approved and
not in maintenance; delivery active (held or draining → `503` with
Retry-After); last controller contact within the service's
`policy_ttl_seconds` (default 3600, 60 s–7 d; stale → `503`); local share
folder accepted. Files are served with Range and conditional requests;
directories serve the index document or `404` (never listings); symlinks,
hidden `.eridian*` names and share exclusions are `404`.

## Optional settings

- `edge-access`: signed links, IP and country rules, rate limits.
- `edge-content`: compression, headers, CORS, not-found answers, path rules.
- `site-mode`: `delivery.mode: "site"` puts a whole web application (logins,
  forms, a same-origin API) behind a proxy origin on its own domains; the
  edges then cache only what is the same for everybody.
- `access-logs`: one line per request.

`eridian_delivery_edge_check` explains what an edge would do with a request, also
for a draft.

## Taking an edge out of service

- **Drain** or **maintenance**: lookups stop choosing the edge at once. The edge
  still serves new requests for 10 s, for clients that were already sent to it,
  then answers `503`. Downloads in progress finish.
- **Hold**: an immediate stop. New requests get `503` at once, so clients that
  were just redirected to the edge can fail. Drain first to avoid that.
- Suspending a service (`403`) and revoking a server are immediate too.

## Changing a published service

Edits go draft → preview → staged rollout (canary stages, bake time, max
failures). Rollback restores the previous version on every server at once; for a
new service it unpublishes it. Console: **Delivery**.

A draft edit changes only the fields you give and keeps all others.

A change that removes signed links or access rules, or lets another service answer
protected paths, fails with `details.reason: unprotect` and says what becomes
public. This holds for publish, rollback and unpublish. Tell the user; only if they
agree, repeat with `allow_unprotect: true`.

New protection is complete only when the rollout is complete: publish it in one
stage. Upgrade the controller, then lookups, then edges before you turn it on; edges
that are not upgraded stop serving the protected service and the parent service on
the same domain (`edge-access`).
