package shares

import (
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestShareFiles (PG3): members' reported file versions become one entry
// per path with its state across members, newest first; one path lists
// every member's copy and its relation to the newest version.
func TestShareFiles(t *testing.T) {
	f := newFixture(t)
	sh := f.share("fares")
	a := f.node("a", "linux", apiv1.MembershipApproved)
	b := f.node("b", "linux", apiv1.MembershipApproved)
	c := f.node("c", "linux", apiv1.MembershipApproved)
	old := f.node("old", "linux", apiv1.MembershipApproved)
	for _, n := range []apiv1.NodeIdentity{a, b, c, old} {
		if _, err := f.put(sh, n, apiv1.ShareReadWrite, "/srv/fares", 0); err != nil {
			t.Fatal(err)
		}
	}
	t1, t2, t3 := time.Unix(1700000000, 0).UTC(), time.Unix(1700000600, 0).UTC(), time.Unix(1700001200, 0).UTC()
	fv := func(p, hash string, mt time.Time, v apiv1.VersionVector) apiv1.FileVersion {
		return apiv1.FileVersion{Path: p, Kind: apiv1.KindFile, Hash: hash, Size: 4, ModTime: &mt, Version: v}
	}
	dec := &apiv1.VersionDecision{Rule: apiv1.RuleConflict, WinnerBy: apiv1.WinnerMtime, Local: apiv1.VersionVector{b.ID: 2}, Peer: apiv1.VersionVector{a.ID: 2}, At: t3}
	// fares.csv: a and b concurrent; readme.md: c behind a; notice.txt in sync.
	f.reports[a.ID] = map[string]apiv1.ShareReport{sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive, FileVersions: []apiv1.FileVersion{
		fv("fares.csv", "sha256:aa", t3, apiv1.VersionVector{a.ID: 2}),
		fv("readme.md", "sha256:r2", t2, apiv1.VersionVector{a.ID: 3}),
		fv("notice.txt", "sha256:nn", t1, apiv1.VersionVector{a.ID: 4, b.ID: 4}),
	}}}
	bf := fv("fares.csv", "sha256:bb", t2, apiv1.VersionVector{a.ID: 1, b.ID: 2})
	bf.Decision = dec
	f.reports[b.ID] = map[string]apiv1.ShareReport{sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive, FileVersions: []apiv1.FileVersion{
		bf, fv("notice.txt", "sha256:nn", t1, apiv1.VersionVector{a.ID: 4, b.ID: 4}),
	}}}
	f.reports[c.ID] = map[string]apiv1.ShareReport{sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive, FileVersions: []apiv1.FileVersion{
		fv("readme.md", "sha256:r1", t1, apiv1.VersionVector{a.ID: 1}),
		{Path: "gone.txt", Kind: apiv1.KindFile, Deleted: true, Version: apiv1.VersionVector{c.ID: 5}},
	}}}
	f.reports[old.ID] = map[string]apiv1.ShareReport{sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive}} // older agent

	list, err := f.svc.Files(f.ctx, sh.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if list.Schema != apiv1.SchemaShareFiles || list.Total != 4 || list.Reporting != 3 || len(list.Silent) != 1 || list.Silent[0] != old.ID {
		t.Fatalf("list %+v", list)
	}
	want := []struct {
		path  string
		state apiv1.FileSyncState
		n, v  int
	}{
		{"fares.csv", apiv1.FileConcurrent, 2, 2},
		{"readme.md", apiv1.FileBehind, 2, 2},
		{"notice.txt", apiv1.FileInSync, 2, 1},
		{"gone.txt", apiv1.FileInSync, 1, 1}, // no mtime: last
	}
	for i, w := range want {
		it := list.Items[i]
		if it.Path != w.path || it.State != w.state || it.Members != w.n || it.Versions != w.v || it.Copies != nil {
			t.Fatalf("item %d = %+v, want %+v", i, it, w)
		}
	}
	if !list.Items[3].Deleted || list.Items[0].Deleted {
		t.Fatalf("deleted flags %+v", list.Items)
	}
	if got := list.Items[0].Latest; got[a.ID] != 2 || got[b.ID] != 2 {
		t.Fatalf("latest of concurrent = %v, want the merged frontier", got)
	}

	one, err := f.svc.Files(f.ctx, sh.ID, "readme.md")
	if err != nil || len(one.Items) != 1 {
		t.Fatalf("one %+v %v", one, err)
	}
	cp := one.Items[0].Copies
	if len(cp) != 2 || cp[0].NodeID != a.ID || cp[0].Relation != apiv1.RelationLatest || cp[1].NodeID != c.ID || cp[1].Relation != apiv1.RelationAncestor {
		t.Fatalf("readme copies %+v", cp)
	}
	one, _ = f.svc.Files(f.ctx, sh.ID, "fares.csv")
	cp = one.Items[0].Copies
	if len(cp) != 2 || cp[0].Relation != apiv1.RelationConcurrent || cp[1].Relation != apiv1.RelationConcurrent {
		t.Fatalf("fares copies %+v", cp)
	}
	for _, x := range cp {
		if x.NodeID == b.ID && (x.Decision == nil || x.Decision.Rule != apiv1.RuleConflict) {
			t.Fatalf("b's decision lost: %+v", x)
		}
	}
	if none, err := f.svc.Files(f.ctx, sh.ID, "missing.txt"); err != nil || len(none.Items) != 0 || none.Total != 0 {
		t.Fatalf("missing %+v %v", none, err)
	}
	_, err = f.svc.Files(f.ctx, apiv1.NewID(apiv1.PrefixShare), "")
	wantCode(t, err, apiv1.CodeNotFound)
}
