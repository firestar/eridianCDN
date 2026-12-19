# Fleet scale and resilience (card 40)

Reproducible 500-node, 13-site validation of the control plane, lookups,
replication and fleet history, with the bottlenecks it found, what was
fixed, and the limits that still stand. Every figure below comes from the
evidence files in `docs/evidence/fleet-scale/` (recorded 2026-12-18).

**Host:** one Linux amd64 machine, 64 CPUs, 124 GiB RAM, go1.26.5,
loopback only. The controller ran as its own process with
`GOMAXPROCS=4` (a modest controller box); the 500 agents, edges and
lookups share the rest of the machine. Loopback hides network latency
and bandwidth limits: treat throughput figures as CPU-bound upper bounds,
latency figures as the system's own cost on top of the network.

## How to run

```
# control plane: real controller (child process) + 500 real agents, 13 sites (~10 min)
go run ./tools/fleetbench -dir dist/bench/run500 -n 500 -offline \
  -out docs/evidence/fleet-scale/control.json

# lookups, replication, 24 h history (default sizes are small and part of go test;
# MERIDIAN_SCALE=1 runs them at 500 nodes / 275 MiB / 24 h x 500)
MERIDIAN_SCALE=1 MERIDIAN_EVIDENCE_DIR=$PWD/docs/evidence/fleet-scale go test -count=1 -v -timeout 30m \
  -run 'TestLookupScale|TestLookupProbeCapacity|TestReplicationScale|TestScale24h' \
  ./internal/routing/ ./internal/transfer/ ./internal/telemetry/
```

`fleetbench` flags: `-n` nodes, `-probes` (nodes timing heartbeats with
`wait=0` every second), `-steady`, `-writers`, `-contention`, `-outage`,
`-partition-site`, `-offline` (hold the partition until the site is
offline, 5 min+), `-controller-procs` (controller `GOMAXPROCS`, default
4). It exits 1 and lists `failures` in the JSON when a check fails.
Nothing leaves 127.0.0.1; no secrets; the work directory is wiped first.

## What the workload is

`tools/fleetbench` uses only production paths: `meridian run` as the
controller, owner via the setup API, every node enrolled over the
mutual-TLS node listener with its own key (`enroll.Client`), bulk approve
/ site / group / release through `/api/v1/fleet/actions`, share
assignments through the shares API, one service on all 13 sites and one
zone route per site (2 lookups each, fallback to the next site). Each of
the 500 nodes runs the real `control.Agent` long poll (25 s) with share
reports and telemetry (edge, cache, replication, disk, 2 peer links).
Each site's agents reach the controller through their own loopback TCP
relay, so one site can be cut off (relay closes connections and
blackholes new ones) while the rest stay connected.

Fleet: 13 sites (SFO … ORD, 38–39 nodes each), 6 groups, 4 shares
(`web-assets` on every node, the other three on two of three nodes, so
each node is in 3–4 shares with ~330–500 members), 26 lookups.

## Results — control plane (500 agents, `control.json`)

Baseline before the card 40 fixes: `control-before.json` (same workload).

| Measure | Before | After |
|---|---|---|
| Enroll 500 nodes (32 at once) | 1.57 s, p99 148 ms | 1.22 s, p99 33 ms |
| Bulk approve 500 | 503 ms | 407 ms |
| All 500 online and in sync after agents start | 2.03 s | 2.09 s |
| Heartbeat round trip, idle (wait=0 probes, n=1200) | p50 1.24 / p99 2.54 ms | p50 1.14 / p99 2.26 ms |
| Change → every affected agent applied: site (37 nodes) | p50 ~487 ms, max 502 ms | p50 ~210 ms, max 229 ms |
| Change → applied: group (216 nodes) | p50 ~560–600 ms, max 621 ms | p50 ~255–280 ms, max 315 ms |
| API writes, 4 concurrent writers + 500 heartbeating | **2.07/s, p50 2224 ms, p99 2333 ms** | 12.3/s, p50 327 ms, p99 355 ms |
| Heartbeat round trip during those writes | **p50 224 ms, p99 451 ms** | p50 8 ms, p99 31 ms |
| Node-health page (500 nodes) during writes | p50 355 ms | p50 25 ms |
| SQLite busy / locked errors, write errors | 0 / 0 | 0 / 0 |
| Controller RSS: steady / peak (VmHWM) | 254–305 / 368 MiB | 402–404 / 535 MiB (parallel rebuilds) |
| Controller RSS just after a restart, 500 connected | 206 MiB | 201 MiB |
| Controller DB after the run (`meridian.db` / `telemetry.db`) | 6.3 MiB / — | 6.4 MiB / 1.0 MiB |
| Snapshot per node / whole fleet | not recorded | 186–197 KiB / 91 MiB |

