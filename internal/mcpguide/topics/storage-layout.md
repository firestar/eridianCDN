---
id: storage-layout
title: Where Eridian keeps files
category: architecture
summary: Configuration path, controller and node state under data_dir, share folders, edge cache, and systemd write restrictions.
keywords: data_dir, disk, state, database, eridian.db, inventory.db, routing.db, cache, readwritepaths, systemd, storage, folder
related: data_dir, edge.cache_max_bytes, agent.transfer.min_free_bytes, workflow-backup-upgrade
sources: docs/operator-guide.md, docs/architecture.md, internal/cli/cli.go
---
| What | Where | Notes |
| --- | --- | --- |
| Configuration | `/etc/eridian/eridian.json` (0640 root:eridian); Windows `C:\ProgramData\Eridian\eridian.json` | not in backups; keep a copy |
| Controller state | `<data_dir>/controller` (`eridian.db`, CA, backups) | `data_dir` usually `/var/lib/eridian` |
| Node state | `<data_dir>/node` (identity, `control/` with the last snapshot and controller contact, `inventory.db`, `routing.db`, `shares.json`) | indexes are caches; delete to rescan. Keep `control/`: it lets the node serve after a restart while the controller is down |
| Share content | folders assigned per server in the console, or static `agent.roots` | absolute, outside `data_dir`, non-overlapping |
| Edge proxy cache | `<data_dir>/edge/cache` | bounded by `edge.cache_max_bytes` (default 10 GiB) |

Under systemd the service may write only to `/var/lib/eridian` and
`/srv/eridian`. For share folders elsewhere run `sudo systemctl edit eridian`
and add `[Service]` / `ReadWritePaths=/data/shares`.

Replication leaves `agent.transfer.min_free_bytes` free (default 256 MiB).
Plan disk for the share size plus retained deletions and conflicts.
