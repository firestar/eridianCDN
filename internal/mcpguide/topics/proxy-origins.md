---
id: proxy-origins
title: Proxy and object-storage origins
category: feature
summary: Services that proxy upstream HTTP or S3-compatible object storage through edges with a disk cache, origin network restrictions and credential references.
keywords: proxy, origin, upstream, object storage, s3, bucket, sigv4, credential_ref, cache, purge, private network, cidr
related: edge.allow_origin_networks, controller.allow_origin_networks, edge.origin_credentials, controller.origin_credentials, edge.cache_max_bytes, publishing
sources: docs/architecture.md, internal/config/config.go, internal/publish/originnet.go
---
A proxy service has ordered endpoints (up to 8): `upstream` (http/https base
URL) or `object` (S3-compatible, path style, signed with SigV4 through a
`credential_ref`, or anonymous). Any approved edge selected by the service
serves it, including edges without the agent role. Responses are cached under
`<data_dir>/edge/cache`, bounded by `edge.cache_max_bytes` (default 10 GiB);
purges are issued from the console.

**Network restrictions.** Edges connect only to public addresses; loopback,
private, link-local (including 169.254.169.254), CGNAT and reserved ranges
are refused unless listed in `edge.allow_origin_networks`. The controller
separately refuses endpoint IP literals outside
`controller.allow_origin_networks`. Redirects are relayed, never followed.

**Credentials.** Key files live on the edges only:
`edge.origin_credentials: [{name, file}]`, JSON with `access_key_id`,
`secret_access_key` and optional `session_token`, re-read when changed. They
never reach the controller. `controller.origin_credentials` binds names to
customers: an owned service may use only names listing its customer, an
unowned service only names bound to no customer. An unknown name fails the
endpoint with `502`.
