# B9: port 53 in the server's own firewall, stuck "awaiting approval"

Card B9, 2026-12-26, branch r17-cloud. No real provider calls: the test
tokens were revoked. **The port 53 fix was not tested again on a real
Vultr server**; it is tested with simulated servers and stub ufw /
firewall-cmd only.

## 1. Port 53 in the host firewall

Options compared:

| Option | Verdict |
|---|---|
| Open UDP and TCP 53 in an active ufw/firewalld at install, provider firewall stays the gate | **chosen**: no new privilege; same for ufw, firewalld and none |
| Narrow privileged helper on the node (sudoers rule, root unit the node service triggers) | rejected: new root path reachable from the node service, two firewall front ends to drive |
| `CAP_NET_ADMIN` / firewall rights for the node service | rejected: broad rights over host networking |
| Keep the bootstrap SSH access to follow the switch later | rejected: standing root credential on every server |

Behaviour:

- ufw active: `ufw allow <port>/tcp` for control and role ports,
  `ufw allow 53/udp`, `ufw allow 53/tcp` (comment eridian).
- firewalld active: runtime and `--permanent` `--add-port` for the same.
- none active: nothing changed, recorded `host_firewall: none`.
- Windows: MSI rules, recorded `windows`.
- Off: the provider firewall closes 53 (every adapter implements
  `NameserverFirewall`), and nothing listens on 53 while the switch is off.
- Server without a provider firewall: every cloud server Eridian creates
  has one; if an operator removed it, 53 is reachable only while the switch
  is on. Servers enrolled without the cloud installer are not touched.
- Servers installed before 1.4.0 (no `host_firewall`): with the switch on,
  the nameserver problems (console DNS page, MCP DNS tools) and the
  server's row in Provisioning show the command to run once:
  `sudo ufw allow 53/udp && sudo ufw allow 53/tcp` or
  `sudo firewall-cmd --permanent --add-port=53/udp --add-port=53/tcp && sudo firewall-cmd --reload`.
  The problem clears once the controller's port check gets UDP and TCP
  answers at every address.

## 2. Stuck awaiting_approval

`settleRemoved` (internal/cloud/run.go) runs when a server's delete
finishes; console, API and MCP removals all go through
`POST /api/v1/cloud-provisions/{id}/servers/{index}/remove` and the same
cleanup. `settleStuck` (internal/cloud/reconcile.go) cancels records an
older controller left stuck, once at start.

| Situation | Result |
|---|---|
| Every server removed | `canceled`, step "every server removed", retryable |
| Some removed, one still pending approval | `awaiting_approval` |
| Some removed, every server left approved | `completed` |
| Removal queued, controller restarted before cleanup | cleanup runs on the next start, then `canceled` |
| Record left stuck by an older version | `canceled` at start (event `cloud_provision.canceled`, `found_at_start`), once |

## Tests

- Go: `TestRemovingEveryServerEndsAwaitingApproval`,
  `TestRemovalWithSeveralServers`, `TestRemovalQueuedBeforeRestart`,
  `TestStuckRecordSettlesAtStart`, `TestHostFirewallWarningForOlderInstalls`
  (internal/cloud); `TestRemovingServersThroughRoutesSettlesProvision`
  (internal/roles/controller, HTTP routes the console uses);
  `TestRemoveServerThroughMCPSettlesProvision` (internal/mcpdelivery);
  `TestHostFirewallWarningClearsWhenAnswered` (internal/dnsports);
  `TestHostFirewallUFW/Firewalld/None`, `TestCloudInstallerOverSSH`
  (internal/enroll/remote; the firewalld "each rule once" check was nested
  inside the ufw branch and never ran; fixed).
- Web: `src/cloud/hostFirewall.test.ts`.
- Full suites: see the card summary.

## Browser (cloudfixture, 127.0.0.1 only)

- `desktop-host-firewall.png`: Host firewall line on each server.
- `desktop-completed-approved-left.png`: seeded 2-server provision, one
  approved, the pending one removed in the console: Completed.
- `desktop-canceled-every-server-removed.png`,
  `mobile-canceled-every-server-removed.png` (375 px): new 1-server
  provision, server removed in the console: Canceled, "every server
  removed", Retry offered.
- `mobile-completed-host-firewall.png` (375 px).

Not checked in the browser: the "installed before 1.4.0" hint (the
fixture has no pre-1.4.0 server; covered by tests).
