---
id: troubleshoot-replication
title: "Troubleshooting: files do not replicate"
category: troubleshooting
summary: Diagnosing the transfer health check, unreachable peers, disk space, folder permissions and slow propagation.
keywords: not syncing, replication stuck, transfer degraded, disk full, min_free_bytes, peer unreachable, permission_denied, unavailable, readwritepaths, folder unavailable, slow, late
related: shares-replication, agent.listen, agent.advertise, agent.transfer.min_free_bytes, transport.poll_interval_seconds, agent_settings.transfer_cap_mib_per_second, storage-layout
sources: internal/transfer/replicator.go, docs/architecture.md, docs/operator-guide.md
---
1. `eridian_share_get`: is every member `active`? If not, it says why.
2. `eridian_share_catchup`: how far each member is behind. For one server in all
   its shares: `eridian_node_catchup`.
3. `eridian_transfer_list` with `state: "failing"`: links between servers that
   fail, with the last error. `eridian_telemetry` with `scope: "link"` shows the
   history of one link; `range: "15m"` is the most recent.
4. `eridian_share_files` with `state: "behind"`: files that some members still
   lack. With a `path`: which members hold which version.
5. `eridian_link_policies`: is this link off or limited?

In the console, a server's `transfer` check turns degraded while a share's last
transfer failed within the past 5 minutes, with the reason per share.

- **Disk full** — downloads keep `agent.transfer.min_free_bytes` (default
  256 MiB) free on the share's volume. Free space or lower the threshold.
- **Peers unreachable** — the sending member needs `agent.listen` open to
  its peers, and peers dial `agent.advertise` (default derived from
  `agent.listen` or the address the node connects to the controller from).
  Set `agent.advertise` behind NAT or port forwarding.
- **permission_denied / unavailable from a peer** — the caller must be a
  receiving member (`read_write`/`receive_only`), the sender a sending member
  (`read_write`/`send_only`), and the share active, not paused and inside
  its schedule.
- **Folder unavailable or rejected** — the folder must be absolute, outside
  `data_dir`, not overlap other shares, and be writable for receiving
  members. Under systemd add `ReadWritePaths=` for folders outside
  `/var/lib/eridian` and `/srv/eridian`.
- **Node not approved** — held nodes receive no shares.
- **Slow propagation** — check `transport.poll_interval_seconds` (receivers
  poll each peer this often), `transport.concurrency`, per-server
  `agent_settings.transfer_cap_mib_per_second` and the share's
  per-transfer bandwidth; the Network page shows directional link health.
- **Replica count lower than expected** — with a `copies` policy, a site
  with fewer available members than copies reports insufficient placement.
