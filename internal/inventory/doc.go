// Package inventory indexes share roots on a node into a local SQLite index
// (<data_dir>/node/inventory.db, pure-Go modernc.org/sqlite, WAL) and
// produces api/v1.Inventory documents, full and delta.
//
// Reconciliation: Scanner walks directories one at a time, compares each
// listing with the indexed children and commits changes in bounded batches;
// every committed batch with a visible change is one generation, so readers
// always see a consistent snapshot. Unchanged files (size, mtime, and on
// Linux ctime and inode) are never re-read. Memory is bounded by the largest
// single directory, the batch size and one 256 KiB hash buffer.
//
// Platform rules:
//   - paths are canonical '/'-separated share-relative (api/v1.ValidatePath);
//     names no supported OS can store are excluded and reported as issues;
//   - siblings equal under Unicode simple case folding collide on Windows:
//     the indexed one (else the byte-wise smallest) wins, the rest are issues;
//   - symlinks are never followed; targets are recorded share-relative and
//     links escaping the share are issues; other special files are issues;
//   - files younger than Options.Settle, or that change while hashed, or are
//     locked by a writer, keep their previous version until stable; names
//     starting with PartialPrefix are ignored entirely;
//   - renames appear as tombstone + new entry; the hash is reused from the
//     old row by (device, inode, size, mtime) instead of re-reading content;
//   - an unavailable root fails the scan instead of tombstoning the share.
//
// Change events: Linux inotify (per directory) or Windows
// ReadDirectoryChangesW (recursive) turn into directory rescans; overflow or
// watch limits fall back to the periodic full reconcile, which is the source
// of truth. Index.Subscribe delivers a Change per committed generation.
package inventory
