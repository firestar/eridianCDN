package transfer

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

// PG3 follow-up: a member behind two same-content concurrent versions
// (a receive-only replica while two read_write members made the same
// change) takes the content with both histories, so it ends on the merged
// vector the writers hold instead of the tie-break winner's alone.
func TestDecideTakesSameChangeHistories(t *testing.T) {
	A, B := "node_a", "node_b"
	vv := func(kv ...any) apiv1.VersionVector {
		v := apiv1.VersionVector{}
		for i := 0; i < len(kv); i += 2 {
			v[kv[i].(string)] = uint64(kv[i+1].(int))
		}
		return v
	}
	file := func(node, hash string, mt int64, vec apiv1.VersionVector) version {
		return version{node: node, kind: apiv1.KindFile, hash: hash, mtimeNs: mt, vec: vec}
	}
	l := localVersion{has: true, kind: apiv1.KindFile, hash: "h0", mtimeNs: 1, vec: vv(A, 1)}
	peers := []version{file(A, "h1", 2, vv(A, 2)), file(B, "h1", 3, vv(A, 1, B, 1))}
	for _, recvOnly := range []bool{true, false} {
		d := decide(l, peers, recvOnly)
		if d.act != actFetch || d.want.hash != "h1" {
			t.Fatalf("recvOnly=%v: %+v", recvOnly, d)
		}
		if want := vv(A, 2, B, 1); d.vec.Compare(want) != apiv1.VersionEqual {
			t.Fatalf("recvOnly=%v: adopted %v, want %v", recvOnly, d.vec, want)
		}
	}
	// A different-content candidate's history is not taken.
	d := decide(l, []version{file(A, "h1", 2, vv(A, 2)), file(B, "h2", 3, vv(A, 1, B, 1))}, true)
	if d.want.hash != "h2" || d.vec.Compare(vv(A, 1, B, 1)) != apiv1.VersionEqual {
		t.Fatalf("different content: %+v", d)
	}
	// The members' reports then relate as in sync.
	merged := vv(A, 2, B, 1)
	vs := []apiv1.NodeFileVersion{
		{NodeID: A, FileVersion: apiv1.FileVersion{Path: "n", Kind: apiv1.KindFile, Hash: "h1", Version: merged}},
		{NodeID: B, FileVersion: apiv1.FileVersion{Path: "n", Kind: apiv1.KindFile, Hash: "h1", Version: merged}},
		{NodeID: "node_c", FileVersion: apiv1.FileVersion{Path: "n", Kind: apiv1.KindFile, Hash: "h1",
			Version: inventory.ToWire(decide(l, peers, true).vec, "node_c")}},
	}
	if st, _ := apiv1.RelateVersions(vs); st != apiv1.FileInSync {
		t.Fatalf("state %s", st)
	}
}

