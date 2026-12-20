package transfer

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

// TestDecideRules (PG3): every decision names the rule that settled it
// and, for concurrent versions, the tie-break.
func TestDecideRules(t *testing.T) {
	A, B := "node_a", "node_b"
	self := inventory.SelfKey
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
	local := func(hash string, mt int64, vec apiv1.VersionVector) localVersion {
		return localVersion{has: true, kind: apiv1.KindFile, hash: hash, mtimeNs: mt, vec: vec}
	}
	for _, c := range []struct {
		name     string
		l        localVersion
		peers    []version
		recvOnly bool
		rule     apiv1.VersionRule
		by       apiv1.WinnerBy
	}{
		{"missing locally", localVersion{vec: vv()}, []version{file(A, "h1", 1, vv(A, 1))}, false, apiv1.RuleFollows, ""},
		{"peer descends", local("h1", 5, vv(A, 1)), []version{file(A, "h2", 1, vv(A, 2))}, false, apiv1.RuleFollows, ""},
		{"peer deletion descends", local("h1", 1, vv(A, 1)), []version{{node: A, kind: apiv1.KindFile, deleted: true, vec: vv(A, 2)}}, false, apiv1.RuleFollows, ""},
		{"concurrent, later mtime wins", local("h1", 1, vv(A, 1, self, 1)), []version{file(B, "h2", 2, vv(A, 1, B, 1))}, false, apiv1.RuleConflict, apiv1.WinnerMtime},
		{"concurrent, equal mtime: larger hash", local("h1", 2, vv(A, 1, self, 1)), []version{file(B, "h2", 2, vv(A, 1, B, 1))}, false, apiv1.RuleConflict, apiv1.WinnerHash},
		{"same content merges", local("h1", 1, vv(self, 3)), []version{file(A, "h1", 9, vv(A, 1))}, false, apiv1.RuleMerged, ""},
		{"edit beats deletion", localVersion{has: true, deleted: true, kind: apiv1.KindFile, vec: vv(A, 1, self, 1)},
			[]version{file(B, "h2", 1, vv(A, 1, B, 1))}, false, apiv1.RuleEditBeatsDelete, apiv1.WinnerContent},
		{"receive-only mirrors", local("hx", 9, vv(A, 1, B, 2)), []version{file(A, "h1", 1, vv(A, 2))}, true, apiv1.RuleMirror, ""},
	} {
		d := decide(c.l, c.peers, c.recvOnly)
		if d.rule != c.rule || d.winnerBy != c.by {
			t.Errorf("%s: rule %q by %q, want %q by %q", c.name, d.rule, d.winnerBy, c.rule, c.by)
		}
		rec := d.record(c.l, "node_self", time.Unix(5, 0))
		if _, own := rec.Local[self]; own {
			t.Errorf("%s: recorded vector keeps the local key: %v", c.name, rec.Local)
		}
		if c.l.vec[self] > 0 && rec.Local["node_self"] != c.l.vec[self] {
			t.Errorf("%s: own counter not mapped to the node ID: %v", c.name, rec.Local)
		}
	}
	// Local wins against a concurrent peer: nothing to record here.
	if d := decide(local("h1", 3, vv(A, 1, self, 1)), []version{file(B, "h2", 2, vv(A, 1, B, 1))}, false); d.act != actNone || d.rule != "" {
		t.Errorf("local win: %+v", d)
	}
}

