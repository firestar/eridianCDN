# Eridian installer and operator guide

Self-hosted file replication and CDN. One binary (`eridian`), four roles:
`controller`, `agent`, `lookup`, `edge`. No Docker, Node runtime, external
database or broker. Content traffic never touches the controller.

Related: [backup, upgrade and recovery](backup-upgrade-recovery.md) ·
[Windows installer](windows-installer.md) · [Linux packaging](../packaging/linux/README.md) ·
[architecture](architecture.md) · [MCP](mcp.md).

## 1. Supported platforms

| Role | Linux amd64/arm64 | Windows x64 |
| --- | --- | --- |
| controller | yes (`.deb`, `.rpm`, systemd) | no |
| agent, lookup, edge | yes | yes (MSI) |

Build targets are `linux/amd64`, `linux/arm64`, `windows/amd64`
(`CGO_ENABLED=0`, `scripts/build.sh`). Linux packages need systemd. The Windows
MSI and service were not executed on Windows in the authoring environment;
`installer/windows/test-msi.ps1` runs on a windows-2022 CI runner.

## 2. Quick start (one host, controller + agent)

```sh
sudo apt install ./eridian_<version>_amd64.deb         # or: sudo dnf install ./eridian-<version>.x86_64.rpm
sudo cat /var/lib/eridian/controller/bootstrap-token   # one-time owner token (root only)
eridian setup-url                                      # e.g. http://host:7400/
```

1. The console listens on `127.0.0.1:7400` by default. From your workstation:
   `ssh -L 7400:127.0.0.1:7400 user@host`, then open `http://127.0.0.1:7400/`.
   To listen elsewhere, set `controller.listen` in `/etc/eridian/eridian.json`
   and `sudo systemctl restart eridian`.
2. Create the owner with the bootstrap token (valid 24 h, single use, file
   deleted afterwards; a lost or expired token is rotated within a minute).
   Passwords need 12+ characters.
3. The `/setup` wizard: cluster name → join first server (`single_host` for
   this machine, or an invitation for another) → approve its fingerprint →
   first share → finish.
4. Unattended installs: `ERIDIAN_ROLES`, `ERIDIAN_LISTEN`,
   `ERIDIAN_CONTROLLER_URL`, `ERIDIAN_NO_START=1`. Read only when
   `/etc/eridian/eridian.json` does not exist (see the Linux packaging page).

Check: `eridian version`, `eridian config validate`, `systemctl status eridian`,
`eridian node status` (node host; exit 0 = approved and ready).

## 3. Ports

All defaults are unprivileged; the service runs with no capabilities.

| Port | Role / config key | Protocol | Open to |
| --- | --- | --- | --- |
| 7400 | `controller.listen` | HTTP, console and API | operators only (default loopback) |
| 7404 | `controller.node_listen` | HTTPS, mutual TLS | every node |
| 7405 | `accept_enrollment.listen` (optional, preinstalled agents) | HTTPS | controller |
| 7401 | `agent.listen` | peer transfers, mutual TLS | other agents in the same share |
| 7402 | `lookup.listen` | HTTP (zone requests, redirects) | clients |
| 7403 | `edge.listen` | HTTP content | clients |
| user choice | `edge.tls_listen`, `edge.quic_listen` (UDP) | HTTPS, HTTP/3 | clients |

Clients expect 80 and 443. Because the service cannot bind privileged ports,
forward them at the firewall, for example 80→7403 and 443→`tls_listen`, and set
`edge.public_https_port` to `443` so redirects and `Alt-Svc` carry the public port.
Listeners must not overlap (`config validate` reports clashes).
Nodes only dial out to the controller (7404); the controller does not carry
content, so size its bandwidth for control traffic only.

## 4. Identity and trust

- **Cluster CA.** Created by the controller. Its key is the cluster identity;
  nodes pin it. Back it up (section 10).
