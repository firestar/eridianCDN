---
id: troubleshoot-delivery
title: "Troubleshooting: an edge does not serve a file"
category: troubleshooting
summary: What 404, 405, 421, 503 and 502 from an edge mean and how to fix each.
keywords: 404, 405, 421, 503, 502, retry-after, not serving, edge error, held, draining, maintenance, policy_ttl_seconds, stale, sni mismatch, index document
related: publishing, proxy-origins, certificates, edge.listen, edge.tls_listen
sources: docs/architecture.md, docs/operator-guide.md
---
Edge gates run in this order:

| Status | Cause | Fix |
| --- | --- | --- |
| `405` | method other than GET/HEAD | use GET or HEAD |
| `503` | node not approved, in maintenance, or delivery held/draining (with Retry-After) | approve the node, end maintenance or drain |
| `503` | no controller contact within the service's `policy_ttl_seconds` (default 3600 s) | restore connectivity to `controller_url` |
| `503` | local share folder not accepted (missing, unavailable, rejected) | fix the share folder on this node |
| `421` | HTTPS request whose Host differs from the TLS SNI name | request the same name the certificate was negotiated for |
| `404` | no service binds this Host and path prefix on this listener | check the service bindings and listener (http vs https) |
| `404` | file missing, a directory without the index document, a symlink, a hidden `.eridian*` name or excluded by the share | publish the file or adjust exclusions |
| `502` | proxy origin failed or names an unknown `credential_ref` | check endpoints and `edge.origin_credentials` |

A service is delivered only to approved edge-role nodes that hold a
delivered membership of its share; check **Delivery → service → targets**
for the resolution state per node (serving, excluded, not_edge,
not_approved, no_member, held, draining, maintenance, folder_unavailable).
An edge without the agent role serves only proxy services.
