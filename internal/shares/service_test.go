package shares

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/store"
)

type fakeReports map[string]map[string]apiv1.ShareReport

func (f fakeReports) ShareReports(id string) (map[string]apiv1.ShareReport, time.Time) {
	r, ok := f[id]
	if !ok {
		return nil, time.Time{}
	}
	return r, time.Unix(1700000000, 0).UTC()
}

type fixture struct {
	t       *testing.T
	ctx     context.Context
	st      *store.Store
	svc     *Service
	reports fakeReports
	changes int
	actor   apiv1.Actor
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: context.Background(), reports: fakeReports{},
		actor: apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}}
	st, err := store.Open(f.ctx, filepath.Join(t.TempDir(), store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st
	f.svc = New(auth.Static(st), Options{Reports: f.reports, Changed: func() { f.changes++ }})
	return f
}

// node stores an approved node resource for goos.
func (f *fixture) node(name, goos string, m apiv1.MembershipState) apiv1.NodeIdentity {
	f.t.Helper()
	n := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: name, Hostname: name,
		Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: goos, Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleAgent}, Membership: m, Delivery: apiv1.DeliveryHeld, Version: "test",
		EnrolledAt: time.Now().UTC(), Revision: 1}
	if err := n.Validate(); err != nil {
		f.t.Fatal(err)
	}
	b, _ := json.Marshal(n)
	if err := f.st.Update(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceNode, n.ID, b, store.Change{Actor: f.actor, Summary: "test node"})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) share(name string) apiv1.Share {
	f.t.Helper()
	sh, err := f.svc.CreateShare(f.ctx, f.actor, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: name})
	if err != nil {
		f.t.Fatal(err)
	}
	return sh
}

func (f *fixture) put(sh apiv1.Share, n apiv1.NodeIdentity, role apiv1.ShareRole, path string, rev uint64) (apiv1.ShareMember, error) {
	return f.svc.PutMember(f.ctx, f.actor, sh.ID, n.ID, rev, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest, Role: role, Path: path})
}

func wantCode(t *testing.T, err error, code apiv1.Code) {
	t.Helper()
	if apiv1.CodeOf(err) != code {
		t.Fatalf("got %v, want %s", err, code)
	}
}

func TestShareCRUD(t *testing.T) {
	f := newFixture(t)
	sh := f.share("web")
	if sh.Policy.Schedule.Mode != apiv1.ScheduleContinuous || sh.Policy.Retention.Days != 14 || sh.Revision != 1 {
		t.Fatalf("defaults: %+v", sh)
	}
	_, err := f.svc.CreateShare(f.ctx, f.actor, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "WEB"})
	wantCode(t, err, apiv1.CodeAlreadyExists)
	bad := apiv1.SharePolicy{Schedule: apiv1.ShareSchedule{Mode: "sometimes"}}
	_, err = f.svc.CreateShare(f.ctx, f.actor, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "x", Policy: &bad})
	wantCode(t, err, apiv1.CodeInvalidArgument)

	pol := apiv1.SharePolicy{Schedule: apiv1.ShareSchedule{Mode: apiv1.ScheduleWindows, Windows: []apiv1.ScheduleWindow{{Start: "01:00", End: "05:00"}}},
		Bandwidth: apiv1.ShareBandwidth{PerTransfer: 1 << 20}, Retention: apiv1.ShareRetention{Days: 30, Versions: 5}, Exclusions: []string{"*.tmp"}}
	req := apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web", Description: "site", Policy: &pol}
	_, err = f.svc.UpdateShare(f.ctx, f.actor, sh.ID, 0, req)
	wantCode(t, err, apiv1.CodeFailedPrecondition) // If-Match required
	_, err = f.svc.UpdateShare(f.ctx, f.actor, sh.ID, 7, req)
	wantCode(t, err, apiv1.CodeRevisionMismatch)
	up, err := f.svc.UpdateShare(f.ctx, f.actor, sh.ID, 1, req)
	if err != nil || up.Revision != 2 || up.Policy.Bandwidth.PerTransfer != 1<<20 || up.Description != "site" {
		t.Fatalf("update: %+v %v", up, err)
	}
	// Same content: no new revision. Nil policy keeps the policy.
	same, err := f.svc.UpdateShare(f.ctx, f.actor, sh.ID, 2, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web", Description: "site"})
	if err != nil || same.Revision != 2 || same.Policy.Retention.Days != 30 {
		t.Fatalf("no-op update: %+v %v", same, err)
	}
	p, err := f.svc.PauseShare(f.ctx, f.actor, sh.ID, 2, apiv1.SharePause{Schema: apiv1.SchemaSharePause, Paused: true, Reason: "maintenance"})
	if err != nil || !p.Paused || p.PauseReason != "maintenance" || p.Revision != 3 {
		t.Fatalf("pause: %+v %v", p, err)
	}
	if p, err = f.svc.PauseShare(f.ctx, f.actor, sh.ID, 3, apiv1.SharePause{Schema: apiv1.SchemaSharePause, Paused: true}); err != nil || p.Revision != 3 {
		t.Fatalf("repeat pause: %+v %v", p, err)
	}
	evs, _ := f.st.Events(f.ctx, store.EventQuery{Type: "share.paused"})
	if len(evs) != 1 || evs[0].Subject.ID != sh.ID {
		t.Fatalf("pause events: %+v", evs)
	}
	list, err := f.svc.ListShares(f.ctx, "", 0)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}

	// Delete is refused while members exist.
	n := f.node("a", "linux", apiv1.MembershipApproved)
	m, err := f.put(sh, n, apiv1.ShareReadWrite, "/srv/web", 0)
	if err != nil {
		t.Fatal(err)
	}
	wantCode(t, f.svc.DeleteShare(f.ctx, f.actor, sh.ID, 3), apiv1.CodeFailedPrecondition)
	if err := f.svc.DeleteMember(f.ctx, f.actor, sh.ID, n.ID, m.Revision); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteShare(f.ctx, f.actor, sh.ID, 3); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.GetShare(f.ctx, sh.ID)
	wantCode(t, err, apiv1.CodeNotFound)
}

