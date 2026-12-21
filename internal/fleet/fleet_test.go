package fleet

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/shares"
	"eridian/internal/store"
)

type fixture struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store
	en    *enroll.Service
	ctl   *control.Service
	sh    *shares.Service
	fl    *Service
	owner apiv1.Actor
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(dir, store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &fixture{t: t, ctx: ctx, st: st, owner: apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}}
	f.en = enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, "ca")})
	if err := f.en.Start(); err != nil {
		t.Fatal(err)
	}
	f.ctl = control.New(auth.Static(st), control.Options{})
	if err := f.ctl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	f.sh = shares.New(auth.Static(st), shares.Options{Reports: f.ctl})
	f.fl = New(auth.Static(st), f.ctl, f.en, f.sh, Options{})
	return f
}

// enrollN registers n pending nodes named prefix-000.. through the real
// enrollment path (invitation + key), without TLS.
func (f *fixture) enrollN(prefix string, n int, os string) []apiv1.NodeIdentity {
	f.t.Helper()
	out := make([]apiv1.NodeIdentity, 0, n)
	for i := 0; i < n; i++ {
		inv, err := f.en.CreateInvitation(f.ctx, f.owner, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, ExpiresIn: 3600})
		if err != nil {
			f.t.Fatal(err)
		}
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			f.t.Fatal(err)
		}
		host := fmt.Sprintf("%s-%03d", prefix, i)
		e, _, err := f.en.Enroll(f.ctx, key.Public(), apiv1.EnrollRequest{Schema: apiv1.SchemaEnrollRequest, Token: inv.Token,
			Hostname: host, Platform: apiv1.Platform{OS: os, Arch: "amd64"}, Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge},
			Version: "1.0.0"}, "127.0.0.1")
		if err != nil {
			f.t.Fatal(err)
		}
		node, err := f.en.GetNode(f.ctx, e.NodeID)
		if err != nil {
			f.t.Fatal(err)
		}
		out = append(out, node)
	}
	return out
}

func targets(nodes []apiv1.NodeIdentity, fp bool) []apiv1.FleetActionTarget {
	out := make([]apiv1.FleetActionTarget, len(nodes))
	for i, n := range nodes {
		out[i] = apiv1.FleetActionTarget{ID: n.ID, Revision: n.Revision}
		if fp {
			out[i].Fingerprint = n.Fingerprint
		}
	}
	return out
}

func (f *fixture) apply(a apiv1.FleetAction) apiv1.FleetActionResult {
	f.t.Helper()
	a.Schema = apiv1.SchemaFleetAction
	res, err := f.fl.Apply(f.ctx, f.owner, a)
	if err != nil {
		f.t.Fatal(err)
	}
	return res
}

