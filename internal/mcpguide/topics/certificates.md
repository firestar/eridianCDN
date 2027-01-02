---
id: certificates
title: Certificates and TLS
category: feature
summary: Managed ACME certificates (HTTP-01 through the edges or DNS-01 through a DNS provider, per domain), imported certificates and local certificate files, readiness, renewal and rollback.
keywords: tls, https, certificate, cert, acme, letsencrypt, http-01, dns-01, wildcard, dns provider, cloudflare, route53, azure dns, google cloud dns, rfc2136, tsig, port 80, sni, renewal, import, pem, http3, quic
related: controller.acme, controller.acme.directory_url, edge.tls_listen, edge.certificates, lookup.certificates, edge.quic_listen, troubleshoot-certificates, cloud-provisioning, dns-editor
sources: docs/operator-guide.md, docs/architecture.md, internal/config/tls.go, internal/certs/readiness.go
---
## Get a certificate over MCP

1. `eridian_certificates`: existing certificates and whether ACME is on. If it is
   off, set `acme.directory_url` and `acme.accept_terms` with
   `eridian_settings_set` (console: Settings › Managed certificates). It applies
   at once.
2. For DNS-01: store the provider's API secret with `eridian_credential_change`
   (kind `dns.<kind>`), then add the provider with
   `eridian_dns_provider_change`. `eridian_dns_providers` lists providers and
   the fields each kind needs.
3. `eridian_certificate_readiness` with the domains and challenges: fix what it
   reports before you order.
4. `eridian_certificate_change` with `action: "create"`. The same tool imports,
   renews, rolls back and deletes. `action: "update"` takes only the `fields` to
   change; the others stay as they are.
5. Put the certificate ID in the service: `eridian_delivery_draft_save`
   `tls: {certificate_id}`, then publish.

Console: **Delivery → Domains**; DNS providers under **Accounts → DNS providers**.

## Managed (ACME)

The controller calls the CA; the CA never connects to the controller. Each domain
picks its challenge (`challenges`; the default is HTTP-01):

- **HTTP-01**: the CA fetches
  `http://<domain>/.well-known/acme-challenge/<token>` on public port **80**,
  which must reach `edge.listen` (7403) on the edges DNS points at. Forward 80
  to it, or create cloud edges with `open_web`. No wildcards. A zone
  hostname works when the servers that answer it have both the lookup and edge
  roles; servers with only the lookup role cannot answer the CA, so use DNS-01
  there.
  A site in site mode (`site-mode`) works too, also with https only or
  `redirect_http`: the edges in its DNS answer the challenge before the
  application sees it, so port 80 must reach each of them.
- **DNS-01**: the controller writes the TXT record `_acme-challenge.<domain>`
  through a DNS provider (Cloudflare, Route 53, Azure DNS, Google Cloud DNS or
  RFC 2136 with TSIG), waits until the zone's nameservers answer it, lets the
  CA validate and removes it. No inbound port. Wildcards work.

DNS-01 records show in the DNS editor as owner `acme` (`eridian_dns_records`)
while a challenge runs and cannot be edited there. For a domain hosted on
Eridian nameservers (`dns-hosting`), the provider is a DNS provider of kind
`eridian` that lists the hosted domain (no credential), when
`eridian_dns_providers` offers that kind; the controller then asks the
domain's own nameservers whether the TXT value is answered. A domain with
DNSSEC at the registrar but hosted on Eridian does not resolve at all, so
every challenge fails: see `troubleshoot-dns`.
Start with the Let's Encrypt staging directory. A failed renewal keeps the active
certificate and backs off from 1 minute, doubling to 12 hours.

## Imported and local

- **Imported.** Upload a PEM chain (leaf first) and key; wildcards allowed. Over
  MCP the chain goes in `fields.certificate_pem` and the key in the separate,
  write-only argument `private_key_pem`. Keys are stored encrypted. Eridian
  cannot renew them: import again in time.
- **Local files.** `edge.certificates` / `lookup.certificates` (`cert_file`,
  `key_file`, absolute paths), read again about every 10 s when they change.

## Which certificate is used

A server picks the certificate whose DNS names cover the requested name (exact,
or a wildcard for one label). Unknown names and clients without SNI fail. TLS
1.2 or later. HTTP/3 needs `edge.quic_listen` (UDP) next to `edge.tls_listen`. An
https zone hostname needs a certificate that covers it.

Rollback swaps back to the previous version while that is still valid.

The console itself is plain HTTP: put it behind a TLS reverse proxy or an SSH
tunnel, and set the public URL to the https address (`listen-recovery`).
