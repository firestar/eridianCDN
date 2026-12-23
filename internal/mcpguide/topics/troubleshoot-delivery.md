---
id: troubleshoot-delivery
title: "Troubleshooting: an edge does not serve a file"
category: troubleshooting
summary: What 404, 405, 421, 503 and 502 from an edge mean and how to fix each.
keywords: 404, 405, 421, 503, 502, retry-after, not serving, edge error, held, draining, maintenance, policy_ttl_seconds, stale, sni mismatch, index document
related: publishing, proxy-origins, certificates, edge.listen, edge.tls_listen
sources: docs/architecture.md, docs/operator-guide.md, internal/publish/edge.go, internal/mcpdelivery/services.go
---
Start with `eridian_delivery_service`: it lists every target server with its state
(serving, excluded, not_edge, not_approved, no_member, held, draining,
maintenance, folder_unavailable). With `drift: true` it also lists servers that
did not take the latest configuration; `eridian_delivery_drift_reconcile` sends it
again. `eridian_zone_test` shows the edge's real answer.

An edge checks in this order:

| Status | Cause | Fix |
| --- | --- | --- |
| `405` | method other than GET/HEAD | use GET or HEAD |
| `503` | server not approved, held, or in maintenance or draining for more than 10 s (with Retry-After) | `eridian_fleet_action`: approve, `maintenance_off` or release |
| `503` | no controller contact within the service's `policy_ttl_seconds` (default 3600 s) | restore the control connection: `eridian_reach` shows who dials whom and the last error |
| `503` | local share folder not accepted (missing, unavailable, rejected) | fix the folder on this server; `eridian_share_get` shows the reason |
| `421` | HTTPS request whose Host differs from the TLS SNI name | request the name used for the TLS connection |
| `404` | no service binds this host and path prefix on this listener | check domains, path prefix and listeners (http or https) |
| `404` | file missing, a directory without the index document, a symlink, a hidden `.eridian*` name or excluded by the share | `eridian_share_files` with the `path`; upload it or change the exclusions |
| `403` | the customer or service is suspended | `eridian_customer`; lift it with `eridian_customer_suspension` |
| `502` | proxy origin failed, or its key name is unknown | check the endpoints and `eridian_origin_credentials` (`proxy-origins`) |

A share service is delivered only by approved edges that are members of its
share. An edge without the agent role serves only proxy services.