func (f *fixture) list(q apiv1.FleetQuery, after string, limit int) apiv1.FleetPage {
	f.t.Helper()
	p, err := f.fl.List(f.ctx, q, after, limit)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// all pages through the inventory and returns every item.
func (f *fixture) all(q apiv1.FleetQuery, limit int) ([]apiv1.FleetNode, int) {
	f.t.Helper()
	var (
		items []apiv1.FleetNode
		after string
		pages int
	)
	for {
		p := f.list(q, after, limit)
		pages++
		items = append(items, p.Items...)
		if p.NextCursor == "" {
			return items, pages
		}
		if len(p.Items) != limit {
			f.t.Fatalf("non-final page has %d items, want %d", len(p.Items), limit)
		}
		after = p.NextCursor
	}
}

func (f *fixture) current(nodes []apiv1.NodeIdentity) []apiv1.NodeIdentity {
	f.t.Helper()
	out := make([]apiv1.NodeIdentity, len(nodes))
	for i, n := range nodes {
		c, err := f.en.GetNode(f.ctx, n.ID)
		if err != nil {
			f.t.Fatal(err)
		}
		out[i] = c
	}
	return out
}

func TestListFiltersAndPaging(t *testing.T) {
	f := newFixture(t)
	lin := f.enrollN("sfo-edge", 23, "linux")
	win := f.enrollN("nyc-win", 7, "windows")
	site, err := f.ctl.CreateSite(f.ctx, f.owner, apiv1.SiteRequest{Name: "SFO"})
	if err != nil {
		t.Fatal(err)
	}
	group, err := f.ctl.CreateGroup(f.ctx, f.owner, apiv1.GroupRequest{Name: "canary"})
	if err != nil {
		t.Fatal(err)
	}
	if res := f.apply(apiv1.FleetAction{Action: apiv1.FleetApprove, Nodes: targets(lin, true)}); res.Succeeded != len(lin) || res.Failed != 0 {
		t.Fatalf("approve: %+v", res)
	}
	lin = f.current(lin)
	if res := f.apply(apiv1.FleetAction{Action: apiv1.FleetSetSite, SiteID: site.ID, Nodes: targets(lin[:10], false)}); res.Succeeded != 10 {
		t.Fatalf("set site: %+v", res)
	}
	lin = f.current(lin)
	if res := f.apply(apiv1.FleetAction{Action: apiv1.FleetAddGroup, GroupID: group.ID, Nodes: targets(lin[5:15], false)}); res.Succeeded != 10 {
		t.Fatalf("add group: %+v", res)
	}
	lin = f.current(lin)
	if lin[5].SiteID != site.ID || len(lin[5].GroupIDs) != 1 || lin[12].SiteID != "" || lin[12].GroupIDs[0] != group.ID {
		t.Fatalf("assignment: %+v %+v", lin[5], lin[12])
	}
	sh, err := f.sh.CreateShare(f.ctx, f.owner, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "assets"})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range lin[:3] {
		if _, err := f.sh.PutMember(f.ctx, f.owner, sh.ID, n.ID, 0, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
			Role: apiv1.ShareReadWrite, Path: "/srv/assets"}); err != nil {
			t.Fatal(err)
		}
	}

	items, pages := f.all(apiv1.FleetQuery{}, 7)
	if len(items) != 30 || pages != 5 {
		t.Fatalf("all: %d items in %d pages", len(items), pages)
	}
	for i := 1; i < len(items); i++ {
		if sortKey(items[i-1].Node) >= sortKey(items[i].Node) {
			t.Fatalf("not sorted at %d: %s >= %s", i, items[i-1].Node.Name, items[i].Node.Name)
		}
	}
	if items[0].Node.Name != "nyc-win-000" || items[0].Health.Connectivity != apiv1.ConnUnknown {
		t.Fatalf("first: %+v", items[0])
	}

	yes := true
	for name, c := range map[string]struct {
		q    apiv1.FleetQuery
		want int
	}{
		"site":        {apiv1.FleetQuery{SiteID: site.ID}, 10},
		"no site":     {apiv1.FleetQuery{SiteID: apiv1.FleetSiteNone}, 20},
		"group":       {apiv1.FleetQuery{GroupID: group.ID}, 10},
		"site+group":  {apiv1.FleetQuery{SiteID: site.ID, GroupID: group.ID}, 5},
		"pending":     {apiv1.FleetQuery{Membership: apiv1.MembershipPending}, 7},
		"windows":     {apiv1.FleetQuery{OS: "windows"}, 7},
		"search":      {apiv1.FleetQuery{Q: "SFO-EDGE-01"}, 10},
		"search id":   {apiv1.FleetQuery{Q: win[3].ID}, 1},
		"share":       {apiv1.FleetQuery{ShareID: sh.ID}, 3},
		"maintenance": {apiv1.FleetQuery{Maintenance: &yes}, 0},
		"reach node":  {apiv1.FleetQuery{Reach: apiv1.ReachNodeDials}, 30},
		"reach ctl":   {apiv1.FleetQuery{Reach: apiv1.ReachControllerDials}, 0},
		"role":        {apiv1.FleetQuery{Role: apiv1.RoleEdge}, 30},
		"version":     {apiv1.FleetQuery{Version: "1.0.0"}, 30},
		"offline":     {apiv1.FleetQuery{Connectivity: apiv1.ConnOffline}, 0},
	} {
		p := f.list(c.q, "", 4)
		got, _ := f.all(c.q, 4)
		if p.Matching != c.want || len(got) != c.want {
			t.Errorf("%s: matching %d, paged %d, want %d", name, p.Matching, len(got), c.want)
		}
		if p.Total != 30 {
			t.Errorf("%s: total %d", name, p.Total)
		}
	}
	p := f.list(apiv1.FleetQuery{ShareID: sh.ID}, "", 0)
	for _, it := range p.Items {
		if it.Shares != 1 || it.Schema != apiv1.SchemaFleetNode {
			t.Fatalf("share count: %+v", it)
		}
	}
	if p.Counts.Pending != 7 || p.Counts.Approved != 23 || p.Counts.Held != 30 || p.Counts.Unknown != 30 || p.Counts.NodeDials != 30 || p.Counts.ControllerDials != 0 {
		t.Fatalf("counts: %+v", p.Counts)
	}
	if len(p.Versions) != 1 || p.Versions[0] != "1.0.0" {
		t.Fatalf("versions: %v", p.Versions)
	}
	for _, bad := range []apiv1.FleetQuery{{SiteID: "x"}, {Membership: "gone"}, {Role: apiv1.RoleController}, {OS: "plan9"}} {
		if _, err := f.fl.List(f.ctx, bad, "", 0); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
			t.Errorf("query %+v: %v", bad, err)
		}
	}
	if _, err := f.fl.List(f.ctx, apiv1.FleetQuery{}, "!!", 0); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Errorf("bad cursor: %v", err)
	}
}

