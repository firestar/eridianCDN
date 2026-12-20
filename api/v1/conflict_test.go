package v1

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestVersionVector(t *testing.T) {
	a, b := fixedID(PrefixNode, 1), fixedID(PrefixNode, 2)
	v := func(kv ...any) VersionVector {
		out := VersionVector{}
		for i := 0; i < len(kv); i += 2 {
			out[kv[i].(string)] = uint64(kv[i+1].(int))
		}
		return out
	}
	for _, c := range []struct {
		x, y VersionVector
		want Ordering
	}{
		{v(), v(), VersionEqual},
		{v(a, 1), v(a, 1), VersionEqual},
		{v(a, 1), v(a, 2), VersionBefore},
		{v(), v(a, 1), VersionBefore},
		{v(a, 2, b, 1), v(a, 2), VersionAfter},
		{v(a, 2), v(a, 1, b, 1), VersionConcurrent},
		{nil, VersionVector{a: 0}, VersionEqual},
	} {
		if got := c.x.Compare(c.y); got != c.want {
			t.Errorf("%v vs %v: %s, want %s", c.x, c.y, got, c.want)
		}
	}
	m := v(a, 2).Merge(v(a, 1, b, 3))
	if m.String() != a+":2,"+b+":3" {
		t.Fatalf("merge %s", m.String())
	}
	back, err := ParseVersionVector(m.String())
	if err != nil || back.Compare(m) != VersionEqual {
		t.Fatalf("round trip %v %v", back, err)
	}
	for _, bad := range []string{"x", "a:", ":1", "a:-1", "a:1,"} {
		if _, err := ParseVersionVector(bad); err == nil {
			t.Errorf("parsed %q", bad)
		}
	}
	if err := (VersionVector{"node_bad": 1}).Validate(); err == nil {
		t.Error("bad key accepted")
	}
	if err := (VersionVector{a: 0}).Validate(); err == nil {
		t.Error("zero counter accepted")
	}
}

