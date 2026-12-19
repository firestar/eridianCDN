package v1

import (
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
