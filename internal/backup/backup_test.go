package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/enroll"
	"eridian/internal/inventory"
	"eridian/internal/store"
	"eridian/internal/transfer"
)

const pass = "correct horse battery staple"

func TestMain(m *testing.M) {
	keyIterations = apiv1.MinKeyIterations // keep tests fast
	os.Exit(m.Run())
}

var actor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}

type controller struct {
	dataDir string
	st      *store.Store
	ca      *enroll.CA
}

// newController builds controller state like a running controller would:
// database with a resource and a live session, and a cluster CA.
func newController(t *testing.T) *controller {
	t.Helper()
	ctx := context.Background()
	c := &controller{dataDir: t.TempDir()}
	if err := os.MkdirAll(ControllerDir(c.dataDir), 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, store.Path(c.dataDir), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c.st = st
	if err := st.Update(ctx, func(tx *store.Tx) error {
		if _, err := tx.Create(apiv1.ResourceSite, "site_sfo", []byte(`{"name":"sfo"}`), store.Change{Actor: actor}); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO auth_sessions (id, token_hash, user_id, created_at, last_seen_at, expires_at) VALUES ('ses_x', 'h', 'usr_x', 1, 1, ?)`,
			time.Now().Add(time.Hour).UnixNano())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if c.ca, err = enroll.LoadOrCreateCA(filepath.Join(ControllerDir(c.dataDir), caDir), time.Now()); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *controller) backup(t *testing.T, opts CreateOptions) (string, apiv1.BackupManifest) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "b"+Extension)
	opts.DataDir = c.dataDir
	m, err := CreateFile(context.Background(), out, opts)
	if err != nil {
		t.Fatal(err)
	}
	return out, m
}

func wantCode(t *testing.T, err error, code apiv1.Code) {
	t.Helper()
	if apiv1.CodeOf(err) != code {
		t.Fatalf("got %v, want %s", err, code)
	}
}

func clockFrom(t0 time.Time) func() time.Time {
	n := 0
	return func() time.Time { n++; return t0.Add(time.Duration(n) * time.Minute) }
}

// TestControllerReplacement: an online backup of a running controller is
// restored onto a fresh host; state and cluster identity carry over.
func TestControllerReplacement(t *testing.T) {
	ctx := context.Background()
	src := newController(t)

	// Missing passphrase / too short.
	if _, err := CreateFile(ctx, filepath.Join(t.TempDir(), "x.mbak"), CreateOptions{DataDir: src.dataDir}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("no passphrase: %v", err)
	}
	if _, err := CreateFile(ctx, filepath.Join(t.TempDir(), "x.mbak"), CreateOptions{DataDir: src.dataDir, Passphrase: "short"}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("short passphrase: %v", err)
	}

	archive, m := src.backup(t, CreateOptions{Passphrase: pass})
	if m.Kind != apiv1.BackupFull || m.Keys == nil || m.ClusterCA != src.ca.Pin() || len(m.Files) != 3 || m.SchemaVersion != len(store.Migrations()) {
		t.Fatalf("manifest: %+v", m)
	}
	if fi, _ := os.Stat(archive); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("archive mode %v", fi.Mode())
	}
	if _, err := CreateFile(ctx, archive, CreateOptions{DataDir: src.dataDir, Passphrase: pass}); apiv1.CodeOf(err) != apiv1.CodeAlreadyExists {
		t.Fatalf("overwrite: %v", err)
	}
	// The plaintext CA key never appears in the archive.
	raw, _ := os.ReadFile(archive)
	keyPEM, _ := os.ReadFile(filepath.Join(ControllerDir(src.dataDir), caDir, enroll.CAKeyFile))
	if strings.Contains(string(raw), string(keyPEM)) {
		t.Fatal("CA key stored in clear")
	}

	r, err := Verify(ctx, archive, VerifyOptions{})
	if err != nil || !r.OK || r.KeysVerified || !r.KeysIncluded {
		t.Fatalf("verify without passphrase: %+v %v", r, err)
	}
	if r, err := Verify(ctx, archive, VerifyOptions{Passphrase: pass}); err != nil || !r.KeysVerified {
		t.Fatalf("verify with passphrase: %+v %v", r, err)
	}
	r, err = Verify(ctx, archive, VerifyOptions{Passphrase: "wrong passphrase!!"})
	if err == nil || r.OK || !strings.Contains(err.Error(), "CA key") {
		t.Fatalf("wrong passphrase: %+v %v", r, err)
	}

	// Replacement host.
	dst := t.TempDir()
	if _, err := Restore(ctx, archive, RestoreOptions{DataDir: dst}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("restore without passphrase: %v", err)
	}
	if _, err := Restore(ctx, archive, RestoreOptions{DataDir: dst, Passphrase: "wrong passphrase!!"}); err == nil {
		t.Fatal("restore with wrong passphrase")
	}
	if _, err := os.Stat(ControllerDir(dst)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed restore left controller state behind")
	}
	res, err := Restore(ctx, archive, RestoreOptions{DataDir: dst, Passphrase: pass})
	if err != nil {
		t.Fatal(err)
	}
	if res.Record.ReplacedDir != "" || !res.Record.BackupCreatedAt.Equal(m.CreatedAt) {
		t.Fatalf("record: %+v", res.Record)
	}
	ca, err := enroll.LoadCA(filepath.Join(ControllerDir(dst), caDir))
	if err != nil || ca.Pin() != src.ca.Pin() {
		t.Fatalf("restored CA: %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(ControllerDir(dst), caDir, enroll.CAKeyFile)); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("restored key mode %v", fi.Mode())
	}
	rec, err := ReadRestoreRecord(ControllerDir(dst))
	if err != nil || rec == nil {
		t.Fatalf("restore record: %v", err)
	}
	if after, until := RejoinWindow(rec); !after.Equal(m.CreatedAt) || !until.After(time.Now().Add(30*24*time.Hour)) {
		t.Fatalf("rejoin window %v %v", after, until)
	}
	st, err := store.Open(ctx, store.Path(dst), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(ctx, apiv1.ResourceSite, "site_sfo"); err != nil {
		t.Fatalf("restored data: %v", err)
	}
	var live int
	st.View(ctx, func(r *store.ReadTx) error {
		return r.QueryRow(`SELECT count(*) FROM auth_sessions WHERE revoked_at = 0`).Scan(&live)
	})
	if live != 0 {
		t.Fatalf("%d sessions survived the restore", live)
	}

	// Running controller: refused. Existing state without --force: refused.
	if _, err := Restore(ctx, archive, RestoreOptions{DataDir: dst, Passphrase: pass, Force: true}); apiv1.CodeOf(err) != apiv1.CodeUnavailable {
		t.Fatalf("restore while running: %v", err)
	}
	st.Close()
	if _, err := Restore(ctx, archive, RestoreOptions{DataDir: dst, Passphrase: pass}); apiv1.CodeOf(err) != apiv1.CodeAlreadyExists {
		t.Fatalf("restore over state: %v", err)
	}
	res, err = Restore(ctx, archive, RestoreOptions{DataDir: dst, Passphrase: pass, Force: true, Now: clockFrom(time.Now())})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(res.Record.ReplacedDir, store.FileName)); err != nil {
		t.Fatalf("replaced state not kept: %v", err)
	}
	// Staging directories are gone.
	ents, _ := os.ReadDir(dst)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "controller.restore-") {
			t.Fatalf("staging left behind: %s", e.Name())
		}
	}
}

// TestVerifyRejectsDamage: corrupt, truncated and incompatible archives
// fail validation and are never restored.
func TestVerifyRejectsDamage(t *testing.T) {
	ctx := context.Background()
	src := newController(t)
	archive, _ := src.backup(t, CreateOptions{Passphrase: pass})
	raw, _ := os.ReadFile(archive)

	for name, b := range map[string][]byte{
		"truncated": raw[:len(raw)/2],
		"flipped":   append(append(append([]byte{}, raw[:len(raw)/2]...), raw[len(raw)/2]^0xff), raw[len(raw)/2+1:]...),
		"empty":     {},
	} {
		p := filepath.Join(t.TempDir(), name+".mbak")
		os.WriteFile(p, b, 0o600)
		if _, err := Verify(ctx, p, VerifyOptions{}); err == nil {
			t.Errorf("%s archive verified", name)
		}
		dst := t.TempDir()
		if _, err := Restore(ctx, p, RestoreOptions{DataDir: dst, Passphrase: pass}); err == nil {
			t.Errorf("%s archive restored", name)
		}
		if _, err := os.Stat(ControllerDir(dst)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: state written", name)
		}
	}

	// Schema history this build does not recognise (edited migration).
	work := t.TempDir()
	snap := filepath.Join(work, store.FileName)
	if err := src.st.Snapshot(ctx, snap); err != nil {
		t.Fatal(err)
	}
	db, _ := sql.Open("sqlite", snap)
	if _, err := db.Exec(`UPDATE schema_migrations SET checksum = 'edited' WHERE version = 1`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, _ := store.Inspect(ctx, snap)
	m := apiv1.BackupManifest{Schema: apiv1.SchemaBackupManifest, Kind: apiv1.BackupFull, CreatedAt: time.Now().UTC(),
		EridianVersion: "test", SchemaVersion: st.Version, Migrations: st.Applied}
	ms := []member{{name: memberDB, path: snap}}
	f, _ := digest(ms[0])
	m.Files = []apiv1.BackupFile{f}
	bad := filepath.Join(work, "edited.mbak")
	out, _ := os.Create(bad)
	if err := writeArchive(ctx, out, m, ms); err != nil {
		t.Fatal(err)
	}
	out.Close()
	r, err := Verify(ctx, bad, VerifyOptions{})
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	if r.OK || !strings.Contains(err.Error(), "compatibility") {
		t.Fatalf("edited history: %v", err)
	}
	if _, err := Restore(ctx, bad, RestoreOptions{DataDir: t.TempDir()}); err == nil {
		t.Fatal("incompatible archive restored")
	}
}

// dropLastMigration makes the database look one schema version older while
// keeping the last migration's objects, so re-applying it fails: a real
// failed upgrade.
func dropLastMigration(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = (SELECT max(version) FROM schema_migrations)`); err != nil {
		t.Fatal(err)
	}
	// Guarantee the re-run fails even if the migration is idempotent.
	if _, err := db.Exec(`CREATE TRIGGER inject_failure BEFORE INSERT ON schema_migrations BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
}

// TestFailedUpgradeAndRollback: before migrating, the controller writes a
// pre-upgrade archive; the migration fails and leaves the old schema; the
// archive validates and restores in place with the existing CA.
func TestFailedUpgradeAndRollback(t *testing.T) {
	ctx := context.Background()
	c := newController(t)
	c.st.Close()
	path := store.Path(c.dataDir)
	dropLastMigration(t, path)
	latest := len(store.Migrations())

	chk := CheckUpgrade(ctx, c.dataDir, []apiv1.Role{apiv1.RoleController})
	if !chk.Compatible || chk.Controller.SchemaVersion != latest-1 || len(chk.Controller.Pending) != 1 {
		t.Fatalf("upgrade check before: %+v", chk)
	}

	_, err := store.Open(ctx, path, store.Options{BeforeMigrate: PreUpgradeHook(c.dataDir, nil)})
	if err == nil {
		t.Fatal("migration should fail")
	}
	if st, _ := store.Inspect(ctx, path); st.Version != latest-1 {
		t.Fatalf("schema moved to %d after failed migration", st.Version)
	}
	dir := filepath.Join(ControllerDir(c.dataDir), BackupsDir)
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 || !strings.HasPrefix(ents[0].Name(), "pre-upgrade-v") {
		t.Fatalf("pre-upgrade archives: %v", ents)
	}
	pre := filepath.Join(dir, ents[0].Name())
	r, err := Verify(ctx, pre, VerifyOptions{})
	if err != nil || r.Manifest.Kind != apiv1.BackupPreUpgrade || r.Manifest.Keys != nil || r.Manifest.SchemaVersion != latest-1 || len(r.Pending) != 1 {
		t.Fatalf("pre-upgrade archive: %+v %v", r, err)
	}

	// Keyless archives need the same CA in place.
	if _, err := Restore(ctx, pre, RestoreOptions{DataDir: t.TempDir()}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("keyless restore onto a fresh host: %v", err)
	}
	// Roll back in place (what an operator does before reinstalling the
	// previous build); the archives directory is carried over.
	res, err := Restore(ctx, pre, RestoreOptions{DataDir: c.dataDir, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if ca, err := enroll.LoadCA(filepath.Join(ControllerDir(c.dataDir), caDir)); err != nil || ca.Pin() != c.ca.Pin() {
		t.Fatalf("CA after rollback: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ControllerDir(c.dataDir), BackupsDir, ents[0].Name())); err != nil {
		t.Fatalf("pre-upgrade archives not carried over: %v", err)
	}
	if st, _ := store.Inspect(ctx, path); st.Version != latest-1 || !st.Compatible() {
		t.Fatalf("rolled back schema: %+v", st)
	}
	if res.Record.BackupKind != apiv1.BackupPreUpgrade {
		t.Fatalf("record %+v", res.Record)
	}

	// Pruning keeps the newest archives only.
	hook := PreUpgradeHook(c.dataDir, nil)
	for i := 0; i < KeepPreUpgrade+2; i++ {
		if err := hook(ctx, path, latest-1, latest); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if ents, _ := os.ReadDir(filepath.Join(ControllerDir(c.dataDir), BackupsDir)); len(ents) != KeepPreUpgrade {
		t.Fatalf("kept %d archives", len(ents))
	}
}

// TestUpgradeCheck covers fresh, current, running, newer-than-build and
// node index states.
func TestUpgradeCheck(t *testing.T) {
	ctx := context.Background()
	fresh := CheckUpgrade(ctx, t.TempDir(), []apiv1.Role{apiv1.RoleController, apiv1.RoleAgent})
	if !fresh.Compatible || fresh.Controller == nil || fresh.Controller.Present || fresh.Node == nil || fresh.Node.Enrolled {
		t.Fatalf("fresh: %+v", fresh)
	}

	c := newController(t)
	run := CheckUpgrade(ctx, c.dataDir, []apiv1.Role{apiv1.RoleController})
	if !run.Compatible || !run.Controller.InUse || run.Controller.ClusterCA != c.ca.Pin() || len(run.Controller.Pending) != 0 || run.Controller.Integrity != "ok" {
		t.Fatalf("running: %+v", run.Controller)
	}
	c.st.Close()
	if chk := CheckUpgrade(ctx, c.dataDir, nil); chk.Controller == nil || chk.Controller.InUse {
		t.Fatalf("stopped: %+v", chk.Controller)
	}

	// A database written by a newer build.
	db, _ := sql.Open("sqlite", store.Path(c.dataDir))
	db.Exec(`INSERT INTO schema_migrations (version, name, checksum, applied_at) VALUES (999, 'future', 'x', 0)`)
	db.Close()
	newer := CheckUpgrade(ctx, c.dataDir, []apiv1.Role{apiv1.RoleController})
	if newer.Compatible || !strings.Contains(strings.Join(newer.Problems, ";"), "newer than this build") {
		t.Fatalf("newer: %+v", newer)
	}
	if _, err := CreateFile(ctx, filepath.Join(t.TempDir(), "n.mbak"), CreateOptions{DataDir: c.dataDir, Passphrase: pass}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("backup of a newer schema: %v", err)
	}

	// Node index from a newer build: reported with the rebuild hint.
	node := t.TempDir()
	os.MkdirAll(filepath.Join(node, "node"), 0o700)
	idx := filepath.Join(node, "node", inventory.IndexFile)
	db, _ = sql.Open("sqlite", idx)
	db.Exec(`PRAGMA user_version = 99`)
	db.Close()
	chk := CheckUpgrade(ctx, node, []apiv1.Role{apiv1.RoleAgent})
	if chk.Compatible || chk.Node == nil || chk.Node.IndexVersion != 99 || !strings.Contains(chk.Problems[0], "delete") {
		t.Fatalf("node index: %+v", chk)
	}
}

// TestUpgradeCheckTransferState: the agent's replication state is
// reported against this build; an older schema notes the pre-upgrade
// copy, a newer one is a problem naming the copy to restore.
func TestUpgradeCheckTransferState(t *testing.T) {
	ctx := context.Background()
	node := t.TempDir()
	os.MkdirAll(filepath.Join(node, "node"), 0o700)
	st := filepath.Join(node, "node", transfer.StateFile)
	setVersion := func(p string, v int) {
		db, _ := sql.Open("sqlite", p)
		db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, v))
		db.Close()
	}
	setVersion(st, 3)
	chk := CheckUpgrade(ctx, node, []apiv1.Role{apiv1.RoleAgent})
	if !chk.Node.TransferStatePresent || chk.Node.TransferStateVersion != 3 || chk.Node.SupportedTransferStateVersion != transfer.StateVersion ||
		!slices.ContainsFunc(chk.Notes, func(n string) bool { return strings.Contains(n, "transfer.db.pre-upgrade-v3") }) {
		t.Fatalf("older state: %+v %v", chk.Node, chk.Notes)
	}

	setVersion(st, transfer.StateVersion+1)
	chk = CheckUpgrade(ctx, node, []apiv1.Role{apiv1.RoleAgent})
	if chk.Compatible || !slices.ContainsFunc(chk.Problems, func(p string) bool { return strings.Contains(p, "no pre-upgrade copy") }) {
		t.Fatalf("newer state without copy: %+v", chk)
	}
	cp := transfer.PreUpgradeName(st, transfer.StateVersion)
	setVersion(cp, transfer.StateVersion)
	chk = CheckUpgrade(ctx, node, []apiv1.Role{apiv1.RoleAgent})
	if chk.Compatible || len(chk.Node.TransferStateCopies) != 1 ||
		!slices.ContainsFunc(chk.Problems, func(p string) bool { return strings.Contains(p, "copy "+cp+" to "+st) }) {
		t.Fatalf("newer state with copy: %+v", chk)
	}
}
