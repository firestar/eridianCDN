# PD6 — private controller, outbound only, end to end

Card PD6 integrates PD1–PD5. Hard constraint under test: the controller sits
on a private network, can dial out, and **nothing ever connects into it**.
Run on 2026-12-21 against the integrated tree, package `eridian_1.1.0_amd64.deb`
(`VERSION=1.1.0 scripts/package-linux.sh`, console rebuilt). Nothing reached a
real cloud, CA or DNS; nothing was deployed or published.

## 1. Lab (`tools/privlab`, result: PASS)

```
docker build -t eridian-privlab scripts/privlab              # once
VERSION=1.1.0 sh scripts/package-linux.sh .lab/dist && cp .lab/dist/eridian_1.1.0_amd64.deb .lab/pkgs/
CGO_ENABLED=0 go build -o .lab/bin/privlab ./tools/privlab
.lab/bin/privlab run -lab .lab -out docs/evidence/pd6-private-controller/run [-keep]
.lab/bin/privlab run -down                                   # remove containers + networks
```

Topology (Docker, systemd PID 1 in every host, both networks `--internal`):

| Net | Host | Role |
| --- | --- | --- |
| lan 10.66.1.0/24 | router .2 | NAT lan→public (MASQUERADE to 198.51.100.2); FORWARD from public only ESTABLISHED/RELATED; everything else dropped and counted (`LAN_IN_NEW` = SYN / new UDP / ping, `LAN_IN_STRAY` = any other non-reply, `ROUTER_IN` = to the router itself) |
| lan | controller .10 | real controller (`controller.ServicesExtra`); only substitutions: AWS adapter endpoint → mock EC2, lab CA added to trusted roots (`SSL_CERT_FILE`) |
| lan | lan-1 .11 | .deb, agent+lookup+edge, `ERIDIAN_CONTROLLER_URL` (node_dials), edge exposure internal |
| lan | lan-client .20 | internal HTTP client |
| public 198.51.100.0/24 | cloud-api .10 | mock AWS EC2/STS/SSM (`awsmock`), instance metadata, HTTPS package mirror, ACME CA (`acmetest`, https), authoritative DNS + RFC 2136 (`dnstest`) |
| public | vm-1 .21 | "cloud VM": sshd, no host keys until first boot; `privlab vm` fetches user data like cloud-init, runs it, posts the bootstrap log as the console |
| public | remote-1 .30 | remote-site node, .deb with `ERIDIAN_CONTROL_LISTEN=:7405` + CA pin only |
| public | public-client .40 | internet client |

Every public host has a route to 10.66.1.0/24 via the router, so any attempt
to reach the LAN would be counted rather than silently unroutable.

Steps (`run/evidence.json`, `run/run.log`, host logs in `run/logs/`):

| Step | Result |
| --- | --- |
| provision via mocked cloud | AWS account connected; estimate firewall: 7401/7403 public, **22 + 7405 only from 198.51.100.2/32** (the NAT egress); RunInstances; user data = one-time key `from="198.51.100.2/32"`, no URL, no token |
| controller SSH install | host key pinned from the console output (`console_output`), package fetched by the controller from the mirror and pushed over SSH, installed with a control listener; bootstrap revoked (sudo rule gone); VM config has `control_listener`, no `controller_url` |
| enroll | cloud VM and remote-1 enrolled over connections the controller opened to :7405 (reach mode `controller_dials`, no node-dialed heartbeat ever); lan-1 with a one-use invitation over :7404 |
| control | agent settings (scan 45 m) applied on vm-1; `listen.edge_tls :7443` set from the console on all three edges and bound; staged rollout applied on vm-1 + remote-1 (2/2); purge delivered; node action (maintenance on/off) acknowledged |
| replicate LAN→cloud and cloud→LAN | share `web` (lan-1 rw, vm-1 rw, remote-1 receive-only): 3 MB LAN file on vm-1 + remote-1 in 11.5 s, 2 MB cloud file on lan-1 in 10.2 s; peer links: cloud pulls from LAN **reversed** (LAN side dials) |
| lookup/edge, internal/public edges | LAN client via lan-1 lookup: 12/12 served, all three edges used; public client via remote-1 lookup: 20/20 served, **only public edges** (vm-1, remote-1); controller route test as public client selects a public edge |
| ACME DNS-01 | RFC 2136 provider (TSIG) tested; certificate `example.test, *.example.test, *.edge.example.test` issued over dns-01 (2+ validations, 5 RFC 2136 updates); `https://www.example.test` on remote-1:7443 and the full path http zone → 307 https edge → 8/8 verified against the CA from public edges (cloud edge included) |
| controller restart | session kept; lan-1 redialed :7404; vm-1 and remote-1 redialed by the new process |
| node restarts | vm-1, remote-1, lan-1 back online + in sync (HTTPS listener rebinds from the committed console address); new LAN file replicated and served over HTTPS to the public client |
| **no inbound** | `LAN_IN_NEW=0 LAN_IN_STRAY=0 ROUTER_IN=0` after the whole run |
| negative control | public-client → 10.66.1.10:7404 refused; `LAN_IN_NEW` counted 3 (the counters work) |

## 2. Defects found by the lab and fixed