// Real members settle a partition's edits with each rule and report why:
// a conflict (later mtime wins, the loser is a copy), an edit beating a
// concurrent deletion, the same change merging, and an edit following its
// ancestor (the ancestor retained). Each member reports its versions of
// those paths with node-ID vectors.
func TestDecisionsEndToEnd(t *testing.T) {
	share, a, b := rwPair(t)
	old := time.Now().Add(-time.Hour)
	for _, f := range []string{"fares.csv", "timetable.txt", "notice.txt", "readme.md"} {
		setFile(t, a, f, "v1 "+f, old)
	}
	a.scan()
	b.scan()
	ra, rb := start(t, a, share), start(t, b, share)
	for _, f := range []string{"fares.csv", "timetable.txt", "notice.txt", "readme.md"} {
		waitFor(t, 10*time.Second, "b indexed "+f, func() bool { return indexed(b, share, f, sha("v1 "+f)) })
	}
	ra.stop()
	rb.stop()

	// Partitioned edits.
	setFile(t, a, "fares.csv", "EUR 2.90", time.Now().Add(time.Minute)) // later: wins
	setFile(t, b, "fares.csv", "EUR 2.60", time.Now())
	if err := os.Remove(filepath.Join(a.root, "timetable.txt")); err != nil {
		t.Fatal(err)
	}
	setFile(t, b, "timetable.txt", "new timetable", time.Now())
	setFile(t, a, "notice.txt", "same notice", time.Now())
	setFile(t, b, "notice.txt", "same notice", time.Now().Add(time.Second))
	setFile(t, a, "readme.md", "v2 readme", time.Now())
	a.scan()
	b.scan()

	ra, rb = start(t, a, share), start(t, b, share)
	ctx := context.Background()
	cp := conflictName("fares.csv", mustRow(t, b, share, "fares.csv").MtimeNs, sha("EUR 2.60"))
	for _, n := range []*node{a, b} {
		waitContent(t, n, "fares.csv", []byte("EUR 2.90"))
		waitContent(t, n, cp, []byte("EUR 2.60"))
		waitContent(t, n, "timetable.txt", []byte("new timetable"))
		waitContent(t, n, "readme.md", []byte("v2 readme"))
	}

	// Conflict on b: the copy's vector (b's edit) lost to a's by mtime.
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
	d := c.Decision
	if d == nil || d.Rule != apiv1.RuleConflict || d.WinnerBy != apiv1.WinnerMtime || d.PeerNodeID != a.id {
		t.Fatalf("conflict decision %+v", d)
	}
	if d.Local[b.id] == 0 || d.Peer[a.id] == 0 || d.Local.Compare(d.Peer) != apiv1.VersionConcurrent || d.LocalModTime == nil || d.PeerModTime == nil ||
		!d.PeerModTime.After(*d.LocalModTime) {
		t.Fatalf("conflict vectors/mtimes %+v", d)
	}

	// Edit beats deletion on a; same change merged; readme followed on b.
	waitFor(t, 5*time.Second, "decisions recorded", func() bool {
		tt, _ := ra.r.st.decision(ctx, share, "timetable.txt")
		na, _ := ra.r.st.decision(ctx, share, "notice.txt")
		nb, _ := rb.r.st.decision(ctx, share, "notice.txt")
		rm, _ := rb.r.st.decision(ctx, share, "readme.md")
		merged := (na != nil && na.Rule == apiv1.RuleMerged) || (nb != nil && nb.Rule == apiv1.RuleMerged)
		return tt != nil && tt.Rule == apiv1.RuleEditBeatsDelete && tt.LocalDeleted && tt.WinnerBy == apiv1.WinnerContent &&
			merged && rm != nil && rm.Rule == apiv1.RuleFollows
	})
	waitFor(t, 5*time.Second, "b retained readme v1 with its rule", func() bool {
		vs, _, _, _ := rb.r.st.listRetained(ctx, share, 20)
		for _, v := range vs {
			if v.Path == "readme.md" && v.Hash == sha("v1 readme.md") {
				dd := v.Decision
				return dd != nil && dd.Rule == apiv1.RuleFollows && dd.Local.Compare(dd.Peer) == apiv1.VersionBefore && dd.PeerNodeID == a.id
			}
		}
		return false
	})

	// Versions across members: each reports node-ID vectors; a's and b's
	// fares.csv are equal once settled.
	var fa, fb map[string]apiv1.FileVersion
	waitFor(t, 5*time.Second, "file versions settle", func() bool {
		la, err1 := ra.r.fileVersions(ctx, a.ix, share, a.id)
		lb, err2 := rb.r.fileVersions(ctx, b.ix, share, b.id)
		if err1 != nil || err2 != nil {
			return false
		}
		fa, fb = byPath(la), byPath(lb)
		x, y := fa["fares.csv"], fb["fares.csv"]
		return x.Hash == sha("EUR 2.90") && y.Hash == x.Hash && x.Version.Compare(y.Version) == apiv1.VersionEqual
	})
	for _, p := range []string{"fares.csv", cp, "timetable.txt", "notice.txt", "readme.md"} {
		fv, ok := fb[p]
		if !ok {
			t.Fatalf("b does not report %s: %v", p, fb)
		}
		if _, own := fv.Version[inventory.SelfKey]; own || len(fv.Version) == 0 || fv.ModTime == nil {
			t.Fatalf("%s reported with local keys or no mtime: %+v", p, fv)
		}
	}
	if fb["fares.csv"].Decision == nil || fb["fares.csv"].Decision.Rule != apiv1.RuleConflict {
		t.Fatalf("b fares decision %+v", fb["fares.csv"].Decision)
	}

	// Resolving (keep current) retains the copy with the restore rule.
	id := apiv1.NewID(apiv1.PrefixShareAction)
	rb.act(share, apiv1.ShareAction{ID: id, Kind: apiv1.ActionResolve, Path: "fares.csv", ConflictID: c.ID, Resolution: apiv1.ResolveKeepCurrent})
	if res := rb.result(t, share, id); res.State != apiv1.ActionDone {
		t.Fatalf("resolve %+v", res)
	}
	waitFor(t, 5*time.Second, "copy retained as restored", func() bool {
		vs, _, _, _ := rb.r.st.listRetained(ctx, share, 20)
		for _, v := range vs {
			if v.Path == cp {
				return v.Reason == apiv1.RetainedRestored && v.Decision != nil && v.Decision.Rule == apiv1.RuleRestored && v.Decision.Local[b.id] > 0
			}
		}
		return false
	})

	// A later local edit makes the last decision history: it is no longer
	// reported with the path.
	setFile(t, b, "readme.md", "v3 readme from b", time.Now())
	waitFor(t, 10*time.Second, "stale decision dropped", func() bool {
		lb, err := rb.r.fileVersions(ctx, b.ix, share, b.id)
		if err != nil {
			return false
		}
		fv := byPath(lb)["readme.md"]
		return fv.Hash == sha("v3 readme from b") && fv.Decision == nil
	})
}

