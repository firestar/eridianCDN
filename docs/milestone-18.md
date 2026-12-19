# Milestone 18 — install to delivery

Reproducible end-to-end check of the first milestone: clean installs of one
controller and two nodes, enrollment, replication, publication, a client
following the lookup's 307 to an edge, failover after losing the selected
node, and controller restart persistence.

Test: `internal/e2e/milestone_test.go` (`TestInstallToDeliveryMilestone`).
Evidence of the recorded run: `docs/evidence/milestone-18/` (`evidence.json`
plus each host's log).

## Run it

```
# with the code under test (test binary re-executes itself as `meridian`):
go test -count=1 -v -run TestInstallToDeliveryMilestone ./internal/e2e/

# against a built (or package-extracted) binary, keeping evidence
# (absolute paths: go test runs in the package directory):
CGO_ENABLED=0 go build -trimpath -o dist/milestone/meridian ./cmd/meridian
MERIDIAN_BIN=$PWD/dist/milestone/meridian MERIDIAN_EVIDENCE_DIR=$PWD/docs/evidence/milestone-18 \
  go test -count=1 -v -run TestInstallToDeliveryMilestone ./internal/e2e/
```

Runtime 70–140 s (dominated by the controller's 60 s stale threshold and
replication start latency); it is part of `scripts/check.sh`
(`go test -race ./...`). Skipped with `-short` and on Windows. No
network access, Docker, external DB or real secrets: every listener is on
127.0.0.1 with a free port, every host lives in its own temp directory.

## What one run does

Every host is a separate OS process (`meridian run`) with its own
`etc/meridian/meridian.json`, `var/lib/meridian` data dir, share folder,
`HOME` and log, and a scrubbed environment (no inherited `MERIDIAN_*`).

| Phase | How | Checked |
|---|---|---|
| Controller install | `config example --role controller` → set data dir/ports → `config validate` → `setup-url` → `run` | `/healthz` 200, setup URL matches listener |
| Owner | bootstrap token from `<data>/controller/bootstrap-token` → `POST /api/v1/setup/owner` | session issued |
| Node installs | `configure --roles agent,lookup,edge --controller-url … --data-dir …` (the package/MSI path) → `config validate` → `node status --json` | fresh node: not enrolled, exit 1 |
| Enroll | invitation → `meridian enroll --token` → approve fingerprint → assign site SFO → `run` | pending + held before approval; invitation replay from a second install rejected; both online, in sync, `node status` ready; delivery still **held** |
| Replicate | share `web`: node-a read_write (6 MiB `big.bin` + `site/index.html`), node-b receive_only | files on node-b byte-identical (node↔node, no controller in path) |
| Publish | service on the share targeting SFO; zone `sfo.cdn.example.test`, lookups node-a + node-b | held edges: both lookups 503, no redirect |
| Deliver | release both nodes; a plain Go `net/http` client (redirect-following, like `curl -L`) asks each lookup; host names resolved by a test resolver that records every dial | 307 → `http://sfo-node-X.cdn.example.test/…` → 200 from that edge's listener; SHA-256 equal to source; `Range: bytes=1000-1999` → 206 exact; `/site/` → index document; controller route test agrees; **no client dial ever reached a controller listener** |
| Failover | node selected by the route test is **SIGKILLed**; client switches to the surviving lookup | stable failover (20 consecutive good answers) ≤ 8 s (one 5 s probe interval: the first failed probe makes the dead edge ineligible, card 18b), bytes identical; route test via dead lookup = `lookup_unreachable`; controller marks the node stale/ineligible |
| Controller restart | SIGTERM (exit 0); delivery checked while it is down; `run` again on the same data dir | old session cookie still valid, password login works, bootstrap stays consumed, nodes approved/active/site, share, service and zone unchanged, survivor heartbeats the new process in sync, route test served |
| Rejoin | killed node restarted from its own data dir (no re-enroll) | online, in sync, eligible with a heartbeat after restart; its lookup serves identical bytes |
| Shutdown | SIGTERM all | every process exits 0 |

## Results (recorded run)

`docs/evidence/milestone-18/evidence.json` (+ `controller.log`,
`node-a.log`, `node-b.log`): linux/amd64, `CGO_ENABLED=0 -trimpath` build
`0.0.0-dev` (card 18b rerun, 2026-12-18), go1.26.5, PASS in 73.9 s.

- Enroll to both nodes online, in sync, `node status` ready: 5.2 s.
- Replication of 6 MiB + index.html to the receive-only node: 5.0 s
  (one earlier run: 73.2 s, see gap 3).
- Both lookups 307 → node-a edge; SHA-256
  `38f2ccd1…60e1d6` equal to source; range 206 exact.
- Failover after SIGKILL of node-b: stable after 5.8 s; before that 13
  client requests through the surviving lookup were redirected to the dead
  edge (connection refused, 0.3 s–5.6 s after the kill, i.e. until the
  lookup's next status probe failed) and 10 succeeded. Before card 18b:
  14.9 s with 47 failed requests (health expiry only).
- Controller marks node-b `stale`, `eligible=false` after 59.5 s.
- Controller SIGTERM exit 0; delivery kept working while it was down;
  restart restored everything and node-a heartbeated the new process
  within 1 s.
- node-b rejoined from its data dir without re-enrolling; all processes
  exited 0 on SIGTERM.

Earlier runs of the same test (self-exec binary): one PASS in 140 s
(replication 73 s, failover 15.1 s with 48 failed requests, before card
18b); after card 18b one PASS in 68.5 s (failover 5.1 s, 10 failed
requests), all checks otherwise identical.

Under `go test -race` (as `scripts/check.sh` runs it) node-a first exited
66: a data race between heartbeat telemetry (`Edge.Telemetry` →
`Proxy.CacheCounters` → `Proxy.CacheStats`) and `Proxy.init` (reading
`p.cache` before `Run`'s `sync.Once` set it). Fixed in
`internal/publish/proxy.go` (`CacheStats` goes through `p.init()`); the
milestone and `internal/publish` tests then passed with `-race` (96 s).

## Platform gaps (not covered by this milestone run)

1. **Failover leaves a short client-visible error window.** Fixed in card
   18b: an edge whose latest status probe failed is passed over at once
   while another edge is eligible (`probe_failed` in route traces), so the
   window is bounded by one probe interval (5 s ±10 %) instead of
   `HealthTTL` (15 s). Requests between the crash and the next probe still
   get redirected to the dead edge; clients without retry see failures for
   up to ~5.5 s. Shorter would need a faster probe interval or passive
   failure signals.
2. **Single host, loopback only.** All three "hosts" are processes on one
   Linux machine on 127.0.0.1. Real multi-host networking, NAT, firewalls,
   DNS for zone/edge host names and TLS on edges were not exercised (the
   test resolver stands in for DNS; HTTPS listeners are covered by card 27
   tests).
3. **Replication start latency varies** (5 s vs 73 s for the same data in
   two otherwise identical runs). Bytes always matched; the wait is a
   transfer scheduling/backoff delay, not a correctness issue. Not
   root-caused here.
4. **Packages and service managers not used.** Installs use the same CLI the
   .deb/.rpm postinst and MSI call (`configure`, `config validate`, `enroll`,
   `node status`) but not dpkg/rpm/systemd/Windows SCM. Package install on
   real hosts is card 15b; the MSI on a Windows runner is the "Verify Windows
   MSI" card.
5. **No Windows or arm64 nodes in the run.** Linux amd64 only. The test
   skips on Windows (no SIGTERM for graceful stop; the controller is
   Linux-only). Windows nodes joining a Linux controller remain unverified
   end to end, so the "exit 0 on SIGTERM" assertions are Linux-only.
6. **One site, one share, two edges.** Fallback zones, multi-site routing,
   HTTPS, customer suspension and scale (card 40) are outside this run.
