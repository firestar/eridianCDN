package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func dbPath(t *testing.T) string { return filepath.Join(t.TempDir(), FileName) }

func openT(t *testing.T, path string, opts Options) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, opts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func wantCode(t *testing.T, err error, code apiv1.Code) {
	t.Helper()
	if got := apiv1.CodeOf(err); got != code {
		t.Fatalf("error %v: code %q, want %q", err, got, code)
	}
}

// rawTables lists user tables via a separate connection, bypassing Store.
func rawTables(t *testing.T, path string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		out = append(out, n)
	}
	return out
}

func TestOpenFreshReopenAndPermissions(t *testing.T) {
	path := dbPath(t)
	s := openT(t, path, Options{})
	if s.SchemaVersion() != len(migrations) {
		t.Fatalf("schema version %d, want %d", s.SchemaVersion(), len(migrations))
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("db mode %v, want 0600", fi.Mode().Perm())
		}
	}
	ctx := context.Background()
	err := s.Update(ctx, func(tx *Tx) error {
		_, err := tx.Create(apiv1.ResourceSite, "site_a", []byte(`{"name":"Frankfurt"}`), Change{Actor: userActor})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}

	s2 := openT(t, path, Options{})
	r, err := s2.Get(ctx, apiv1.ResourceSite, "site_a")
	if err != nil {
		t.Fatal(err)
	}
	if string(r.Data) != `{"name":"Frankfurt"}` || r.Revision != 1 {
		t.Fatalf("after restart got %+v", r)
	}
}

func TestSingleOwnerLock(t *testing.T) {
	path := dbPath(t)
	s := openT(t, path, Options{})
	_, err := Open(context.Background(), path, Options{})
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("second open: %v, want ErrLocked", err)
	}
	s.Close()
	s2 := openT(t, path, Options{})
	s2.Close()
}

func TestOpenCanceledContextKeepsLock(t *testing.T) {
	path := dbPath(t)
	ctx, cancel := context.WithCancel(context.Background())
	s, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cancel()
	time.Sleep(20 * time.Millisecond)
	if _, err := Open(context.Background(), path, Options{}); !errors.Is(err, ErrLocked) {
		t.Fatalf("lock dropped with open context: %v", err)
	}
}

func TestRejectForeignFiles(t *testing.T) {
	ctx := context.Background()

	other := dbPath(t)
	db, err := sql.Open("sqlite", other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE photos (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	_, err = Open(ctx, other, Options{})
	wantCode(t, err, apiv1.CodeFailedPrecondition)

	garbage := dbPath(t)
	if err := os.WriteFile(garbage, []byte(strings.Repeat("not a database ", 512)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, garbage, Options{}); err == nil {
		t.Fatal("garbage file opened")
	}

	if _, err := Open(ctx, "", Options{}); err == nil {
		t.Fatal("empty path accepted")
	}
}

var v2ok = migration{2, "labels", `CREATE TABLE labels (name TEXT PRIMARY KEY); INSERT INTO labels VALUES ('x');`}

func TestFailedMigrationRollsBack(t *testing.T) {
	ctx := context.Background()
	path := dbPath(t)
	s := openT(t, path, Options{migrations: migrations[:1]})
	if err := s.Update(ctx, func(tx *Tx) error {
		_, err := tx.Create(apiv1.ResourceSite, "site_a", []byte(`{}`), Change{Actor: userActor})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// v2 creates a table, then fails part-way: nothing of it may remain.
	bad := migration{2, "labels", `CREATE TABLE labels (name TEXT PRIMARY KEY); INSERT INTO missing_table VALUES (1);`}
	_, err := Open(ctx, path, Options{migrations: []migration{migrations[0], bad}})
	if err == nil || !strings.Contains(err.Error(), "migration 2 (labels) failed") {
		t.Fatalf("bad migration: %v", err)
	}
	for _, tbl := range rawTables(t, path) {
		if tbl == "labels" {
			t.Fatal("partial migration left table labels behind")
		}
	}

	// The old build still opens the database at version 1 with data intact.
	s = openT(t, path, Options{migrations: migrations[:1]})
	if s.SchemaVersion() != 1 {
		t.Fatalf("version %d after failed migration, want 1", s.SchemaVersion())
	}
	if _, err := s.Get(ctx, apiv1.ResourceSite, "site_a"); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// A fixed v2 applies cleanly.
	s = openT(t, path, Options{migrations: []migration{migrations[0], v2ok}})
	if s.SchemaVersion() != 2 {
		t.Fatalf("version %d, want 2", s.SchemaVersion())
	}
}

func TestNewerSchemaRefused(t *testing.T) {
	path := dbPath(t)
	s := openT(t, path, Options{migrations: []migration{migrations[0], v2ok}})
	s.Close()
	_, err := Open(context.Background(), path, Options{migrations: migrations[:1]})
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "newer than this build") {
		t.Fatalf("unexpected message: %v", err)
	}
}

func TestEditedMigrationRefused(t *testing.T) {
	path := dbPath(t)
	s := openT(t, path, Options{migrations: []migration{migrations[0], v2ok}})
	s.Close()
	edited := v2ok
	edited.sql += " -- changed"
	_, err := Open(context.Background(), path, Options{migrations: []migration{migrations[0], edited}})
	wantCode(t, err, apiv1.CodeFailedPrecondition)
}

func TestNonContiguousMigrationsRejected(t *testing.T) {
	_, err := Open(context.Background(), dbPath(t), Options{migrations: []migration{{1, "a", "SELECT 1"}, {3, "c", "SELECT 1"}}})
	wantCode(t, err, apiv1.CodeInternal)
}

func TestServiceLifecycle(t *testing.T) {
	path := dbPath(t)
	// Leave a running job behind, as a crashed controller would.
	s := openT(t, path, Options{})
	ctx := context.Background()
	j, err := s.Enqueue(ctx, JobSpec{Type: "node.install"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, "old-process", time.Hour); err != nil {
		t.Fatal(err)
	}
	s.Close()

	svc := NewService(path, nil)
	if svc.Name() != "controller.store" || svc.Store() != nil {
		t.Fatal("service not idle before run")
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- svc.Run(runCtx) }()
	select {
	case <-svc.Ready():
	case err := <-done:
		t.Fatalf("service exited: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("store not ready")
	}
	got, err := svc.Store().Job(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != JobQueued {
		t.Fatalf("job state %s after service start, want queued", got.State)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("service stop: %v", err)
	}
	// Lock released on stop.
	openT(t, path, Options{}).Close()
}
