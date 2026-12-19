package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/inventory"
)

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ---- pure version choice ----

func TestDecide(t *testing.T) {
	A, B, C := "node_a", "node_b", "node_c"
	vv := func(kv ...any) apiv1.VersionVector {
		v := apiv1.VersionVector{}
		for i := 0; i < len(kv); i += 2 {
			v[kv[i].(string)] = uint64(kv[i+1].(int))
		}
		return v
	}
	self := inventory.SelfKey
	file := func(node, hash string, mt int64, vec apiv1.VersionVector) version {
		return version{node: node, kind: apiv1.KindFile, hash: hash, mtimeNs: mt, vec: vec}
	}
	tomb := func(node string, vec apiv1.VersionVector) version {
		return version{node: node, kind: apiv1.KindFile, deleted: true, vec: vec}
	}
	local := func(hash string, mt int64, vec apiv1.VersionVector) localVersion {
		return localVersion{has: true, kind: apiv1.KindFile, hash: hash, mtimeNs: mt, vec: vec}
	}
	cases := []struct {
		name     string
		l        localVersion
		peers    []version
		recvOnly bool
		act      actKind
		want     string // winning hash ("" = none)
		conflict bool
	}{
		{"missing locally", localVersion{vec: vv()}, []version{file(A, "h1", 1, vv(A, 1))}, false, actFetch, "h1", false},
		{"peer descends", local("h1", 5, vv(A, 1)), []version{file(A, "h2", 1, vv(A, 2))}, false, actFetch, "h2", false},
		// Clock skew: the peer's mtime is far ahead but its version is an
		// ancestor of the local edit.
		{"skewed ancestor", local("h2", 1, vv(A, 1, self, 1)), []version{file(A, "h1", 1<<60, vv(A, 1))}, false, actNone, "", false},
		{"same history", local("h1", 1, vv(A, 1)), []version{file(A, "h1", 1, vv(A, 1))}, false, actNone, "", false},
		{"same content merges", local("h1", 1, vv(self, 3)), []version{file(A, "h1", 9, vv(A, 1))}, false, actMerge, "", false},
		{"concurrent, peer wins", local("h1", 1, vv(A, 1, self, 1)), []version{file(B, "h2", 2, vv(A, 1, B, 1))}, false, actFetch, "h2", true},
		{"concurrent, local wins", local("h1", 3, vv(A, 1, self, 1)), []version{file(B, "h2", 2, vv(A, 1, B, 1))}, false, actNone, "", false},
		{"equal vectors, other content", local("h1", 1, vv(A, 1)), []version{file(B, "h9", 2, vv(A, 1))}, false, actFetch, "h9", true},
		{"peer deletion descends", local("h1", 1, vv(A, 1)), []version{tomb(A, vv(A, 2))}, false, actDelete, "", false},
		{"edit beats concurrent deletion", local("h1", 1, vv(A, 1, self, 1)), []version{tomb(B, vv(A, 1, B, 1))}, false, actNone, "", false},
		{"deleted here, peer edited concurrently", localVersion{has: true, deleted: true, kind: apiv1.KindFile, vec: vv(A, 1, self, 1)},
			[]version{file(B, "h2", 1, vv(A, 1, B, 1))}, false, actFetch, "h2", false},
		{"deleted here, peer still has ancestor", localVersion{has: true, deleted: true, kind: apiv1.KindFile, vec: vv(A, 1, self, 1)},
			[]version{file(A, "h1", 1, vv(A, 1))}, false, actNone, "", false},
		{"eviction tombstone (equal history) is not a deletion", local("h1", 1, vv(A, 1)), []version{tomb(B, vv(A, 1))}, false, actNone, "", false},
		{"two concurrent peers: deterministic winner", localVersion{vec: vv()},
			[]version{file(B, "hb", 5, vv(B, 1)), file(C, "hc", 7, vv(C, 1))}, false, actFetch, "hc", false},
		{"dominated peer ignored", local("h1", 1, vv(A, 1)),
			[]version{file(B, "h2", 9, vv(A, 1)), file(C, "h3", 1, vv(A, 2))}, false, actFetch, "h3", false},
		// Receive-only: local edits do not count; ancestors are not taken.
		{"receive-only reverts local edit", local("hx", 9, vv(A, 1, self, 4)), []version{file(A, "h1", 1, vv(A, 1))}, true, actFetch, "h1", false},
		{"receive-only keeps newer than peers", local("h2", 1, vv(A, 2)), []version{file(B, "h1", 9, vv(A, 1))}, true, actNone, "", false},
		// Review fix: an eviction tombstone on a sender carries the holder's
		// vector; receive-only members must not mirror it as a deletion.
		{"receive-only ignores eviction tombstone", local("h1", 1, vv(A, 1)), []version{tomb(B, vv(A, 1))}, true, actNone, "", false},
		{"receive-only still applies real deletion", local("h1", 1, vv(A, 1)), []version{tomb(B, vv(A, 1, B, 1))}, true, actDelete, "", false},
		{"receive-only reverts own re-creation of deleted file", local("hx", 1, vv(A, 2, self, 5)), []version{tomb(A, vv(A, 2))}, true, actDelete, "", false},
	}
	for _, c := range cases {
		d := decide(c.l, c.peers, c.recvOnly)
		if d.act != c.act || (c.want != "" && d.want.hash != c.want) || d.conflict != c.conflict {
			t.Errorf("%s: got act %d want %q conflict %v; expected act %d want %q conflict %v", c.name, d.act, d.want.hash, d.conflict, c.act, c.want, c.conflict)
		}
	}
}