- **Node identity.** Each node holds its own key under `<data_dir>/node`.
  `eridian identity` prints the fingerprint (use it to pin a preinstalled
  agent for remote enrollment).
- **Enrollment.** Create an invitation in the console, then on the node:
  `sudo -u eridian env ERIDIAN_ENROLL_TOKEN=<token> eridian enroll --name sfo1`
  (also `--token-file`; avoid `--token`, it lands in shell history).
  `--force` discards an existing identity.
- **Enrolled nodes are held.** A new node receives no content or service until an
  operator approves it by checking the fingerprint shown in the console against
  `eridian node status` on the node. Cloud-provisioned nodes are never
  auto-approved.
- Node connections use mutual TLS; the controller's certificate name is fixed
  and does not depend on DNS.

## 5. DNS and TLS

DNS you own:

| Name (example) | Points to |
| --- | --- |
| `ctl.example.net` | controller (`controller_url` host, port 7404) |
| `sfo1.cdn.example.net` | the SFO edge (an edge's host is `<label>.<edge_domain>`; label = node name if a DNS label) |
| `sfo.cdn.example.net` (zone host name) | the SFO lookup node(s); two or more avoid a single point of failure |

Clients use the **zone host name**. Lookups match a request's `Host` against
zone host names only, never a service's published domains, so a CNAME from
`files.example.net` to the zone host name does not work: the client keeps
`Host: files.example.net` and the lookup answers `404 no zone route for this
host and path`. To serve clients under a public name, make that name the zone
host name (e.g. zone hostname `files.example.net`, its A/AAAA records → the
lookups) and cover it with the service's certificate.

Lookups answer GET/HEAD with a `307` to a healthy edge, `no-store`.

Certificates (console Delivery → certificates; contract in architecture.md
"Domains, certificates and listeners"):

- **Managed (ACME HTTP-01).** Set `controller.acme` (`directory_url`, `email`,
  `accept_terms: true`). The CA reaches the edge on port **80** for each exact
  host name, so port 80 must forward to `edge.listen`. No wildcards. Start with
  the Let's Encrypt staging directory (as in the example), then switch to
  `https://acme-v02.api.letsencrypt.org/directory`. Failures keep the active
  certificate and back off 1 m doubling to 12 h. Rollback swaps current/previous.
- **Imported.** Upload a PEM chain (leaf first) and key; wildcards allowed. Keys
  are stored sealed (AES-256-GCM, key derived from the CA key).
- **Local files.** `edge.certificates: [{cert_file, key_file}]`, absolute paths,
  re-read every 10 s.
- The console is plain HTTP. Put it behind a TLS reverse proxy or an SSH tunnel and
  set `controller.public_url` to the `https://` address so the session cookie
  is sent with `Secure` and the `__Host-` prefix.

## 6. Storage

| What | Where | Notes |
| --- | --- | --- |
| Config | `/etc/eridian/eridian.json` (0640 root:eridian); Windows `%ProgramData%\Eridian\eridian.json` | back up separately |
| Controller state | `<data_dir>/controller` (database, CA, backups) | `data_dir` default `/var/lib/eridian`, mode 0750 |
| Node state | `<data_dir>/node` (identity, `inventory.db`, `routing.db`) | indexes are caches; delete to rescan |
| Share content | `agent` share roots, absolute, outside `data_dir`, non-overlapping | assigned in the console |
| Edge proxy cache | `<data_dir>/edge/cache` | `edge.cache_max_bytes`, default 10 GiB |

systemd allows writes only to `/var/lib/eridian` and `/srv/eridian`. For share
roots elsewhere: `sudo systemctl edit eridian` →
`[Service]` / `ReadWritePaths=/data/shares`.
Replication leaves `agent.transfer.min_free_bytes` free (default 256 MiB). Plan
disk for the share size plus retained deletions and conflicts.

## 7. Accounts and scopes

Roles: `owner` (everything, including `setup.manage`), `operator` (cluster,
customers, services, audit; no team management), `viewer` (read only).
Independent of role, a user has a scope:

| Scope | Reach |
| --- | --- |
| `infrastructure` (default; owners always) | everything the role grants |
| `customers` + customer list | only `customer.read/edit` and `service.read/edit`, and only for those customers' services and domains; anything else answers 404 |

Customer-scoped users cannot touch nodes, shares, certificates they do not
own, team, audit, or proxy `credential_ref`, and may suspend but not lift a
suspension. The last active owner cannot be demoted, disabled or deleted. Add
members by invitation (7 days by default). Optional TOTP MFA with 10 recovery
codes; an owner resets a member's MFA. Sign-in is throttled after 5 failures.

Programmatic access (scripts, MCP clients) uses API credentials, not
sessions; see [api-credentials.md](api-credentials.md) and [mcp.md](mcp.md).

## 8. Cloud accounts and costs

Provisioning creates real cloud servers for AWS, Azure or GCP.

- Credentials are entered in the console or kept in files on the controller:
  - **Add cloud account** (Accounts → Cloud accounts): pick the provider,
    follow the setup steps (IAM user access key, Azure service principal with
    client secret and resource group, GCP service-account JSON key), name the
    account, **Test connection**, confirm with your current password (and
    authenticator code when two-factor sign-in is on), **Save**. The secret
    becomes a stored credential: encrypted with the controller's master key in
    `<data_dir>/controller/secrets/<id>.sec` (0600, directory 0700, key in
    `master.key`) and never shown again or returned by the API. **Rotate
    credentials** checks the new secret (same provider account) and asks for
    your password again; deleting the last account using a stored credential
    deletes it. Needs `cluster.edit`. The generic API is
    `/api/v1/credentials` (other features will store their secrets the same
    way).
  - **Use credentials from controller configuration**:
    `controller.cloud.credentials: [{name, provider, file}]` (owner-only,
    ≤64 KiB; restart to add). Config names are resolved first. Rotate these
    by replacing the file.
  Neither kind enters the database, API, events or logs. Full backups (with
  passphrase) carry the stored credentials and their master key sealed with
  the passphrase; `--no-keys` and pre-upgrade backups leave them out (an
  in-place restore keeps the ones present). Keep `master.key` with the data
  directory: without it stored credentials cannot be read.
- `controller.cloud.callback_url` must be the public `https://…:7404` address new
  servers can reach. Packages for the new servers come from
  `controller.cloud.packages` (https URL + sha256, verified before install).
- Connecting an account runs an access check; missing permissions are listed.
- **Cost review is mandatory.** The console shows an estimate of
  (size price + disk price) × quantity from list prices (monthly, 730 h);
  create fails with `reason=cost_changed` if the price moved since you looked.
  The estimate covers compute and disk (Azure also a static IP); it does not
  include traffic, snapshots or taxes. There is no spend cap beyond this
  per-request review.
- Servers enroll held. You approve each by fingerprint. A server that does not
  enroll within `enroll_timeout` (30 m) fails and is cleaned up; use **cancel**
  or **remove server** to delete instances. Deleting a provisioned node:
  decommission it first.
- Disconnecting an account stops new provisioning but keeps existing servers
  managed.

Always confirm the instance is gone in the provider console after cleanup.

## 9. SFO example (copyable)

A controller at `ctl.example.net` and one San Francisco site node `sfo1` running
agent + lookup + edge, serving `files.example.net`. Files:
[`examples/sfo/controller.json`](examples/sfo/controller.json),
[`examples/sfo/sfo-node.json`](examples/sfo/sfo-node.json) (both pass
`eridian config validate`).

```sh
# --- controller host ---
sudo apt install ./eridian_<version>_amd64.deb
sudo install -m 0640 -o root -g eridian docs/examples/sfo/controller.json /etc/eridian/eridian.json
sudo systemctl restart eridian

# --- sfo1 host (agent, lookup, edge) ---
sudo ERIDIAN_NO_START=1 ERIDIAN_ROLES=agent,lookup,edge \
     ERIDIAN_CONTROLLER_URL=https://ctl.example.net:7404 apt-get install -y ./eridian_<version>_amd64.deb
sudo install -m 0640 -o root -g eridian docs/examples/sfo/sfo-node.json /etc/eridian/eridian.json
sudo eridian config validate
# firewall: 80->7403, 443->7443 (tcp), 443->7443 (udp only if edge.quic_listen is set), 7402, 7401 from peers
sudo -u eridian env ERIDIAN_ENROLL_TOKEN='<invitation-token>' eridian enroll --name sfo1
sudo systemctl start eridian
sudo -u eridian eridian node status      # "pending approval" until step 1 below
```

Then in the console:

1. **Approve** `sfo1` after matching the fingerprint. It stays held until then.
2. **Sites**: create site `sfo`; set `sfo1` site to `sfo`.
3. **Shares**: create share `assets`, place it on `sfo1` with a folder such as
   `/srv/eridian/assets`.
4. **Delivery**: publish a service for `assets` bound to `files.example.net`
   (http and https). Issue a managed certificate for `files.example.net` and
   `sfo1.cdn.example.net` (add `sfo.cdn.example.net` only if a lookup runs
   `lookup.tls_listen`).
5. **Zone**: hostname `sfo.cdn.example.net`, edge domain `cdn.example.net`,
   site `sfo`, lookup `sfo1`, strategy `least_utilization`.
6. **DNS**: `sfo.cdn.example.net` and `sfo1.cdn.example.net` → sfo1's public IP.
   Clients fetch `http://sfo.cdn.example.net:7402/…` (the lookup's
   `lookup.listen`; port 443 on this host is the edge, which does not answer
   the zone host name). For an `https://sfo.cdn.example.net/` URL, run the
   lookup with `lookup.tls_listen` on a host or address whose 443 is not the
   edge's. Do not CNAME `files.example.net` to the zone host name (the lookup
   matches zone host names only; see §5); to route `files.example.net`
   through the lookup, use it as the zone hostname instead.
