# Backup, upgrade and recovery

Tools: `eridian backup create|verify|restore`, `eridian upgrade check`
(package `internal/backup`). Everything is local files; nothing is uploaded.

## What a backup holds

`eridian backup create` writes one archive (`.mbak`, gzip tar, mode 0600):

| Member | Content |
| --- | --- |
| `manifest.json` | `eridian.backup_manifest/v1`: kind, time, build, schema version, migration checksums, cluster CA pin, SHA-256 of every member |
| `controller/<database file>` | consistent copy of the controller database (`VACUUM INTO`, one read transaction; safe while the controller runs) |
| `controller/ca/ca.crt` | cluster CA certificate |
| `controller/ca/ca.key.enc` | cluster CA private key, AES-256-GCM, key from PBKDF2-SHA256 (600k iterations) of your passphrase, bound to the CA pin |
| `controller/secrets.enc` | stored credentials (cloud, SMTP, SSH/WinRM, DNS and origin keys) and their master key, sealed with the same passphrase. Only present when credentials are stored |

**The CA key is the cluster identity.** Nodes pin it. Without it a
replacement controller has a new CA and every node must enroll again. Keep the
passphrase (at least 12 characters) apart from the archive. A lost passphrase
cannot be recovered. `--no-keys` leaves out the CA key and the stored
credentials; restoring such an archive keeps the credentials already on the
host. You can restore such an
archive only onto a controller that still has the same CA, for example an
in-place rollback.

Not in the backup: `/etc/eridian/eridian.json` (back it up separately),
node-local state (identity keys, inventories and share content stay on the
nodes), logs, and the first-boot token.

Password hashes, session-token hashes and invitation-token hashes are in the
database. Stored credentials are never in it and never in plain text in the
archive. Keep the archive private anyway.

## Routine backup

```
# as root or the eridian user; the controller may keep running
printf '%s\n' 'long backup passphrase' > /root/eridian-backup.pass; chmod 600 /root/eridian-backup.pass
eridian backup create --out /var/backups/eridian-$(date -u +%Y%m%dT%H%M%SZ).mbak \
    --passphrase-file /root/eridian-backup.pass
eridian backup verify --in /var/backups/eridian-<time>.mbak --passphrase-file /root/eridian-backup.pass
```

The passphrase can also come from `$ERIDIAN_BACKUP_PASSPHRASE`. Do not put it
on the command line. `create` never overwrites a file. It refuses a database
that fails the integrity check, or one whose schema is newer than the binary.
Schedule it with a systemd timer or cron, and copy the archives off the host.

`verify` unpacks the archive into a temporary directory and checks:

- member digests
- SQLite integrity
- the schema history against the manifest and against this build
- the CA certificate pin
- with the passphrase: that the CA key decrypts and matches the certificate

Without the passphrase the key check reads "not verified". Exit code 0 means
this build can restore the archive.

## Upgrade

1. `eridian upgrade check` (exit 0 = compatible, 1 = not). It reads only.
   It shows:
   - the database schema against the schema this build supports
   - pending migrations
   - integrity
   - whether the controller is running
   - the CA pin
   - the node identity and index versions

   Run it with the **new** binary before you restart onto it.
2. Upgrade the package (`apt install ./eridian_<new>.deb`, `dnf install …`,
   MSI major upgrade). Configuration and data are kept.
3. On first start the controller writes a keyless `pre_upgrade` archive to
   `<data_dir>/controller/backups/pre-upgrade-v<from>-to-v<to>-<time>.mbak`
   and then migrates. It keeps the newest 3. If the archive cannot be written
   (for example the disk is full), the migration does not run and the
   controller does not start.

### Upgrade from 1.1.14 or earlier (contract v47, edge features)

Order: **controller, lookups, edges. Then turn on protection** (signed links, IP and
country rules).

- Nothing changes by the upgrade itself: same answers and headers, caches are kept, and
  the servers do not reload their configuration. Two exceptions. A client that names
  other codings, but not the one the origin compressed a file with, now gets the file
  decoded, and such files have `Vary: Accept-Encoding`. Answers with `Vary: Origin` are
  now cached, because edges never send `Origin` to the origin.