func TestConflictName(t *testing.T) {
	mt := time.Date(2026, 12, 18, 10, 30, 5, 0, time.UTC).UnixNano()
	h := "sha256:" + strings.Repeat("ab", 32)
	for in, want := range map[string]string{
		"docs/index.json": "docs/index.conflict-20261218-103005-abababab.json",
		"README":          "README.conflict-20261218-103005-abababab",
		".bashrc":         ".bashrc.conflict-20261218-103005-abababab",
	} {
		if got := conflictName(in, mt, h); got != want || apiv1.ValidatePath(got) != nil {
			t.Errorf("%s: %s", in, got)
		}
	}
	long := strings.Repeat("é", 200) + ".txt"
	if got := conflictName(long, mt, h); len(got) > 255 || apiv1.ValidatePath(got) != nil {
		t.Errorf("long name: %d bytes, %v", len(got), apiv1.ValidatePath(got))
	}
}

// ---- end to end ----

// rwPair builds two read_write members a and b serving each other.
func rwPair(t *testing.T) (string, *node, *node) {
	t.Helper()
	ca := newCA(t)
	share := apiv1.NewID(apiv1.PrefixShare)
	a, b := newNode(t, ca, share), newNode(t, ca, share)
	a.serve()
	b.serve()
	a.shares.set(nodeShare(share, apiv1.ShareReadWrite, a.root, b.peer(apiv1.ShareReadWrite)))
	b.shares.set(nodeShare(share, apiv1.ShareReadWrite, b.root, a.peer(apiv1.ShareReadWrite)))
	return share, a, b
}

type running struct {
	r    *Replicator
	snap *fakeSnap
	stop func()
}

// start runs n's replicator for its membership of share, with a scanner
// indexing n's folder continuously (like the inventory service).
func start(t *testing.T, n *node, share string) *running {
	t.Helper()
	sh, _, _ := n.shares.Share(share)
	snap := &fakeSnap{s: apiv1.ClusterSnapshot{Schema: apiv1.SchemaClusterSnapshot, NodeID: n.id, Revision: 1,
		Node: apiv1.NodeIdentity{ID: n.id, Membership: apiv1.MembershipApproved}, Shares: []apiv1.NodeShare{sh}}}
	r := &Replicator{Creds: n.creds, Snapshots: snap, Shares: n.shares, Inventory: staticIndex{n.ix},
		StatePath: filepath.Join(n.root, "..", StateFile), PollInterval: 50 * time.Millisecond, MinFree: 1,
		MaintainInterval: 20 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 2)
	go func() { done <- r.Run(ctx) }()
	go func() {
		tk := time.NewTicker(50 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				done <- nil
				return
			case <-tk.C:
				n.sc.Scan(ctx)
			}
		}
	}()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		for i := 0; i < 2; i++ {
			if err := <-done; err != nil {
				t.Errorf("replicator: %v", err)
			}
		}
	}
	t.Cleanup(stop)
	<-r.Ready()
	return &running{r: r, snap: snap, stop: stop}
}