func TestShareActionValidation(t *testing.T) {
	ok := ShareActionRequest{Schema: SchemaShareActionRequest, NodeID: fixedID(PrefixNode, 1), Kind: ActionRestore, Path: "a/b.txt", VersionID: "abc"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*ShareActionRequest){
		"no version":     func(r *ShareActionRequest) { r.VersionID = "" },
		"bad path":       func(r *ShareActionRequest) { r.Path = "../x" },
		"bad kind":       func(r *ShareActionRequest) { r.Kind = "wipe" },
		"bad resolution": func(r *ShareActionRequest) { r.Kind, r.ConflictID, r.Resolution = ActionResolve, "c1", "pick" },
		"no conflict":    func(r *ShareActionRequest) { r.Kind, r.Resolution = ActionResolve, ResolveKeepBoth },
		"bad node":       func(r *ShareActionRequest) { r.NodeID = "x" },
	} {
		r := ok
		mut(&r)
		if err := r.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestConflictGolden(t *testing.T) {
	done := t0.Add(time.Minute)
	rec := &ShareActionRecord{
		Schema: SchemaShareAction, ShareID: fixedID(PrefixShare, 4), NodeID: fixedID(PrefixNode, 1),
		Action: ShareAction{ID: fixedID(PrefixShareAction, 9), Kind: ActionResolve, Path: "docs/index.json",
			ConflictID: "0f3a9c1d2e4b5a6c", Resolution: ResolveKeepCopy},
		State: ActionDone, CreatedAt: t0, FinishedAt: &done,
		Actor: Actor{Kind: ActorUser, ID: fixedID(PrefixUser, 5)}, Revision: 2,
	}
	checkGolden(t, "share_action.json", SchemaShareAction, rec, func() any { return &ShareActionRecord{} })
}

// TestRelateVersions (PG3): each member's copy is related to the newest
// version; concurrent frontiers and equal vectors with other content are
// concurrent.
func TestRelateVersions(t *testing.T) {
	a, b, c := fixedID(PrefixNode, 1), fixedID(PrefixNode, 2), fixedID(PrefixNode, 3)
	cp := func(node, hash string, v VersionVector) NodeFileVersion {
		return NodeFileVersion{NodeID: node, FileVersion: FileVersion{Path: "f", Kind: KindFile, Hash: hash, Version: v}}
	}
	rels := func(vs []NodeFileVersion) []FileRelation {
		out := make([]FileRelation, len(vs))
		for i, v := range vs {
			out[i] = v.Relation
		}
		return out
	}
	for name, c := range map[string]struct {
		vs     []NodeFileVersion
		state  FileSyncState
		rels   []FileRelation
		latest string
	}{
		"equal": {[]NodeFileVersion{cp(a, "h", VersionVector{a: 1}), cp(b, "h", VersionVector{a: 1})}, FileInSync,
			[]FileRelation{RelationLatest, RelationLatest}, a + ":1"},
		"ancestor": {[]NodeFileVersion{cp(a, "h2", VersionVector{a: 2}), cp(b, "h1", VersionVector{a: 1}), cp(c, "h2", VersionVector{a: 2})}, FileBehind,
			[]FileRelation{RelationLatest, RelationAncestor, RelationLatest}, a + ":2"},
		"concurrent": {[]NodeFileVersion{cp(a, "x", VersionVector{a: 2}), cp(b, "y", VersionVector{a: 1, b: 1}), cp(c, "o", VersionVector{a: 1})}, FileConcurrent,
			[]FileRelation{RelationConcurrent, RelationConcurrent, RelationAncestor}, a + ":2," + b + ":1"},
		"same vector other content": {[]NodeFileVersion{cp(a, "x", VersionVector{a: 1}), cp(b, "y", VersionVector{a: 1})}, FileConcurrent,
			[]FileRelation{RelationConcurrent, RelationConcurrent}, a + ":1"},
	} {
		state, latest := RelateVersions(c.vs)
		if state != c.state || latest.String() != c.latest || !slices.Equal(rels(c.vs), c.rels) {
			t.Errorf("%s: %s %s %v, want %s %s %v", name, state, latest, rels(c.vs), c.state, c.latest, c.rels)
		}
	}
	if st, l := RelateVersions(nil); st != FileInSync || len(l) != 0 {
		t.Errorf("empty: %s %v", st, l)
	}
	for _, r := range []VersionRule{RuleFollows, RuleConflict, RuleEditBeatsDelete, RuleMerged, RuleMirror, RuleRestored} {
		if !r.Valid() {
			t.Errorf("%s invalid", r)
		}
	}
	if VersionRule("newest").Valid() {
		t.Error("unknown rule valid")
	}
}

func TestShareFilesGolden(t *testing.T) {
	mt := t0.Add(-time.Hour)
	a, b := fixedID(PrefixNode, 1), fixedID(PrefixNode, 2)
	doc := &ShareFiles{Schema: SchemaShareFiles, ShareID: fixedID(PrefixShare, 4), Total: 1, Reporting: 2, Items: []ShareFile{{
		Path: "fares.csv", State: FileConcurrent, Members: 2, Versions: 2, Latest: VersionVector{a: 2, b: 1}, LatestModTime: &mt,
		Copies: []NodeFileVersion{
			{NodeID: a, Relation: RelationConcurrent, FileVersion: FileVersion{Path: "fares.csv", Kind: KindFile, Hash: "sha256:" + strings.Repeat("a", 64),
				Size: 5, ModTime: &mt, Version: VersionVector{a: 2}}},
			{NodeID: b, Relation: RelationConcurrent, FileVersion: FileVersion{Path: "fares.csv", Kind: KindFile, Hash: "sha256:" + strings.Repeat("b", 64),
				Size: 5, ModTime: &mt, Version: VersionVector{a: 1, b: 1}, Decision: &VersionDecision{Rule: RuleConflict, WinnerBy: WinnerMtime,
					Local: VersionVector{a: 1, b: 1}, LocalModTime: &mt, Peer: VersionVector{a: 2}, PeerNodeID: a, PeerModTime: &t0, Result: VersionVector{a: 2}, At: t0}}},
		},
	}}}
	checkGolden(t, "share_files.json", SchemaShareFiles, doc, func() any { return &ShareFiles{} })
}