- Old and new servers work together meanwhile: replication, cache sync and cache to
  share included. An old edge ignores the new settings that do not protect.
- An old edge does not serve a protected service, nor the public service above a
  protected folder. If you protect something before the upgrade is complete, these
  servers drop out, and zones use the others.
- An old lookup still sends clients to the right edges, but it shows whether a file of a
  protected share service exists (redirect or 404).
- Going back: an edge taken back to 1.1.14 keeps serving the rest and stops serving what
  is protected, also while the controller is away. A controller cannot go back on the new
  database (schema 14). **The archive from before the upgrade holds the services as they
  were then, without the protection you added since.** Restoring it makes that content
  public. Unpublish those services first, or hold delivery on the edges.

### Failed migration

Each migration runs in its own transaction. A failure leaves the database at
the previous schema version and the controller exits with
`controller database migration N (...) failed; schema left at version N-1`.
The pre-upgrade archive is already on disk. To recover:

1. Reinstall the previous package. It opens the untouched database.
2. Or, if the database itself is suspect, restore the pre-upgrade archive:
   `eridian backup restore --in <data_dir>/controller/backups/pre-upgrade-….mbak --force`
   (no passphrase is needed; the CA in place is reused).

### Rollback after a successful upgrade

Older builds refuse a newer schema:
`schema version N is newer than this build supports`. To roll back:

1. Stop the service.
2. Restore the pre-upgrade archive with `--force`.
3. On hosts with the agent role, roll back the node state too (next section).
4. Install the older package.

Changes made after the upgrade are lost.

### Node rollback (agent replication state)

The controller backup does not cover node-local state. The agent's
replication state, `<data_dir>/node/transfer.db` (peer inventories, pending
work, conflict records, version decisions, catch-up), has its own schema, and
an older release refuses a newer one:
`transfer: state schema 6 is newer than supported 3`.

Before migrating it, the agent writes a consistent copy at the old schema to
`<data_dir>/node/transfer.db.pre-upgrade-v<old>` (mode 0600; one per schema,
replaced by the next upgrade from that schema). If the copy cannot be written,
the agent does not migrate and does not start. `eridian upgrade check` lists
the copies, notes the migration a new build will run, and on a too-new state
names the copy to restore.

To roll a node back (as root, Linux paths; on Windows use
`eridian service stop|start` and `<data_dir>\node`):

```
systemctl stop eridian
cd /var/lib/eridian/node
mkdir -p rolled-back
mv transfer.db transfer.db-wal transfer.db-shm rolled-back/ 2>/dev/null
cp -p transfer.db.pre-upgrade-v3 transfer.db   # v<schema of the older release>
# install the older package (controller hosts: restore the archive first), then
systemctl start eridian
```

`cp -p` keeps the `eridian` owner and mode 0600. 1.0.1 reads schema 3.
Work recorded after the upgrade (new conflict records, decisions) is not in the
copy; conflict copies on disk stay. Peer inventories are fetched again. Delete
`rolled-back/` once the node runs. Rolling forward migrates the restored state
again and writes a fresh copy.

No copy (state upgraded by a build without this step, or deleted): move
`transfer.db*` aside instead. The state is rebuilt from peers, but its
conflict records and decisions are lost.

## Controller replacement (host lost)

1. On the new host install the package, then stop the service
   (`systemctl stop eridian`). Use the same `controller.node_listen` address,
   or point the nodes' `controller_url` / DNS at the new host. Nodes verify
   the CA and the controller's fixed certificate name, not the hostname.
2. `eridian backup verify --in <archive> --passphrase-file <file>`
3. `eridian backup restore --in <archive> --passphrase-file <file> [--force]`
4. `systemctl start eridian`

`restore` refuses to run while a controller holds the database lock.
Without `--force` it also refuses to replace existing state. It validates
everything first, then:

- stages the state into `<data_dir>/controller.restore-*`
- moves any existing `<data_dir>/controller` to `controller.replaced-<time>`
  (never deleted) and carries over pre-upgrade archives
- installs the staged state with the data directory's owner, so files stay
  `eridian`-owned when run as root
- writes `restore.json` (`eridian.restore_record/v1`)
- revokes every sign-in session from the backup, so users sign in again

After a restore:

- **Nodes enrolled before the backup** reconnect unchanged.
- **Nodes that renewed or rotated their certificate after the backup** rejoin
  automatically. The restored database lost that certificate, but it is valid,
  issued by this CA, newer than any certificate on record for the node, and
  the node is approved. The controller adopts it and audits `node.rejoined`.
  This window lasts 31 days after the restore (`restore.json`). By then every
  certificate issued before the restore has expired. An older post-backup
  certificate cannot displace a newer one.
- **Nodes enrolled after the backup** are unknown. Discard their identity and
  enroll them again:
  `eridian enroll --force --token-file <new invitation>`.
  They then wait in held state for approval as usual.
- **Changes after the backup are lost.** This covers approvals, revocations,
  holds, sites and groups. Review the node list. Revoke again any node that
  was revoked after the backup: its old approval came back with the restore.

## Data-preserving uninstall

| Platform | Remove | Data |
| --- | --- | --- |
| Debian/RPM | `apt remove` / `apt purge` / `dnf remove` | `/etc/eridian`, `/var/lib/eridian` and the `eridian` user are **kept** on remove and purge |
| Windows MSI | uninstall | `%ProgramData%\Eridian` (config, identity, indexes, logs) kept unless `REMOVE_DATA=1` |

Reinstalling resumes the same cluster identity, database and node identities.
`eridian upgrade check` confirms that the retained state is usable by the
installed build. To discard everything, take a backup first, then delete the
directories by hand. `scripts/test-packages/container-test.sh` exercises remove,
reinstall, upgrade check, backup, verify and restore (as root) on retained
state.

## Version compatibility

| Item | Rule |
| --- | --- |
| Controller database | Forward-only migrations (`internal/store/migrate.go`), checksummed. A build opens any older schema (pending migrations applied after the pre-upgrade backup), refuses a newer one, and refuses edited history. Downgrade = restore a backup taken at the older schema |
| Backup archive | `eridian.backup_manifest/v1`. Restorable by a build whose schema is ≥ the archive's with identical checksums for the shared migrations; newer migrations are applied on first start. A `v2` manifest is refused by v1 readers (`unsupported_schema`) |
| Wire API | `api/v1`, additive only: mixed controller/node versions within v1 interoperate. Upgrade the controller first, then nodes |
| Node identity | `<data_dir>/node/identity` format is stable across v1 builds |
| Node inventory index | SQLite `user_version` (currently 1). It is a cache: a newer index is reported by `upgrade check`; delete `inventory.db` to rebuild by rescanning |

Current controller schema history (`eridian upgrade check --json` lists the
exact checksums):

| Version | Name | Added by |
| --- | --- | --- |
| 1 | initial (resources, revisions, events, jobs) | store |
| 2 | auth (bootstrap, credentials, sessions) | first boot |
| 3 | enroll (invitations, keys, certificates) | node enrollment |
| 4 | control (per-node snapshot and health) | cluster state |
| 5 | tenancy (customer usage and quotas) | customers |
| 6 | team (invitations, MFA) | team access |
| 7 | ops (alerts, automation, notifications) | operations |
| 8 | ops_peer_actions (approvals name the other server of a link) | operations |
| 9 | control_peer_sets (peer sets for large fleets) | cluster state |
| 10 | api_credentials | API credentials |
| 11 | mcp_oauth (remote MCP clients, grants and signing keys) | remote MCP |
| 12 | control_origin_imports (pending origin credential imports) | origin credentials |
| 13 | dns_managed_records (DNS records Eridian manages for zones) | managed zone DNS |
| 14 | control_node_edge (edge feature reports per server) | edge features |
| 15 | dns_hosted (hosted domains: records, history, content, checks) | DNS editor and nameservers |
| 16 | dns_nameserver_names (numbers and provider records of automatic nameserver names) | automatic nameserver names |
| 17 | dns_nameserver_adopted (records at nameserver names that were there before and stay) | automatic nameserver names |
| 18 | dns_nameserver_pending (nameserver records being written at DNS providers) | automatic nameserver names |

A feature that needs new tables adds the next version. The list in the code is
`migrations` in `internal/store/migrate.go`; `eridian upgrade check` shows the
version a build supports.