Resilience (same runs; FRA = 39 nodes):

| Scenario | Before | After |
|---|---|---|
| Partition FRA (relay blackholes): all 39 stale | 60.6 s | 59.6 s (stale threshold 60 s) |
| … all 39 offline | 300.7 s | 299.6 s (offline threshold 5 m) |
| … other 461 nodes online throughout; FRA agents keep snapshots, report disconnected | yes (39/39) | yes (39/39) |
| … heal: relay back → all 500 online and in sync | **59.6 s** | 11.9 s |
| … snapshot revisions bumped over the whole partition | **15 480** | 6 499 (1 500 from going offline) |
| Controller SIGKILL, 30 s down: agents keep snapshots | 500/500 | 500/500 |
| … every agent reached the new controller boot | p50 16.6 s, **max 29.9 s** | p50 4.0 s, max 9.9 s |
| … nodes flagged stale/offline after restart | 0 (grace 60 s) | 0 |
| … snapshot revisions bumped by the restart | 499 | 0 |
| Controller SIGTERM + immediate restart: exit code, reconnect max | 0, 2.7 s | 0, 1.2 s |

Before the fix the SIGKILL reconnect already reached 30 s for a 30 s
outage (agent backoff doubling to 1 min): an outage of a minute or more
would have pushed reconnects past the 60 s stale grace. Each node that
leaves or rejoins changes the `lost` flag in every share-mate's snapshot
(see limits); rejoining spread over 60 s instead of 12 s cost 2.4× the
revision bumps. This bench serves no content: delivery through a
controller outage is covered by milestone 18 (2 nodes), not at 500.

SQLite contention: the controller store has one writer connection, so
writes queue in-process instead of failing; no `SQLITE_BUSY` / `database
is locked` line appeared in either run. The contention that mattered was
the snapshot rebuild each write triggered (fixes 1–2 below), not the
database. Heartbeats write only on transitions plus one batched flush of
every dirty node row per 30 s.

## Results — bounded snapshots with share peer sets (card 40 follow-up, `control-peersets.json`)

Same workload and host, `go run ./tools/fleetbench -n 500 -offline
-out docs/evidence/fleet-scale/control-peersets.json` (agents advertise
`peer_sets`; `-inline-peers` reproduces the column on the left, recorded
in `control.json`). Snapshots no longer list share-mates; each share's
members are one peer set with its own revision, delivered beside the
snapshot as a full set or a delta since the acknowledged revision
(`docs/architecture.md`, replication section).

| Measure | Inline peers (`control.json`) | Peer sets |
|---|---|---|
| Snapshot per node (wire) / whole fleet | 186–197 KiB / 91 MiB | 2–13 KiB (p50 2) / 1.3 MiB |
| Peers as consumers see them (`Agent.Snapshot`) | same as wire | unchanged: 186–197 KiB / 91 MiB |
| Change → applied: site (37 nodes) | p50 ~200–220 ms | p50 ~36–46 ms |
| Change → applied: group (216 nodes) | p50 ~255–280 ms, max 315 ms | p50 ~54–96 ms, max 101 ms |
| API writes, 4 writers + 500 heartbeating | 12.3/s, p50 327 ms, p99 355 ms | 76/s, p50 52 ms, p99 63 ms |
| Heartbeat round trip during writes | p99 31 ms | p99 3.5 ms |
| Partition FRA (39 nodes) until offline, then heal: snapshot revisions bumped | 1 500 by offline, 6 499 total (~1.2 GiB of snapshots) | **0 / 0** |
| … control bytes all 500 agents received over the partition (incl. 25 s keep-alive polls) | not recorded | 20.7 MiB (10.4 MiB until offline); 17 662 deltas, 0 full sets |
| … heal to all online and in sync | 11.9 s | 9.4 s |
| Controller SIGKILL within ~1 s of the heal, 30 s down: reconnect max / snapshot bumps | 9.9 s / 0 | 9.7 s / 0; 0.52 MiB peer sets (1 166 deltas, 0 full; was 74 MiB / 1 179 full before follow-up 2) |
| Controller SIGTERM restart: reconnect max / bytes | 1.2 s / — | 1.0 s / 0.2 MiB (0 peer set updates: persisted epoch/revision still current; was 1 500 confirmations) |
| Controller RSS steady / peak | 402–404 / 535 MiB | 143 / 150 MiB |