func (x *running) act(share string, as ...apiv1.ShareAction) {
	x.update(func(sh *apiv1.NodeShare) { sh.Actions = as })
}

// update replaces the snapshot's membership (copy on write: the
// replicator reads the previous snapshot concurrently).
func (x *running) update(f func(*apiv1.NodeShare)) {
	x.snap.mu.Lock()
	x.snap.s.Revision++
	sh := x.snap.s.Shares[0]
	f(&sh)
	x.snap.s.Shares = []apiv1.NodeShare{sh}
	x.snap.mu.Unlock()
	x.r.Kick()
}

func (x *running) result(t *testing.T, share, id string) apiv1.ShareActionResult {
	t.Helper()
	var res apiv1.ShareActionResult
	waitFor(t, 10*time.Second, "action "+id, func() bool {
		r, ok, err := x.r.st.actionResult(context.Background(), share, id)
		res = r
		return err == nil && ok
	})
	return res
}

func setFile(t *testing.T, n *node, rel, data string, mt time.Time) {
	t.Helper()
	n.write(rel, []byte(data))
	if err := os.Chtimes(filepath.Join(n.root, rel), mt, mt); err != nil {
		t.Fatal(err)
	}
}

func indexed(n *node, share, rel, hash string) bool {
	row, ok, err := n.ix.Get(context.Background(), share, rel)
	return err == nil && ok && !row.Deleted && row.Hash == hash
}

// Members edit the same file while partitioned (offline), one with a
// clock an hour ahead. On rejoin neither edit is lost: the later mtime
// keeps the name on both, the other edit survives as the same conflict
// copy on both; resolving keeps the copy everywhere.
func TestOfflineConcurrentEditsKeepBoth(t *testing.T) {
	share, a, b := rwPair(t)
	setFile(t, a, "doc.txt", "v1", time.Now().Add(-time.Hour))
	a.scan()
	b.scan()
	ra, rb := start(t, a, share), start(t, b, share)
	waitContent(t, b, "doc.txt", []byte("v1"))
	waitFor(t, 10*time.Second, "b indexed v1", func() bool { return indexed(b, share, "doc.txt", sha("v1")) })
	ra.stop()
	rb.stop()

	// Partitioned: both edit.
	skewed := time.Now().Add(time.Hour)
	setFile(t, a, "doc.txt", "edit from a", skewed)
	setFile(t, b, "doc.txt", "edit from b", time.Now())
	a.scan()
	b.scan()

	ra, rb = start(t, a, share), start(t, b, share)
	cp := conflictName("doc.txt", mustRow(t, b, share, "doc.txt").MtimeNs, sha("edit from b"))
	for _, n := range []*node{a, b} {
		waitContent(t, n, "doc.txt", []byte("edit from a"))
		waitContent(t, n, cp, []byte("edit from b"))
	}
	if st := rb.r.Stats(); st.Conflicts != 1 {
		t.Errorf("b stats %+v", st)
	}
	if st := ra.r.Stats(); st.Conflicts != 0 {
		t.Errorf("a kept its winning edit, stats %+v", st)
	}
	var c apiv1.ShareConflict
	waitFor(t, 5*time.Second, "conflict reported", func() bool {
		rep := apiv1.ShareReport{ShareID: share}
		rb.r.addVersionReport(&rep)
		if rep.ConflictCount != 1 {
			return false
		}
		c = rep.Conflicts[0]
		return true
	})
	if c.Path != "doc.txt" || c.CopyPath != cp || c.CopyHash != sha("edit from b") || c.WinnerHash != sha("edit from a") {
		t.Fatalf("conflict %+v", c)
	}
	// The replaced v1 was not overwritten silently anywhere either: a
	// kept nothing to retain (its own edit won); b's edit is the copy.

	// Resolve: keep the copy. b's edit takes the name on both members,
	// the copy disappears on both, a retains what it replaced.
	id := apiv1.NewID(apiv1.PrefixShareAction)
	rb.act(share, apiv1.ShareAction{ID: id, Kind: apiv1.ActionResolve, Path: "doc.txt", ConflictID: c.ID, Resolution: apiv1.ResolveKeepCopy})
	if res := rb.result(t, share, id); res.State != apiv1.ActionDone {
		t.Fatalf("resolve %+v", res)
	}
	for _, n := range []*node{a, b} {
		waitContent(t, n, "doc.txt", []byte("edit from b"))
		waitFor(t, 10*time.Second, "copy removed", func() bool { _, err := n.read(cp); return os.IsNotExist(err) })
	}
	waitFor(t, 5*time.Second, "conflict settled", func() bool {
		_, n, err := rb.r.st.openConflicts(context.Background(), share, 10)
		return err == nil && n == 0
	})
	waitFor(t, 5*time.Second, "a retained the replaced edit", func() bool {
		vs, _, _, _ := ra.r.st.listRetained(context.Background(), share, 10)
		for _, v := range vs {
			if v.Path == "doc.txt" && v.Hash == sha("edit from a") {
				return true
			}
		}
		return false
	})
}

