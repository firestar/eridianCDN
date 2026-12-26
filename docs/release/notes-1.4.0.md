## Eridian 1.4.0

1.4.0 upgrades 1.3.0 in place. Controllers and nodes keep their data. The
database needs no migration: existing AWS, Azure and GCP accounts,
provisions and servers stay as they are. Upgrade the controller first;
servers can follow later.

Make a backup before you upgrade. Going back to 1.3.0 with the same database
was not tested; to go back, restore the backup.

## Five more cloud providers

- **Hetzner Cloud, DigitalOcean, Vultr, Akamai Linode and OVHcloud** next to
  AWS, Azure and Google Cloud. Connect an account, pick a location, size and
  image, review the monthly cost and the firewall, and Eridian creates the
  servers, installs itself and enrolls them, as for the other providers.
- **Linux servers only** on these five. Windows images are not offered.
- **Simple credentials.** Hetzner Cloud, DigitalOcean, Vultr and Linode use
  one API token. OVHcloud uses an OpenStack user of your Public Cloud project
  and the country of your OVHcloud account (it picks the price list). The
  Add account wizard lists the token scopes or roles each provider needs.
  The token or password is only ever sent to that provider's API.
- **Prices in the provider's currency.** Hetzner Cloud and OVHcloud bill in
  euros (OVHcloud accounts in Canada in Canadian dollars). Set the dollar
  rate under **Settings → Cloud provisioning →
  Currency rates** (or `eridian_cloud_settings` over MCP); Eridian uses no
  outside rate service. Without a rate you see the native price and cannot
  create servers. Costs are shown in that currency and in dollars; the high-cost
  threshold stays in dollars. If the rate changes after you reviewed a cost,
  Eridian asks you to review it again.
- **Disk and traffic included.** Sizes of these providers include their
  disk, so the disk size follows the size and costs nothing extra. Included
  monthly traffic is shown where the provider lists it.
- **SSH host keys without a console.** Hetzner Cloud, DigitalOcean, Vultr
  and Linode do not show a server's console text. Eridian makes the new
  server's first SSH host key itself, trusts only that key, and has the
  server replace it before the setup access is removed. OVHcloud servers
  print their keys on the console log, which Eridian reads. A server
  presenting any other key is refused and deleted.
- **Firewall first.** Each server gets a firewall that opens SSH and the
  control port only to the controller's address. Nameserver servers get UDP
  and TCP 53 while their nameserver switch is on (approved servers only).
- **Host firewalls.** Some images turn on a firewall inside the server
  (Vultr's Ubuntu runs ufw with only SSH open). After installing, Eridian
  opens its control and role ports and UDP and TCP 53 in an active ufw or
  firewalld (nothing is changed when neither is active); the provider
  firewall still decides who may connect, and opens 53 only while the
  nameserver switch is on. Turning the switch off closes 53 at the
  provider, and nothing listens on 53 while it is off. Eridian cannot
  change the server's own firewall later: the node service has no rights
  on it and the setup access is removed after enrollment. Each server's
  page shows what was opened (Host firewall).
- **Servers installed before 1.4.0** (release candidates included) did not
  get port 53 in their own firewall. When the nameserver switch of such a
  Linux server is on, the console and MCP show a warning with the command
  to run once on the server: `sudo ufw allow 53/udp && sudo ufw allow
  53/tcp` (ufw) or `sudo firewall-cmd --permanent --add-port=53/udp
  --add-port=53/tcp && sudo firewall-cmd --reload` (firewalld). The warning
  goes away once the controller's port check gets answers. **This fix was
  not tested again on a real Vultr server**; it was tested with simulated
  servers and a stub ufw and firewalld only.
- **Cleanup.** Deleting a server removes it and the resources made for it
  (addresses, per-server firewalls, ports, and its own tags on DigitalOcean
  and Linode). Shared Eridian firewalls and tags are kept for the next
  server. Eridian only touches resources it created.
- **Removing every server ends the provision.** A provision waiting for
  approval whose last server was removed (from the console, the API or
  MCP) is now canceled with "every server removed" (it was left waiting for
  approval with no server); retry it to create the servers again. With
  servers left it keeps waiting while one awaits approval and is completed
  once every server left is approved. Provisions an earlier version left
  stuck are canceled when the controller starts on 1.4.0.
- **Release feed.** The controller's package feed now finds the `.rpm` of
  a pre-release (`eridian-1.4.0-rc1.x86_64.rpm`, the name the package build
  writes); before, pre-release rpms were never offered. Custom packages
  (`cloud.packages`) and the release feed follow one URL rule: https, or
  http only to a loopback address of the controller (`127.0.0.1`, `::1`,
  `localhost`).

## What was and was not tested

Please read this before your first real server:

- **In short: DigitalOcean, Akamai Linode and Vultr were tested with real
  servers. OVHcloud and Hetzner Cloud were tested against simulated APIs
  only: no real server was created at either.** The port 53 host firewall
  fix (Host firewalls, above) was not tested again on a real Vultr server.
  The five new providers create Linux servers only.
- **Vultr, DigitalOcean and Akamai Linode were tested with one real server
  each** (December 2026): account check, prices against the providers'
  own price lists, create, the pinned and replaced host key, install,
  enroll, the nameserver switch, delete and cleanup. No server was
  reachable on a port its firewall did not open at any point of the boot
  (IPv4; IPv6 was not probed). The real Vultr API showed three behaviours
  the simulation did not have (the host firewall, a "stopped" state during
  setup, "Server is currently locked" on an early delete); all three are
  fixed in this release, as are tags DigitalOcean and Linode kept after a
  delete.
- **OVHcloud**: the real API was used up to the create (account, regions,
  prices in
  the account's currency); no server was created because the test
  project's security group quota was 0. A project needs room for one
  security group per server.
- **Hetzner Cloud was tested against a simulated API only.**
- Every step also runs through the real controller against simulated
  provider APIs: a lost create answer, a controller restart in the middle
  of a create, a wrong host key and a missing currency rate.
- Start with one small server and check the provider's console after you
  delete it. `docs/budget-clouds-runbook.md` describes one manual create and
  delete per provider (about a cent each).
- Azure keeps trusting the first SSH host key it sees, as in 1.3.0.

## Console and AI assistants

- The Add account wizard has a setup guide for each new provider.
- New settings page **Currency rates**.
- The provisioning page shows the provider's own price, the included disk
  and traffic, and a banner when a rate is missing.
- MCP: still 133 tools. The provider lists, credential kinds, catalog,
  estimate, create and settings tools cover the five providers, including
  currency, included disk and traffic. The guide topic
  `cloud-provisioning` explains the differences.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: no 1.4.0 Windows download. The Windows download stays on
  1.2.1 until a 1.4.0 MSI has been tested on a Windows device; 1.2.1 nodes
  work with a 1.4.0 controller but cannot be DNS nameservers.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`.
