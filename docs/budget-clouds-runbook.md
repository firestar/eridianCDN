# Budget clouds: one real create and delete per provider (runbook)

Card B7, release 1.4.0. The five budget adapters (Hetzner Cloud,
DigitalOcean, Vultr, Akamai Linode, OVHcloud) were tested only against
their API mocks (`internal/cloud/<id>/<id>mock`,
`tools/cloudfixture/budget_e2e_test.go`). This runbook is the first check
against the real APIs. **Each run creates one billed server. Do not run it
without the account owner's approval** (it was not run for 1.4.0).

Prices below are the providers' list prices as documented in 2026-12; they
were not checked against a live price page. The console's estimate is the
figure to confirm.

## Before every run

1. A test controller on 1.4.0 (not meridian-01), with `cloud.egress_addresses`
   set to its public address and the Linux packages verified (readiness green).
2. Settings → Cloud provisioning → Currency rates: `EUR` set (Hetzner Cloud,
   OVHcloud).
3. A fresh project/account at the provider with **nothing else in it**, so
   anything left after the delete is visibly ours.
4. Create in the console: 1 server, roles **agent** only, approval
   **manual**, the cheapest size below, Ubuntu 24.04. Review the estimate and
   the firewall lines before confirming.
5. After **Ready**: check the server row shows `host key: generated,
   replaced` (OVHcloud: `console output`) and the node is pending with
   delivery held. Optional: turn the nameserver switch on for 2 minutes and
   check the provider console shows UDP/TCP 53, then off.
6. Remove the server (Provisioning → server → Remove), wait for **Deleted**.
7. In the provider's console check that no server, IP address, volume or
   per-server firewall is left. Shared `eridian-*` firewalls / groups and the
   `eridian-bootstrap` SSH key entry may stay by design; delete them by hand
   when finished.
8. Disconnect and delete the account, delete the stored credential, revoke
   the token at the provider.

Each run proves, against the real API: the token check and its scope
report, catalog and price shape (currency, included disk and traffic),
create with first-boot data accepted (size limits, encoding), firewall
attached before the server takes traffic, host key handover, delete and
cleanup. It does not prove sold-out, quota or rate-limit handling (mocked
only).

## Hetzner Cloud

- Account: Hetzner Cloud project. Token: Security → API tokens, **Read &
  Write** (read-only tokens are refused).
- Cheapest: `cx22`/`cx23` (2 vCPU, 4 GiB, 40 GB), about EUR 3.79-4.59 per
  month, billed hourly (about EUR 0.006 per hour, one hour minimum). Primary
  IPv4 adds about EUR 0.50 per month.
- Expected cost of one run: under EUR 0.02.
- Also proves: server stays powered off until its firewall reports applied;
  the primary IP is deleted with the server.

## DigitalOcean

- Token: API → Tokens, **custom scopes**: account:read, regions:read,
  sizes:read, image:read, vpc:read, ssh_key:read/create, tag:read/create/delete,
  firewall:read/create/update, droplet:read/create/delete; optional
  droplet:update, reserved_ip:read.
- Cheapest: `s-1vcpu-512mb-10gb` USD 4 per month (USD 0.006 per hour); the
  mock case uses `s-2vcpu-4gb` (USD 24 per month).
- Expected cost: USD 0.01 (per-second billing with a one-minute minimum, or
  one hour depending on account terms).
- Also proves: the team-wide `eridian-*` firewall is applied by tag, not
  duplicated; the scope check names a missing scope.

## Vultr

- Key: Account → API, a user with **subscriptions_view, subscriptions,
  provisioning, firewall**. Add the controller's egress address to the key's
  access control list, or every call answers "Unauthorized IP".
- Cheapest: `vc2-1c-1gb` USD 5 per month (USD 0.007 per hour);
  `vc2-1c-0.5gb` is IPv6-only and not suitable.
- Expected cost: USD 0.01.
- Also proves: base64 user data is accepted; the firewall group is set at
  create; the IP access-list error is reported plainly.

## Akamai Linode

- Token: Cloud Manager → API Tokens, **Linodes read/write, Firewalls
  read/write, Images read only**.
- Cheapest: `g6-nanode-1` (Nanode 1 GB) USD 5 per month (USD 0.0075 per
  hour); region needs the Metadata capability for user data.
- Expected cost: USD 0.01.
- Also proves: per-server Cloud Firewall attached at create and deleted with
  the server; generated root password never stored.

## OVHcloud Public Cloud

- Account: a Public Cloud project; Users & Roles → an OpenStack user with
  **Compute Operator, Network Operator, Network Security Operator, Image
  Operator**. Enter user name, password, project ID and the account's
  subsidiary (country). US accounts use `auth.cloud.ovh.us`.
- Cheapest: `d2-2` (1 vCPU, 2 GB, 25 GB) about EUR 0.0088 per hour (monthly
  price is the hourly price x 730 in the estimate); `b3-8` is the mock case.
- Expected cost: under EUR 0.02.
- Also proves: Keystone auth to an OVHcloud host only, prices from the
  subsidiary's public catalog, host keys read from the Nova console log
  (`console_output`), security groups on the server's port, port cleanup.

## Record the result

Per provider: date, controller version, region, size, the estimate shown,
the provider's invoice line, the request log excerpt (`<dir>/requests.jsonl`
when run through `tools/cloudfixture` is not applicable here; use the
controller's audit events), anything left after step 7, and every
difference from the mock. File each difference as a card against the
adapter.