func mustRow(t *testing.T, n *node, share, rel string) inventory.Row {
	t.Helper()
	row, ok, err := n.ix.Get(context.Background(), share, rel)
	if err != nil || !ok {
		t.Fatalf("%s: %v %v", rel, ok, err)
	}
	return row
}

// A member whose clock runs far ahead cannot replace a newer edit: order
// comes from version vectors, not mtimes, in both directions.
func TestClockSkewCannotOverwrite(t *testing.T) {
	share, a, b := rwPair(t)
	setFile(t, a, "f.txt", "v1", time.Now().Add(365*24*time.Hour)) // a's clock a year ahead
	a.scan()
	b.scan()
	ra, rb := start(t, a, share), start(t, b, share)
	waitFor(t, 10*time.Second, "b indexed v1", func() bool { return indexed(b, share, "f.txt", sha("v1")) })
	// b edits with a correct, much earlier clock: its edit descends from
	// v1, so it wins on a too.
	setFile(t, b, "f.txt", "v2", time.Now())
	waitContent(t, a, "f.txt", []byte("v2"))
	waitFor(t, 10*time.Second, "a indexed v2", func() bool { return indexed(a, share, "f.txt", sha("v2")) })
	// a edits again with a clock far behind: still the newest version.
	setFile(t, a, "f.txt", "v3", time.Now().Add(-365*24*time.Hour))
	waitContent(t, b, "f.txt", []byte("v3"))
	time.Sleep(300 * time.Millisecond)
	for _, n := range []*node{a, b} {
		if got, _ := n.read("f.txt"); string(got) != "v3" {
			t.Errorf("%s holds %q", n.id, got)
		}
		ents, _ := os.ReadDir(n.root)
		for _, e := range ents {
			if isConflictCopy(e.Name()) {
				t.Errorf("unexpected conflict copy %s", e.Name())
			}
		}
	}
	if ra.r.Stats().Conflicts+rb.r.Stats().Conflicts != 0 {
		t.Error("ordered edits counted as conflicts")
	}
}

