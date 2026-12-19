package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	apiv1 "meridian/api/v1"
)

// TestSnapshotWhileWriting copies the database while another goroutine
// keeps committing: the copy is a consistent, complete Meridian database.
func TestSnapshotWhileWriting(t *testing.T) {
	ctx := context.Background()
	path := dbPath(t)
	s := openT(t, path, Options{})
	create := func(id string) error {
		return s.Update(ctx, func(tx *Tx) error {
			_, err := tx.Create(apiv1.ResourceSite, id, []byte(`{}`), Change{Actor: userActor})
			return err
		})
	}
	if err := create("site_before"); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := create("site_w" + string(rune('a'+i%26)) + strings.Repeat("x", i/26)); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	dst := filepath.Join(t.TempDir(), "snap.db")
	err := s.Snapshot(ctx, dst)
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dst); err != nil || (fi.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/') {
		t.Fatalf("snapshot file: %v %v", fi, err)
	}
	st, err := Inspect(ctx, dst)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Compatible() || st.Version != len(migrations) || st.Integrity != "ok" || len(st.Pending) != 0 || len(st.Applied) != len(migrations) {
		t.Fatalf("snapshot status: %+v", st)
	}
	c := openT(t, dst, Options{})
	if _, err := c.Get(ctx, apiv1.ResourceSite, "site_before"); err != nil {
		t.Fatal(err)
	}
	// Every resource in the copy has its full revision history (one snapshot).
	err = c.View(ctx, func(r *ReadTx) error {
		res, err := r.List(apiv1.ResourceSite, "", 1000)
		if err != nil {
			return err
		}
		for _, x := range res {
			h, err := r.History(apiv1.ResourceSite, x.ID)
			if err != nil || len(h) != 1 {
				t.Errorf("history of %s: %v %v", x.ID, h, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Never overwrites, never snapshots foreign files.
	if err := SnapshotFile(ctx, path, dst); err == nil {
		t.Fatal("snapshot overwrote an existing file")
	}
	foreign := filepath.Join(t.TempDir(), "x.db")
	os.WriteFile(foreign, []byte("not sqlite at all, just text padding the header....................................................."), 0o600)
	if err := SnapshotFile(ctx, foreign, filepath.Join(t.TempDir(), "y.db")); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("foreign file: %v", err)
	}
	if _, err := Inspect(ctx, filepath.Join(t.TempDir(), "missing.db")); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("missing: %v", err)
	}
}

func TestInspectReportsUpgradeState(t *testing.T) {
	ctx := context.Background()
	path := dbPath(t)
	s := openT(t, path, Options{migrations: migrations[:1]})
	s.Close()

	st, err := inspect(ctx, path, []migration{migrations[0], v2ok})
	if err != nil {
		t.Fatal(err)
	}
	if !st.Compatible() || st.Version != 1 || st.Supported != 2 || len(st.Pending) != 1 || st.Pending[0].Name != "labels" {
		t.Fatalf("pending: %+v", st)
	}
	// Inspect changed nothing.
	if st, _ := inspect(ctx, path, []migration{migrations[0], v2ok}); st.Version != 1 {
		t.Fatal("inspect migrated the database")
	}
	// Newer than the build, and edited history, are problems.
	s = openT(t, path, Options{migrations: []migration{migrations[0], v2ok}})
	s.Close()
	if st, _ := inspect(ctx, path, migrations[:1]); st.Compatible() || !strings.Contains(st.Problems[0], "newer than this build") {
		t.Fatalf("newer: %+v", st)
	}
	edited := v2ok
	edited.sql += " -- edited"
	if st, _ := inspect(ctx, path, []migration{migrations[0], edited}); st.Compatible() || !strings.Contains(st.Problems[0], "does not match") {
		t.Fatalf("edited: %+v", st)
	}
}

// TestBeforeMigrateHook: the hook sees the old version before anything is
// applied, its failure aborts the upgrade, and a failed migration after a
// pre-upgrade snapshot leaves both the database and the snapshot usable.
func TestBeforeMigrateHook(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)

	var calls [][2]int
	snap := filepath.Join(dir, "pre.db")
	hook := func(ctx context.Context, p string, from, to int) error {
		calls = append(calls, [2]int{from, to})
		if p != path {
			t.Errorf("hook path %s", p)
		}
		os.Remove(snap)
		return SnapshotFile(ctx, p, snap)
	}
	// A brand-new database has nothing to protect: no hook.
	s := openT(t, path, Options{migrations: migrations[:1], BeforeMigrate: hook})
	if err := s.Update(ctx, func(tx *Tx) error {
		_, err := tx.Create(apiv1.ResourceSite, "site_a", []byte(`{}`), Change{Actor: userActor})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if len(calls) != 0 {
		t.Fatalf("hook ran on a new database: %v", calls)
	}

	// Hook failure: no migration runs.
	_, err := Open(ctx, path, Options{migrations: []migration{migrations[0], v2ok}, BeforeMigrate: func(context.Context, string, int, int) error {
		return errors.New("disk full")
	}})
	if apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition || !strings.Contains(err.Error(), "pre-upgrade backup failed") {
		t.Fatalf("hook failure: %v", err)
	}
	if st, _ := inspect(ctx, path, migrations[:1]); st.Version != 1 {
		t.Fatalf("version %d after hook failure", st.Version)
	}

	// Failed migration after a successful snapshot.
	bad := migration{2, "labels", `CREATE TABLE labels (name TEXT PRIMARY KEY); INSERT INTO missing_table VALUES (1);`}
	if _, err := Open(ctx, path, Options{migrations: []migration{migrations[0], bad}, BeforeMigrate: hook}); err == nil {
		t.Fatal("bad migration applied")
	}
	if len(calls) != 1 || calls[0] != [2]int{1, 2} {
		t.Fatalf("hook calls %v", calls)
	}
	for _, p := range []string{path, snap} {
		st, err := inspect(ctx, p, migrations[:1])
		if err != nil || st.Version != 1 || !st.Compatible() {
			t.Fatalf("%s after failed migration: %+v %v", p, st, err)
		}
		c := openT(t, p, Options{migrations: migrations[:1]})
		if _, err := c.Get(ctx, apiv1.ResourceSite, "site_a"); err != nil {
			t.Fatalf("%s lost data: %v", p, err)
		}
		c.Close()
	}

	// Fixed migration: hook runs again, then the upgrade applies; up to date
	// afterwards means no further hook calls.
	openT(t, path, Options{migrations: []migration{migrations[0], v2ok}, BeforeMigrate: hook}).Close()
	openT(t, path, Options{migrations: []migration{migrations[0], v2ok}, BeforeMigrate: hook}).Close()
	if len(calls) != 2 {
		t.Fatalf("hook calls %v", calls)
	}
}

func TestAcquireLock(t *testing.T) {
	ctx := context.Background()
	path := dbPath(t)
	s := openT(t, path, Options{})
	if _, err := AcquireLock(ctx, path); !errors.Is(err, ErrLocked) {
		t.Fatalf("lock while open: %v", err)
	}
	s.Close()
	release, err := AcquireLock(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, path, Options{}); !errors.Is(err, ErrLocked) {
		t.Fatalf("open while locked: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	openT(t, path, Options{}).Close()
}