func byPath(vs []apiv1.FileVersion) map[string]apiv1.FileVersion {
	out := map[string]apiv1.FileVersion{}
	for _, v := range vs {
		out[v.Path] = v
	}
	return out
}

// TestStateUpgradeToDecisions: a schema 3 database keeps its conflicts
// and retained versions (without decisions) when upgraded.
func TestStateUpgradeToDecisions(t *testing.T) {
	path := filepath.Join(t.TempDir(), StateFile)
	db, err := sql.Open("sqlite", path)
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
	if _, err := db.Exec(`INSERT INTO retained (share_id, id, path, hash, size, mode, mtime_ns, reason, retained_ns)
		VALUES ('s', 'r1', 'a.txt', 'h', 1, 420, 1, 'replaced', 2)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := openState(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	ctx := context.Background()
	c, ok, err := st.conflict(ctx, "s", "c1")
	if err != nil || !ok || c.Decision != nil {
		t.Fatalf("conflict %+v %v %v", c, ok, err)
	}
	r, ok, err := st.retained(ctx, "s", "r1")
	if err != nil || !ok || r.Decision != nil {
		t.Fatalf("retained %+v %v %v", r, ok, err)
	}
	// Decisions are bounded per share.
	for i := 0; i < maxDecisions+5; i++ {
		if err := st.recordDecision(ctx, "s", fmt.Sprintf("f%05d", i), &apiv1.VersionDecision{Rule: apiv1.RuleFollows, At: time.Unix(int64(i+1), 0)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.pruneDecisions(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	var n int
	st.db.QueryRow(`SELECT count(*) FROM decisions WHERE share_id = 's'`).Scan(&n)
	if n != maxDecisions {
		t.Fatalf("kept %d decisions, want %d", n, maxDecisions)
	}
	if d, _ := st.decision(ctx, "s", "f00000"); d != nil {
		t.Fatal("oldest decision kept")
	}
	if d, _ := st.decision(ctx, "s", fmt.Sprintf("f%05d", maxDecisions+4)); d == nil || d.Rule != apiv1.RuleFollows {
		t.Fatalf("newest decision %+v", d)
	}
}