A node going offline or online now moves one peer-set revision per share
it is in and sends every share-mate a one-entry delta (~250 bytes)
instead of re-building and re-sending every share-mate's ~190 KiB
snapshot. Rebuilds stay coalesced to at most one per 1 s tick and no
longer list peers, so they are cheap enough that write latency fell 6x.

## Results — lookups (500 real edges, `lookup-scale.json`, `lookup-probe-capacity.json`)

Worst case: one lookup routing all 13 zones over all 500 edges (normally a
lookup covers its site and fallback, ~77 edges). Real `EdgeServer`s over
mutual TLS, each with its own inventory (50 files).

- Cold start (empty replica index) to every edge probed and every index
  synced: 2.5 s. Replica index on disk 4.4 MiB.
- Redirect latency over real HTTP (16 clients, 10 000 requests, both
  lookups): p50 3.1 ms, p90 10.9 ms, p99 24.4 ms, max 63 ms; all 500
  edges used. The lookup's own answer time (in process): p50 0.41 ms,
  p99 1.15 ms.
- Lookup loss: one of two lookups stopped; the survivor answered all 5 000
  following requests (0 errors, p99 40.6 ms). Clients need a second
  lookup address (DNS) to fail over; nothing is shared between lookups.
- Lookup restart from its persisted index: first redirect after 28 ms,
  all edges ready after 121 ms.
- Edge loss: 50 of 500 edges killed at once; redirects to dead edges stop
  after 5.06 s (one probe interval); 776 of 8 060 redirects meanwhile
  (9.6 %) pointed at a dead edge.
- Probe capacity with every edge behind a 200 ms round trip: **before**,
  only 362/500 edges were ever healthy (8 workers for 500 probes per 5 s
  plus 500 index syncs per 10 s: health expired); **after**, 500/500 ready
  in 1.06 s and none expired over 30 s (pool 250).

## Results — replication and repair (`replication.json`)

One read_write source, three receive_only nodes at once, 16 × 16 MiB +
5 000 × 4 KiB (275.5 MiB, 5 016 files), production replicator defaults
(4 transfers, poll 10 s, hourly replan), mutual TLS on loopback.

- First full copy 5.2 s (52.8 MiB/s per receiver); all three 5.5 s
  (149.8 MiB/s aggregate from one source, 2 728 files/s). 0 corrupt
  chunks, 0 failures. CPU-bound on loopback (TLS + SHA-256); a real WAN
  link will be the limit. Per-node and per-share limits (card 36) apply.
- Repair after local loss: 502 files (10 %) deleted on one receiver after
  its scanner had indexed them: **before**, nothing came back within 60 s
  (only the hourly replan re-checked them; `TestReplicatorRepairsLocalLoss`
  times out without the fix); **after**, all 502 byte-identical again 2.4 s
  after the deletion, of which 1.9 s was the scan noticing it.

## Results — 24-hour fleet history (`telemetry-24h.json`)

500 nodes in 13 sites, a heartbeat every 30 s for 24 h of controller
time (1 440 500 reports, 1 000 directional links), persisted every
simulated minute to the history database:

- Ingest 92 µs per report (one core) — 500 nodes every 25 s need ~2 ms/s.
- Flush (1 440 times): avg 88 ms, max 157 ms.
- Heap after the day 27 MiB; `telemetry.db` 51 MiB; ring slots bounded at
  289 per series; 0 dropped, 0 faults.
