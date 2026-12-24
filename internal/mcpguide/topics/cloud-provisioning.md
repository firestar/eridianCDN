---
id: cloud-provisioning
title: Cloud accounts and provisioning
category: feature
summary: Provision AWS, Azure or GCP servers the private controller dials over SSH/WinRM, installs and enrolls over their control listener, with mandatory cost review and cleanup.
keywords: cloud, aws, azure, gcp, provision, instance, cost, estimate, billing, credentials, egress, ssh, winrm, host key, enroll_timeout, reach_timeout, packages, permissions, nameserver
related: controller.cloud, controller.cloud.credentials, controller.cloud.packages, controller.cloud.enroll_timeout, control_listener, workflow-enroll-node
sources: docs/operator-guide.md, internal/config/cloud.go, docs/architecture.md
---
Provisioning creates **real, billed** cloud servers. Never confirm a cost the
user has not seen and accepted.

**Connect an account over MCP:**

1. The user creates the cloud identity and its key. The console's Add account
   wizard shows how.
2. Store the key: `eridian_credential_change` with `action: "create"` and kind
   `cloud.aws`, `cloud.azure` or `cloud.gcp`. It needs
   `credentials.secret_write`. `eridian_credentials` lists the stored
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
