package transfer

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestStatePreUpgradeCopy: migrating an existing schema 3 database first
// writes transfer.db.pre-upgrade-v3, a complete copy at schema 3 holding
// the old rows, that the older release opens as is (node rollback). A
// fresh database writes no copy; a copy that cannot be written leaves the
// state at the old schema.
func TestStatePreUpgradeCopy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, StateFile)
	db, err := sql.Open("sqlite", path+"?_journal_mode=WAL")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range stateSQL[:3] {
		for _, s := range step {
			if _, err := db.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.Exec(`PRAGMA user_version = 3`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO conflicts (share_id, id, path, copy_path, copy_hash, copy_size, winner_hash, detected_ns)
		VALUES ('s', 'c1', 'a.txt', 'a.conflict.txt', 'h', 1, 'w', 1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err := openState(path)
	if err != nil {
		t.Fatal(err)
	}
	st.close()
	cp := PreUpgradeName(path, 3)
	if filepath.Base(cp) != "transfer.db.pre-upgrade-v3" {
		t.Fatalf("copy name %s", cp)
	}
	fi, err := os.Stat(cp)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("copy mode %v", fi.Mode().Perm())
	}
	if _, err := os.Stat(cp + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temporary copy left: %v", err)
	}
	old, err := sql.Open("sqlite", cp)
	if err != nil {
		t.Fatal(err)
	}
	var v, n int
	old.QueryRow(`PRAGMA user_version`).Scan(&v)
	old.QueryRow(`SELECT count(*) FROM conflicts WHERE id = 'c1'`).Scan(&n)
	var cols int
	old.QueryRow(`SELECT count(*) FROM pragma_table_info('pending') WHERE name = 'mark'`).Scan(&cols)
	old.Close()
	if v != 3 || n != 1 || cols != 0 {
		t.Fatalf("copy schema %d conflicts %d mark columns %d, want 3 1 0", v, n, cols)
	}
	// Already current: no new copy.
	os.Remove(cp)
	if st, err = openState(path); err != nil {
		t.Fatal(err)
	}
	st.close()
	if _, err := os.Stat(cp); !os.IsNotExist(err) {
		t.Fatalf("copy written for a current database: %v", err)
	}

	// Fresh database: nothing to keep.
	fresh := filepath.Join(t.TempDir(), StateFile)
	if st, err = openState(fresh); err != nil {
		t.Fatal(err)
	}
	st.close()
	if m, _ := filepath.Glob(fresh + ".pre-upgrade-*"); len(m) != 0 {
		t.Fatalf("copy written for a fresh database: %v", m)
	}

	// Copy cannot be written (a directory squats its name): the open
	// fails and the schema stays at 3.
	dir2 := t.TempDir()
	p2 := filepath.Join(dir2, StateFile)
	db, _ = sql.Open("sqlite", p2)
	for _, s := range stateSQL[0] {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	db.Exec(`PRAGMA user_version = 1`)
	db.Close()
	if err := os.Mkdir(PreUpgradeName(p2, 1), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := openState(p2); err == nil || !strings.Contains(err.Error(), "pre-upgrade copy") {
		t.Fatalf("open with unwritable copy: %v", err)
	}
	db, _ = sql.Open("sqlite", p2)
	db.QueryRow(`PRAGMA user_version`).Scan(&v)
	db.Close()
	if v != 1 {
		t.Fatalf("schema %d after failed copy, want 1", v)
	}
}