- Queries: fleet 24 h 26 ms, node 24 h 0.02 ms, links page 0.6 ms, site
  links 0.08 ms, link 24 h 0.01 ms. Reload after restart 1.9 s with the
  day intact.

## Bottlenecks found and fixed

1. **Every API write rebuilt every snapshot, one after another**
   (`control.reconcileAfterWrite` → `Reconcile` under `recMu`, ~0.5 s at
   500 nodes): 4 writers got 2 writes/s at 2.2 s each. Now
   `reconcileCovering` returns once any rebuild that read the event log
   after the write has finished, so queued writers share one
   (`internal/control/service.go`, test
   `TestConcurrentWritesPublishTheirEffect`).
2. **Rebuilds held the node-state lock while building 500 snapshots**, so
   every heartbeat and health read waited (heartbeat p50 224 ms under
   writes). Snapshots are now built outside `s.mu` and in parallel
   (`buildAll`); revisions/hashes still only change under `recMu`.
3. **Lookup probe pool fixed at 8 workers**: at 500 edges and 200 ms RTT
   health expired for 138 edges. Pool now `items/4` within [8, 256],
   resized every step (`routing.probeWorkers`).
4. **Files lost locally waited for the hourly replan** before being fetched
   again. The replicator now checks the local index delta every step and
   queues deleted paths a peer holds (`Replicator.repairLocal`,
   `state.markPaths`).
5. **Agent reconnect backoff capped at 1 min**: after a controller
   restart or healed partition, nodes took up to a minute to come back —
   at the 60 s stale grace — and rejoins spread over many rebuilds. Cap now
   10 s (`control.defaultMaxBackoff`).

## Limits that still stand (before any scale claim)

- **Peer sets are O(share size) per member** (card 40 follow-up, see
  above). Snapshots no longer carry peers, but each member still holds
  its shares' full peer sets (the consumer view is unchanged: 186–197 KiB
  per node, 91 MiB fleet, downloaded once per agent and kept on disk).
  Placement needs every same-site member and senders authorize every
  receiver, so a member cannot use a smaller list without changing
  placement and authorization. A liveness flip costs one entry per
  share-mate, not a snapshot.
- **Peer sets after a controller crash** (fixed in follow-up 2): each
  share's epoch, revision, entry fingerprints and last 512 change-log
  entries are persisted in `control_peer_sets` with every rebuild, before
  agents see the revision, so a SIGKILLed controller keeps serving deltas
  (bench: 0 full sets, 0.52 MiB, was 1 179 full / 74 MiB). Still full:
  agents more than 512 logged changes behind after a restart (4 096
  without one), deltas touching half the set or more, and sets whose row
  was rolled back by a restore (hash check). Snapshot revisions never
  move on restart.
- **Older agents** (no `peer_sets` capability) still get inline peers and
  keep the pre-follow-up costs for themselves.
- **Write latency** ~52 ms at 500 nodes, 4 cores (one rebuild, now cheap);
  ~76 writes/s with 4 writers.
- **Controller memory** ~140 MiB RSS steady, 150 MiB peak at 500 nodes
  (was ~400 / 535 MiB with inline peers). Plan ≥512 MiB.
- **Clients see failures for up to one probe interval** (5 s) after edges
  die (card 18b); 9.6 % of redirects in that window at 10 % edge loss.
- **Lookup probe pool** keeps health fresh up to ~1 s RTT at ≤1 024
  tracked items; beyond the 256-worker cap, probe intervals stretch.
- **Files removed before their first scan** (between promotion and the
  scanner committing them) leave no tombstone and still wait for the
  hourly replan.
- **Single host, loopback, Linux amd64 only.** No real WAN latency or
  bandwidth, packet loss, NAT, DNS, Windows/arm64 nodes, or multi-host
  CPU contention; agents are in-process (500 goroutine agents, one
  binary) rather than 500 OS processes. Partition = TCP blackhole at a
  relay, not a routing failure.
- 24 h history was simulated with a test clock (compressed), not a 24 h
  wall-clock run; the live controller's ingest and flush paths are the
  same code.
