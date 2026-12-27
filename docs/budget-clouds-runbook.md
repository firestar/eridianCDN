# Budget clouds: one real create and delete per provider (runbook)

Card B7, release 1.4.0. The five budget adapters (Hetzner Cloud,
DigitalOcean, Vultr, Akamai Linode, OVHcloud) were first tested only against
their API mocks (`internal/cloud/<id>/<id>mock`,
`tools/cloudfixture/budget_e2e_test.go`). Card B8 (2026-12-26) ran this
runbook against the real APIs of Vultr, DigitalOcean and Akamai Linode;
OVHcloud was checked up to the create (blocked by a security group quota of
0) and Hetzner Cloud was not tested. Card B11 (2026-12-27) added the host
firewall fallback for such projects and ran OVHcloud for real. Results and
the fixes they led to: `docs/evidence/b8-real-providers/README.md`,
`docs/evidence/b11-ovh-live/README.md`. **Each run creates one billed
server. Do not run it without the account owner's approval.**

Prices below were checked on 2026-12-26 against each provider's own public
price list (Hetzner: not checked). The console's estimate is the figure to
confirm.

## Before every run

1. A test controller on 1.4.0 (not meridian-01), with `cloud.egress_addresses`
   set to its public address and the Linux packages verified (readiness:
   ready). A private test controller can take packages from a loopback
   release feed (`cloud.release_feed_url` `http://127.0.0.1:<port>`, a
   throwaway key in `cloud.release_keys`); `cloud.packages` accepts https
   only.