// PG3 follow-up (re-check race): a peer inventory that marks a path while
// it is being evaluated or transferred must not be lost when that pass
// finishes; the path stays due for the new versions.
func TestPendingRemarkSurvivesFinish(t *testing.T) {
	ctx := context.Background()
	st, err := openState(filepath.Join(t.TempDir(), StateFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	mark := func() {
		if _, err := st.db.ExecContext(ctx, markPending, "s", "t.txt"); err != nil {
			t.Fatal(err)
		}
	}
	dueRow := func() pendingRow {
		rows, err := st.due(ctx, "s", time.Now(), 10)
		if err != nil || len(rows) != 1 {
			t.Fatalf("due %v %v", rows, err)
		}
		return rows[0]
	}
	count := func() int {
		n, err := st.pendingCount(ctx, "s")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	mark()
	row := dueRow()
	mark() // a poll stored a new peer version meanwhile
	if err := st.done(ctx, row); err != nil {
		t.Fatal(err)
	}
	if count() != 1 {
		t.Fatal("re-marked path dropped by done")
	}
	row = dueRow()
	mark()
	if err := st.retry(ctx, row, 1, time.Now().Add(time.Hour), "failed"); err != nil {
		t.Fatal(err)
	}
	row = dueRow() // still due now, not delayed
	if err := st.done(ctx, row); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatal("finished path kept")
	}
}

// A schema 5 database gains pending.mark, keeping its pending rows.
func TestStateUpgradeToPendingMark(t *testing.T) {
	path := filepath.Join(t.TempDir(), StateFile)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range stateSQL[:5] {
		for _, s := range step {
			if _, err := db.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.Exec(`PRAGMA user_version = 5`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO pending (share_id, path) VALUES ('s', 'a.txt')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := openState(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	rows, err := st.due(context.Background(), "s", time.Now(), 10)
	if err != nil || len(rows) != 1 || rows[0].mark != 0 {
		t.Fatalf("due %v %v", rows, err)
	}
}

// End to end: two read_write members make the same change while
// partitioned; the receive-only replica ends on the vector they merged to,
// so all three report the path in sync.
func TestSameChangeReachesReceiveOnly(t *testing.T) {
	ca := newCA(t)
	share := apiv1.NewID(apiv1.PrefixShare)
	a, b, c := newNode(t, ca, share), newNode(t, ca, share), newNode(t, ca, share)
	a.serve()
	b.serve()
	a.shares.set(nodeShare(share, apiv1.ShareReadWrite, a.root, b.peer(apiv1.ShareReadWrite), c.peer(apiv1.ShareReceiveOnly)))
	b.shares.set(nodeShare(share, apiv1.ShareReadWrite, b.root, a.peer(apiv1.ShareReadWrite), c.peer(apiv1.ShareReceiveOnly)))
	c.shares.set(nodeShare(share, apiv1.ShareReceiveOnly, c.root, a.peer(apiv1.ShareReadWrite), b.peer(apiv1.ShareReadWrite)))
	old := time.Now().Add(-time.Hour)
	setFile(t, a, "notice.txt", "closed", old)
	a.scan()
	ra, rb, rc := start(t, a, share), start(t, b, share), start(t, c, share)
	for _, n := range []*node{b, c} {
		waitFor(t, 10*time.Second, "seed indexed", func() bool { return indexed(n, share, "notice.txt", sha("closed")) })
	}
	ra.stop()
	rb.stop()
	rc.stop()

	setFile(t, a, "notice.txt", "reopened", time.Now())
	setFile(t, b, "notice.txt", "reopened", time.Now().Add(time.Second))
	a.scan()
	b.scan()
	ra, rb, rc = start(t, a, share), start(t, b, share), start(t, c, share)
	waitContent(t, c, "notice.txt", []byte("reopened"))

	ctx := context.Background()
	var last []apiv1.NodeFileVersion
	// 30s, not 10s: the receive-only member may re-evaluate the path
	// (re-marked by the second writer's inventory) before its scanner
	// indexed the file it just fetched; that pass waits out the 10s
	// ReasonLocalChanged retry before merging (seen ~1 in 20 runs).
	waitFor(t, 30*time.Second, "notice.txt in sync on all three", func() bool {
		last = last[:0]
		for _, x := range []struct {
			r *running
			n *node
		}{{ra, a}, {rb, b}, {rc, c}} {
			fvs, err := x.r.r.fileVersions(ctx, x.n.ix, share, x.n.id)
			if err != nil {
				return false
			}
			fv, ok := byPath(fvs)["notice.txt"]
			if !ok {
				return false
			}
			last = append(last, apiv1.NodeFileVersion{NodeID: x.n.id, FileVersion: fv})
		}
		st, _ := apiv1.RelateVersions(last)
		return st == apiv1.FileInSync
	})
	if last[0].Version[a.id] == 0 || last[0].Version[b.id] == 0 {
		t.Fatalf("merged vector missing a writer: %v", last[0].Version)
	}
}
