---
id: troubleshoot-dns
title: Troubleshooting DNS hosting
category: troubleshooting
summary: A nameserver that does not answer (port 53 in use, firewall, switched off), wrong or missing glue, a stale copy, DNSSEC still on at the registrar, and what each delegation state means.
keywords: dns, port 53, address already in use, systemd-resolved, dnsmasq, firewall, ufw, firewalld, nftables, windows firewall, lame, mismatch, not_delegated, stale_serial, glue, servfail, stale, expired, dnssec, ds record, alert, dns_nameserver_down, dns_delegation, dns_copy_stale, dns_nameserver_address, dns_nameserver_clash, dns_nameserver_record, record_state, clash, take_over_records
related: dns-hosting, dns-editor, ports, reachability
sources: docs/dns-contract.md, internal/dnsports/manual.go, internal/dnsports/servers.go, internal/nameserver/server.go, internal/dnshost/delegation.go, packaging/linux/eridian.service
---
Start with `eridian_dns_nameservers` (problems and last report per server),
`eridian_dns_domains` with `domain` (each assigned server's state) and
`eridian_dns_delegation_check` (the parent's and the nameservers' view). The
controller checks from its own network; the internet may differ until caches
expire.

## Port 53 already in use

Report `last_error` "listen udp ...: bind: address already in use
(systemd-resolved? ...)", problem "another DNS service (often
systemd-resolved) holds port 53".

On Linux the systemd-resolved stub listens on 127.0.0.53:53, so binding every
address at once (`:53`) fails. From 1.5.0 the default `:53` works beside it:
the nameserver binds each of the server's addresses instead and looks for new
ones every 30 seconds. If the error remains, bind, dnsmasq or another DNS
server holds the server's own address: stop or move it.

Servers before 1.5.0 lack this (their service unit blocks listing the
addresses). Upgrade the package, or:

- set the listen address to the public one: `eridian_dns_nameserver_change`
  action `set_listen`, `listen` `203.0.113.5:53` (behind NAT: the server's
  private address that the public address forwards to); this stays possible
  in every version; or
- turn the stub off: `DNSStubListener=no` in /etc/systemd/resolved.conf, then
  `systemctl restart systemd-resolved`.

"could not list this server's addresses": the running service unit lacks
`AF_NETLINK` in `RestrictAddressFamilies` (an old unit or a drop-in). Update
the package, run `systemctl daemon-reload` and restart the service, or set
the listen address as above.

"may not bind port 53": the service unit of 1.3.0 grants
`CAP_NET_BIND_SERVICE`; update the package and restart (a drop-in that clears
`AmbientCapabilities` keeps it from working).

## Firewall

Problems such as "does not answer over UDP" or "over TCP" come from the
controller's port check. Resolvers need both: UDP for most answers, TCP for
large ones (truncated). Open inbound UDP and TCP 53 from anywhere:

- network firewall in front of the server (cloud security group, router,
  hosting panel). Servers Eridian creates with the nameserver planned get the
  rule (GCP: IPv4 only);
- firewalld: `firewall-cmd --permanent --add-port=53/udp --add-port=53/tcp && firewall-cmd --reload`;
- ufw: `ufw allow 53/udp && ufw allow 53/tcp`;
- nftables: `nft add rule inet filter input udp dport 53 accept` and the same for tcp;
- Windows: the installer adds rules for eridian.exe; by hand
  `New-NetFirewallRule -Name eridian-dns-udp -Direction Inbound -Protocol UDP -LocalPort 53 -Action Allow`
  and the same for TCP.

Servers with `host_firewall: eridian-nftables` (OVHcloud projects without
room for security groups) have no provider firewall to change: their own
nftables table `inet eridian` opens UDP and TCP 53 while the switch is on.
If such a server is on but not listening, read its `last_error` and see
"Port 53 already in use" above. On the server,
`sudo nft list set inet eridian dns_ports` lists 53 while the switch is on.

A server whose exposure is internal, or without a public address, cannot be
reached from the internet at all: give it a reach entry with role `dns` and
its public IP on port 53 (`eridian_reach_change`).

## Switched off or not serving

State `not_serving`: `nameserver.enabled` is off for the server (check its
group and the cluster default with `eridian_settings_get` document server),
or it is not listening. `offline`: no heartbeat. `unsupported`: the server
runs a build without the nameserver (before 1.3.0); upgrade it. Turning an
assigned server off asks for confirmation; take it out of the domain first.

## Nameserver name: clash or error

With automatic names (cluster setting `dns.nameserver_domain`) Eridian keeps
the address records of every nameserver name in that domain.
`eridian_dns_nameservers` shows `record_state` per server:

- `clash` (alert `dns_nameserver_clash` after 5 minutes): other records hold
  the name (`record_found`) and are not overwritten. If `can_take_over` is
  true and the user agrees that nothing else needs them,
  `eridian_dns_nameserver_change` action `take_over_records` replaces them.
  A CNAME, a record of a managed zone or a read-only provider record must be
  deleted or moved first, or give the server another name
  (`set_public_name`). A Cloudflare proxied record clashes even with the right
  address.
- `error` (alert `dns_nameserver_record`): `record_error` says why: no public
  IP address (add a reach entry with role `dns`), two servers with the same
  name, or the DNS provider refused the write (it is retried).
- `pending`: not written yet, or the domain has no nameserver of its own.

## Wrong or missing glue

Delegation `mismatch` lists `missing` and `extra` names: the registrar's
nameserver list must equal the domain's. `glue_ok` false: the parent returns
addresses for an in-domain nameserver name that are not its current address,
often after the server moved; update the host records at the registrar (alert
`dns_nameserver_address`). A public name that is a host name instead of an
address cannot be used for glue (problem on the nameserver). Every change at
the registrar takes the parent's TTL to show.

## Lame delegation

`lame`: the parent lists a server that does not answer authoritatively for
the domain: it is off, port 53 is blocked, the domain is not assigned to it,
or its public name points at another host. Fix that server or remove it at
the registrar.

## Stale copy

`stale_serial`, state `stale` and alert `dns_copy_stale` (10 minutes): a
server answers an older serial because it cannot fetch the new content (no
control connection, or content rejected: see its `error`). It keeps answering
the old data until the SOA `expire` (default 14 days) without contact, then
state `expired` and SERVFAIL. Bring its control connection back
(`eridian_node_get`); it fetches the current content at once.
`dns_nameserver_down`: an assigned server has not served the current serial
for 5 minutes.

## DNSSEC still on at the registrar

Import warning `dnssec_at_parent` or check `ds_at_parent`: the parent has DS
records, so validating resolvers expect signed answers. Eridian does not sign,
and those resolvers return SERVFAIL for the whole domain. Remove the DS
records (turn DNSSEC off) at the registrar, wait for their TTL, then
delegate. Keep DNSSEC-signed domains at a provider that signs.

## Answers look wrong

`eridian_dns_records` shows what is stored; `eridian_dns_zonefile` the zone
as served. The serial in `eridian_dns_domains` must match what each server
reports. Resolvers cache answers for their TTL (and "no such name" for the
SOA negative TTL, 300 s by default): lower TTLs before planned changes.