1. **Edge HTTPS could not be turned on from the console** on servers without
   `edge.tls_listen` in their file (every controller-installed/cloud server):
   `listen.edge_tls` reported "applied" but nothing bound. `internal/roles/edge/edge.go`
   now always builds the `edge.https` slot, idle until an address arrives
   (reuses PD3 gap 2's `listenslot.Slot.Idle`). Tests: `internal/roles/pd6_test.go`,
   `roles_test.go`.
2. **Share folders under `/srv/eridian` were read-only to the service** when
   `/srv/eridian` did not exist at service start (`ReadWritePaths=-/srv/eridian`
   is skipped then): replication to cloud servers stalled with "read-only file
   system" until a restart. `packaging/linux/postinst.sh` now creates
   `/srv/eridian` (eridian:eridian).
3. **A settings PUT carrying a retired key was refused** (400 unknown setting),
   e.g. a console tab or script holding a pre-upgrade document with
   `cloud.callback_url`. `api/v1` `SettingsDocument.Problems` now drops
   `RetiredSettingKeys` with a warning. Test: `api/v1/pd6_test.go`.
4. **Console said "Server → Eridian · enrolled with an invitation (incoming)"**
   for controller-dialed servers (the reach enrollment also issues an
   invitation). `web/src/servers/NodeDetail.tsx` uses `enrollment_direction` and
   `reach_mode`; test `web/src/servers/enrolledHow.test.ts`.
5. Stale test: `internal/e2e/mcp_test.go` expected the remote-MCP guide topic
   to use a public host name; PD4 moved it to `eridian.corp.internal`.

## 3. Audit (search_files): callback URL / public controller / inbound 7404

Remaining `callback_url` mentions are all "retired, ignored" notes, the
retirement code itself, its tests and the 1.0.2 release notes (history).
Fixed stale guidance: `internal/mcpguide/topics/ports.md` (7404 "every node",
"nodes only dial out to the controller on 7404"), `topics/troubleshoot-enrollment.md`,
`mcpguide/keys.go` (`controller.node_listen` "without it no node can enroll"),
`internal/config/config.go` comment, `README.md` ports, `site/guide/index.html`,
`site/guide/reference.html`, `site/download/index.html` (7404 "every node"),
`docs/architecture.md` (GCP `no_external_ip` "needs Cloud NAT to reach the
controller"), `docs/operator-guide.md` (DNS-01 + edge HTTPS listener).
Site sources only; nothing published.

## 4. Upgrade drill from 1.0.2 (result: PASS)

`scripts/privlab/upgrade.sh` → `scripts/test-packages/systemd/host-pd6-upgrade.sh`
in a privileged Debian container (`--network none`), real apt + systemd.
1.0.2 runs with `callback_url` in the file and **stored as runtime settings**
(`cloud.callback_url`, `remote.callback_url`); backup; apt upgrade to 1.1.0:
file unchanged and still valid, both keys gone from stored/effective/suggested
settings, 26 other stored keys kept, settings editable, a stale PUT with the
retired key accepted and dropped, restart keeps it. Log: `upgrade-1.0.2.log`.
The retired keys stay in the stored row until the next settings save (they are
dropped on read).

## 5. Browser walkthrough (desktop 1440×900, mobile 390×844)

Live lab console (`http://10.66.1.10:7400`, operator on the LAN):
`desktop-servers.png`, `desktop-cloud-server-reachability.png` (controller dials,
peer links reversed, Edge HTTPS listener :7443 "This server"),
`desktop-lan-server-internal-edge.png` (edge exposure internal),
`desktop-provisioning.png`, `desktop-provision-form.png`,
`desktop-provision-review-firewall.png` (22/7405 from 198.51.100.2/32 only),
`desktop-add-server.png`, `desktop-add-server-lan.png`,
`desktop-add-server-elsewhere.png`, `desktop-domains-dns01.png`,
`desktop-dns-providers.png`; mobile: `mobile-servers.png`,
`mobile-cloud-server-reachability.png`, `mobile-provisioning.png`,
`mobile-add-server-elsewhere.png`, `mobile-dns01.png`.

Mobile gap pass (2026-12-21, 390×844, lab re-run `privlab run -keep`, PASS,
then `run -down`): `mobile-add-server-lan.png` (Add server · Install, location
"On the controller's network (LAN)", one-use invitation with .deb, enroll and
start commands, Copy buttons; invitation revoked after),
`mobile-lan-server-internal-edge.png` (lan-1 Reachability: server dials the
controller, private network, edge exposure "Internal (private-network clients
only)"), `mobile-cloud-server-public-edge.png` (vm-1: controller dials the
server on :7405, internet, edge exposure "Public"). Defect found and fixed:
on phones the reachability tables broke `host:port` mid-port (`.mono` has
`overflow-wrap: anywhere`) and squeezed the peer-link "Why" column into
one-word lines (very tall, mostly empty rows). `web/src/servers/Reach.tsx` +
`servers.css` (`.reach-addr` nowrap, `.reach-why` min-width 16rem); the tables
still scroll sideways inside their frame as designed.

- Windows/WinRM cloud servers, Azure and GCP adapters (mocks exercised by their
  own tests only), arm64 and rpm hosts.
- The lab controller is `privlab controller` (same services, mock AWS endpoint),
  not the packaged `eridian` binary; it reports version 0.0.0-dev, so the Add
  server command shows `eridian_0.0.0-dev_*.deb`.
- HTTPS ports: redirects name 80/443; the lab dials 7403/7443 (production
  forwards 80/443 or uses `open_web`).
- `internal/listenctl` `TestListenTrialReverts` failed once under load in a full
  run (free-port reuse), passes 5/5 alone; pre-existing.