func TestMemberPathsAndOverlap(t *testing.T) {
	f := newFixture(t)
	web, img, logs := f.share("web"), f.share("img"), f.share("logs")
	lin := f.node("lin", "linux", apiv1.MembershipApproved)
	win := f.node("win", "windows", apiv1.MembershipPending) // may be pre-assigned before approval
	gone := f.node("gone", "linux", apiv1.MembershipRevoked)

	m, err := f.put(web, lin, apiv1.ShareReadWrite, "/srv/web", 0)
	if err != nil || m.Revision != 1 || m.OS != "linux" || m.Status == nil || m.Status.State != apiv1.MemberPending {
		t.Fatalf("create: %+v %v", m, err)
	}
	_, err = f.put(web, lin, apiv1.ShareReadWrite, "/srv/web", 0)
	wantCode(t, err, apiv1.CodeFailedPrecondition) // exists; If-Match needed

	// Nested either way, or the same folder, is refused on one node.
	for _, p := range []string{"/srv/web", "/srv/web/img", "/srv"} {
		_, err = f.put(img, lin, apiv1.ShareReadWrite, p, 0)
		wantCode(t, err, apiv1.CodeFailedPrecondition)
		if e := err.(*apiv1.Error); e.Field != "path" || e.Details["share_id"] != web.ID {
			t.Fatalf("overlap error: %+v", e)
		}
	}
	// Sibling folders and the same path on another node are fine.
	if _, err := f.put(img, lin, apiv1.ShareReceiveOnly, "/srv/website", 0); err != nil {
		t.Fatal(err)
	}
	// Invalid for the node's platform.
	for _, p := range []string{`D:\Sync\logs`, "relative", "/proc/logs", "/srv/logs/", "/"} {
		_, err = f.put(logs, lin, apiv1.ShareReadWrite, p, 0)
		wantCode(t, err, apiv1.CodeInvalidArgument)
	}
	// Windows paths are canonicalized and compared case-insensitively.
	wm, err := f.put(web, win, apiv1.ShareSendOnly, "d:/Sync/Web", 0)
	if err != nil || wm.Path != `D:\Sync\Web` || wm.OS != "windows" {
		t.Fatalf("windows: %+v %v", wm, err)
	}
	_, err = f.put(img, win, apiv1.ShareReadWrite, `D:\sync\web\img`, 0)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	_, err = f.put(logs, win, apiv1.ShareReadWrite, "/srv/logs", 0)
	wantCode(t, err, apiv1.CodeInvalidArgument)
	// Revoked nodes and unknown nodes/shares are refused.
	_, err = f.put(logs, gone, apiv1.ShareReadWrite, "/srv/logs", 0)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	_, err = f.svc.PutMember(f.ctx, f.actor, logs.ID, apiv1.NewID(apiv1.PrefixNode), 0,
		apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest, Role: apiv1.ShareReadWrite, Path: "/srv/x"})
	wantCode(t, err, apiv1.CodeNotFound)
	_, err = f.svc.PutMember(f.ctx, f.actor, apiv1.NewID(apiv1.PrefixShare), lin.ID, 0,
		apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest, Role: apiv1.ShareReadWrite, Path: "/srv/x"})
	wantCode(t, err, apiv1.CodeNotFound)

	// Moving web's folder is checked against the other memberships too,
	// never against itself.
	m2, err := f.put(web, lin, apiv1.ShareReceiveOnly, "/srv/web2", 1)
	if err != nil || m2.Revision != 2 || m2.Role != apiv1.ShareReceiveOnly {
		t.Fatalf("move: %+v %v", m2, err)
	}
	_, err = f.put(web, lin, apiv1.ShareReceiveOnly, "/srv/website/x", 2)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	// Unchanged replace: no new revision.
	if m3, err := f.put(web, lin, apiv1.ShareReceiveOnly, "/srv/web2", 2); err != nil || m3.Revision != 2 {
		t.Fatalf("no-op: %+v %v", m3, err)
	}
	pm, err := f.svc.PauseMember(f.ctx, f.actor, web.ID, lin.ID, 2, apiv1.SharePause{Schema: apiv1.SchemaSharePause, Paused: true})
	if err != nil || !pm.Paused || pm.Revision != 3 || pm.Path != "/srv/web2" {
		t.Fatalf("pause member: %+v %v", pm, err)
	}
	_, err = f.svc.PauseMember(f.ctx, f.actor, web.ID, lin.ID, 2, apiv1.SharePause{Schema: apiv1.SchemaSharePause})
	wantCode(t, err, apiv1.CodeRevisionMismatch)

	nodeShares, err := f.svc.ListNodeMembers(f.ctx, lin.ID)
	if err != nil || len(nodeShares) != 2 {
		t.Fatalf("node members: %+v %v", nodeShares, err)
	}
	members, cursor, err := f.svc.ListMembers(f.ctx, web.ID, "", 1)
	if err != nil || len(members) != 1 || cursor == "" {
		t.Fatalf("page 1: %+v %q %v", members, cursor, err)
	}
	rest, cursor2, err := f.svc.ListMembers(f.ctx, web.ID, cursor, 1)
	if err != nil || len(rest) != 1 || rest[0].NodeID == members[0].NodeID {
		t.Fatalf("page 2: %+v %q %v", rest, cursor2, err)
	}
	if last, _, err := f.svc.ListMembers(f.ctx, web.ID, cursor2, 1); err != nil || len(last) != 0 {
		t.Fatalf("page 3: %+v %v", last, err)
	}
}

