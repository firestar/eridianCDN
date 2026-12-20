package mcpfleet_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpfleet"
)

// TestPlaygroundReads (MCP-PG-F): with a read-only credential, file
// versions and decisions across members (PG3), conflicts and retained
// versions with decisions, placement what-if over hypothetical servers
// (PG6, changes nothing) and per-share / per-server catch-up (PG7), all
// through the controller's real routes over reports standing in for
// agent heartbeats; plus argument checks and bounds.
func TestPlaygroundReads(t *testing.T) {
	f := newFixture(t)
	reader := f.connect(f.issue("reader", "cluster.read").Token)
	editor := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	owner := apiv1.Actor{Kind: apiv1.ActorUser, ID: f.owner.ID}
	src, rcv, away := f.enroll("pg-src"), f.enroll("pg-rcv"), f.enroll("pg-away")
	for _, n := range []apiv1.NodeIdentity{src, rcv, away} {
		if _, err := f.en.Approve(f.ctx, owner, n.ID, n.Revision, n.Fingerprint); err != nil {
			t.Fatal(err)
		}
	}
	res, body := f.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "docs"}, "")
	var sh apiv1.Share
	if res.StatusCode != 201 || json.Unmarshal(body, &sh) != nil {
		t.Fatalf("create share: %d %s", res.StatusCode, body)
	}
	roles := map[string]apiv1.ShareRole{src.ID: apiv1.ShareReadWrite, rcv.ID: apiv1.ShareReceiveOnly, away.ID: apiv1.ShareReadWrite}
	for _, n := range []apiv1.NodeIdentity{src, rcv, away} {
		if res, body := f.do("PUT", "/api/v1/shares/"+sh.ID+"/members/"+n.ID, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
			Role: roles[n.ID], Path: "/srv/docs"}, ""); res.StatusCode != 201 {
			t.Fatalf("member %s: %d %s", n.Name, res.StatusCode, body)
		}
	}

	now := time.Now().UTC().Truncate(time.Second)
	t1, t2 := now.Add(-2*time.Hour), now.Add(-time.Hour)
	conflict := &apiv1.VersionDecision{Rule: apiv1.RuleConflict, WinnerBy: apiv1.WinnerMtime, Local: apiv1.VersionVector{src.ID: 1},
		Peer: apiv1.VersionVector{away.ID: 1}, PeerNodeID: away.ID, Result: apiv1.VersionVector{src.ID: 1, away.ID: 1}, At: now}
	merged := apiv1.VersionVector{src.ID: 1, away.ID: 1}
	f.report(src.ID, apiv1.ConnOnline, apiv1.ShareReport{ShareID: sh.ID, State: apiv1.MemberActive, IndexSeq: 10,
		FileVersions: []apiv1.FileVersion{
			{Path: "docs/a.txt", Kind: apiv1.KindFile, Hash: "sha256:a2", Size: 20, ModTime: &t2, Version: apiv1.VersionVector{src.ID: 2}},
			{Path: "docs/c.txt", Kind: apiv1.KindFile, Hash: "sha256:c1", Size: 30, ModTime: &t1, Version: merged, Decision: conflict},
		},
		Conflicts: []apiv1.ShareConflict{{ID: "cf1", Path: "docs/c.txt", CopyPath: "docs/c.conflict.txt", CopyHash: "sha256:c0", CopySize: 29,
			WinnerHash: "sha256:c1", DetectedAt: now, Decision: conflict}},
		ConflictCount: 1})
	f.report(rcv.ID, apiv1.ConnOnline, apiv1.ShareReport{ShareID: sh.ID, State: apiv1.MemberActive,
		FileVersions: []apiv1.FileVersion{{Path: "docs/a.txt", Kind: apiv1.KindFile, Hash: "sha256:a1", Size: 10, ModTime: &t1,
			Version: apiv1.VersionVector{src.ID: 1}}},
		Versions: []apiv1.RetainedVersion{{ID: "rv1", Path: "docs/a.txt", Hash: "sha256:a0", Size: 3, ModTime: t1, Reason: apiv1.RetainedReplaced,
			RetainedAt: t2, Decision: &apiv1.VersionDecision{Rule: apiv1.RuleFollows, Local: apiv1.VersionVector{src.ID: 0},
				Peer: apiv1.VersionVector{src.ID: 1}, PeerNodeID: src.ID, At: t2}}},
		VersionCount: 1, RetainedBytes: 3,
		Catchup: &apiv1.ShareCatchup{Files: 2, Bytes: 4096, Chunks: 2, ReceivedChunks: 1,
			Sources: []apiv1.CatchupSource{{NodeID: src.ID, Seq: 7}},
			Top:     []apiv1.CatchupFile{{Path: "docs/a.txt", Size: 2048, Bytes: 2048, Chunks: 1}, {Path: "docs/b.bin", Size: 2048, Bytes: 2048, Chunks: 1}}}})
	f.report(away.ID, apiv1.ConnOffline, apiv1.ShareReport{ShareID: sh.ID, State: apiv1.MemberActive, IndexSeq: 3,
		FileVersions:  []apiv1.FileVersion{{Path: "docs/c.txt", Kind: apiv1.KindFile, Hash: "sha256:c1", Size: 30, ModTime: &t1, Version: merged}},
		Conflicts:     []apiv1.ShareConflict{{ID: "cf2", Path: "docs/old.txt", CopyPath: "docs/old.conflict.txt", CopyHash: "sha256:o0", DetectedAt: t1}},
		ConflictCount: 1,
		Catchup:       &apiv1.ShareCatchup{Sources: []apiv1.CatchupSource{{NodeID: src.ID, Seq: 10}}}})

	// PG3 files: states across members, bounded list, one path with copies
	// and the decision that settled it.
	fl := call[apiv1.ShareFiles](t, reader, "eridian_share_files", map[string]any{"share_id": sh.ID})
	if fl.Schema != apiv1.SchemaShareFiles || fl.Total != 2 || len(fl.Items) != 2 || fl.Reporting != 3 || len(fl.Silent) != 0 {
		t.Fatalf("files = %+v", fl)
	}
	states := map[string]apiv1.FileSyncState{}
	for _, it := range fl.Items {
		states[it.Path] = it.State
		if it.Copies != nil {
			t.Errorf("copies listed without path: %+v", it)
		}
	}
	if states["docs/a.txt"] != apiv1.FileBehind || states["docs/c.txt"] != apiv1.FileInSync {
		t.Fatalf("file states = %v", states)
	}
	if one := call[apiv1.ShareFiles](t, reader, "eridian_share_files", map[string]any{"share_id": sh.ID, "limit": 1}); one.Total != 2 || len(one.Items) != 1 ||
		one.Items[0].Path != "docs/a.txt" {
		t.Fatalf("files limit 1 = %+v", one)
	}
	c := call[apiv1.ShareFiles](t, reader, "eridian_share_files", map[string]any{"share_id": sh.ID, "path": "docs/c.txt"})
	if len(c.Items) != 1 || len(c.Items[0].Copies) != 2 || c.Items[0].Versions != 1 {
		t.Fatalf("one path = %+v", c)
	}
	var decided *apiv1.VersionDecision
	for _, cp := range c.Items[0].Copies {
		if cp.NodeID == src.ID {
			decided = cp.Decision
		}
		if cp.Relation != apiv1.RelationLatest {
			t.Errorf("copy %s relation %s", cp.NodeID, cp.Relation)
		}
	}
	if decided == nil || decided.Rule != apiv1.RuleConflict || decided.WinnerBy != apiv1.WinnerMtime || decided.PeerNodeID != away.ID {
		t.Fatalf("decision = %+v", decided)
	}
	a := call[apiv1.ShareFiles](t, reader, "eridian_share_files", map[string]any{"share_id": sh.ID, "path": "docs/a.txt"})
	if len(a.Items) != 1 || a.Items[0].State != apiv1.FileBehind || len(a.Items[0].Copies) != 2 || a.Items[0].Copies[1].NodeID != rcv.ID ||
		a.Items[0].Copies[1].Relation != apiv1.RelationAncestor {
		t.Fatalf("behind path = %+v", a)
	}
	if e := callErr(t, reader, "eridian_share_files", map[string]any{"share_id": sh.ID, "path": "../etc/passwd"}); e.Code != apiv1.CodeInvalidArgument || e.Field != "path" {
		t.Fatalf("bad path: %+v", e)
	}
	if e := callErr(t, reader, "eridian_share_files", map[string]any{"share_id": "nope"}); e.Code != apiv1.CodeInvalidArgument || e.Field != "share_id" {
		t.Fatalf("bad share id: %+v", e)
	}
	if e := callErr(t, reader, "eridian_share_files", map[string]any{"share_id": apiv1.NewID(apiv1.PrefixShare)}); e.Code != apiv1.CodeNotFound {
		t.Fatalf("unknown share: %+v", e)
	}

	// Conflicts with their decisions (an older agent's has none), then
	// one member's retained versions.
	cf := call[mcpfleet.ShareConflictsOutput](t, reader, "eridian_share_conflicts", map[string]any{"share_id": sh.ID})
	if cf.ConflictsTotal != 2 || cf.ConflictsMatched != 2 || len(cf.Conflicts) != 2 || cf.Versions != nil ||
		cf.Rules["conflict"] != 1 || cf.Rules["unrecorded"] != 1 || cf.WinnerBy["later_mtime"] != 1 {
		t.Fatalf("conflicts = %+v", cf)
	}
	if cf.Conflicts[0].NodeID != src.ID || cf.Conflicts[0].Decision == nil || cf.Conflicts[0].Decision.Rule != apiv1.RuleConflict {
		t.Fatalf("newest conflict = %+v", cf.Conflicts[0])
	}
	byCopy := call[mcpfleet.ShareConflictsOutput](t, reader, "eridian_share_conflicts", map[string]any{"share_id": sh.ID, "path": "docs/c.conflict.txt"})
	if byCopy.ConflictsMatched != 1 || len(byCopy.Conflicts) != 1 || byCopy.Conflicts[0].ID != "cf1" {
		t.Fatalf("conflict by copy path = %+v", byCopy)
	}
	vs := call[mcpfleet.ShareConflictsOutput](t, reader, "eridian_share_conflicts", map[string]any{"share_id": sh.ID, "node_id": rcv.ID,
		"include_versions": true})
	if vs.ConflictsTotal != 2 || vs.ConflictsMatched != 0 || len(vs.Conflicts) != 0 || vs.Versions == nil || vs.Versions.Total != 1 ||
		vs.Versions.Bytes != 3 || len(vs.Versions.Items) != 1 || vs.Versions.Items[0].Decision == nil ||
		vs.Versions.Items[0].Decision.Rule != apiv1.RuleFollows || vs.Rules["follows"] != 1 || vs.WinnerBy != nil {
		t.Fatalf("versions = %+v", vs)
	}
	if e := callErr(t, reader, "eridian_share_conflicts", map[string]any{"share_id": sh.ID, "node_id": "node-1"}); e.Code != apiv1.CodeInvalidArgument || e.Field != "node_id" {
		t.Fatalf("bad node id: %+v", e)
	}

	// PG7 catch-up per share (bounded, one member) and per server.
	sc := call[apiv1.ShareCatchupStatus](t, reader, "eridian_share_catchup", map[string]any{"share_id": sh.ID})
	if sc.Schema != apiv1.SchemaShareCatchup || sc.Total != 3 || len(sc.Items) != 3 || sc.Totals.Members != 3 || sc.Totals.Offline != 1 ||
		sc.Totals.Files != 2 || sc.Totals.Bytes != 4096 {
		t.Fatalf("share catchup = %+v", sc)
	}
	rows := map[string]apiv1.CatchupMember{}
	for _, it := range sc.Items {
		rows[it.NodeID] = it
	}
	if r := rows[rcv.ID]; r.VersionsBehind != 3 || r.Catchup == nil || r.Catchup.Files != 2 || r.Status == apiv1.CatchupCaughtUp {
		t.Fatalf("receiver row = %+v", r)
	}
	if r := rows[away.ID]; r.Status != apiv1.CatchupOffline || r.Connectivity != apiv1.ConnOffline {
		t.Fatalf("offline row = %+v", r)
	}
	if one := call[apiv1.ShareCatchupStatus](t, reader, "eridian_share_catchup", map[string]any{"share_id": sh.ID, "limit": 1}); len(one.Items) != 1 ||
		one.Total != 3 || one.Totals.Members != 3 {
		t.Fatalf("catchup limit 1 = %+v", one)
	}
	mine := call[apiv1.ShareCatchupStatus](t, reader, "eridian_share_catchup", map[string]any{"share_id": sh.ID, "node_id": rcv.ID})
	if len(mine.Items) != 1 || mine.Items[0].NodeID != rcv.ID || len(mine.Items[0].Catchup.Top) != 2 {
		t.Fatalf("one member catchup = %+v", mine)
	}
	stranger := f.enroll("pg-other")
	if e := callErr(t, reader, "eridian_share_catchup", map[string]any{"share_id": sh.ID, "node_id": stranger.ID}); e.Code != apiv1.CodeNotFound {
		t.Fatalf("non-member catchup: %+v", e)
	}
	nc := call[apiv1.NodeCatchupStatus](t, reader, "eridian_node_catchup", map[string]any{"node_id": rcv.ID})
	if nc.Schema != apiv1.SchemaNodeCatchup || nc.NodeID != rcv.ID || len(nc.Items) != 1 || nc.Items[0].ShareID != sh.ID || nc.Items[0].ShareName != "docs" {
		t.Fatalf("node catchup = %+v", nc)
	}
	if e := callErr(t, reader, "eridian_node_catchup", map[string]any{"node_id": apiv1.NewID(apiv1.PrefixNode)}); e.Code != apiv1.CodeNotFound {
		t.Fatalf("unknown node catchup: %+v", e)
	}

	// PG6 what-if: current policy (one copy, set through share_update),
	// another policy or full replication, hypothetical servers in a site,
	// copies compared; nothing changes.
	edit := map[string]any{"share_id": sh.ID, "placement": map[string]any{"copies": 1}}
	up := call[change[mcpfleet.ShareImpact, apiv1.Share]](t, editor, "eridian_share_update", edit)
	edit["mode"], edit["confirmation"] = "apply", up.Confirmation
	ua := call[change[mcpfleet.ShareImpact, apiv1.Share]](t, editor, "eridian_share_update", edit)
	if !ua.Applied {
		t.Fatalf("set placement: %+v", ua)
	}
	res, body = f.do("POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "SFO"}, "")
	var site apiv1.Site
	if res.StatusCode != 201 || json.Unmarshal(body, &site) != nil {
		t.Fatalf("create site: %d %s", res.StatusCode, body)
	}
	w := call[apiv1.PlacementWhatIf](t, reader, "eridian_share_placement_whatif", map[string]any{"share_id": sh.ID,
		"extra_servers": []any{map[string]any{"site_id": site.ID, "count": 2}}, "compare_copies": []any{1, 2, 0}})
	if w.Schema != apiv1.SchemaPlacementWhatIf || w.ShareID != sh.ID || w.HypotheticalServers != 2 || w.Plan.Mode != apiv1.PlacementHashed ||
		w.Plan.Placement.Copies != 1 || len(w.Scenarios) != 3 || w.Scenarios[0].Copies != 1 || w.Scenarios[1].Copies != 2 ||
		w.Scenarios[2].Copies != 0 || w.Scenarios[2].Mode != apiv1.PlacementFull {
		t.Fatalf("what-if = %+v", w)
	}
	hyp, sfo := 0, false
	for _, z := range w.Plan.Zones {
		sfo = sfo || (z.SiteID == site.ID && z.Available == 2)
		for _, n := range z.Nodes {
			if n.Hypothetical {
				hyp++
			}
		}
	}
	if hyp != 2 || !sfo {
		t.Fatalf("what-if plan: %d hypothetical servers, SFO zone %v: %+v", hyp, sfo, w.Plan.Zones)
	}
	if full := call[apiv1.PlacementWhatIf](t, reader, "eridian_share_placement_whatif", map[string]any{"share_id": sh.ID, "full_replication": true}); full.Plan.Mode != apiv1.PlacementFull || full.HypotheticalServers != 0 {
		t.Fatalf("full what-if = %+v", full)
	}
	if two := call[apiv1.PlacementWhatIf](t, reader, "eridian_share_placement_whatif", map[string]any{"share_id": sh.ID, "placement": map[string]any{"copies": 2}}); two.Plan.Placement.Copies != 2 {
		t.Fatalf("two-copy what-if = %+v", two.Plan.Placement)
	}
	var cur apiv1.Share
	_, body = f.do("GET", "/api/v1/shares/"+sh.ID, nil, "")
	_ = json.Unmarshal(body, &cur)
	if cur.Revision != ua.Result.Revision || cur.Policy.Placement == nil || cur.Policy.Placement.Copies != 1 {
		t.Fatalf("what-if changed the share: %+v", cur)
	}
	for _, bad := range []struct {
		args  map[string]any
		field string
	}{
		{map[string]any{"share_id": sh.ID, "compare_copies": []any{1, 1}}, "compare_copies[1]"},
		{map[string]any{"share_id": sh.ID, "full_replication": true, "placement": map[string]any{"copies": 1}}, "full_replication"},
		{map[string]any{"share_id": sh.ID, "extra_servers": []any{map[string]any{"site_id": "sfo", "count": 1}}}, "extra_servers[0].site_id"},
	} {
		if e := callErr(t, reader, "eridian_share_placement_whatif", bad.args); e.Code != apiv1.CodeInvalidArgument || e.Field != bad.field {
			t.Errorf("what-if %v: %+v", bad.args, e)
		}
	}
	// Schema bounds: counts and copy numbers are limited before any call.
	for _, args := range []map[string]any{
		{"share_id": sh.ID, "extra_servers": []any{map[string]any{"site_id": site.ID, "count": 0}}},
		{"share_id": sh.ID, "compare_copies": []any{17}},
	} {
		if res, raw := callRaw(t, reader, "eridian_share_placement_whatif", args); !res.IsError || !strings.Contains(raw, "invalid") {
			t.Errorf("what-if %v accepted: %s", args, raw)
		}
	}
	if e := callErr(t, reader, "eridian_share_placement_whatif", map[string]any{"share_id": sh.ID,
		"extra_servers": []any{map[string]any{"site_id": apiv1.NewID(apiv1.PrefixSite), "count": 1}}}); e.Code == "" {
		t.Fatalf("unknown site accepted: %+v", e)
	}
}