7. **Route test** in Delivery: expect a `307` to `https://sfo1.cdn.example.net/…`.

## 10. Backup, fallback and rollback

**Routing fallback.** A zone names at most one other site (`fallback_site_id`).
Lookups use local-site edges first; the fallback site only when no local edge is
healthy and has the file; never a third site. No candidate → `503` if the file is
known, else `404`. A lookup keeps working through a controller outage for the
service's `policy_ttl_seconds`, then answers `503`. Run two lookups per site.

**Service rollback.** Changes to a published service go through draft → preview →
staged rollout (canary stages, bake time, max failures). Rollback restores the
previous spec on every node at once; for a new service it unpublishes it.
Certificate rollback swaps back to the previous version while it is valid.

**Upgrade rollback and disaster recovery.** See
[backup-upgrade-recovery.md](backup-upgrade-recovery.md): pre-upgrade archives are
written automatically; restore them with `--force` and reinstall the older
package. Take a backup with the CA key before every upgrade:

```sh
eridian backup create --out /var/backups/eridian-$(date -u +%Y%m%dT%H%M%SZ).mbak \
    --passphrase-file /root/eridian-backup.pass
eridian backup verify --in <file> --passphrase-file /root/eridian-backup.pass
eridian upgrade check
```

Upgrade nodes after the controller. Uninstall keeps config and state.

## 11. Verification status

Checked while writing: both SFO configs pass `eridian config validate`; the
CLI usage, ports and defaults above match `internal/cli`, `internal/config`
and `internal/auth`. Package install, remove/reinstall, backup, verify and
restore are exercised by `scripts/test-packages/container-test.sh`. Not run
here: a live SFO deployment, a real ACME CA, real cloud accounts, Windows.
