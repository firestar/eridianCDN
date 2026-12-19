package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"

	apiv1 "meridian/api/v1"
)

// Migrations lists the schema migrations built into this binary, oldest
// first. Its length is the schema version this build supports.
func Migrations() []apiv1.SchemaMigration { return infos(migrations) }

func infos(ms []migration) []apiv1.SchemaMigration {
	out := make([]apiv1.SchemaMigration, len(ms))
	for i, m := range ms {
		out[i] = apiv1.SchemaMigration{Version: m.version, Name: m.name, Checksum: m.checksum()}
	}
	return out
}

// SchemaStatus is what Inspect found in a controller database file.
type SchemaStatus struct {
	Version   int                     // highest applied migration
	Supported int                     // migrations built into this binary
	Applied   []apiv1.SchemaMigration // as recorded in the database
	Pending   []apiv1.SchemaMigration // would run on the next Open
	Integrity string                  // "ok" or SQLite's first complaint
	// Problems are reasons this build cannot open the database (newer
	// schema, edited or missing migrations, corruption).
	Problems []string
}

// Compatible reports whether Open would succeed (possibly after applying
// Pending migrations).
func (s SchemaStatus) Compatible() bool { return len(s.Problems) == 0 }

// Inspect reads a controller database's schema history and integrity
// without migrating, locking or otherwise changing it. It works while a
// controller has the database open.
func Inspect(ctx context.Context, path string) (SchemaStatus, error) {
	return inspect(ctx, path, migrations)
}

func inspect(ctx context.Context, path string, ms []migration) (SchemaStatus, error) {
	st := SchemaStatus{Supported: len(ms)}
	db, err := openExisting(ctx, path, "query_only(1)")
	if err != nil {
		return st, err
	}
	defer db.Close()

	var n int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'schema_migrations'").Scan(&n); err != nil {
		return st, dbErr(ctx, err, "inspect controller database")
	}
	if n == 1 {
		rows, err := db.QueryContext(ctx, "SELECT version, name, checksum FROM schema_migrations ORDER BY version")
		if err != nil {
			return st, dbErr(ctx, err, "read schema_migrations")
		}
		for rows.Next() {
			var m apiv1.SchemaMigration
			if err := rows.Scan(&m.Version, &m.Name, &m.Checksum); err != nil {
				rows.Close()
				return st, dbErr(ctx, err, "read schema_migrations")
			}
			st.Applied = append(st.Applied, m)
			st.Version = max(st.Version, m.Version)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return st, dbErr(ctx, err, "read schema_migrations")
		}
	}
	built := infos(ms)
	if st.Version > len(ms) {
		st.Problems = append(st.Problems, fmt.Sprintf("schema version %d is newer than this build supports (%d); run a newer meridian or restore an older backup", st.Version, len(ms)))
	}
	byVersion := map[int]apiv1.SchemaMigration{}
	for _, m := range st.Applied {
		byVersion[m.Version] = m
	}
	for v := 1; v <= min(st.Version, len(ms)); v++ {
		m, ok := byVersion[v]
		switch {
		case !ok:
			st.Problems = append(st.Problems, "migration "+strconv.Itoa(v)+" is missing")
		case m.Checksum != built[v-1].Checksum:
			st.Problems = append(st.Problems, fmt.Sprintf("migration %d (%s) does not match this build", v, built[v-1].Name))
		}
	}
	if st.Version < len(ms) {
		st.Pending = built[st.Version:]
	}

	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&st.Integrity); err != nil {
		return st, dbErr(ctx, err, "check controller database integrity")
	}
	if st.Integrity != "ok" {
		st.Problems = append(st.Problems, "integrity check failed: "+st.Integrity)
	}
	return st, nil
}

// openExisting opens an existing Meridian database file on one connection
// and checks its application ID. It never creates the file.
func openExisting(ctx context.Context, path string, pragmas ...string) (*sql.DB, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, apiv1.Errorf(apiv1.CodeNotFound, "no controller database at %s", path)
	}
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "stat controller database")
	}
	if !fi.Mode().IsRegular() {
		return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is not a regular file", path)
	}
	db, err := sql.Open("sqlite", dsn(path, "", append([]string{"busy_timeout(10000)"}, pragmas...)...))
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "open controller database")
	}
	db.SetMaxOpenConns(1)
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		db.Close()
		return nil, apiv1.Wrap(apiv1.CodeFailedPrecondition, err, "controller database is unreadable or not a SQLite file")
	}
	if id != applicationID {
		db.Close()
		return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is not a Meridian controller database", path)
	}
	return db, nil
}

// SnapshotFile writes a transactionally consistent copy of the database at
// src to dst (created 0600; must not exist) with VACUUM INTO. It reads one
// snapshot, so it is safe while a controller is writing, and the copy has
// no WAL to go with it.
func SnapshotFile(ctx context.Context, src, dst string) (err error) {
	db, err := openExisting(ctx, src)
	if err != nil {
		return err
	}
	defer db.Close()
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "create database snapshot")
	}
	f.Close()
	defer func() {
		if err != nil {
			os.Remove(dst)
		}
	}()
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", dst); err != nil {
		return dbErr(ctx, err, "snapshot controller database")
	}
	f, err = os.OpenFile(dst, os.O_RDWR, 0)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "sync database snapshot")
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "sync database snapshot")
	}
	return nil
}

// Snapshot writes a consistent copy of the open database to dst; see
// SnapshotFile.
func (s *Store) Snapshot(ctx context.Context, dst string) error {
	return SnapshotFile(ctx, s.path, dst)
}
