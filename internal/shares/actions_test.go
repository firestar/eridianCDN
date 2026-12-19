package shares

import (
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

func TestShareActionsLifecycle(t *testing.T) {
	f := newFixture(t)
	sh := f.share("docs")
	rw := f.node("rw", "linux", apiv1.MembershipApproved)
	snd := f.node("snd", "linux", apiv1.MembershipApproved)
	other := f.node("other", "linux", apiv1.MembershipApproved)
	if _, err := f.put(sh, rw, apiv1.ShareReadWrite, "/srv/docs", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.put(sh, snd, apiv1.ShareSendOnly, "/srv/docs", 0); err != nil {
		t.Fatal(err)
	}
	req := func(node, kind string) apiv1.ShareActionRequest {
		r := apiv1.ShareActionRequest{Schema: apiv1.SchemaShareActionRequest, NodeID: node, Path: "a.txt", Kind: apiv1.ShareActionKind(kind)}
		if kind == "restore" {
			r.VersionID = "v1"
		} else {
			r.ConflictID, r.Resolution = "c1", apiv1.ResolveKeepCopy
		}
		return r
	}
	// Only receiving members take actions; non-members never.
	_, err := f.svc.CreateAction(f.ctx, f.actor, sh.ID, req(snd.ID, "restore"))
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	_, err = f.svc.CreateAction(f.ctx, f.actor, sh.ID, req(other.ID, "restore"))
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	bad := req(rw.ID, "resolve")
	bad.Resolution = "pick"
	_, err = f.svc.CreateAction(f.ctx, f.actor, sh.ID, bad)
	wantCode(t, err, apiv1.CodeInvalidArgument)

	before := f.changes
	restore, err := f.svc.CreateAction(f.ctx, f.actor, sh.ID, req(rw.ID, "restore"))
	if err != nil || restore.State != apiv1.ActionPending || restore.Action.Kind != apiv1.ActionRestore || f.changes != before+1 {
		t.Fatalf("create %+v %v", restore, err)
	}
	resolve, err := f.svc.CreateAction(f.ctx, f.actor, sh.ID, req(rw.ID, "resolve"))
	if err != nil {
		t.Fatal(err)
	}
	list, err := f.svc.ListActions(f.ctx, sh.ID)
	if err != nil || len(list.Items) != 2 {
		t.Fatalf("list %+v %v", list, err)
	}

	// Results from another node, for unknown IDs or not final are ignored.
	at := time.Now().UTC().Truncate(time.Second)
	f.svc.RecordActionResults(f.ctx, other.ID, map[string][]apiv1.ShareActionResult{sh.ID: {{ID: restore.Action.ID, State: apiv1.ActionDone, At: at}}})
	f.svc.RecordActionResults(f.ctx, rw.ID, map[string][]apiv1.ShareActionResult{sh.ID: {{ID: resolve.Action.ID, State: apiv1.ActionPending}}})
	for _, id := range []string{restore.Action.ID, resolve.Action.ID} {
		if got, _ := f.svc.GetAction(f.ctx, sh.ID, id); got.State != apiv1.ActionPending {
			t.Fatalf("foreign or non-final result applied: %+v", got)
		}
	}
	f.svc.RecordActionResults(f.ctx, rw.ID, map[string][]apiv1.ShareActionResult{sh.ID: {
		{ID: restore.Action.ID, State: apiv1.ActionDone, At: at},
		{ID: resolve.Action.ID, State: apiv1.ActionFailed, Message: "conflict copy was edited", At: at},
	}})
	got, err := f.svc.GetAction(f.ctx, sh.ID, restore.Action.ID)
	if err != nil || got.State != apiv1.ActionDone || got.FinishedAt == nil || !got.FinishedAt.Equal(at) || got.Revision != 2 {
		t.Fatalf("done %+v %v", got, err)
	}
	if got, _ := f.svc.GetAction(f.ctx, sh.ID, resolve.Action.ID); got.State != apiv1.ActionFailed || got.Message == "" {
		t.Fatalf("failed %+v", got)
	}
	// A repeated report changes nothing.
	f.svc.RecordActionResults(f.ctx, rw.ID, map[string][]apiv1.ShareActionResult{sh.ID: {{ID: restore.Action.ID, State: apiv1.ActionFailed, At: at}}})
	if got, _ := f.svc.GetAction(f.ctx, sh.ID, restore.Action.ID); got.State != apiv1.ActionDone || got.Revision != 2 {
		t.Fatalf("finished action changed: %+v", got)
	}
	// Another share's action ID is not found under this share.
	sh2 := f.share("media")
	_, err = f.svc.GetAction(f.ctx, sh2.ID, restore.Action.ID)
	wantCode(t, err, apiv1.CodeNotFound)
}

func TestConflictAndVersionReports(t *testing.T) {
	f := newFixture(t)
	sh := f.share("docs")
	a := f.node("a", "linux", apiv1.MembershipApproved)
	b := f.node("b", "linux", apiv1.MembershipApproved)
	f.put(sh, a, apiv1.ShareReadWrite, "/srv/docs", 0)
	f.put(sh, b, apiv1.ShareReadWrite, "/srv/docs", 0)
	t1, t2 := time.Unix(1700000000, 0).UTC(), time.Unix(1700000600, 0).UTC()
	f.reports[a.ID] = map[string]apiv1.ShareReport{sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive, ConflictCount: 3,
		Conflicts:    []apiv1.ShareConflict{{ID: "c1", Path: "x.txt", CopyPath: "x.conflict-1.txt", DetectedAt: t1}},
		VersionCount: 2, RetainedBytes: 30,
		Versions: []apiv1.RetainedVersion{{ID: "v1", Path: "x.txt", Size: 10, RetainedAt: t1}, {ID: "v2", Path: "y.txt", Size: 20, RetainedAt: t2}}}}
	f.reports[b.ID] = map[string]apiv1.ShareReport{sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive, ConflictCount: 1,
		Conflicts: []apiv1.ShareConflict{{ID: "c9", Path: "z.txt", DetectedAt: t2}}}}
	cs, err := f.svc.Conflicts(f.ctx, sh.ID)
	if err != nil || cs.Total != 4 || len(cs.Items) != 2 || cs.Items[0].NodeID != b.ID || cs.Items[1].ID != "c1" {
		t.Fatalf("conflicts %+v %v", cs, err)
	}
	vs, err := f.svc.Versions(f.ctx, sh.ID, "", "")
	if err != nil || vs.Total != 2 || vs.Bytes != 30 || len(vs.Items) != 2 || vs.Items[0].ID != "v2" {
		t.Fatalf("versions %+v %v", vs, err)
	}
	vs, err = f.svc.Versions(f.ctx, sh.ID, a.ID, "x.txt")
	if err != nil || vs.Total != 1 || vs.Items[0].ID != "v1" || vs.Bytes != 10 {
		t.Fatalf("filtered versions %+v %v", vs, err)
	}
	if vs, _ := f.svc.Versions(f.ctx, sh.ID, b.ID, ""); len(vs.Items) != 0 {
		t.Fatalf("b versions %+v", vs)
	}
	_, err = f.svc.Conflicts(f.ctx, apiv1.NewID(apiv1.PrefixShare))
	wantCode(t, err, apiv1.CodeNotFound)
}
