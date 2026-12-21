---
id: cloud-provisioning
title: Cloud accounts and provisioning
category: feature
summary: Provision AWS, Azure or GCP servers the private controller dials over SSH/WinRM, installs and enrolls over their control listener, with mandatory cost review and cleanup.
keywords: cloud, aws, azure, gcp, provision, instance, cost, estimate, billing, credentials, egress, ssh, winrm, host key, enroll_timeout, reach_timeout, packages
related: controller.cloud, controller.cloud.credentials, controller.cloud.packages, controller.cloud.enroll_timeout, control_listener, workflow-enroll-node
sources: docs/operator-guide.md, internal/config/cloud.go, docs/architecture.md
---
Provisioning creates **real, billed** cloud servers. The controller is
private: **nothing connects to it**. It dials every new server itself.

**How a server comes up (card PD2):**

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
- Provider credentials: stored credentials (console) or
  `controller.cloud.credentials` files.
- Regions: an account offers every region (AWS), location (Azure) or zone
  (GCP) its provider has. Limit it per account with **Allowed regions**
  (console account → Settings, or `eridian_cloud_account_settings`
  `allowed_regions`); no key rotation is needed. Region, location or zone
  lists inside credentials are ignored.

**Workflow (console Cloud):** connect an account (an access check lists
missing permissions) → choose region, size, disk and quantity → review the
cost estimate and inbound firewall → create. If the price moved since you
looked, create fails with `reason=cost_changed`.

Servers enroll **held**; with the default `approval: manual` approve each by
fingerprint. Use **cancel** or **remove server** to delete instances. Always
confirm in the provider console that deleted instances are gone.
