---
id: cache-sync-and-share
title: Cache sync and cache to share
category: feature
summary: Two ways for the edges of a proxy service to reuse each other's origin fetches: push fills to other edges, or write them into a share.
keywords: cache sync, cache to share, push, peer fill, x-cache, x-cache-fill, origin load, warm cache, cache.sync, cache.share, prefetch
related: proxy-origins, shares-replication, publishing, edge.cache_max_bytes
sources: api/v1/cachesync.go, api/v1/cacheshare.go, internal/mcpdelivery/proxy_draft.go, internal/publish/cachesync.go, internal/publish/sharecache.go, docs/operator-guide.md
---
Both apply to **proxy** services only, are off by default, and are set in the
service's cache policy. One is usually enough: both copy the same objects.

| | Cache sync (`cache.sync`) | Cache to share (`cache.share`) |
| --- | --- | --- |
| What happens | the edge that fetched an object tells the other edges, which copy it at once | the edge writes the object into a share, which replicates it |
| Use it when | several edges serve the same objects and the origin is slow or costly | you also want the cached files kept as files on the share's members |
| Which edges | delivering edges with the agent role (they need a peer listener) | delivering edges that are members of the share |
| Answer header | `X-Cache: HIT`, `X-Cache-Fill: peer` | `X-Cache: HIT`, `X-Cache-Fill: share` |

## Turn it on over MCP

1. `eridian_delivery_draft_save` with the `service_id` and one of:

   ```json
   {"service_id": "svc_...", "cache": {"sync": {"mode": "push"}}}
   {"service_id": "svc_...", "cache": {"share": {"share_id": "share_..."}}}
   ```

   Only the fields you give change.
2. Read the warnings in the result (or `eridian_delivery_draft_preview`): they
   name edges that cannot take part.
3. `eridian_delivery_publish`: preview, ask the user, publish.
4. Check with `eridian_zone_test` (edge response headers) and
   `eridian_telemetry`.

Turn sync off with `cache.sync.mode: "off"`. Turn cache to share off with
`clear: ["cache.share"]`.

## Limits

| Field | Default | Meaning |
| --- | --- | --- |
| `sync.max_object_bytes` | 64 MiB | larger objects are not pushed |
| `sync.min_ttl_seconds` | 60 | only objects with this much freshness left are pushed |
| `share.max_object_bytes` | 64 MiB | larger objects are not written |
| `share.max_total_bytes` | 4 GiB | per edge; beyond it the edge removes its least recently used files |

Neither object limit can exceed the policy's `max_object_bytes`.

Only `200` answers the policy may store are shared: no credentials in the
request, no `Set-Cookie`, not `private` or `no-store`, at least 60 s fresh.
A receiving edge keeps the original expiry. `eridian_delivery_purge` clears an
object on every edge.

In the share, a file has its request path as name; its metadata is in
`.eridian-cache/`. A `receive_only` member reads from the share but does not
write to it.
