# End-to-end test: install to delivery

Reproducible check of the whole path: clean installs of one controller and two
nodes, enrollment, replication, publication, a client following the lookup's
307 to an edge, failover after losing the selected node, and controller
restart persistence.

Test: `internal/e2e/milestone_test.go` (`TestInstallToDeliveryMilestone`).
Recorded evidence, if present: `docs/evidence/milestone-18/` (`evidence.json`
plus each host's log).

## Run it

```
# with the code under test (the test binary re-executes itself as `eridian`):
go test -count=1 -v -run TestInstallToDeliveryMilestone ./internal/e2e/

# against a built (or package-extracted) binary, keeping evidence
# (absolute paths: go test runs in the package directory):
CGO_ENABLED=0 go build -trimpath -o dist/milestone/eridian ./cmd/eridian
ERIDIAN_BIN=$PWD/dist/milestone/eridian ERIDIAN_EVIDENCE_DIR=$PWD/docs/evidence/milestone-18 \
  go test -count=1 -v -run TestInstallToDeliveryMilestone ./internal/e2e/
```

Runtime is 70–140 s (dominated by the controller's 60 s stale threshold and
replication start latency). It is part of `scripts/check.sh`
(`go test -race ./...`). It is skipped with `-short` and on Windows. It needs no
network access, Docker, external database or real secrets: every listener is on
127.0.0.1 with a free port, and every host lives in its own temp directory.

## What one run does

Every host is a separate OS process (`eridian run`) with its own
`etc/eridian/eridian.json`, `var/lib/eridian` data dir, share folder,
`HOME` and log, and a scrubbed environment (no inherited `ERIDIAN_*`).

| Phase | How | Checked |
|---|---|---|
| Controller install | `config example --role controller` → set data dir/ports → `config validate` → `setup-url` → `run` | `/healthz` 200, setup URL matches listener |
| Owner | bootstrap token from `<data>/controller/bootstrap-token` → `POST /api/v1/setup/owner` | session issued |
| Node installs | `configure --roles agent,lookup,edge --controller-url … --data-dir …` (the package/MSI path) → `config validate` → `node status --json` | fresh node: not enrolled, exit 1 |
| Enroll | invitation → `eridian enroll --token` → approve fingerprint → assign site SFO → `run` | pending + held before approval; invitation replay from a second install rejected; both online, in sync, `node status` ready; delivery still **held** |
| Replicate | share `web`: node-a read_write (6 MiB `big.bin` + `site/index.html`), node-b receive_only | files on node-b byte-identical (node↔node, no controller in path) |
| Publish | service on the share targeting SFO; zone `sfo.cdn.example.test`, lookups node-a + node-b | held edges: both lookups 503, no redirect |
| Deliver | release both nodes; a plain Go `net/http` client (redirect-following, like `curl -L`) asks each lookup; host names resolved by a test resolver that records every dial | 307 → `http://sfo-node-X.cdn.example.test/…` → 200 from that edge's listener; SHA-256 equal to source; `Range: bytes=1000-1999` → 206 exact; `/site/` → index document; controller route test agrees; **no client dial ever reached a controller listener** |
| Failover | node selected by the route test is **SIGKILLed**; client switches to the surviving lookup | stable failover (20 consecutive good answers) within about 8 s (one 5 s probe interval: the first failed probe makes the dead edge ineligible), bytes identical; route test via dead lookup = `lookup_unreachable`; controller marks the node stale/ineligible |
| Controller restart | SIGTERM (exit 0); delivery checked while it is down; `run` again on the same data dir | old session cookie still valid, password login works, bootstrap stays consumed, nodes approved/active/site, share, service and zone unchanged, survivor heartbeats the new process in sync, route test served |
| Rejoin | killed node restarted from its own data dir (no re-enroll) | online, in sync, eligible with a heartbeat after restart; its lookup serves identical bytes |
| Shutdown | SIGTERM all | every process exits 0 |

## Failover behavior

An edge whose latest status probe failed is passed over at once while another
edge is eligible (`probe_failed` in route traces), so the client-visible error
window is bounded by one probe interval (5 s ±10 %). Requests between the crash
and the next probe still get redirected to the dead edge; clients without retry
see failures for up to about 5.5 s.

## What this test does not cover

1. **Single host, loopback only.** All three "hosts" are processes on one
   Linux machine on 127.0.0.1. Real multi-host networking, NAT, firewalls,
   DNS for zone/edge host names and TLS on edges are not exercised (a test
   resolver stands in for DNS; HTTPS listeners have their own tests).
2. **Replication start latency varies** (5 s to 73 s for the same data).
   Bytes always match; the wait is a transfer scheduling/backoff delay.
3. **Packages and service managers are not used.** Installs use the same CLI
   the `.deb`/`.rpm` postinst and the MSI call (`configure`, `config validate`,
   `enroll`, `node status`), not dpkg/rpm/systemd/Windows SCM. Package
   lifecycle is covered by `scripts/test-packages/` (see
   [release.md](release.md)); the MSI by [windows-installer.md](windows-installer.md).
4. **Linux amd64 only.** The test skips on Windows (no SIGTERM for graceful
   stop; the controller is Linux-only).
5. **One site, one share, two edges.** Fallback zones, multi-site routing,
   HTTPS, customer suspension and scale ([fleet-scale.md](fleet-scale.md))
   are outside this run.
