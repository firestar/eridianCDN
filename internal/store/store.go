package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // CGO-free SQLite driver, registers "sqlite"

	apiv1 "meridian/api/v1"
)

// FileName is the controller database file inside <data_dir>/controller.
const FileName = "meridian.db"

// Path returns the controller database path for a data directory. The
// "controller" segment matches roles.ControllerDir.
func Path(dataDir string) string { return filepath.Join(dataDir, "controller", FileName) }

// applicationID marks SQLite files created by Meridian ("MRDN").
const applicationID = 0x4d52444e

// Options tune a Store. The zero value is valid.
type Options struct {
	Logger *slog.Logger
	// Now is the clock for timestamps, leases and retries (default time.Now).
	Now func() time.Time
	// BusyTimeout bounds waits on SQLite locks (default 10s).
	BusyTimeout time.Duration
	// ReadConns is the size of the read pool (default 4).
	ReadConns int
	// BeforeMigrate, when set, runs once pending migrations have been found
	// on a database that already has a schema (from >= 1), after the applied
	// ones were checked and before any is applied — the controller takes its
	// pre-upgrade backup here. An error aborts Open with the schema untouched.
	BeforeMigrate func(ctx context.Context, path string, from, to int) error

	migrations []migration // tests only; nil means the built-in list
}

// Store is an open controller database. It is safe for concurrent use.
type Store struct {
	path    string
	w       *sql.DB // single writer connection
	r       *sql.DB // read-only pool
	lockDB  *sql.DB
	lockTx  *sql.Tx
	now     func() time.Time
	log     *slog.Logger
	version int

	closeOnce sync.Once
	closeErr  error
}

// ErrLocked is returned by Open when another process owns the database.
var ErrLocked = apiv1.NewError(apiv1.CodeUnavailable, "controller database is in use by another process")

// Open opens (creating if needed) the database at path, takes the
// single-owner lock and applies pending migrations.
func Open(ctx context.Context, path string, opts Options) (*Store, error) {
	if path == "" || strings.ContainsAny(path, "?#") {
		return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "invalid database path %q", path)
	}
	s := &Store{path: path, now: opts.Now, log: opts.Logger}
	if s.now == nil {
		s.now = time.Now
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	busy := opts.BusyTimeout
	if busy <= 0 {
		busy = 10 * time.Second
	}
	readConns := opts.ReadConns
	if readConns <= 0 {
		readConns = 4
	}
	ms := opts.migrations
	if ms == nil {
		ms = migrations
	}

	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			s.Close()
		}
	}()

	// Create the file owner-only before SQLite does (it would use 0644).
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "open controller database")
	}
	f.Close()

	bt := "busy_timeout(" + strconv.FormatInt(busy.Milliseconds(), 10) + ")"
	s.w, err = sql.Open("sqlite", dsn(path, "immediate", bt, "journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(1)"))
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "open controller database")
	}
	s.w.SetMaxOpenConns(1)
	s.w.SetMaxIdleConns(1)
	s.w.SetConnMaxLifetime(0)
	s.w.SetConnMaxIdleTime(0)

	var mode string
	if err := s.w.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return nil, apiv1.Wrap(apiv1.CodeFailedPrecondition, err, "controller database is unreadable or not a SQLite file")
	}
	if !strings.EqualFold(mode, "wal") {
		return nil, apiv1.Errorf(apiv1.CodeInternal, "controller database journal mode is %q, want wal", mode)
	}
	if err := s.checkApplication(ctx); err != nil {
		return nil, err
	}
	var before func(from, to int) error
	if opts.BeforeMigrate != nil {
		before = func(from, to int) error { return opts.BeforeMigrate(ctx, path, from, to) }
	}
	if s.version, err = migrate(ctx, s.w, ms, s.now, s.log, before); err != nil {
		return nil, err
	}

	s.r, err = sql.Open("sqlite", dsn(path, "", bt, "foreign_keys(1)", "query_only(1)"))
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "open controller database")
	}
	s.r.SetMaxOpenConns(readConns)
	s.r.SetMaxIdleConns(readConns)
	if err := s.r.PingContext(ctx); err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "open controller database")
	}
	ok = true
	s.log.Info("controller store open", "path", path, "schema_version", s.version)
	return s, nil
}

func dsn(path, txlock string, pragmas ...string) string {
	v := url.Values{}
	for _, p := range pragmas {
		v.Add("_pragma", p)
	}
	if txlock != "" {
		v.Set("_txlock", txlock)
	}
	return path + "?" + v.Encode()
}

// lock takes an exclusive SQLite lock on <path>.lock for the Store's
// lifetime. SQLite's own file locking works across processes and within one
// process on every supported OS, and the OS releases it if the process dies.
func (s *Store) lock(ctx context.Context) error {
	db, tx, err := acquireLock(ctx, s.path)
	if err != nil {
		return err
	}
	s.lockDB, s.lockTx = db, tx
	return nil
}

