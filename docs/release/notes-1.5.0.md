## Eridian 1.5.0
1.5.0 upgrades 1.4.x and 1.3.0 in place. Controllers and nodes keep their
data; the controller's database gets migrations 16, 17 and 18.

Make a backup before you upgrade. A 1.4.x controller refuses the upgraded
database, so going back means restoring that backup and installing the older
package.

## Eridian can name the nameservers

- **Choose one domain, and every nameserver gets its name.** The new setting
  **Nameserver domain** (`dns.nameserver_domain`) names a domain under DNS ›
  Domains, hosted by Eridian or kept at a DNS provider. Every server whose
  nameserver is on becomes `ns1`, `ns2`, ... in it, and Eridian keeps the A
  and AAAA records of those names pointing at the servers.
- **It is off until you choose a domain.** Names typed on a server keep
  working and win over the automatic one. Servers already called `ns1` to
  `ns4` in that domain keep those numbers. Typing a name another server has
  automatically asks first; that server then gets the lowest free number.
- **A server keeps its number** while it is offline or draining. Turning its
  nameserver off, revoking or decommissioning it frees the number, and the
  next new nameserver takes the lowest free one.
- **Your records are safe.** A record with other values at such a name is
  never overwritten: the server shows a clash, and you can let Eridian take
  the record over. A record that already had the right address is used as it
  is and stays when the name is no longer needed.
- **Renaming asks first.** Choosing another domain, or none, lists the
  servers that are renamed and the domains that would be left without a
  nameserver, and needs a confirmation. Changing the setting needs the
  `dns.edit` permission besides `cluster.edit`.
- **New alerts:** `dns_nameserver_clash` (other records hold a nameserver's
  name) and `dns_nameserver_record` (its records cannot be kept).
- Registrars still need to be told: after a name or an address changes,
  update the nameservers and glue there. Use fixed public addresses.
- API and MCP: new fields in `GET /api/v1/dns/nameservers`, `POST
  /api/v1/dns/nameservers/{node_id}/take-over`, the MCP action
  `take_over_records`, and `confirm_nameserver` for the cluster settings in
  `eridian_settings_set` and `eridian_settings_rollback`.

## Port 53 beside systemd-resolved

- **The default listener `:53` works on servers where systemd-resolved holds
  127.0.0.53:53** (Ubuntu and others). Before, `nameserver.listen` had to be
  set to the server's address; that stays possible. The Linux service unit
  changed, so upgrade the package on the nameserver servers, not only the
  controller.

## What was and was not tested

- Automatic names were tested with real server processes answering DNS
  over UDP and TCP: numbering, a replacement server taking the freed number
  while the other nameserver kept answering, typed names, renaming with the
  confirmation, clash, take-over and switching off.
- Records at DNS providers were tested against simulated provider APIs
  (Cloudflare, Route 53, Azure DNS, Google Cloud DNS, RFC 2136), not with a
  real provider account before this release.
- The console was walked in a browser against a local controller. Two
  messages were checked in automated tests only: the refusal for a user
  without `dns.edit`, and the reasons a take-over can be refused.
- Port 53 was tested with the packaged service under systemd next to the
  real systemd-resolved, on Debian 13 and Fedora 41, amd64 and arm64: the
  released 1.4.3 does not listen, and after the package upgrade with no
  settings change it answers over UDP and TCP. The query came from the same
  host; a query from another machine, IPv6 and a reboot were not tested.
- Known limits: changing a provider domain's default TTL does not change
  existing nameserver records; two servers that already had the same typed
  name before this version keep it, and one of them shows an error.
- Cloud providers: unchanged since 1.4.1. Hetzner Cloud is still tested
  against a simulated API only.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: no 1.5.0 Windows download. The Windows download stays on
  1.2.1 until a newer MSI has been tested on a Windows device; 1.2.1 nodes
  work with a 1.5.0 controller but cannot be DNS nameservers.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`.