// Deletions propagate with tombstones; the deleted version is retained
// and a verified restore brings it back everywhere. A corrupted retained
// copy is refused.
func TestDeletionRetentionAndVerifiedRestore(t *testing.T) {
	share, a, b := rwPair(t)
	setFile(t, a, "keep/report.csv", "rows", time.Now().Add(-time.Hour))
	setFile(t, a, "keep/other.csv", "other", time.Now().Add(-time.Hour))
	a.scan()
	b.scan()
	ra, rb := start(t, a, share), start(t, b, share)
	waitFor(t, 10*time.Second, "b indexed", func() bool {
		return indexed(b, share, "keep/report.csv", sha("rows")) && indexed(b, share, "keep/other.csv", sha("other"))
	})
	os.Remove(filepath.Join(a.root, "keep", "report.csv"))
	os.Remove(filepath.Join(a.root, "keep", "other.csv"))
	for _, rel := range []string{"keep/report.csv", "keep/other.csv"} {
		waitFor(t, 10*time.Second, "deleted on b", func() bool { _, err := b.read(rel); return os.IsNotExist(err) })
	}
	var report, other retainedRow
	waitFor(t, 5*time.Second, "retained on b", func() bool {
		vs, _, _, _ := rb.r.st.listRetained(context.Background(), share, 10)
		for _, v := range vs {
			switch v.Path {
			case "keep/report.csv":
				report = v
			case "keep/other.csv":
				other = v
			}
		}
		return report.ID != "" && other.ID != ""
	})
	if report.Reason != apiv1.RetainedDeleted || report.Hash != sha("rows") {
		t.Fatalf("retained %+v", report)
	}
	// Corrupt one retained copy: its restore is refused.
	if err := os.WriteFile(filepath.Join(b.root, RetainDir, other.ID), []byte("bit rot"), 0o600); err != nil {
		t.Fatal(err)
	}
	good, bad := apiv1.NewID(apiv1.PrefixShareAction), apiv1.NewID(apiv1.PrefixShareAction)
	rb.act(share,
		apiv1.ShareAction{ID: good, Kind: apiv1.ActionRestore, Path: "keep/report.csv", VersionID: report.ID},
		apiv1.ShareAction{ID: bad, Kind: apiv1.ActionRestore, Path: "keep/other.csv", VersionID: other.ID})
	if res := rb.result(t, share, good); res.State != apiv1.ActionDone {
		t.Fatalf("restore %+v", res)
	}
	if res := rb.result(t, share, bad); res.State != apiv1.ActionFailed || !strings.Contains(res.Message, "verification") {
		t.Fatalf("corrupt restore %+v", res)
	}
	if _, err := b.read("keep/other.csv"); err == nil {
		t.Fatal("corrupt version restored")
	}
	// The restore is a new edit: it replicates back to a.
	waitContent(t, a, "keep/report.csv", []byte("rows"))
	// Results are reported with the share.
	waitFor(t, 5*time.Second, "results reported", func() bool {
		rep := apiv1.ShareReport{ShareID: share}
		rb.r.addVersionReport(&rep)
		return len(rep.ActionResults) == 2
	})
	// An action runs once, even when delivered again.
	rb.act(share, apiv1.ShareAction{ID: good, Kind: apiv1.ActionRestore, Path: "keep/report.csv", VersionID: report.ID})
	time.Sleep(200 * time.Millisecond)
	if res, _, _ := rb.r.st.actionResult(context.Background(), share, good); res.State != apiv1.ActionDone {
		t.Fatalf("re-delivered action %+v", res)
	}
	if st := ra.r.Stats(); st.Files == 0 {
		t.Errorf("a stats %+v", st)
	}
}

// Retention keeps at most the policy's versions per path; zero keeps
// none.
func TestRetentionPolicy(t *testing.T) {
	share, a, b := pair(t) // b receive-only
	sh, _, _ := b.shares.Share(share)
	sh.Policy.Retention = apiv1.ShareRetention{Days: 30, Versions: 2}
	b.shares.set(sh)
	a.scan()
	b.scan()
	rb := start(t, b, share)
	for i, v := range []string{"one", "two", "three", "four"} {
		setFile(t, a, "f.txt", v, time.Now().Add(time.Duration(i)*time.Minute))
		a.scan()
		waitContent(t, b, "f.txt", []byte(v))
		waitFor(t, 10*time.Second, "b indexed "+v, func() bool { return indexed(b, share, "f.txt", sha(v)) })
	}
	waitFor(t, 5*time.Second, "pruned to 2", func() bool {
		vs, n, _, err := rb.r.st.listRetained(context.Background(), share, 10)
		return err == nil && n == 2 && vs[0].Hash == sha("three") && vs[1].Hash == sha("two")
	})
	ents, _ := os.ReadDir(filepath.Join(b.root, RetainDir))
	if len(ents) != 2 {
		t.Fatalf("retention folder holds %d files", len(ents))
	}
	// Policy zero: everything retained goes.
	sh.Policy.Retention = apiv1.ShareRetention{}
	rb.update(func(s *apiv1.NodeShare) { s.Policy.Retention = sh.Policy.Retention })
	b.shares.set(sh)
	waitFor(t, 5*time.Second, "pruned to 0", func() bool {
		_, n, _, err := rb.r.st.listRetained(context.Background(), share, 10)
		return err == nil && n == 0
	})
	// The retention folder is never indexed.
	if _, ok, _ := b.ix.Get(context.Background(), share, RetainDir); ok {
		t.Fatal("retention folder indexed")
	}
}