// AcquireLock takes the single-owner lock of the database at path without
// opening it, for offline tools (restore) that must not run beside a
// controller. It returns ErrLocked while a controller owns the database.
func AcquireLock(ctx context.Context, path string) (release func() error, err error) {
	db, tx, err := acquireLock(ctx, path)
	if err != nil {
		return nil, err
	}
	return func() error { tx.Rollback(); return db.Close() }, nil
}

func acquireLock(ctx context.Context, path string) (*sql.DB, *sql.Tx, error) {
	db, err := sql.Open("sqlite", dsn(path+".lock", "exclusive", "busy_timeout(0)", "journal_mode(DELETE)"))
	if err != nil {
		return nil, nil, apiv1.Wrap(apiv1.CodeInternal, err, "open controller lock")
	}
	db.SetMaxOpenConns(1)
	// Not ctx: database/sql rolls a transaction back when its context ends,
	// which would silently drop the lock.
	tx, err := db.BeginTx(context.Background(), nil)
	if err == nil {
		// Writing makes the exclusive lock real even on an empty file.
		_, err = tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS owner(pid INTEGER); DELETE FROM owner; INSERT INTO owner VALUES(?)", os.Getpid())
		if err != nil {
			tx.Rollback()
		}
	}
	if err != nil {
		db.Close()
		if isBusy(err) {
			return nil, nil, ErrLocked
		}
		return nil, nil, apiv1.Wrap(apiv1.CodeInternal, err, "lock controller database")
	}
	return db, tx, nil
}

func isBusy(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}

// checkApplication refuses SQLite files that belong to something else and
// stamps new files as Meridian's.
func (s *Store) checkApplication(ctx context.Context) error {
	var id int64
	if err := s.w.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return apiv1.Wrap(apiv1.CodeFailedPrecondition, err, "controller database is unreadable")
	}
	if id == applicationID {
		return nil
	}
	if id != 0 {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is not a Meridian controller database (application_id %#x)", s.path, id)
	}
	var tables int
	if err := s.w.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&tables); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "inspect controller database")
	}
	if tables != 0 {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is not a Meridian controller database", s.path)
	}
	if _, err := s.w.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id = %d", applicationID)); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "initialise controller database")
	}
	return nil
}

// SchemaVersion reports the applied migration version.
func (s *Store) SchemaVersion() int { return s.version }

// Close closes the database and releases the owner lock. Closing the last
// connection checkpoints the WAL.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		var errs []error
		if s.r != nil {
			errs = append(errs, s.r.Close())
		}
		if s.w != nil {
			errs = append(errs, s.w.Close())
		}
		if s.lockTx != nil {
			s.lockTx.Rollback()
		}
		if s.lockDB != nil {
			errs = append(errs, s.lockDB.Close())
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// queryer is satisfied by *sql.Tx.
type queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ReadTx is a consistent read snapshot.
type ReadTx struct {
	ctx context.Context
	q   queryer
	s   *Store
}

// Tx is a write transaction. All writes and events in one Tx commit or roll
// back together.
type Tx struct {
	ReadTx
	now time.Time
}

// Now is the transaction's timestamp, shared by every write in it.
func (tx *Tx) Now() time.Time { return tx.now }

// Update runs fn in a write transaction and commits it if fn returns nil.
// Writes are serialized; fn should not block on anything slow.
func (s *Store) Update(ctx context.Context, fn func(tx *Tx) error) (err error) {
	sqlTx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return dbErr(ctx, err, "begin transaction")
	}
	done := false
	defer func() {
		if !done {
			sqlTx.Rollback()
		}
	}()
	tx := &Tx{ReadTx: ReadTx{ctx: ctx, q: sqlTx, s: s}, now: s.now().UTC()}
	if err := fn(tx); err != nil {
		return err
	}
	done = true
	if err := sqlTx.Commit(); err != nil {
		return dbErr(ctx, err, "commit transaction")
	}
	return nil
}

// View runs fn against a read-only snapshot.
func (s *Store) View(ctx context.Context, fn func(tx *ReadTx) error) error {
	sqlTx, err := s.r.BeginTx(ctx, nil)
	if err != nil {
		return dbErr(ctx, err, "begin read")
	}
	defer sqlTx.Rollback()
	return fn(&ReadTx{ctx: ctx, q: sqlTx, s: s})
}

// dbErr turns driver errors into typed API errors without exposing SQL.
func dbErr(ctx context.Context, err error, op string) error {
	if err == nil {
		return nil
	}
	var e *apiv1.Error
	if errors.As(err, &e) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if isBusy(err) {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "controller database busy: "+op)
	}
	return apiv1.Wrap(apiv1.CodeInternal, err, "controller database: "+op)
}

func nanos(t time.Time) int64 { return t.UnixNano() }

func fromNanos(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}
