package shares

import (
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
)

// connReports adds connectivity to fakeReports (control.Service).
type connReports struct {
	fakeReports
	conn map[string]apiv1.Connectivity
	seen map[string]time.Time
}

func (l connReports) Connectivity(id string) (apiv1.Connectivity, time.Time) {
	c, ok := l.conn[id]
	if !ok {
		return apiv1.ConnUnknown, time.Time{}
	}
	return c, l.seen[id]
}

// TestShareCatchup (PG7): the controller combines the members' catch-up
// reports with the sources' index sequences: syncing, behind, offline
// (with what it will fetch and skip on reconnect), caught up and sending
// members, most behind first, bounded, per share and per server.
func TestShareCatchup(t *testing.T) {
	f := newFixture(t)
	sh := f.share("web")
	src := f.node("origin", "linux", apiv1.MembershipApproved)
	syncing := f.node("edge-sync", "linux", apiv1.MembershipApproved)
	away := f.node("edge-away", "linux", apiv1.MembershipApproved)
	done := f.node("edge-done", "linux", apiv1.MembershipApproved)
	sender := f.node("uploader", "linux", apiv1.MembershipApproved)
	silent := f.node("edge-new", "windows", apiv1.MembershipApproved)
	roles := map[string]apiv1.ShareRole{src.ID: apiv1.ShareReadWrite, syncing.ID: apiv1.ShareReceiveOnly, away.ID: apiv1.ShareReceiveOnly,
		done.ID: apiv1.ShareReadWrite, sender.ID: apiv1.ShareSendOnly, silent.ID: apiv1.ShareReceiveOnly}
	for _, n := range []apiv1.NodeIdentity{src, syncing, away, done, sender, silent} {
		p := "/srv/web"
		if n.Platform.OS == "windows" {
			p = `D:\Sync\web`
		}
		if _, err := f.put(sh, n, roles[n.ID], p, 0); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	seen := now.Add(-time.Hour)
	before, after := seen.Add(-time.Hour), seen.Add(30*time.Minute)
	file := func(p, hash string, size int64, mt time.Time) apiv1.FileVersion {
		return apiv1.FileVersion{Path: p, Kind: apiv1.KindFile, Hash: hash, Size: size, ModTime: &mt, Version: apiv1.VersionVector{src.ID: 1}}
	}
	reps := fakeReports{
		src.ID: {sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive, IndexSeq: 20, FileVersions: []apiv1.FileVersion{
			file("notes.txt", "sha256:n5", 50, after),                // edited while edge-away was gone
			file("video.bin", "sha256:v1", 12<<20, after),            // added meanwhile
			file("old.txt", "sha256:o1", 3, before),                  // before: not counted
			file("same.txt", "sha256:s1", 3, after.Add(time.Second)), // edge-away already holds it
		}}},
		sender.ID: {sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive, IndexSeq: 4}},
		syncing.ID: {sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive, Catchup: &apiv1.ShareCatchup{
			Files: 5, Bytes: 40 << 20, Chunks: 10, StagedChunks: 2, StagedBytes: 8 << 20, StagedFiles: 1, ReceivedChunks: 3,
			Sources: []apiv1.CatchupSource{{NodeID: src.ID, Seq: 20}, {NodeID: sender.ID, Seq: 4}},
			Active:  []apiv1.CatchupTransfer{{Path: "big.iso", Size: 24 << 20, Chunks: 6, ChunksDone: 4, ResumedChunks: 1, BytesDone: 16 << 20, From: src.ID, StartedAt: now}},
			Top: []apiv1.CatchupFile{{Path: "a", Size: 9, Bytes: 9, Chunks: 1}, {Path: "b", Size: 8, Bytes: 8, Chunks: 1},
				{Path: "c", Size: 7, Bytes: 7, Chunks: 1}, {Path: "d", Size: 6, Bytes: 6, Chunks: 1}, {Path: "e", Size: 5, Bytes: 5, Chunks: 1}},
		}}},
		away.ID: {sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive, Catchup: &apiv1.ShareCatchup{
			Files: 1, Bytes: 4 << 20, Chunks: 1, StagedFiles: 1, StagedChunks: 2, StagedBytes: 8 << 20,
			Sources: []apiv1.CatchupSource{{NodeID: src.ID, Seq: 15}}, // never synced with the uploader
		}, FileVersions: []apiv1.FileVersion{file("notes.txt", "sha256:n1", 10, before), file("same.txt", "sha256:s1", 3, before)}}},
		done.ID: {sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive, IndexSeq: 20, Catchup: &apiv1.ShareCatchup{
			Sources: []apiv1.CatchupSource{{NodeID: src.ID, Seq: 20}, {NodeID: sender.ID, Seq: 4}}}}},
	}
	live := connReports{fakeReports: reps,
		conn: map[string]apiv1.Connectivity{src.ID: apiv1.ConnOnline, syncing.ID: apiv1.ConnOnline, away.ID: apiv1.ConnOffline,
			done.ID: apiv1.ConnOnline, sender.ID: apiv1.ConnOnline},
		seen: map[string]time.Time{src.ID: now, syncing.ID: now, away.ID: seen, done.ID: now, sender.ID: now}}
	svc := New(auth.Static(f.st), Options{Reports: live})

	got, err := svc.ShareCatchup(f.ctx, sh.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Schema != apiv1.SchemaShareCatchup || got.ShareName != "web" || got.Total != 6 || len(got.Items) != 6 {
		t.Fatalf("doc %+v", got)
	}
	// origin is read_write without catch-up figures (an older agent):
	// unknown, after the never-reported edge-new by name.
	order := []struct {
		id     string
		status apiv1.CatchupStatus
	}{{syncing.ID, apiv1.CatchupSyncing}, {away.ID, apiv1.CatchupOffline}, {silent.ID, apiv1.CatchupUnknown},
		{src.ID, apiv1.CatchupUnknown}, {done.ID, apiv1.CatchupCaughtUp}, {sender.ID, apiv1.CatchupSending}}
	for i, w := range order {
		if got.Items[i].NodeID != w.id || got.Items[i].Status != w.status {
			for _, it := range got.Items {
				t.Logf("%s %s %s", it.Name, it.Status, it.NodeID)
			}
			t.Fatalf("row %d = %s %s, want %s %s", i, got.Items[i].Name, got.Items[i].Status, w.id, w.status)
		}
	}
	rows := map[string]apiv1.CatchupMember{}
	for _, it := range got.Items {
		rows[it.NodeID] = it
	}
	s := rows[syncing.ID]
	if s.VersionsBehind != 0 || s.Catchup.Sources != nil || len(s.Catchup.Top) != apiv1.MaxListedCatchupFiles || s.Name != "edge-sync" ||
		s.Connectivity != apiv1.ConnOnline || s.Changed != nil {
		t.Fatalf("syncing row %+v", s)
	}
	// Progress: 4 chunks verified by the running transfer (more than the 2
	// staged at the last refresh) of 2 staged + 10 left.
	if p := s.Progress; p < 0.33 || p > 0.34 {
		t.Fatalf("syncing progress %v", p)
	}
	a := rows[away.ID]
	if a.VersionsBehind != 5 || a.Changed == nil || a.Changed.Files != 2 || a.Changed.Bytes != 50+12<<20 || a.WillSkip != 3 ||
		a.LastSeenAt == nil || !a.LastSeenAt.Equal(seen) || a.Catchup.StagedChunks != 2 {
		t.Fatalf("offline row %+v changed %+v", a, a.Changed)
	}
	// 2 staged of 2 staged + 1 left + 4 changed meanwhile (notes.txt 1,
	// video.bin 3 chunks of 4 MiB).
	if p := a.Progress; p < 0.28 || p > 0.29 {
		t.Fatalf("offline progress %v", p)
	}
	// Newest first, then by path; old.txt predates and same.txt is held.
	if p := a.Changed.Paths; len(p) != 2 || p[0] != "notes.txt" || p[1] != "video.bin" {
		t.Fatalf("changed paths %v", p)
	}
	if d := rows[done.ID]; d.Progress != 1 || d.VersionsBehind != 0 {
		t.Fatalf("done row %+v", d)
	}
	if u := rows[silent.ID]; u.State != apiv1.MemberPending || u.Catchup != nil || u.Connectivity != apiv1.ConnUnknown {
		t.Fatalf("silent row %+v", u)
	}
	tt := got.Totals
	if tt.Members != 6 || tt.Online != 4 || tt.Offline != 1 || tt.Syncing != 1 || tt.CaughtUp != 1 || tt.Behind != 0 ||
		tt.Files != 6 || tt.Bytes != 44<<20 || tt.Staged != 16<<20 || tt.VersionsBehind != 5 {
		t.Fatalf("totals %+v", tt)
	}
	if len(got.Sources) != 3 {
		t.Fatalf("sources %+v", got.Sources)
	}

	// One server: every reported file, offline detail up to the report bound.
	one, err := svc.ShareCatchup(f.ctx, sh.ID, syncing.ID)
	if err != nil || len(one.Items) != 1 || len(one.Items[0].Catchup.Top) != 5 {
		t.Fatalf("one %+v %v", one, err)
	}
	_, err = svc.ShareCatchup(f.ctx, sh.ID, apiv1.NewID(apiv1.PrefixNode))
	wantCode(t, err, apiv1.CodeNotFound)
	_, err = svc.ShareCatchup(f.ctx, apiv1.NewID(apiv1.PrefixShare), "")
	wantCode(t, err, apiv1.CodeNotFound)
	_, err = svc.ShareCatchup(f.ctx, "nope", "")
	wantCode(t, err, apiv1.CodeInvalidArgument)

	// Per server: the offline edge's row in each of its shares.
	other := f.share("docs")
	if _, err := f.put(other, away, apiv1.ShareReceiveOnly, "/srv/docs", 0); err != nil {
		t.Fatal(err)
	}
	nc, err := svc.NodeCatchup(f.ctx, away.ID)
	if err != nil {
		t.Fatal(err)
	}
	if nc.Schema != apiv1.SchemaNodeCatchup || nc.Connectivity != apiv1.ConnOffline || len(nc.Items) != 2 ||
		nc.Items[0].ShareID != sh.ID || nc.Items[0].VersionsBehind != 5 || nc.Items[1].ShareName != "docs" || nc.Items[1].Status != apiv1.CatchupOffline {
		t.Fatalf("node catch-up %+v", nc)
	}
	_, err = svc.NodeCatchup(f.ctx, apiv1.NewID(apiv1.PrefixNode))
	wantCode(t, err, apiv1.CodeNotFound)

	// Without connectivity (no control service) members with reports
	// count as online.
	plain, err := f.svc.ShareCatchup(f.ctx, sh.ID, "")
	if err != nil || plain.Totals.Offline != 0 {
		t.Fatalf("plain %+v %v", plain.Totals, err)
	}
}