func TestBulkLifecycle(t *testing.T) {
	f := newFixture(t)
	nodes := f.enrollN("edge", 6, "linux")

	// Approve needs the confirmed fingerprint; a wrong one fails only
	// that node.
	tg := targets(nodes, true)
	tg[2].Fingerprint = "sha256:" + fmt.Sprintf("%064x", 7)
	res := f.apply(apiv1.FleetAction{Action: apiv1.FleetApprove, Nodes: tg})
	if res.Succeeded != 5 || res.Failed != 1 || res.Items[2].OK || res.Items[2].Error.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("approve: %+v", res)
	}
	if !res.Items[0].Changed || res.Items[0].Revision != nodes[0].Revision+1 {
		t.Fatalf("approve item: %+v", res.Items[0])
	}
	// Bulk approve without fingerprints is rejected outright.
	if _, err := f.fl.Apply(f.ctx, f.owner, apiv1.FleetAction{Schema: apiv1.SchemaFleetAction, Action: apiv1.FleetApprove,
		Nodes: targets(nodes, false)}); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("approve without fingerprints: %v", err)
	}
	// Reject the unconfirmed one.
	cur := f.current(nodes)
	if res := f.apply(apiv1.FleetAction{Action: apiv1.FleetRevoke, Nodes: targets(cur[2:3], false)}); res.Succeeded != 1 {
		t.Fatalf("reject: %+v", res)
	}
	approved := append(f.current(nodes[:2]), f.current(nodes[3:])...)

	// Stale revision: only that node fails.
	stale := targets(approved, false)
	stale[1].Revision--
	res = f.apply(apiv1.FleetAction{Action: apiv1.FleetRelease, Reason: "rollout", Nodes: stale})
	if res.Succeeded != 4 || res.Items[1].Error.Code != apiv1.CodeRevisionMismatch {
		t.Fatalf("release: %+v", res)
	}
	approved = f.current(approved)
	// Idempotent: releasing again succeeds unchanged.
	res = f.apply(apiv1.FleetAction{Action: apiv1.FleetRelease, Nodes: targets(approved, false)})
	if res.Succeeded != 5 || res.Items[0].Changed || !res.Items[1].Changed {
		t.Fatalf("release again: %+v", res)
	}
	approved = f.current(approved)
	if res := f.apply(apiv1.FleetAction{Action: apiv1.FleetMaintenanceOn, Nodes: targets(approved[:2], false)}); res.Succeeded != 2 {
		t.Fatalf("maintenance: %+v", res)
	}
	approved = f.current(approved)
	if !approved[0].Maintenance || approved[2].Maintenance {
		t.Fatal("maintenance not applied")
	}

	// Decommission refuses active nodes: drain and hold first.
	res = f.apply(apiv1.FleetAction{Action: apiv1.FleetDecommission, Nodes: targets(approved[3:], false)})
	if res.Failed != 2 || res.Items[0].Error.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("decommission active: %+v", res)
	}
	if res := f.apply(apiv1.FleetAction{Action: apiv1.FleetDrain, Nodes: targets(approved[3:], false)}); res.Succeeded != 2 {
		t.Fatalf("drain: %+v", res)
	}
	drained := f.current(approved[3:])
	if drained[0].Delivery != apiv1.DeliveryDraining {
		t.Fatalf("drain: %+v", drained[0])
	}
	// Draining a held node is refused per node.
	if res := f.apply(apiv1.FleetAction{Action: apiv1.FleetDrain, Nodes: targets(f.current(cur[2:3]), false)}); res.Failed != 1 {
		t.Fatalf("drain held: %+v", res)
	}
	if res := f.apply(apiv1.FleetAction{Action: apiv1.FleetHold, Nodes: targets(drained, false)}); res.Succeeded != 2 {
		t.Fatalf("hold: %+v", res)
	}
	drained = f.current(drained)

	sh, err := f.sh.CreateShare(f.ctx, f.owner, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.sh.PutMember(f.ctx, f.owner, sh.ID, drained[0].ID, 0, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
		Role: apiv1.ShareReadWrite, Path: "/srv/web"}); err != nil {
		t.Fatal(err)
	}
	res = f.apply(apiv1.FleetAction{Action: apiv1.FleetDecommission, Reason: "hardware retired", Nodes: targets(drained, false)})
	if res.Succeeded != 2 || res.Items[0].Detail != "removed 1 share memberships" {
		t.Fatalf("decommission: %+v", res)
	}
	gone := f.current(drained)
	if gone[0].Membership != apiv1.MembershipDecommissioned || gone[0].PeerAddress != "" {
		t.Fatalf("decommissioned: %+v", gone[0])
	}
	if m, _ := f.sh.ListNodeMembers(f.ctx, gone[0].ID); len(m) != 0 {
		t.Fatalf("memberships kept: %+v", m)
	}
	// Decommissioned nodes are hidden unless asked for; no further ops.
	p := f.list(apiv1.FleetQuery{}, "", 0)
	if p.Matching != 4 || p.Total != 4 || p.Counts.Decommissioned != 2 || p.Counts.Revoked != 1 {
		t.Fatalf("after decommission: matching %d total %d counts %+v", p.Matching, p.Total, p.Counts)
	}
	if p := f.list(apiv1.FleetQuery{Membership: apiv1.MembershipDecommissioned}, "", 0); p.Matching != 2 {
		t.Fatalf("decommissioned filter: %d", p.Matching)
	}
	if res := f.apply(apiv1.FleetAction{Action: apiv1.FleetRelease, Nodes: targets(gone, false)}); res.Failed != 2 {
		t.Fatalf("release decommissioned: %+v", res)
	}
	if res := f.apply(apiv1.FleetAction{Action: apiv1.FleetDecommission, Nodes: targets(gone, false)}); res.Failed != 2 {
		t.Fatalf("decommission twice: %+v", res)
	}
	// The revoked node can be decommissioned directly (already held).
	if res := f.apply(apiv1.FleetAction{Action: apiv1.FleetDecommission, Nodes: targets(f.current(cur[2:3]), false)}); res.Succeeded != 1 {
		t.Fatalf("decommission revoked: %+v", res)
	}
	evs, err := f.st.Events(f.ctx, store.EventQuery{Type: "node.decommissioned", Limit: 10})
	if err != nil || len(evs) != 3 || evs[0].Actor != f.owner {
		t.Fatalf("events: %v %+v", err, evs)
	}
}

