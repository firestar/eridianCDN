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
  euros. Set the dollar rate under **Settings → Cloud provisioning →
  Currency rates** (or `eridian_cloud_settings` over MCP); Eridian uses no
  outside rate service. Without a rate you see the euro price and cannot
  create servers. Costs are shown in euros and dollars; the high-cost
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
  and TCP 53 while their nameserver switch is on.
- **Cleanup.** Deleting a server removes it and the resources made for it
  (addresses, per-server firewalls, ports). Shared Eridian firewalls are
  kept for the next server. Eridian only touches resources it created.

## What was and was not tested

Please read this before your first real server:

- **The five new providers were tested against simulated provider APIs
  only.** Every step ran through the real controller: adding an account,
  the estimate, creating an edge, the pinned host key, install, enroll, the
  nameserver switch, deleting, a lost create answer, a controller restart
  in the middle of a create, a wrong host key and a missing currency rate.
  **No real Hetzner Cloud, DigitalOcean, Vultr, Linode or OVHcloud account
  was used yet.** Provider APIs can differ from their documentation.
- Start with one small server and check the provider's console after you
  delete it. `docs/budget-clouds-runbook.md` describes one manual create and
  delete per provider (about a cent or less each).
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
- Windows x64: unchanged from 1.3.0 notes (nodes on 1.2.1 keep working).
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`.
