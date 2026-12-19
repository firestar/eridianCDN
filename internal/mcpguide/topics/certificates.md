---
id: certificates
title: Certificates and TLS
category: feature
summary: Managed ACME (HTTP-01) certificates, imported certificates and local certificate files for edges and lookups, renewal and rollback.
keywords: tls, https, certificate, cert, acme, letsencrypt, http-01, wildcard, sni, renewal, import, pem, http3, quic
related: controller.acme, controller.acme.directory_url, edge.tls_listen, edge.certificates, lookup.certificates, edge.quic_listen, troubleshoot-certificates
sources: docs/operator-guide.md, docs/architecture.md, internal/config/tls.go
---
Console **Delivery → Certificates**. Three sources:

- **Managed (ACME HTTP-01).** Set `controller.acme` with `directory_url`,
  optional `email` and `accept_terms: true`, then restart the controller. The
  CA validates each exact host name on port **80** of the edge, so public
  port 80 must forward to `edge.listen`. No wildcards. Start with the Let's
  Encrypt staging directory, then switch to
  `https://acme-v02.api.letsencrypt.org/directory`. Failed renewals keep
  the active certificate and back off from 1 minute, doubling to 12 hours.
- **Imported.** Upload a PEM chain (leaf first) and key; wildcards allowed.
  Keys are stored sealed (AES-256-GCM, key derived from the CA key).
- **Local files.** `edge.certificates` / `lookup.certificates`
  (`cert_file`, `key_file`, absolute paths), re-read about every 10 s when
  they change.

Edges pick the certificate whose DNS names cover the SNI name (exact or
one-label wildcard); unknown names and handshakes without SNI fail. TLS 1.2+.
HTTP/3 needs `edge.quic_listen` (UDP) next to `edge.tls_listen`. Lookups
serving HTTPS (`lookup.tls_listen`) need a certificate covering the zone
hostname.

Certificate rollback swaps back to the previous version while it is valid.

The console itself is plain HTTP: put it behind a TLS reverse proxy or an SSH
tunnel and set `controller.public_url` to the https address.
