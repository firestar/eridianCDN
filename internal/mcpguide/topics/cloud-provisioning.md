---
id: cloud-provisioning
title: Cloud accounts and provisioning
category: feature
summary: Provision AWS, Azure, GCP, Hetzner Cloud, DigitalOcean, Vultr, Akamai Linode or OVHcloud servers the private controller dials over SSH/WinRM, installs and enrolls over their control listener, with mandatory cost review (USD and the provider's own currency) and cleanup.
keywords: cloud, aws, azure, gcp, hetzner, digitalocean, vultr, linode, akamai, ovh, ovhcloud, budget, provision, instance, cost, estimate, billing, currency, eur, currency_rates, included disk, included traffic, credentials, api token, egress, ssh, winrm, host key, generated host key, enroll_timeout, reach_timeout, packages, permissions, nameserver
related: controller.cloud, controller.cloud.credentials, controller.cloud.packages, controller.cloud.enroll_timeout, control_listener, workflow-enroll-node
sources: docs/operator-guide.md, internal/config/cloud.go, docs/architecture.md
---
Provisioning creates **real, billed** cloud servers. Never confirm a cost the
user has not seen and accepted.

**Connect an account over MCP:**

1. The user creates the cloud identity and its key. The console's Add account
2. Store the key: `eridian_credential_change` with `action: "create"` and kind
   `cloud.<provider>`. It needs `credentials.secret_write`.
   `eridian_credentials` lists the stored credentials and the fields of each
   kind:
   - `cloud.aws`, `cloud.azure`, `cloud.gcp`: the provider's key file fields.
   - `cloud.hetzner`, `cloud.digitalocean`, `cloud.vultr`, `cloud.linode`:
     one API token, `{"api_token": "…"}`.
   - `cloud.ovh`: an OpenStack user of the Public Cloud project,
     `{"user_name", "password", "project_id", "auth_url"}`; `auth_url` must
     be an OVHcloud Keystone URL (`https://auth.cloud.ovh.net/v3`, US:
     `https://auth.cloud.ovh.us/v3`). The secret is only ever sent there.
   credentials and the fields of each kind.
3. `eridian_cloud_account_connect` with `provider`, `name` and `auth_ref` (the
   stored credential's `scred_…` ID): preview, ask, `confirm`. The controller
   checks the access first and connects nothing when the check fails; the error
   names missing permissions. Connecting costs nothing.

Optional permission: AWS `ec2:ModifyNetworkInterfaceAttribute` is needed for
nameserver servers (it adds the security group `eridian-nodes-dns`, UDP and
TCP 53, to a server while its nameserver switch is on). The access check does
not look for it; without it the nameserver shows a `permission_denied` problem
naming the action. Azure and GCP need nothing extra.

**Budget providers (1.4.0): Hetzner Cloud, DigitalOcean, Vultr, Akamai
Linode, OVHcloud.** What differs from AWS, Azure and GCP:

- **Linux only.** Windows images are not offered and are refused.
- **Token scope.** Hetzner Cloud: a project token with Read & Write.
  DigitalOcean: a custom-scoped token (account, regions, sizes, image, vpc,
  ssh_key, tag, firewall and droplet read/create/delete; optional
  droplet:update and reserved_ip:read). Vultr: an API key of a user with
  subscriptions, provisioning and firewall, and the key's access control
  list must allow the controller's egress address. Linode: a personal access
  token with Linodes and Firewalls read/write and Images read. OVHcloud: an
  OpenStack user with Compute, Network, Network Security and Image Operator
  roles. The console's Add account wizard has the steps.
- **Disk comes with the size** (`included_disk_gib`): `disk_gib` follows the
  size and the estimate adds no disk cost. **Included traffic**
  (`included_traffic_bytes`) is shown when the provider lists it; absent
  means unknown, never zero (OVHcloud: not metered in most regions).
- **Currency.** Hetzner Cloud and OVHcloud bill in EUR. Set the USD rate
  first: `eridian_cloud_settings` with `currency_rates: {"EUR": "1.08"}`
  (no outside rate service is used). Without it the catalog shows EUR only
  and creating fails with `reason=currency_rate_missing`. A changed rate
  after the preview fails with `reason=currency_rate_changed`: preview
  again. The high-cost threshold and limits stay in USD.
- **SSH host key.** Hetzner Cloud, DigitalOcean, Vultr and Linode have no
  readable console: the controller makes the server's first host key,
  passes it in the first-boot data, pins it before connecting, then has the
  server make a new one and re-pins it (`host_key_source: generated`,
  `host_key_rotation: replaced`). OVHcloud prints its keys on the Nova
  console log (`host_key_source: console_output`). A server presenting
  another key is refused and deleted.
- **Nameserver servers** (UDP and TCP 53 while the switch is on): Hetzner
  Cloud and DigitalOcean attach the firewall `eridian-dns`, Vultr moves the
  server to a firewall group with 53 added, Linode adds `eridian-dns-*`
  rules to the server's own firewall, OVHcloud adds the security group
  `eridian-dns` to the server's port. No extra permission is needed
  (DigitalOcean: reserved_ip:read to see a fixed address).
- **OVHcloud without room for security groups** (often new projects: the
  security_group quota is 0 in every region; the default group allows all
  inbound traffic). The firewall plan then has `host_only: true`, entries
  of kind `host_firewall` and a `warning`: servers get the default group
  unchanged and the same rules in their own firewall (nftables, loaded
  from the first-boot data; port 53 follows the nameserver switch). Tell
  the user plainly that this is **weaker** than a provider firewall and
  show the warning before confirming. A server whose rules fail to load is
  deleted. Its `host_firewall` reads `eridian-nftables`. OVHcloud support
  can raise the quota.
- **Real tests:** Vultr, DigitalOcean and Linode were tested with one real
  server each in 1.4.0; OVHcloud with the host firewall in card B11;
  Hetzner Cloud only against a mock. Tell
  the user so before the first real create, and ask them to check the
  provider's console after deleting. Port 53 opens only for approved
  servers.

**Create servers over MCP:**

1. `eridian_cloud_accounts`: connected accounts, readiness and cloud settings; a
   blocking check refuses every provision. `eridian_cloud_account` shows one
   account. None yet? Connect one (above).
2. `eridian_cloud_catalog`: pick region, size, image and network.
3. `eridian_cloud_provision`: the first call returns the monthly cost and the
   firewall and creates nothing. Show both to the user, then call again with
   `confirm`. A high cost also needs `confirm_high_cost`. If the price moved
   since then, it fails with `reason=cost_changed`: preview again.
4. `eridian_cloud_provision_status` until the servers are enrolled
   (`eridian_cloud_provisions` lists all requests).
5. Approve each by fingerprint, or create them with `approval: "auto"`. Either
   way, release them before they serve clients (`workflow-enroll-node`).

Delete servers with `eridian_cloud_provision_action` (`cancel` or
`remove_server`). Ask the user to confirm in the provider's console that they
are gone.

Limits and options: `eridian_cloud_settings` (high-cost threshold, cache times),
`eridian_cloud_account_settings` (allowed regions and sizes),
`eridian_cloud_account_options` (Azure disk and public IP),
`eridian_cloud_account_action` (check, reconnect, disconnect, delete).

The controller is private: **nothing connects to it**. It dials every new server
itself.

**How a server comes up:**

1. The controller makes a one-time credential per server (Linux: an SSH key
   for the user `eridian-bootstrap`; Windows: a local administrator password
   and a WinRM HTTPS certificate it generated) and passes it in the
   first-boot data. The first-boot data contains no token, URL or package.
2. The managed firewall opens SSH 22 / WinRM 5986 and the node control
   listener 7405 **only to the controller's egress address**; the role
   ports 7401/7402/7403 to everyone; 80/443 on edges with `open_web`.
3. Once the instance runs, the controller dials it (bounded by
   `cloud.reach_timeout`, default 5m: a server it cannot reach fails with
   the reason and is deleted, no 30-minute wait). It pins the SSH host key
   the server printed on its serial console (AWS GetConsoleOutput, GCP
   serial port), else trusts the first key and records it
   (`host_key_source: first_use`); the WinRM certificate is pinned because
   the controller made it.
4. It copies a package from its own package store (downloaded once from
   the signed release feed or a custom URL and verified by sha256),
   installs it with a control listener pinned to the cluster CA, enrolls
   the node over a connection it opens to that listener, records the
   node's public addresses (`controller_dials`), approves it when
   `approval: auto`, and removes the bootstrap access (GCP: also the
   startup script).

**Configure (console Settings → Cloud provisioning, or eridian_settings_set):**

- `cloud.egress_addresses` — the public IP/CIDR your outbound traffic
  leaves from; empty: detected through `cloud.egress_probe_url`
  (default https://checkip.amazonaws.com). Provisioning is refused while
  it is unknown.
- `cloud.packages`, `cloud.release_keys` — packages the controller copies to
  new servers (readiness shows each as verified, reachable or unreachable).
- `cloud.reach_timeout`, `cloud.enroll_timeout`, `cloud.concurrency`.
- Provider credentials: stored credentials (`eridian_credential_change` or the
  console) or `controller.cloud.credentials` files.
- Regions: an account offers every region (AWS), location (Azure) or zone
  (GCP) its provider has. Limit it per account with **Allowed regions**
  (console account → Settings, or `eridian_cloud_account_settings`
  `allowed_regions`); no key rotation is needed. Region, location or zone
  lists inside credentials are ignored.

In the console, **Cloud** offers the same steps. Its Add account wizard also shows
each provider's setup guide: the permissions, a policy or role to copy, and a CLI
script.
