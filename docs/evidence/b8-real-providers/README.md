# B8: real provider test, one server per budget cloud

Card B8, 2026-12-25/26. Test controller 1.4.0-rc1 built from r17-cloud
(9417cf0, then the fixes d3f7a0b and 7853ac9), on a private machine; console
over TLS on a Tailscale address only, login required. Packages from a
loopback feed (`http://127.0.0.1:17480`) whose SHA256SUMS is signed with a
throwaway Ed25519 key (not the release key). Egress `cloud.egress_addresses`
set to the machine's public address (checked with two outside services and
the controller's own probe). Currency rates: EUR 1.0695 USD and CAD 0.6962
USD (ECB reference rates of 2026-12-24; CAD is the EUR cross rate
1.0695 / 1.5362).

The accounts were the owner's live accounts, not empty projects. Before
each create a read-only inventory (GET only: servers, volumes/disks,
addresses, firewalls/groups, SSH keys, tags, VPCs) was saved; after the
delete it was taken again and compared. Only resources this test created
were deleted, by exact ID. No tokens, account IDs or public addresses are
in this file.

Probe method (step 3): from the moment the controller knew the server's
address, a TCP connect every second to 9999 (no rule allows it), 22 and
7405 (allowed from the controller's egress only, which is also where the
probe runs) and 7401 (public). `refused` = the host answered (unfiltered),
`timeout` = dropped (filtered, or not up yet), `open` = listening. 22
answering `refused`/`open` while 9999 still times out shows the host was up
and 9999 filtered at that moment. IPv6 was not probed: the test machine has
no IPv6 internet access.

## Results per provider