func TestAssignIsAllOrNothing(t *testing.T) {
	f := newFixture(t)
	web, other := f.share("web"), f.share("other")
	a, b, c := f.node("a", "linux", apiv1.MembershipApproved), f.node("b", "linux", apiv1.MembershipApproved), f.node("c", "windows", apiv1.MembershipApproved)
	if _, err := f.put(other, c, apiv1.ShareReadWrite, `E:\data`, 0); err != nil {
		t.Fatal(err)
	}
	before := f.changes
	// c's folder overlaps share "other": nothing at all is written.
	_, err := f.svc.Assign(f.ctx, f.actor, web.ID, apiv1.ShareAssignment{Schema: apiv1.SchemaShareAssignment, Assign: []apiv1.ShareAssignmentItem{
		{NodeID: a.ID, Role: apiv1.ShareReceiveOnly, Path: "/srv/web"},
		{NodeID: b.ID, Role: apiv1.ShareReceiveOnly, Path: "/srv/web"},
		{NodeID: c.ID, Role: apiv1.ShareReceiveOnly, Path: `E:\data\web`},
	}})
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	if e := err.(*apiv1.Error); e.Field != "assign[2].path" {
		t.Fatalf("field: %q", e.Field)
	}
	if ms, _, _ := f.svc.ListMembers(f.ctx, web.ID, "", 0); len(ms) != 0 || f.changes != before {
		t.Fatalf("partial assignment written: %+v", ms)
	}
	res, err := f.svc.Assign(f.ctx, f.actor, web.ID, apiv1.ShareAssignment{Schema: apiv1.SchemaShareAssignment, Assign: []apiv1.ShareAssignmentItem{
		{NodeID: a.ID, Role: apiv1.ShareReceiveOnly, Path: "/srv/web"},
		{NodeID: b.ID, Role: apiv1.ShareReceiveOnly, Path: "/srv/web"},
		{NodeID: c.ID, Role: apiv1.ShareReceiveOnly, Path: `D:/Sync/web`},
	}})
	if err != nil || len(res.Members) != 3 || res.Members[2].Path != `D:\Sync\web` {
		t.Fatalf("assign: %+v %v", res, err)
	}
	// Re-assigning the same is a no-op; removal plus a new folder for
	// "other" on c inside web's old folder works because removals go first.
	res, err = f.svc.Assign(f.ctx, f.actor, web.ID, apiv1.ShareAssignment{Schema: apiv1.SchemaShareAssignment,
		Assign: []apiv1.ShareAssignmentItem{{NodeID: a.ID, Role: apiv1.ShareReceiveOnly, Path: "/srv/web"}},
		Remove: []string{c.ID, apiv1.NewID(apiv1.PrefixNode)}})
	if err != nil || len(res.Members) != 0 || len(res.Removed) != 1 || res.Removed[0] != c.ID {
		t.Fatalf("reassign: %+v %v", res, err)
	}
	ms, _, _ := f.svc.ListMembers(f.ctx, web.ID, "", 0)
	if len(ms) != 2 {
		t.Fatalf("members after removal: %+v", ms)
	}
}