2. Settings → Cloud provisioning → Currency rates: `EUR` set (Hetzner Cloud,
   OVHcloud in euro subsidiaries), `CAD` for an OVHcloud CA account (prices
   are in the subsidiary's currency; without the rate sizes show "price
   unavailable" and creation is refused).
3. Preferably a fresh project/account at the provider with **nothing else in
   it**, so anything left after the delete is visibly ours. In a live
   account, save a read-only inventory (servers, volumes, addresses,
   firewalls, SSH keys, tags) before and compare after.
4. Create in the console: 1 server, roles **agent** only, approval
   **manual**, the cheapest size below, Ubuntu 24.04. Review the estimate and
   the firewall lines before confirming.
5. After **Ready**: check the server row shows `host key: generated,
   replaced` (OVHcloud: `console output`) and the node is pending with
   delivery held. Nameserver check: port 53 opens only for **approved**
   servers, so approve the node (delivery stays held), turn the nameserver
   switch on for 2 minutes, check the provider shows UDP/TCP 53, then off.
6. Revoke the node if it was approved, remove the server (Provisioning →
   server → Remove), wait for **Deleted**.
7. In the provider's console check that no server, IP address, volume or
   per-server firewall is left. Shared `eridian-*` firewalls / groups, the
   shared tags and the no-password SSH key (`eridian-no-password-login`,
   DigitalOcean) may stay by design; delete them by hand when finished.
8. Disconnect and delete the account, delete the stored credential, revoke
   the token at the provider.

Each run proves, against the real API: the token check and its scope
report, catalog and price shape (currency, included disk and traffic),
create with first-boot data accepted (size limits, encoding), firewall
attached before the server takes traffic, host key handover, delete and
cleanup. It does not prove sold-out, quota or rate-limit handling (mocked
only).

## Hetzner Cloud (not tested against the real API)

- Account: Hetzner Cloud project. Token: Security → API tokens, **Read &
  Write** (read-only tokens are refused).
- Cheapest: `cx22`/`cx23` (2 vCPU, 4 GiB, 40 GB), about EUR 3.79-4.59 per
  month, billed hourly (about EUR 0.006 per hour, one hour minimum). Primary
  IPv4 adds about EUR 0.50 per month. Not checked against a live price list.
- Expected cost of one run: under EUR 0.02.
- Also proves: server stays powered off until its firewall reports applied;
  the primary IP is deleted with the server.

## DigitalOcean (tested 2026-12-26)

- Token: API → Tokens, **custom scopes**: account:read, regions:read,
  sizes:read, image:read, vpc:read, ssh_key:read/create, tag:read/create/delete,
  firewall:read/create/update, droplet:read/create/delete; for the
  nameserver check also droplet:update, reserved_ip:read.
- Cheapest: `s-1vcpu-512mb-10gb` USD 4 per month (USD 0.00595 per hour,
  0.5 TB); suitable and used: `s-1vcpu-1gb` USD 6 per month
  (USD 0.00893 per hour, 25 GB, 1 TB). Per-second billing with a minimum of
  60 s or USD 0.01.
- Expected cost: USD 0.01.
- Seen: the team firewalls are applied by tag (status `succeeded`, nothing
  pending, from the first read); no unfiltered window was observed; the
  image has no host firewall.

## Vultr (tested 2026-12-26)

- Key: Account → API, a user with **subscriptions_view, subscriptions,
  provisioning, firewall**. Add the controller's egress address to the key's
  access control list, or every call answers "Unauthorized IP".
- Cheapest suitable: `vc2-1c-1gb` USD 5 per month (USD 0.007 per hour, 25 GB,
  1 TB); `vc2-1c-0.5gb` (USD 3.50, 512 MB) is listed but too small, the
  IPv6-only `vc2-1c-0.5gb-v6` is not offered.
- Expected cost: USD 0.01 (hourly billing).
- Seen: Vultr's Ubuntu image runs ufw (SSH only); the installer opens the
  control and role ports in it (fixed in B8). A new instance reports
  "stopped" and delete answers 409 "locked" while Vultr sets it up; both are
  handled since B8.

## Akamai Linode (tested 2026-12-26)

- Token: Cloud Manager → API Tokens, **Linodes read/write, Firewalls
  read/write, Images read only**.
- Cheapest: `g6-nanode-1` (Nanode 1 GB) USD 5 per month (USD 0.0075 per
  hour, 25 GiB, 1 TB); region needs the Metadata capability for user data.
- Expected cost: USD 0.01.
- Seen: per-server Cloud Firewall attached at create and deleted with the
  server; Linode keeps tags after their last object, so the shared tags
  `eridian` and `eridian-account=<id>` stay (delete by hand when finished).

## OVHcloud Public Cloud (tested 2026-12-27, card B11)

- Account: a Public Cloud project; Users & Roles → an OpenStack user with
  **Compute Operator, Network Operator, Network Security Operator, Image
  Operator**. Enter user name, password, project ID and the account's
  subsidiary (country). US accounts use `auth.cloud.ovh.us`.
- Security groups: with room in the region (security_group ≥ 4 and
  security_group_rule ≥ 34 for one agent with the nameserver check)
  Eridian uses its own groups. New projects often have **0 / 0 in every
  region** (the test CA project did, while Nova allowed 3 instances, 6
  cores, 25 GB; GRA11 8 / 34 / 90 GB). Then the estimate shows a
  **host firewall** plan (`host_only`, warning "Weaker firewall"): the
  server gets the default group unchanged and Eridian's rules in nftables
  on the server, loaded from the first-boot data and on every boot; port 53
  follows the nameserver switch; the server detail reads
  `host firewall: eridian-nftables`. The credential check names the quota
  per region. OVHcloud support or the Control Panel AI Assistant can raise
  the quota (the Quotas page upgrade does not cover security groups).
  Results: `docs/evidence/b11-ovh-live/README.md`.
- Nameserver check on Ubuntu: systemd-resolved holds `:53` on
  127.0.0.53; set `nameserver.listen` to the server's public address.
- Cheapest: `d2-2` (1 vCPU, 2 GB, 25 GB). Subsidiary CA: CAD 0.0167 per hour
  (public catalog), shown as CAD 12.19 per month (hourly x 730). Euro
  subsidiaries: about EUR 0.0088 per hour (not checked live).
- Expected cost: under EUR / CAD 0.02 (OVHcloud bills started hours).
- Also proves: Keystone auth to an OVHcloud host only, prices from the
  subsidiary's public catalog, host keys read from the Nova console log
  (`console_output`), security groups or the host firewall on the server,
  port cleanup; with the host firewall also reboot (rules before the
  network) and the nameserver switch on the server.

## Record the result

Per provider: date, controller version, region, size, the estimate shown,
the provider's invoice line, the controller's audit events, anything left
after step 7, and every difference from the mock. Fix each difference with
a mock correction, a test and an adapter fix (as in B8).
