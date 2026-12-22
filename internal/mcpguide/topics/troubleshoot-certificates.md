---
id: troubleshoot-certificates
title: "Troubleshooting: certificates and HTTPS"
category: troubleshooting
summary: ACME HTTP-01 and DNS-01 failures, handshake failures for unknown names, local certificate files and HTTP/3 not advertised.
keywords: acme fails, http-01, dns-01, port 80, letsencrypt, rate limit, staging, handshake failure, unknown name, sni, wildcard, accept_terms, alt-svc, http3 missing, txt record, dns provider
related: certificates, controller.acme, controller.acme.accept_terms, edge.listen, edge.tls_listen, edge.quic_listen, edge.public_https_port
sources: docs/operator-guide.md, docs/architecture.md, internal/config/tls.go, internal/certs/readiness.go, internal/certs/dns01.go, internal/publish/edge.go
---
Start with `eridian_certificate_readiness`: for each domain it lists what blocks
validation and how to fix it. `eridian_certificates` shows each certificate's
state and last error. After a fix, `eridian_certificate_change` with
`action: "renew"` tries again at once. A failed attempt keeps the active
certificate; Eridian retries after 1 minute, doubling to 12 hours. Test with the
CA's staging directory first to avoid rate limits.

## HTTP-01 fails

- The CA must reach the exact host name on public port 80, forwarded to
  `edge.listen` on an edge that delivers a service for that domain over `http`.
- HTTP-01 cannot validate wildcards. Use DNS-01.
- A zone hostname is validated only by servers with both the lookup and edge
  roles, running 1.1.13 or later. Servers with only the lookup role cannot answer
  the CA: use DNS-01, or point the hostname only at servers with both roles.

## DNS-01 fails

DNS-01 needs no inbound port and can issue wildcards.

1. `eridian_dns_providers` with the provider's `id`: is the domain inside one of
   its `zones`?
2. `eridian_dns_provider_change` with `action: "test"` signs in and looks up
   every zone. If sign-in fails, rotate the stored credential
   (`eridian_credential_change`) and test again.
3. The controller waits until the zone's nameservers answer the TXT record
   `_acme-challenge.<domain>`. If that times out, check that the domain is
   delegated to the provider's nameservers and that the controller can reach
   them (outbound DNS).
4. Every domain that uses DNS-01 needs its own entry in `challenges` with
   `type: "dns-01"` and `dns_provider_id`. Domains left out use HTTP-01.

## ACME is off

Set `acme.directory_url` and `acme.accept_terms` (Settings › Managed
certificates, or `eridian_settings_set`). The change applies at once. The
directory URL must be https (http only for a loopback test CA), without query or
fragment.

## HTTPS problems on a server

- **TLS handshake fails.** Edges have no default certificate: a delivered,
  imported or local certificate must cover the requested name (exact, or a
  wildcard for one label). Clients that send no SNI fail.
- **Lookup HTTPS refused.** `lookup.tls_listen` accepts only zone hostnames of
  routes whose service binds https, and the certificate must cover the zone
  hostname.
- **Local files not picked up.** Paths in `edge.certificates` must be absolute
  and readable by the service user. Changed files are read again after about
  10 s; adding an entry needs a restart. They need an HTTPS listener.
- **HTTP/3 not used.** Set the HTTP/3 listener (`listen.edge_quic`) next to the
  HTTPS listener, turn on http3 on the service, forward UDP 443, and set
  `edge.public_https_port` so `Alt-Svc` names the public port.