// TestShareCatchupBounded: a 600-member share lists at most
// MaxListedCatchupMembers rows (here all) and stays small per row.
func TestShareCatchupBounded(t *testing.T) {
	f := newFixture(t)
	sh := f.share("fleet")
	for i := 0; i < 600; i++ {
		n := f.node("n", "linux", apiv1.MembershipApproved)
		if _, err := f.put(sh, n, apiv1.ShareReceiveOnly, "/srv/fleet", 0); err != nil {
			t.Fatal(err)
		}
		top := make([]apiv1.CatchupFile, apiv1.MaxReportedCatchupFiles)
		for k := range top {
			top[k] = apiv1.CatchupFile{Path: "f", Size: 1, Bytes: 1, Chunks: 1}
		}
		f.reports[n.ID] = map[string]apiv1.ShareReport{sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive,
			Catchup: &apiv1.ShareCatchup{Files: 16, Bytes: 16, Chunks: 16, Top: top}}}
	}
	got, err := f.svc.ShareCatchup(f.ctx, sh.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Total != 600 || len(got.Items) != 600 || got.Totals.Files != 600*16 || got.Totals.Behind != 600 {
		t.Fatalf("total %d items %d totals %+v", got.Total, len(got.Items), got.Totals)
	}
	for _, it := range got.Items {
		if len(it.Catchup.Top) > apiv1.MaxListedCatchupFiles {
			t.Fatal("row not bounded")
		}
	}
}

