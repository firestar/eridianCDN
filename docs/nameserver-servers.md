# Nameserver servers: port 53, fixed addresses and replacement

Card D5 of the DNS contract (`docs/dns-contract.md`, section 12). A server
answers DNS for hosted domains only while its nameserver switch is on (node
setting `nameserver.enabled`). It then listens on `nameserver.listen`
(default `:53`) over UDP and TCP. This page says what that needs on the
server, in its network, and before a nameserver server is stopped or
replaced.

## Let Eridian name the nameservers

From 1.5.0 you do not have to type a name on every server. Choose one domain
under DNS › Domains as the **Nameserver domain** (cluster setting
`dns.nameserver_domain`; API and MCP take the domain's ID). It may be hosted
by Eridian or kept at a DNS provider. The setting needs `cluster.edit` and
`dns.edit`.

- **Names.** Every approved server whose nameserver is on gets the lowest
  free name `ns1.<domain>`, `ns2.<domain>`, ... A name typed on the server
  (`nameserver.public_name`) wins; clearing it returns to the automatic one.
  A typed `ns3.<domain>` keeps number 3; if another server has that name
  automatically, Eridian asks first and then gives that server the lowest free
  number.
- **Records.** Eridian keeps an A record for the server's public IPv4 and an
  AAAA record for its public IPv6 address (reach role `dns`, else its other
  roles) at each name, also for typed names inside the domain, and changes
  them when the address changes. Nothing else in the domain is touched.
- **Records that were there before.** Other values at such a name are a
  clash: Eridian leaves them alone, the server's page shows them, and after 5
  minutes there is an alert (`dns_nameserver_clash`). Take them over there
  (MCP `eridian_dns_nameserver_change` action `take_over_records`) or delete
  them. A record that already has the right address is used as it is, and it
  stays when the name is not needed any more; records Eridian created or took
  over are removed then.
- **Replacing a server keeps the number.** A server that is offline or
  draining keeps its number. Turning its nameserver off, revoking or
  decommissioning it frees the number, and the next server switched on takes
  the lowest free one. So to give a new server the old name `ns2`, free it
  first (while the other nameservers answer), then switch the new one on. If
  you bring the new server up first, it gets the next number, such as `ns5`:
  then the registrar needs the new name. If the old record was there before
  Eridian, the new server shows a clash until you take it over.
- **Another domain, or none**, renames every automatic nameserver. Eridian
  lists the servers and the hosted domains left without a nameserver, and asks
  for a confirmation.
- **Fixed addresses still matter.** Eridian changes the records in the
  domain, not the glue at the registrar. When a nameserver's address or name
  changes, update the registrar too (see below).

## What Eridian does

| Where | What |
|---|---|
| Linux package | `eridian.service` grants exactly one capability, `CAP_NET_BIND_SERVICE` (binding ports below 1024), in `CapabilityBoundingSet=` and `AmbientCapabilities=`. Every other hardening line stays (`NoNewPrivileges`, `ProtectSystem=strict`, the syscall filter, ...). Servers installed by the remote installer and cloud provisioning get the same unit from the package. |
| Windows installer | Adds the Windows Firewall rules "Eridian nameserver (UDP 53)" and "(TCP 53)" for `eridian.exe` (removed on uninstall). Windows services may bind 53 without extra rights. |
| Cloud servers Eridian created | UDP 53 and TCP 53 from anywhere are opened while the switch is on and closed when it is turned off, also for servers created before 1.3.0 (nothing is recreated). AWS: managed security group `eridian-nodes-dns` per VPC, added to and removed from the server's network interface (needs `ec2:ModifyNetworkInterfaceAttribute` in the policy in addition to the provisioning permissions). Azure: rules `eridian-dns-udp` and `eridian-dns-tcp` in the server's own network security group. GCP: rule `eridian-dns-<network>` targeting the network tag `eridian-dns`, which the server carries only while the switch is on; Shared VPC networks get no rule (ask the host project to allow udp:53 and tcp:53 to that tag). The cost estimate lists these rules when the request's placement group or the cluster default turns the switch on. |
| Cloud servers' own firewall (1.4.0) | The cloud installer opens UDP and TCP 53 (with the control and role ports) in an active ufw or firewalld at install and never closes them there; the provider firewall above follows the switch, and nothing listens on 53 while it is off. Eridian cannot change the host firewall later (the node service has no rights on it; the setup access is removed after enrollment). The server's page shows what was opened (`host_firewall`). Linux servers installed before 1.4.0 get a problem with the commands to run once (`sudo ufw allow 53/udp && sudo ufw allow 53/tcp`, or `sudo firewall-cmd --permanent --add-port=53/udp --add-port=53/tcp && sudo firewall-cmd --reload`) while their switch is on, until the port check gets answers. |
| Cloud servers with only Eridian's nftables (1.4.1) | OVHcloud projects without security group quota get servers whose only inbound filter is the nftables table `inet eridian` from the first-boot data (`host_firewall: eridian-nftables`). There is no provider rule: the table opens UDP and TCP 53 while the switch is on (`eridian-hostfw-dns.path`). The DNS page, `GET /api/v1/dns/nameservers` (`host_firewall`) and the MCP tools say so instead of asking for a security group rule. Beside Ubuntu's systemd-resolved (`127.0.0.53:53`) the default `:53` works from 1.5.0; on older servers set `nameserver.listen` to the public address. |
| Controller | Every 5 minutes it asks each switched-on server for an SOA over UDP and over TCP at its LAN and public addresses (reach role `dns`, else the hosts of its other roles). A missing answer, a port held by another program, a missing capability, a cloud firewall failure and an address that is not fixed show as problems of the nameserver. The check runs from the controller's network only; the delegation check is the outside view. |

## Servers Eridian does not manage

Open UDP and TCP 53 from anywhere yourself:

1. In the network firewall in front of the server (cloud security group,
   router, hosting panel).
2. On the server: `firewall-cmd --permanent --add-port=53/udp --add-port=53/tcp && firewall-cmd --reload`
   (firewalld), `ufw allow 53/udp && ufw allow 53/tcp` (ufw), or
   `nft add rule inet filter input udp dport 53 accept` and the same for
   `tcp`. Windows: the installer's rules, or
   `New-NetFirewallRule -Name eridian-dns-udp -DisplayName 'Eridian nameserver (UDP 53)' -Direction Inbound -Protocol UDP -LocalPort 53 -Action Allow`
   and the same with `-Protocol TCP`.
3. Port 53 beside systemd-resolved: its stub listener holds `127.0.0.53:53`.
   From 1.5.0 the default `:53` works beside it: the nameserver then binds
   each of the server's addresses instead, and looks for new ones every 30
   seconds. Up to 1.4.3 the Linux service unit kept it from listing the
   addresses, so set `nameserver.listen` to the server's own address there
   (such as `203.0.113.5:53`; behind NAT the private one). That setting
   stays possible, as does `DNSStubListener=no` in
   `/etc/systemd/resolved.conf`. Stop bind (named), dnsmasq or unbound on
   the server's addresses. On Windows the DNS Server role and Internet
   Connection Sharing hold 53.
4. Check: `dig @203.0.113.5 example.com SOA +norecurse` and the same with
   `+tcp` from outside your network.

## Fixed public addresses

Registrars publish a nameserver's address as glue, and resolvers cache it
for up to two days. A nameserver whose address changes is unreachable for
everyone who still has the old one. Give every nameserver server a fixed
address before you assign it to a domain:

| Provider | Address Eridian creates | Fixed address |
|---|---|---|
| AWS | auto-assigned public IPv4: released when the instance stops, gone when it is replaced | Elastic IP associated with the instance |
| Azure | static public IP `<server>-ip`: kept across stop and deallocate, deleted with the server | a static public IP of your own, attached to the server's network interface (Eridian never deletes it) |
| GCP | ephemeral external IP: released when the instance stops, gone when it is replaced | reserved static external address on the instance's access config |

The console warns when a switched-on cloud nameserver's address is not
fixed. Eridian never allocates addresses itself.

## Replacing a nameserver server

Never remove a nameserver from a domain and its registrar in one step.
Resolvers keep the old NS and glue records for their TTL (often 48 hours at
the parent). Do it in this order:

1. **Bring up the new server first.** Enroll it, approve it, set
   `nameserver.public_name` (a new name such as `ns3.example.com`, or the
   old name if you move the address; with automatic names leave it empty for
   the next free number), turn its nameserver on and wait until
   the console shows it listening, serving the current serial, and without
   port problems.
2. **Either move the address**, if the old server has a fixed address
   (Elastic IP, your own static IP, reserved address): stop the old server,
   move the address to the new server, give the new server the old public
   name, and replace the old server with the new one in the domain's
   nameservers. Glue and NS records stay valid; skip to step 5.
3. **Or add the new nameserver everywhere before removing the old one:** add
   the new server to the domain's nameservers (the NS records change and
   both answer), then at the registrar register the new glue host (name and
   address) and add it to the domain's nameservers. Run the delegation check
   until it shows `ok`.
4. **Wait** for the parent zone's NS TTL (the delegation page shows it; 48
   hours when unsure), then remove the old server from the registrar's
   nameserver list and delete its glue host, then from the domain's
   nameservers in Eridian.
5. **Turn the old server's nameserver off**, check the delegation again,
   then decommission the old server.

Changing a nameserver's address in place is the same as step 3 with the new
address: update the glue host at the registrar first, wait for the TTL,
then change the server.
