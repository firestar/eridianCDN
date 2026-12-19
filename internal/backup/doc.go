// Package backup provides consistent controller backups, protected CA key
// recovery, schema upgrade checks and validated restores.
//
// An archive (".mbak") is a gzip-compressed tar whose first member is
// manifest.json (api/v1 BackupManifest), followed by
//
//	controller/meridian.db      VACUUM INTO snapshot (one read transaction)
//	controller/ca/ca.crt        cluster CA certificate
//	controller/ca/ca.key.enc    CA private key sealed with AES-256-GCM under a
//	                            PBKDF2-SHA256 key from the operator passphrase
//
// Every member is listed in the manifest with its size and SHA-256, so
// Verify and Restore validate the whole archive (digests, SQLite integrity,
// schema history against this build, CA pin, key decryption) before
// anything is written. Restore stages into <data_dir>/controller.restore-*,
// moves an existing controller directory aside (never deletes it) and
// writes restore.json, which opens the node rejoin window in
// internal/enroll. PreUpgradeHook writes a keyless "pre_upgrade" archive to
// <data_dir>/controller/backups before schema migrations run.
package backup