func TestMemberStatus(t *testing.T) {
	f := newFixture(t)
	sh := f.share("web")
	n := f.node("a", "linux", apiv1.MembershipApproved)
	m, err := f.put(sh, n, apiv1.ShareReadWrite, "/srv/web", 0)
	if err != nil {
		t.Fatal(err)
	}
	if m.Status.State != apiv1.MemberPending || m.Status.ReportedAt != nil {
		t.Fatalf("no heartbeat: %+v", m.Status)
	}
	f.reports[n.ID] = map[string]apiv1.ShareReport{}
	if m, _ = f.svc.GetMember(f.ctx, sh.ID, n.ID); m.Status.State != apiv1.MemberPending || m.Status.ReportedAt == nil {
		t.Fatalf("not applied yet: %+v", m.Status)
	}
	f.reports[n.ID][sh.ID] = apiv1.ShareReport{ShareID: sh.ID, MemberRevision: 1, State: apiv1.MemberRejected, Message: "not writable"}
	if m, _ = f.svc.GetMember(f.ctx, sh.ID, n.ID); m.Status.State != apiv1.MemberRejected || m.Status.Message != "not writable" {
		t.Fatalf("rejected: %+v", m.Status)
	}
	if m, err = f.put(sh, n, apiv1.ShareReadWrite, "/srv/web2", 1); err != nil || m.Status.State != apiv1.MemberPending || m.Status.ReportedRevision != 1 {
		t.Fatalf("stale report: %+v %v", m.Status, err)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("member document: %v", err)
	}
}

// TestMembershipNeverPublishes: no share or membership operation changes a
// node (delivery stays held, revision unchanged) or writes anything but
// share and share_member records and their events.
func TestMembershipNeverPublishes(t *testing.T) {
	f := newFixture(t)
	n := f.node("a", "linux", apiv1.MembershipApproved)
	seq0, _ := lastSeq(f)
	sh := f.share("web")
	m, err := f.put(sh, n, apiv1.ShareReadWrite, "/srv/web", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.PauseShare(f.ctx, f.actor, sh.ID, 1, apiv1.SharePause{Schema: apiv1.SchemaSharePause, Paused: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.put(sh, n, apiv1.ShareReceiveOnly, "/srv/web", m.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Assign(f.ctx, f.actor, sh.ID, apiv1.ShareAssignment{Schema: apiv1.SchemaShareAssignment, Remove: []string{n.ID}}); err != nil {
		t.Fatal(err)
	}
	evs, err := f.st.Events(f.ctx, store.EventQuery{After: seq0, Limit: 1000})
	if err != nil || len(evs) == 0 {
		t.Fatalf("events: %v", err)
	}
	for _, ev := range evs {
		if !strings.HasPrefix(ev.Type, "share.") && !strings.HasPrefix(ev.Type, "share_member.") {
			t.Errorf("membership change produced %s", ev.Type)
		}
		if ev.Subject.Kind != apiv1.ResourceShare && ev.Subject.Kind != apiv1.ResourceShareMember {
			t.Errorf("event about %s %s", ev.Subject.Kind, ev.Subject.ID)
		}
	}
	err = f.st.View(f.ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceNode, n.ID)
		if err != nil {
			return err
		}
		var got apiv1.NodeIdentity
		json.Unmarshal(res.Data, &got)
		if res.Revision != 1 || got.Delivery != apiv1.DeliveryHeld || got.Serving() {
			t.Errorf("node changed: rev %d delivery %s", res.Revision, got.Delivery)
		}
		svcs, err := r.List(apiv1.ResourceService, "", 10)
		if err != nil || len(svcs) != 0 {
			t.Errorf("services created: %v %v", svcs, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func lastSeq(f *fixture) (seq uint64, err error) {
	err = f.st.View(f.ctx, func(r *store.ReadTx) error {
		seq, err = r.LastSeq()
		return err
	})
	return seq, err
}
