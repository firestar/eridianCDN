---
id: shares-replication
title: Shares, placement and replication
category: feature
summary: How shares are placed on servers, how agents replicate files peer to peer, replica counts per site, and conflict handling.
keywords: share, sync, replicate, replication, placement, copies, peer, member, folder, read_write, receive_only, send_only, conflict, version vector, tombstone
related: agent.listen, agent.advertise, agent.roots, agent.transfer.concurrency, agent.transfer.min_free_bytes, transport-settings, agent-settings, troubleshoot-replication
sources: docs/architecture.md, docs/operator-guide.md, internal/config/config.go
---
A **share** is a named set of files kept in sync on its member servers.
Replication never publishes anything; see `publishing`.

## Tools, by task

- **Look:** `eridian_share_list` (with each share's live transfer rate, open
  conflicts and stalled members), then `eridian_share_get` for the members.
- **Create, delete, place:** `eridian_share_change` (`create`, `assign`,
  `delete`). For one server only, `eridian_share_member`.
- **Rename a share or change its policy** (schedule, bandwidth, retention,
  exclusions, copies): `eridian_share_update`. A new `name` does not move folders
  or affect published services. Stop or continue transfers:
  `eridian_share_pause`.
- **Plan copies:** `eridian_share_placement` shows where copies are and tests
  another policy. `eridian_share_placement_whatif` adds servers you do not have
  yet.
- **List and read files, versions, conflicts:** see `share-files`.
- **Limits between two servers:** `eridian_link_policies` and
  `eridian_link_policy_change` (on or off, bandwidth per direction).
- **Is it in sync?** See `troubleshoot-replication`.

## Placement

Place a share on servers, each with a local folder (for example
`/srv/eridian/assets`) and a role:
`read_write` (sends and receives), `receive_only`, or `send_only` (an origin,
never a holder). The folder must be absolute, outside `data_dir` and not
overlap the server's other shares; a missing leaf folder is created for a
receiving member. Static `agent.roots` in the configuration file also work
but cannot be reused by console placements.

Optional replica policy: `copies` per site (0 = every eligible member keeps
every file, 1–16) and site/group filters. Holders are chosen by rendezvous
hashing, so losing or adding a member moves only the paths it held or gains.
A member counts as lost when it never connected, has been offline 5 minutes,
or its folder is unavailable.

## Transfer

The controller only lists each member's peers. Agents poll peers'
inventories, fetch changed files over the peer listener (`agent.listen`,
TLS 1.3 with mutual node certificates), verify them and leave
`agent.transfer.min_free_bytes` free. Peers reach a node at
`agent.advertise` (default derived from `agent.listen`). Concurrency, poll
interval and timeouts come from the cluster transport settings once saved;
per-server transfer caps from agent settings.

## Conflicts and deletions

Multi-writer shares order versions by version vector, not clocks, so clock
skew or a member rejoining after an outage cannot overwrite content it has not
seen. Deletions replicate too. Concurrent edits keep a conflict copy. To restore
an old version or settle a conflict, use `eridian_share_action` (`share-files`).
