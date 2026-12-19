---
id: troubleshoot-certificates
title: "Troubleshooting: certificates and HTTPS"
category: troubleshooting
summary: ACME issuance failures, handshake failures for unknown names, local certificate files and HTTP/3 not advertised.
keywords: acme fails, http-01, port 80, letsencrypt, rate limit, staging, handshake failure, unknown name, sni, wildcard, accept_terms, alt-svc, http3 missing
related: certificates, controller.acme, controller.acme.accept_terms, edge.listen, edge.tls_listen, edge.quic_listen, edge.public_https_port
sources: docs/operator-guide.md, docs/architecture.md, internal/config/tls.go
---
- **Managed certificate stays pending or fails.** The CA must reach every
  exact host name on public port 80, forwarded to `edge.listen` on an edge
  delivering the service. Wildcards cannot be managed (import them). Test
  against the staging directory first to avoid production rate limits.
  Failed attempts keep the active certificate and retry with backoff from 1
  minute up to 12 hours.
- **Controller refuses to start with ACME set.** `controller.acme.accept_terms`
  must be true; `directory_url` must be https (http only for loopback test
  CAs) without query or fragment; `ca_file` absolute.
- **TLS handshake fails.** Edges have no default certificate: the SNI name
  must be covered by a delivered, imported or local certificate (exact or
  one-label wildcard). Clients without SNI fail.
- **Local files not picked up.** `edge.certificates` paths must be absolute
  and readable by the service user; content is re-read about every 10 s, but
  adding entries needs a restart. They need `edge.tls_listen`.
- **HTTP/3 not used.** Set `edge.quic_listen` (UDP) with `edge.tls_listen`,
  enable http3 on the service, forward UDP 443, and set
  `edge.public_https_port` so `Alt-Svc` names the public port.
- **Lookup HTTPS refused.** `lookup.tls_listen` accepts only zone hostnames
  of routes whose service binds https; the certificate must cover the zone
  hostname.
