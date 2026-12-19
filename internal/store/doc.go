// Package store is the controller's durable state in one local SQLite file
// (<data_dir>/controller/meridian.db, see Path).
//
//   - Migrations: ordered, checksummed, one transaction each. A failed
//     migration rolls back completely and leaves the previous version usable;
//     a database written by a newer build is refused, never downgraded.
//   - Writes: Store.Update runs a function in a single IMMEDIATE transaction on
//     the only writer connection, so read-check-write sequences are atomic.
//     Versioned resources enforce optimistic concurrency with
//     api/v1.CheckRevision and keep their full revision history.
//   - Audit: every resource write appends an api/v1.Event in the same
//     transaction. Event data is redacted (Redact) before it is stored.
//     Sequence numbers never repeat, including after pruning.
//   - Jobs: a durable queue with leases. Jobs enqueued inside a write commit
//     atomically with it; jobs held by a crashed process are recovered on
//     restart (RecoverJobs) or when their lease expires.
//
// One process owns the database at a time (an exclusive lock file next to
// it). Reads use a separate connection pool and see committed snapshots.
//
// New schema changes are appended to the migrations list in migrate.go;
// applied migrations are never edited.
package store