func TestActionValidation(t *testing.T) {
	id := apiv1.NewID(apiv1.PrefixNode)
	for name, a := range map[string]apiv1.FleetAction{
		"empty":     {Action: apiv1.FleetHold},
		"unknown":   {Action: "reboot", Nodes: []apiv1.FleetActionTarget{{ID: id, Revision: 1}}},
		"dup":       {Action: apiv1.FleetHold, Nodes: []apiv1.FleetActionTarget{{ID: id, Revision: 1}, {ID: id, Revision: 1}}},
		"no rev":    {Action: apiv1.FleetHold, Nodes: []apiv1.FleetActionTarget{{ID: id}}},
		"bad id":    {Action: apiv1.FleetHold, Nodes: []apiv1.FleetActionTarget{{ID: "node_x", Revision: 1}}},
		"no group":  {Action: apiv1.FleetAddGroup, Nodes: []apiv1.FleetActionTarget{{ID: id, Revision: 1}}},
		"bad site":  {Action: apiv1.FleetSetSite, SiteID: "grp_x", Nodes: []apiv1.FleetActionTarget{{ID: id, Revision: 1}}},
		"no fp":     {Action: apiv1.FleetApprove, Nodes: []apiv1.FleetActionTarget{{ID: id, Revision: 1}}},
		"bad text":  {Action: apiv1.FleetHold, Reason: "a\x00b", Nodes: []apiv1.FleetActionTarget{{ID: id, Revision: 1}}},
		"too many":  {Action: apiv1.FleetHold, Nodes: make([]apiv1.FleetActionTarget, apiv1.MaxFleetAction+1)},
		"wrong doc": {Schema: apiv1.SchemaNodeDelivery, Action: apiv1.FleetHold, Nodes: []apiv1.FleetActionTarget{{ID: id, Revision: 1}}},
	} {
		if a.Schema == "" {
			a.Schema = apiv1.SchemaFleetAction
		}
		if err := a.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	r := httptest.NewRequest("GET", "/api/v1/fleet?maintenance=maybe", nil)
	if _, err := ParseQuery(r); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("maintenance: %v", err)
	}
	r = httptest.NewRequest("GET", "/api/v1/fleet?maintenance=true&site=none&q=sfo", nil)
	if q, err := ParseQuery(r); err != nil || q.Maintenance == nil || !*q.Maintenance || q.SiteID != apiv1.FleetSiteNone {
		t.Fatalf("parse: %+v %v", q, err)
	}
}