| Provider | Credential check | Create | Result |
|---|---|---|---|
| Vultr | connected; one unverified item (instances.create, untestable without deploying) | 3 creates (limit) | passed on the 3rd run after two fixes |
| DigitalOcean | connected; create/delete/firewall/ssh_key write scopes unverified (cannot be proven without billing) | 1 (plus the owner's earlier console run = 2 of 3) | passed first time |
| Akamai Linode | connected; linode creation unverified (billed) | 1 | passed first time |
| OVHcloud (CA) | connected; Network Security Operator check failed on quota | not created | **blocked by quota** |
| Hetzner Cloud | no account added | not created | **not tested** |

### DigitalOcean

- Earlier run (evidence only): the owner's console provision of 2026-12-25
  18:39 UTC on this controller (cloud-01, atl1, Debian 13,
  `s5-1vcpu-1gb-30gb`, agent+edge) enrolled, had its host key replaced and
  was deleted at 18:40. Checked at the provider: the droplet answers 404;
  no droplet, volume, reserved IP or snapshot left. Left by design: the
  team firewalls eridian-control (22 and 7405 from the egress only, all
  outbound), eridian-peer (7401), eridian-edge (7403), created
  18:39:02-03Z, attached to no droplet; the no-password SSH key
  `eridian-no-password-login`; tags eridian-node/agent/edge and the account
  tag. Left by the bug fixed in d3f7a0b: `eridian-provision:<that run>`
  and `eridian-server:cloud-01`, both on no resource. All matched that run
  and were treated as created by this test.
- Catalog: Ubuntu 24.04 `ubuntu-24-04-x64`. `s-1vcpu-512mb-10gb` USD 4
  (0.5 TB) and `s-1vcpu-1gb` USD 6/month (1 TB transfer, 25 GB); the
  public price page says USD 0.00595 and 0.00893/hour, and per-second
  billing since 2026-01-01 with a minimum of 60 s or USD 0.01. 1 GiB
  chosen (USD 0.003/hour more). Estimate USD 6.00/month, firewalls
  "reuse".
- Run (nyc3, about 4.5 minutes), times from the create call: droplet
  created at +2 s, address known at +26 s, the host first answered at +35 s
  with 22, 7405 and 7401 `refused` (so the image has no host firewall),
  SSH open at +39 s, install from +90 s (the first-boot script finishing),
  7405 open +98 s, enrolled +103 s; host key `generated` / `replaced`,
  bootstrap `revoked`, node pending with delivery held, 1.4.0-rc1.
- Unfiltered window: **none seen**. 9999 timed out on all 83 probes,
  including at +35 s when the other ports answered `refused`. The tag
  firewalls reported status `succeeded` with no `pending_changes` from the
  first read, 16 s after the droplet was created. Not measurable: the
  first 24 s, before DigitalOcean reported an address (the host did not
  answer on any port before +35 s), and IPv6 (the droplet had an IPv6
  address; this machine cannot reach IPv6). During that time the only
  listener is sshd, which takes only the one-time key, from the egress
  only (`from=`), with no password; nothing else listens until the
  controller installs Eridian. Closing services in the first-boot data
  until the firewall is confirmed was not needed for what was observed.
- Nameserver (node approved, delivery held): on created firewall
  eridian-dns (UDP and TCP 53, tag eridian-dns) and tagged the droplet;
  off removed the tag from the droplet.
- Remove: deleted 2 s after the request. With the fix, the token,
  server and provision tags went with the droplet. At the end the four
  eridian-* firewalls, the SSH key and the seven eridian-* tags were
  deleted by ID; the final inventory has only the owner's 4 SSH keys, the
  tag `site-manager` and 4 default VPCs, as before the test.
- Cost: about 6 minutes of 1 GiB droplets over both runs, at most USD 0.02
  (USD 0.01 minimum per droplet).

### Akamai Linode

- Before: no Linode, firewall, IP, volume, VPC; one tag `eridian-check`
  left by the credential check (fixed).
- Catalog (us-east): Ubuntu 24.04 `linode/ubuntu24.04`; `g6-nanode-1`
  (1 vCPU, 1 GiB, 25 GiB, 1 TB transfer) USD 5/month; the public type list
  (`GET /v4/linode/types/g6-nanode-1`, no token) says USD 5/month,
  USD 0.0075/hour, 1000 GB transfer: matches. Estimate USD 5.00/month with
  a per-server Cloud Firewall (inbound policy DROP), deleted with the
  server.
- Run (about 4.5 minutes), times from the create call: firewall created
  1 s before the Linode and attached at create; **address known at +3 s**,
  running at +60 s, host first answered at +73 s (22, 7405, 7401
  `refused`), SSH open +75 s, enrolled +94 s; host key `generated` /
  `replaced`, bootstrap `revoked`, node pending, delivery held.
- Unfiltered window: **none**: 9999 timed out on all 135 probes from 3 s
  after the create call, across the whole boot.
- Nameserver: on added `UDP 53` and `TCP 53` rules to the server's own
  firewall; off removed them.
- Remove: deleted 4 s after the request; firewall deleted with the server;
  with the fix the token, server, provision and firewall-link tags went
  too. Left: the shared tags `eridian` and the account tag, and the old
  `eridian-check`; all three deleted by name at the end. Final inventory:
  empty, as before.
- Cost: one Nanode for about 5 minutes, USD 0.0075 (hourly billing).

### Vultr

- Catalog: 33 regions; Ubuntu 24.04 image `2284`. Cheapest suitable size
  `vc2-1c-1gb` (1 vCPU, 1 GB, 25 GB disk, 1 TB traffic) USD 5.00/month;
  Vultr's public plan list (`GET /v2/plans`, no key) says USD 5/month,
  USD 0.007/hour, 25 GB, 1024 GB bandwidth: matches. `vc2-1c-0.5gb`
  (USD 3.50) is listed in ewr but skipped (512 MB); the IPv6-only
  `vc2-1c-0.5gb-v6` (USD 2.50) is not offered. Estimate shown: USD 5.00/month,
  firewall plan "eridian-nodes agent" (22/7405 from egress, 7401 public).
- Region ewr, role agent, approval manual.
- Run 1 (server lived about 6 minutes): created, firewall group set at
  create, host key generated, package installed, then the control
  listener 7405 never answered: every probe of 7405 and 7401 timed out
  while 22 (same provider rule) was open. **Cause: Vultr's Ubuntu image
  runs ufw with only SSH allowed**; the provider firewall allowed 7405, the
  host dropped it. Canceled; the controller deleted the server.
- Run 2 (about 2.5 minutes): failed before install with "the instance
  stopped before the controller could install it": **a new Vultr instance
  reports status active, power_status stopped while server_status is not
  yet ok**; the adapter read that as a halt. The first delete answered
  **409 "Server is currently locked"**; the cleanup retry deleted it.
- Run 3 (about 7 minutes) after both fixes, times from the create call:
  running with an address at +12 s, SSH open from the egress at +100 s,
  install, host firewall opened, 7405 open at +112 s, enrolled at +117 s;
  host key `generated`, rotation `replaced`, bootstrap `revoked`, node
  pending with delivery held, version 1.4.0-rc1.
- Unfiltered window: **none seen in any run**. 9999 timed out on every
  probe (343 + 132 probes); at the moments 22 answered `refused` (host up,
  sshd starting) 9999 still timed out.
- Nameserver: the switch only opens port 53 for approved servers, so the
  test node was approved (delivery stays held). On: the instance moved to
  the shared group "eridian-nodes agent dns" with UDP and TCP 53 (v4, v6).
  Off: back to "eridian-nodes agent"; 53 no longer applies to it.
- Remove: node revoked, server removed, deleted after 2 s. Inventory after
  each run: no instance, block storage, reserved IP, snapshot or SSH key;
  only the documented shared groups. Both groups (created by this test)
  were deleted by ID at the end; the final inventory equals the one before.
- Cost: 3 servers for about 16 minutes in total at USD 0.007/hour, about
  USD 0.02 (Vultr bills hourly, so up to 3 started hours, USD 0.021).

### OVHcloud Public Cloud (subsidiary CA)

- Credential check: connected; Keystone login and catalog fine; "Network
  Security Operator" unverified: the free security group write probe got
  HTTP 409 "Quota exceeded for resources: ['security_group']".
- Inventory: 9 compute regions, each with only the `default` security
  group; the network quota reports `security_group` limit **0** in every
  region (used 1). No server, port, floating IP, keypair or volume.
- Catalog: prices in **CAD** (subsidiary CA). Cheapest `d2-2` (1 vCPU, 2 GB,
  25 GB): OVHcloud's public catalog
  (`ca.api.ovh.com/v1/order/catalog/public/cloud?ovhSubsidiary=CA`) lists
  `d2-2.consumption` CAD 0.0167/hour (and a monthly plan of CAD 9.14);
  the console shows CAD 12.19/month (hourly x 730), about USD 8.49 with the
  CAD rate. Before the CAD rate was set the sizes showed "price unavailable"
  and creation was refused, as designed.
- Create: **not attempted, blocked by quota**: no region has room for the
  server's own security group, and existing groups were not to be touched.
  To test: raise the security group quota (Public Cloud > Quota and
  Regions) or use a project with room.

### Hetzner Cloud

Not tested: no Hetzner account was added to the test controller.

## Differences from the mocks, and fixes (r17-cloud)

| # | Provider | Real behaviour | Mock before | Fix | Test |
|---|---|---|---|---|---|
| 1 | Vultr (any image with a host firewall) | Ubuntu image runs ufw, only 22 allowed: 7405 and role ports dropped, enrollment never completes | no host firewall modelled | d3f7a0b: after a Linux cloud install the installer opens the control and role ports in an active ufw or firewalld (`internal/enroll/remote/hostfirewall.go`); the provider firewall stays the gate | `hostfirewall_test.go` (ufw, firewalld, none, ports), `TestCloudInstallerOverSSH` expects the step |
| 2 | Vultr | new instance: active + power_status stopped while server_status is none/locked/installingbooting | pending -> running directly | 7853ac9: that state is pending; stopped with server_status ok stays terminated | `TestSetupIsNotAHalt`; mock `SetupGets` |
| 3 | Vultr | DELETE during setup: 409 "Server is currently locked" | delete always succeeded | 7853ac9: classified as unavailable (retried), reason `locked` | `TestSetupIsNotAHalt`; mock answers 409 during setup |
| 4 | DigitalOcean | tags stay after their last Droplet; `eridian-server:<name>` and `eridian-provision:<id>` were left by every delete (seen from the owner's earlier console run) | mock keeps tags (correct) but the test did not check label tags | d3f7a0b: Delete removes both once no other Droplet carries them; confirmed on the real API in this run | `TestDelete` |
| 5 | Akamai Linode | tags stay after their last object; the credential check's probe firewall left tag `eridian-check`; server tags would stay too | no tag registry | d3f7a0b: probe firewall untagged; Delete removes the server's own tags (token, server, provision, firewall link) once unused; mock tag registry with `GET/DELETE /v4/tags/{label}`; confirmed on the real API in this run | `TestValidate`, `TestGetDelete` |

Fixes 1-3 were confirmed by Vultr run 3, 4 and 5 by the DigitalOcean and
Linode runs (all on the controller built from 7853ac9).

## Totals

- Servers created: Vultr 3, DigitalOcean 1 (+1 earlier by the owner),
  Linode 1, OVHcloud 0, Hetzner 0. Estimated spend about USD 0.05.
- Every account ended with the same resources as before the test (Vultr,
  Linode: empty; DigitalOcean: only the owner's keys, tag and default VPCs;
  OVHcloud: unchanged, 9 default security groups).
- Suites at 7853ac9: `go test ./...` green; web `vitest --run` 52 files,
  561 tests passed.

## Open points

Fixed after the run (B8 follow-up and card B9, branch r17-cloud; **not
re-run against a real provider**: the test tokens were revoked, so the
port 53 fix was not tested again on a real Vultr server):

- Port 53 in a host firewall: with ufw active (Vultr Ubuntu), turning the
  nameserver switch on opened UDP/TCP 53 in the provider firewall only.
  Options compared (B9): (a) open UDP and TCP 53 in the host firewall at
  install and leave the provider firewall as the gate; (b) a narrow
  privileged helper on the node (sudoers rule or root unit the node
  service triggers); (c) `CAP_NET_ADMIN` or firewall rights for the node
  service; (d) keeping the bootstrap SSH access to follow the switch.
  Chosen: (a), the only one that adds no privilege: (b) adds a root path
  the node service can reach, (c) is broad, (d) is a standing root
  credential. The install step now opens UDP and TCP 53 in an active
  ufw and/or firewalld together with the control and role ports, never
  closes it there, and records what it found (`CloudServer.host_firewall`:
  `none`, `ufw`, `firewalld`, `windows`). The provider firewall follows
  the switch (every adapter implements `NameserverFirewall`); off closes
  53 at the provider and nothing listens on 53 while it is off. ufw:
  `ufw allow 53/udp`, `53/tcp` (comment eridian); firewalld: runtime and
  permanent `--add-port`; none: nothing changed. Every cloud server
  Eridian creates has a provider firewall; one whose provider firewall was
  removed by hand has 53 reachable only while the switch is on (nothing
  answers while off). Servers enrolled without the cloud installer are not
  touched. Servers installed before (1.4.0-rc1 and earlier, no
  `host_firewall`): with the switch on, the nameserver problems (console
  DNS page, MCP) show `host firewall: <server> was installed before
  Eridian 1.4.0 ...` with the exact commands (`sudo ufw allow 53/udp &&
  sudo ufw allow 53/tcp`, or `sudo firewall-cmd --permanent
  --add-port=53/udp --add-port=53/tcp && sudo firewall-cmd --reload`), and
  the server page shows the same hint; the problem clears once the
  controller's port check gets UDP and TCP answers. Tests:
  `TestHostFirewallUFW`, `TestHostFirewallFirewalld`, `TestHostFirewallNone`
  (stub ufw / firewall-cmd), `TestCloudInstallerOverSSH` (result `ufw`),
  `TestHostFirewallWarningForOlderInstalls` (warning on, off, not for new
  installs), dnsports `TestHostFirewallWarningClearsWhenAnswered`, web
  `hostFirewall.test.ts`.
- After the last server of a provision waiting for approval is removed,
  the provision stayed `awaiting_approval` (server `deleted`). Now it is
  `canceled` with step "every server removed" (retryable). With servers
  left it stays `awaiting_approval` while one waits for approval and reads
  `completed` once every server left is approved (`settleRemoved` in
  `internal/cloud/run.go`). Console, API and MCP removals all end in the
  same cleanup (`POST .../servers/{index}/remove`); records an older
  controller left stuck are canceled once at start (`settleStuck`,
  `internal/cloud/reconcile.go`, event `cloud_provision.canceled` with
  `found_at_start`). Tests: `TestRemovingEveryServerEndsAwaitingApproval`,
  `TestRemovalWithSeveralServers` (three servers: approved, removed,
  pending), `TestRemovalQueuedBeforeRestart`, `TestStuckRecordSettlesAtStart`,
  `TestRemovingServersThroughRoutesSettlesProvision` (HTTP routes the
  console uses), `TestRemoveServerThroughMCPSettlesProvision` (MCP
  `eridian_cloud_provision_action` remove_server).
  servers left it reads `completed` as before (`settleRemoved` in
  `internal/cloud/run.go`). Test: `TestRemovingEveryServerEndsAwaitingApproval`.
  convention); the feed expected `eridian-1.4.0-rc1-1.x86_64.rpm`. The feed
  now computes the same name (`rpmVersionRelease`,
  `internal/cloud/releasefeed.go`). Test: `TestReleaseFeedPrereleaseRPM`,
  mkpkg `TestRPMFileName` (same table).
- `cloud.packages` refused `http://127.0.0.1` while the feed accepted it
  (by a prefix check that also let `http://127.0.0.1.example.com` through).
  Both now use `config.CheckFetchURL`: https, or http only to a loopback
  host. Test: `TestCloudPackagesLoopbackHTTP` (file and settings
  validation), `TestReleaseFeedURLRule`.

Still open:

- IPv6 was not probed on any provider (no IPv6 at the test machine).
- Hetzner Cloud and an OVHcloud create are still untested against the
  real API.
