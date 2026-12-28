---
id: dns-hosting
title: Hosting a domain on your own servers
category: workflow
summary: Turn servers into authoritative nameservers, host a domain (start with a subdomain), give the registrar the names and glue, check the delegation, move a domain from a DNS provider and back, and what is not supported.
keywords: dns, nameserver, authoritative, hosted domain, registrar, glue, delegation, ns record, automatic nameserver names, nameserver domain, ns1, move domain, migrate, subdomain, dnssec, ds record, port 53, eridian_dns_domains, eridian_dns_domain_change, eridian_dns_nameserver_change, eridian_dns_delegation, eridian_dns_delegation_check
related: dns-editor, troubleshoot-dns, ports, reachability, agent-settings
sources: docs/dns-contract.md, docs/operator-guide.md, internal/dnshost/delegation.go, internal/dnshost/move.go, internal/mcpdns/mcpdns.go, internal/nameserver/doc.go
---
Any enrolled server running 1.3.0 or later can answer DNS for your domains.
Being a nameserver is a switch per server (node settings
`nameserver.enabled`, `nameserver.public_name`, `nameserver.listen`), not a
role. The controller stays private: each nameserver fetches its domains over
its control connection and keeps the last good copy on disk, so it keeps
answering while the controller is away (until the SOA `expire`, default 14
days, then SERVFAIL).

**Limits, before you start.** Eridian nameservers do not sign zones (no
DNSSEC), do not act as or feed secondaries (no zone transfers: AXFR/IXFR are
refused), give the same answer everywhere (no location-aware answers yet) and
have no DDoS protection beyond a per-client rate limit (200 answers a second
per /24 or /56). You need at least two nameservers with fixed public
addresses on port 53. If any of that matters for a domain, keep it at a DNS
provider and edit it through Eridian instead (backend provider, see
`dns-editor`).

**Start with a subdomain.** Delegating `cdn.example.com` (an NS record set at
your current provider) puts only that name on Eridian; the parent domain,
its mail and its DNSSEC stay where they are, and undoing it is one record.

## 1. Prepare two or more nameservers

1. `eridian_dns_nameservers` lists every server: `supported` (its build has
   the nameserver), the resolved settings, the public addresses glue would
   use, problems and its last report.
2. For each server: `eridian_dns_nameserver_change` action `enable`, then
   `set_public_name` (such as `ns1.example.com`; one name per server). The
   name must resolve to the server's address: inside the hosted domain the
   controller adds the address records itself (glue), elsewhere add them where
   that name lives.
   From 1.5.0 Eridian can name them for you: set the cluster setting
   `dns.nameserver_domain` to the ID of a domain (`eridian_dns_domains`) with
   `eridian_settings_set` (needs `dns.edit` too). Then `enable` is enough: each
   server becomes the lowest free `ns1`, `ns2`, ... in that domain and Eridian
   keeps the name's A and AAAA records. `set_public_name` overrides a name, an
   empty one returns to the automatic name. An offline server keeps its
   number; disabling, revoking or decommissioning frees it. A typed name wins:
   typing one another server has automatically needs a confirmation, and that
   server gets the lowest free number. Check
   `record_state` in `eridian_dns_nameservers` (`troubleshoot-dns` for `clash`
   and `error`). Changing the domain later renames the servers: it is refused
   (reason `nameserver_renamed`) until the user agrees to `confirm_nameserver`,
   and the registrars must then get the new names.
3. Open UDP and TCP 53 to the internet on each server's public address
   (cloud servers created by Eridian with the nameserver planned get the
   rule; others: see `troubleshoot-dns`). The address used for glue and
   checks is the server's reach entry with role `dns` (`eridian_reach_change`),
   else its public address for the other roles; it must be an IP address
   and port 53.
4. Wait until `eridian_dns_nameservers` shows `listening` and no problems.

## 2. Create the domain and its records

- `eridian_dns_domain_change` action `create` with `fields.name`,
  `fields.backend` `eridian` and `fields.nameserver_node_ids` (in NS order).
  Optional: `default_ttl`, SOA settings. The apex SOA, NS and in-domain
  nameserver addresses are derived (owner `system`).
- Add records with `eridian_dns_changes` (preview, then confirm), or import a
  zone file or the provider's zone with `eridian_dns_import`.
- `eridian_dns_domains` with `domain` shows each nameserver serving the
  current serial.

## 3. Delegate at the registrar

`eridian_dns_delegation` returns the steps in order and the values:

1. If DNSSEC is on (DS records at the parent), remove the DS records at the
   registrar first and wait for their TTL. Eridian does not sign: a signed
   delegation to unsigned nameservers fails for every validating resolver.
2. For names inside the domain (`ns1.example.com` for `example.com`),
   register glue (host records) with the addresses shown.
3. Set the domain's nameservers to the public names, all of them, nothing
   else.
4. Wait for the parent's TTL (often 1-2 days for TLDs), then run
   `eridian_dns_delegation_check`. `ok` means the parent lists exactly your
   nameservers and each answers authoritatively with the current serial.

The controller checks again every 6 hours and 10 minutes after a nameserver
change, and raises the alert `dns_delegation` for `mismatch`, `lame` or
`stale_serial` lasting an hour. Checks run from the controller's network;
the internet may see something else until caches expire.

## Moving a domain to Eridian

A domain's backend never changes: moving is a new hosted domain plus an
import.

1. Create the hosted domain (step 2) while the provider still serves it.
2. `eridian_dns_import` source `provider` (or `zonefile` with an export)
   into it. Read the warnings: a Cloudflare proxied record imports its real
   origin address and publishes it; a flattened apex CNAME becomes ALIAS;
   `dnssec_at_parent` means DS records must go first.
3. `eridian_dns_delegation_check` action `move_check` compares, set by set,
   what the current nameservers answer with what Eridian answers. Pass extra
   names the provider has that the domain may lack (`names`). Fix every
   `different` or `only_current` set until `ready` is true.
4. Lower the TTL of the NS records at the old provider if you can, then
   switch the registrar (step 3). Keep the old provider's zone unchanged until
   the delegation check is `ok` and the old NS TTL has passed: resolvers ask
   either side meanwhile.
5. Delete the domain at the old provider only then. If the domain was edited
   through Eridian as a provider domain, delete that entry with
   `eridian_dns_domain_change` action `delete` (the provider is not touched).

## Moving back to a DNS provider

1. Export with `eridian_dns_zonefile` and import it at the provider (or
   create a provider domain in Eridian for the provider's zone and
   `eridian_dns_import` source `zonefile` into it). ALIAS lines are Eridian
   extensions: replace them with the provider's own (Cloudflare flattened
   CNAME, Route 53 alias) or plain A/AAAA records.
2. Switch the registrar to the provider's nameservers, remove the glue
   records you registered for Eridian's names, and wait for the parent's TTL.
3. Keep the Eridian domain serving until then; delete it last (its
   nameservers stop answering at once).
