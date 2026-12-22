---
id: workflow-backup-upgrade
title: Back up, upgrade and restore the controller
category: workflow
summary: Take and verify encrypted controller backups, check upgrade compatibility, upgrade, and roll back or recover.
keywords: backup, restore, upgrade, rollback, disaster recovery, mbak, passphrase, ca key, pre_upgrade, migration, upgrade check
related: env.ERIDIAN_BACKUP_PASSPHRASE, data_dir, storage-layout
sources: docs/backup-upgrade-recovery.md, docs/operator-guide.md, internal/backup/keys.go, internal/cli/cli.go
---
Backups and upgrades run on the controller host. There is no MCP tool for them:
give the user these commands.

**The CA key is the cluster identity.** Nodes pin it; without it a
replacement controller has a new CA and every node must enroll again.

```sh
printf '%s\n' 'long backup passphrase' > /root/eridian-backup.pass; chmod 600 /root/eridian-backup.pass
eridian backup create --out /var/backups/eridian-$(date -u +%Y%m%dT%H%M%SZ).mbak \
    --passphrase-file /root/eridian-backup.pass
eridian backup verify --in <file> --passphrase-file /root/eridian-backup.pass
```

- The archive (`.mbak`, mode 0600) holds a consistent database copy, the CA
  certificate, and, encrypted with your passphrase, the CA key and the stored
  credentials. The passphrase needs at least 12 characters; a lost one cannot
  be recovered. `--no-keys` leaves the CA key and stored credentials out. The
  controller may keep running.
- The passphrase can come from `$ERIDIAN_BACKUP_PASSPHRASE`; never put it
  on the command line.
- Not included: `/etc/eridian/eridian.json` (back it up separately), node
  state, logs, the bootstrap token.

**Upgrade:** run `eridian upgrade check` with the new binary (exit 0 =
compatible), upgrade the package (configuration and data are kept), upgrade
nodes after the controller. On first start the controller writes a keyless
`pre_upgrade` archive under `<data_dir>/controller/backups/` (newest 3 kept)
before migrating; if it cannot be written, it does not migrate or start.

**Restore / rollback:** stop the controller, `eridian backup restore --in
<file> --passphrase-file <pass> [--force]`, reinstall the older package if
rolling back. Uninstall keeps configuration and state.
