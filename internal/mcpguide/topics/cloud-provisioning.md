---
id: cloud-provisioning
title: Cloud accounts and provisioning
category: feature
summary: Provision AWS, Azure or GCP servers that install Eridian and enroll held, with mandatory cost review and cleanup.
keywords: cloud, aws, azure, gcp, provision, instance, cost, estimate, billing, credentials, callback_url, enroll_timeout, packages
related: controller.cloud, controller.cloud.callback_url, controller.cloud.credentials, controller.cloud.packages, controller.cloud.enroll_timeout, workflow-enroll-node
sources: docs/operator-guide.md, internal/config/cloud.go, docs/architecture.md
---
Provisioning creates **real, billed** cloud servers.

**Configure (controller file, restart after):**

- `controller.cloud.credentials: [{name, provider, file}]` — provider
  credential files on the controller (owner-only, at most 64 KiB). They never
  enter the database, API or events.
- `controller.cloud.callback_url` — the public `https://…:7404` address of
  `controller.node_listen` new servers can reach. Required to provision.
- `controller.cloud.packages` — Eridian packages (https URL + sha256,
  verified before install) for images that do not include Eridian.
- Optional `concurrency` (default 4) and `enroll_timeout` (default 30m,
  5m–24h).

**Workflow (console Cloud):** connect an account (an access check lists
missing permissions) → choose region, size, disk and quantity → review the
cost estimate ((size price + disk price) × quantity from list prices,
monthly at 730 h; Azure adds a static IP; traffic, snapshots and taxes are
not included) → create. If the price moved since you looked, create fails
with `reason=cost_changed`. There is no spend cap beyond this review.

New servers enroll **held** and are never auto-approved; approve each by
fingerprint. A server that does not enroll within `enroll_timeout` fails and
is cleaned up. Use **cancel** or **remove server** to delete instances;
decommission a provisioned node before deleting it. Disconnecting an account
stops new provisioning but keeps existing servers managed. Always confirm in
the provider console that deleted instances are gone.