// TestScale500 drives the inventory and bulk actions at the card's target
// fleet size: 500 nodes enroll, are approved and released in two bulk
// requests, and every filtered page stays fast.
func TestScale500(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	f := newFixture(t)
	start := time.Now()
	nodes := f.enrollN("node", 500, "linux")
	t.Logf("enrolled 500 nodes in %v", time.Since(start))

	start = time.Now()
	res := f.apply(apiv1.FleetAction{Action: apiv1.FleetApprove, Nodes: targets(nodes, true)})
	approveTook := time.Since(start)
	if res.Succeeded != 500 {
		t.Fatalf("approve: %d ok, %d failed", res.Succeeded, res.Failed)
	}
	nodes = f.current(nodes)
	start = time.Now()
	res = f.apply(apiv1.FleetAction{Action: apiv1.FleetRelease, Nodes: targets(nodes, false)})
	releaseTook := time.Since(start)
	if res.Succeeded != 500 {
		t.Fatalf("release: %d ok", res.Succeeded)
	}
	t.Logf("bulk approve 500: %v, bulk release 500: %v", approveTook, releaseTook)
	if approveTook > 30*time.Second || releaseTook > 30*time.Second {
		t.Fatalf("bulk actions too slow: %v / %v", approveTook, releaseTook)
	}
	start = time.Now()
	items, pages := f.all(apiv1.FleetQuery{}, 50)
	listTook := time.Since(start)
	if len(items) != 500 || pages != 10 {
		t.Fatalf("paged %d items in %d pages", len(items), pages)
	}
	p := f.list(apiv1.FleetQuery{Q: "node-4"}, "", 50)
	if p.Matching != 100 || p.Counts.Active != 500 {
		t.Fatalf("search: %d, counts %+v", p.Matching, p.Counts)
	}
	t.Logf("listed 10 pages of 50 in %v", listTook)
	if listTook > 10*time.Second {
		t.Fatalf("listing too slow: %v", listTook)
	}
	// Every node's snapshot reflects the release (one reconcile at the end).
	h, err := f.ctl.Health(f.ctx, nodes[499].ID)
	if err != nil || h.Delivery != apiv1.DeliveryActive || h.DesiredRevision == 0 {
		t.Fatalf("health: %+v %v", h, err)
	}
}
