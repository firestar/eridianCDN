---
id: certificates
title: Certificates and TLS
category: feature
summary: Managed ACME certificates (HTTP-01 through the edges or DNS-01 through a DNS provider, per domain), imported certificates and local certificate files, readiness, renewal and rollback.
keywords: tls, https, certificate, cert, acme, letsencrypt, http-01, dns-01, wildcard, dns provider, cloudflare, route53, azure dns, google cloud dns, rfc2136, tsig, port 80, sni, renewal, import, pem, http3, quic
related: controller.acme, controller.acme.directory_url, edge.tls_listen, edge.certificates, lookup.certificates, edge.quic_listen, troubleshoot-certificates, cloud-provisioning
sources: docs/operator-guide.md, docs/architecture.md, internal/config/tls.go
---
Console **Delivery → Domains**. Three sources:

- **Managed (ACME).** Set ACME in Settings › Managed certificates (directory
  URL, optional email, accept the terms). The controller is private: the CA
  never connects to it; it only calls the CA's API. Each domain picks its
  challenge (`challenges` in the certificate request; tool
  `eridian_certificate_change`):
  - **HTTP-01** (default): the CA fetches
    `http://<domain>/.well-known/acme-challenge/<token>` on public port
    **80**, which must reach `edge.listen` (7403) on the edges DNS points at.
    The challenge reaches every edge serving the domain in its snapshot,
    also edges the controller dials. Forward 80 to `edge.listen`, or create
    cloud edges with `open_web` (the managed firewall opens 80/443 and the
    server redirects them to 7403/7443). No wildcards.
  - **DNS-01**: the controller publishes TXT `_acme-challenge.<domain>`
    through a DNS provider (Cloudflare, Route 53, Azure DNS, Google Cloud
    DNS or RFC 2136 with TSIG; tools `eridian_dns_providers`,
    `eridian_dns_provider_change`), waits until the zone's nameservers answer
    it, lets the CA validate and removes it. No inbound port; wildcards
    work. The provider's API secret is a stored credential of kind
    `dns.<kind>` (`eridian_credential_change`).
  Check with `eridian_certificate_readiness` (also before creating). Start
  with the Let's Encrypt staging directory. Failed renewals keep the active
  certificate and back off from 1 minute, doubling to 12 hours.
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
