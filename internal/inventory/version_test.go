package inventory

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

const peerNode = "node_08000000000000000000000008"

func (f *fixture) row(rel string) Row {
	f.t.Helper()
	r, ok, err := f.ix.Get(f.ctx, testShare, rel)
	if err != nil || !ok {
		f.t.Fatalf("%s: %v %v", rel, ok, err)
	}
	return r
}

func TestVersionVectors(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "one")
	f.scan()
	v1 := f.row("a.txt").Version
	if len(v1) != 1 || v1[SelfKey] < uint64(time.Now().Unix())-5 {
		t.Fatalf("first version %v", v1)
	}
	// Metadata only (mtime): same version.
	later := time.Now().Add(-time.Minute)
	os.Chtimes(filepath.Join(f.root, "a.txt"), later, later)
	f.scan()
	if v := f.row("a.txt").Version; v.Compare(v1) != apiv1.VersionEqual {
		t.Fatalf("touch bumped %v -> %v", v1, v)
	}
	// A content edit descends from the previous version.
	f.write("a.txt", "two")
	f.scan()
	v2 := f.row("a.txt").Version
	if v2.Compare(v1) != apiv1.VersionAfter {
		t.Fatalf("edit %v does not descend from %v", v2, v1)
	}
	// Exports use the node ID, never SelfKey.
	inv := f.inv(0)
	if e := entries(inv)["a.txt"]; e.Version[testNode] != v2[SelfKey] || len(e.Version) != 1 {
		t.Fatalf("exported version %v", e.Version)
	}

	// A peer version announced before it lands is adopted, our own key
	// mapped back to SelfKey.
	peer := apiv1.VersionVector{peerNode: 7, testNode: v2[SelfKey]}
	if err := f.ix.Expect(f.ctx, testShare, "a.txt", Content{Kind: apiv1.KindFile, Hash: hashOf("three")}, peer, testNode); err != nil {
		t.Fatal(err)
	}
	f.write("a.txt", "three")
	f.scan()
	if v := f.row("a.txt").Version; v[peerNode] != 7 || v[SelfKey] != v2[SelfKey] || len(v) != 2 {
		t.Fatalf("adopted %v", v)
	}
	// An announcement the commit does not match is dropped: the change
	// counts as a local edit of the version on disk.
	if err := f.ix.Expect(f.ctx, testShare, "a.txt", Content{Kind: apiv1.KindFile, Hash: hashOf("four")}, apiv1.VersionVector{peerNode: 9}, testNode); err != nil {
		t.Fatal(err)
	}
	f.write("a.txt", "edited instead")
	f.scan()
	v3 := f.row("a.txt").Version
	if v3[peerNode] != 7 || v3[SelfKey] <= v2[SelfKey] {
		t.Fatalf("mismatched announcement adopted: %v", v3)
	}

	// SetVersion records merged knowledge without a new generation.
	gen := f.inv(0).Generation
	merged := ToWire(v3, testNode).Merge(apiv1.VersionVector{peerNode: 8})
	if ok, err := f.ix.SetVersion(f.ctx, testShare, "a.txt", Content{Kind: apiv1.KindFile, Hash: hashOf("edited instead")}, merged, testNode); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, _ := f.ix.SetVersion(f.ctx, testShare, "a.txt", Content{Kind: apiv1.KindFile, Hash: hashOf("other")}, merged, testNode); ok {
		t.Fatal("SetVersion applied to other content")
	}
	if v := f.row("a.txt").Version; v[peerNode] != 8 || f.inv(0).Generation != gen {
		t.Fatalf("merge %v (generation %d -> %d)", v, gen, f.inv(0).Generation)
	}

	// Deletion: the tombstone descends from the deleted version and is in
	// deltas and in full inventories that ask for tombstones.
	os.Remove(filepath.Join(f.root, "a.txt"))
	f.scan()
	tomb := f.row("a.txt")
	if !tomb.Deleted || tomb.Version.Compare(f.rowVersionBefore(v3, 8)) != apiv1.VersionAfter {
		t.Fatalf("tombstone %+v", tomb)
	}
	if _, ok := entries(f.inv(0))["a.txt"]; ok {
		t.Fatal("tombstone in plain full inventory")
	}
	if e := entries(f.inv(gen))["a.txt"]; !e.Deleted || e.Version[testNode] != tomb.Version[SelfKey] {
		t.Fatalf("delta tombstone %+v", e)
	}
	var buf bytesBuffer
	if err := f.ix.WriteInventoryWith(f.ctx, &buf, testNode, testShare, 0, true); err != nil {
		t.Fatal(err)
	}
	var full apiv1.Inventory
	if err := apiv1.Decode(buf.b, apiv1.SchemaInventory, &full); err != nil || !full.Tombstones {
		t.Fatalf("full with tombstones: %v %+v", err, full)
	}
	if e := entries(&full)["a.txt"]; !e.Deleted || e.Version == nil {
		t.Fatalf("full tombstone %+v", e)
	}
	// An announced peer deletion is adopted by the tombstone.
	f.write("b.txt", "b")
	f.scan()
	pdel := apiv1.VersionVector{peerNode: 3}.Merge(ToWire(f.row("b.txt").Version, testNode))
	pdel[peerNode] = 4
	f.ix.Expect(f.ctx, testShare, "b.txt", Content{Deleted: true}, pdel, testNode)
	os.Remove(filepath.Join(f.root, "b.txt"))
	f.scan()
	if v := f.row("b.txt").Version; v.Compare(FromWire(pdel, testNode)) != apiv1.VersionEqual {
		t.Fatalf("peer deletion not adopted: %v", v)
	}
}

// rowVersionBefore returns v with peerNode set (the merge above).
func (f *fixture) rowVersionBefore(v apiv1.VersionVector, peer uint64) apiv1.VersionVector {
	out := v.Merge(nil)
	out[peerNode] = peer
	return out
}

type bytesBuffer struct{ b []byte }

func (w *bytesBuffer) Write(p []byte) (int, error) { w.b = append(w.b, p...); return len(p), nil }

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// An index from before version vectors (schema 1) is upgraded in place:
// every entry gets a first own version.
func TestIndexUpgradeFromSchema1(t *testing.T) {
	f := newFixture(t)
	f.write("old.txt", "old")
	f.scan()
	f.ix.Close()
	db, err := sql.Open("sqlite", filepath.Join(f.dir, IndexFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`ALTER TABLE entries DROP COLUMN version`, `DROP TABLE expect`, `PRAGMA user_version = 1`} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(s, err)
		}
	}
	db.Close()
	f.open()
	if v := f.row("old.txt").Version; v.String() != ".:1" {
		t.Fatalf("upgraded version %v", v)
	}
	f.write("old.txt", "new")
	f.scan()
	if v := f.row("old.txt").Version; v[SelfKey] <= 1 {
		t.Fatalf("edit after upgrade %v", v)
	}
}