// At the start of a burst the 10s figures can still say nothing is left
// while a transfer already runs: the bar must not read done.
func TestCatchupProgressBurstStart(t *testing.T) {
	if p := catchupProgress(&apiv1.ShareCatchup{}, 0, 0); p != 1 {
		t.Fatalf("idle, nothing left = %v, want 1", p)
	}
	stale := &apiv1.ShareCatchup{Active: []apiv1.CatchupTransfer{{Path: "a", Chunks: 4, ChunksDone: 1}}}
	if p := catchupProgress(stale, 0, 0); p != 0.25 {
		t.Fatalf("burst start = %v, want 0.25 (active chunks are the known work)", p)
	}
	empty := &apiv1.ShareCatchup{Active: []apiv1.CatchupTransfer{{Path: "a"}}}
	if p := catchupProgress(empty, 0, 0); p != 0 {
		t.Fatalf("transfer without chunk count = %v, want 0", p)
	}
	done := &apiv1.ShareCatchup{StagedChunks: 8, Active: []apiv1.CatchupTransfer{{Path: "a", Chunks: 2, ChunksDone: 2}}}
	if p := catchupProgress(done, 0, 0); p >= 1 {
		t.Fatalf("running transfer = %v, want < 1", p)
	}
}

// A member behind its sources with no file totals yet is not done: the
// bar must not read 100% (ams-03 in tools/catchupfixture).
func TestCatchupProgressBehindWithoutTotals(t *testing.T) {
	if p := catchupProgress(&apiv1.ShareCatchup{}, 0, 3); p != 0 {
		t.Fatalf("behind, no totals = %v, want 0", p)
	}
	staged := &apiv1.ShareCatchup{StagedChunks: 4}
	if p := catchupProgress(staged, 0, 3); p >= 1 {
		t.Fatalf("behind, all known staged = %v, want < 1", p)
	}
	if p := catchupProgress(staged, 0, 0); p != 1 {
		t.Fatalf("caught up, all staged = %v, want 1", p)
	}
}
