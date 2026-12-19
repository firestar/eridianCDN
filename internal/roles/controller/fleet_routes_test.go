package controller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/control"
	"meridian/internal/enroll"
	"meridian/internal/fleet"
	"meridian/internal/httpapi"
	"meridian/internal/publish"
	"meridian/internal/shares"
)

// TestFleetRoutes drives the fleet API as Services wires it: the filtered
// inventory, bulk approve/release/hold with CSRF and per-node results,
// per-node service placements, and decommission (If-Match, held only,
// share memberships removed).
func TestFleetRoutes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	ctl := control.New(auth.Static(st), control.Options{})
	if err := ctl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	sh := shares.New(auth.Static(st), shares.Options{Reports: ctl, Changed: ctl.Notify})
	pub := publish.New(auth.Static(st), PublishOptions(ctl, slog.New(slog.DiscardHandler)))
	fl := fleet.New(auth.Static(st), ctl, en, sh, fleet.Options{})
	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		sh.Routes(mux, a)
		pub.Routes(mux, a)
		pub.NodeRoutes(mux, a)
		fl.Routes(mux, a)
	}))
	defer api.Close()

	anon := &apiCall{t: t, base: api.URL}
	anon.do("GET", "/api/v1/fleet", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	sess := decodeSession(t, r.body)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: sess.CSRFToken}
	actor := apiv1.Actor{Kind: apiv1.ActorUser, ID: sess.User.ID}

	var ids []string
	for i := 0; i < 3; i++ {
		inv, err := en.CreateInvitation(ctx, actor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
		if err != nil {
			t.Fatal(err)
		}
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		e, _, err := en.Enroll(ctx, key.Public(), apiv1.EnrollRequest{Schema: apiv1.SchemaEnrollRequest, Token: inv.Token,
			Hostname: fmt.Sprintf("fra-edge-%02d", i), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
			Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, Version: "1.2.3"}, "127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, e.NodeID)
	}

	fleetPage := func(query string) apiv1.FleetPage {
		t.Helper()
		r := owner.do("GET", "/api/v1/fleet"+query, nil, nil)
		var p apiv1.FleetPage
		if r.status != 200 || json.Unmarshal([]byte(r.body), &p) != nil || p.Schema != apiv1.SchemaFleetPage {
			t.Fatalf("fleet%s: %d %s", query, r.status, r.body)
		}
		return p
	}
	p := fleetPage("?membership=pending&limit=2")
	if p.Matching != 3 || len(p.Items) != 2 || p.NextCursor == "" || p.Items[0].Health.Schema != apiv1.SchemaNodeHealth {
		t.Fatalf("pending page: %+v", p)
	}
	if p2 := fleetPage("?membership=pending&limit=2&after=" + p.NextCursor); len(p2.Items) != 1 || p2.NextCursor != "" {
		t.Fatalf("second page: %+v", p2)
	}
	owner.do("GET", "/api/v1/fleet?connectivity=lost", nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)

	act := func(a apiv1.FleetAction) apiv1.FleetActionResult {
		t.Helper()
		a.Schema = apiv1.SchemaFleetAction
		r := owner.do("POST", "/api/v1/fleet/actions", a, nil)
		var res apiv1.FleetActionResult
		if r.status != 200 || json.Unmarshal([]byte(r.body), &res) != nil || res.Schema != apiv1.SchemaFleetActionResult {
			t.Fatalf("action %s: %d %s", a.Action, r.status, r.body)
		}
		return res
	}
	tg := make([]apiv1.FleetActionTarget, len(p.Items)+1)
	all := append(p.Items, fleetPage("?membership=pending&limit=2&after="+p.NextCursor).Items...)
	for i, it := range all {
		tg[i] = apiv1.FleetActionTarget{ID: it.Node.ID, Revision: it.Node.Revision, Fingerprint: it.Node.Fingerprint}
	}
	// CSRF is required for bulk writes.
	noCSRF := &apiCall{t: t, base: api.URL, cookie: owner.cookie}
	noCSRF.do("POST", "/api/v1/fleet/actions", apiv1.FleetAction{Schema: apiv1.SchemaFleetAction, Action: apiv1.FleetApprove, Nodes: tg}, nil).
		expectErr(t, 403, apiv1.CodePermissionDenied)
	if res := act(apiv1.FleetAction{Action: apiv1.FleetApprove, Nodes: tg}); res.Succeeded != 3 {
		t.Fatalf("approve: %+v", res)
	}
	owner.do("POST", "/api/v1/fleet/actions", apiv1.FleetAction{Schema: apiv1.SchemaFleetAction, Action: apiv1.FleetApprove,
		Nodes: []apiv1.FleetActionTarget{{ID: ids[0], Revision: 2}}}, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)

	// Placement: a service selecting node 0 through its share membership.
	share, err := sh.CreateShare(ctx, actor, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sh.PutMember(ctx, actor, share.ID, ids[0], 0, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
		Role: apiv1.ShareReceiveOnly, Path: "/srv/web"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pub.CreateService(ctx, actor, apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "site",
		Domains: []string{"cdn.example.test"}, Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
		Origin: apiv1.ServiceOrigin{ShareID: share.ID}, Targets: apiv1.ServiceTargets{NodeIDs: ids[:2]}}); err != nil {
		t.Fatal(err)
	}
	placements := func(id string) []apiv1.NodeServicePlacement {
		t.Helper()
		r := owner.do("GET", "/api/v1/nodes/"+id+"/services", nil, nil)
		var pg apiv1.Page[apiv1.NodeServicePlacement]
		if r.status != 200 || json.Unmarshal([]byte(r.body), &pg) != nil {
			t.Fatalf("services of %s: %d %s", id, r.status, r.body)
		}
		return pg.Items
	}
	if pl := placements(ids[0]); len(pl) != 1 || pl[0].State != apiv1.TargetHeld || !pl[0].Delivered || pl[0].Path != "/srv/web" ||
		pl[0].Schema != apiv1.SchemaNodeServicePlacement {
		t.Fatalf("node 0 placements: %+v", pl)
	}
	if pl := placements(ids[1]); len(pl) != 1 || pl[0].State != apiv1.TargetNoMember || pl[0].Delivered {
		t.Fatalf("node 1 placements: %+v", pl)
	}
	if pl := placements(ids[2]); len(pl) != 0 {
		t.Fatalf("node 2 placements: %+v", pl)
	}
	if p := fleetPage("?share=" + share.ID); p.Matching != 1 || p.Items[0].Shares != 1 {
		t.Fatalf("share filter: %+v", p)
	}

	// Release node 0, then decommission must be refused until it is held.
	n0, _ := en.GetNode(ctx, ids[0])
	if res := act(apiv1.FleetAction{Action: apiv1.FleetRelease, Nodes: []apiv1.FleetActionTarget{{ID: n0.ID, Revision: n0.Revision}}}); res.Succeeded != 1 {
		t.Fatalf("release: %+v", res)
	}
	if pl := placements(ids[0]); pl[0].State != apiv1.TargetServing && pl[0].State != apiv1.TargetFolderUnavailable {
		t.Fatalf("released placement: %+v", pl)
	}
	n0, _ = en.GetNode(ctx, ids[0])
	dec := "/api/v1/nodes/" + n0.ID + "/decommission"
	owner.do("POST", dec, nil, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	owner.do("POST", dec, nil, map[string]string{"If-Match": apiv1.ETag(n0.Revision)}).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	if res := act(apiv1.FleetAction{Action: apiv1.FleetHold, Nodes: []apiv1.FleetActionTarget{{ID: n0.ID, Revision: n0.Revision}}}); res.Succeeded != 1 {
		t.Fatalf("hold: %+v", res)
	}
	n0, _ = en.GetNode(ctx, ids[0])
	r = owner.do("POST", dec, nil, map[string]string{"If-Match": apiv1.ETag(n0.Revision)})
	var gone apiv1.NodeIdentity
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaNode, &gone) != nil || gone.Membership != apiv1.MembershipDecommissioned ||
		r.res.Header.Get("Meridian-Detail") != "removed 1 share memberships" || r.res.Header.Get("ETag") != apiv1.ETag(gone.Revision) {
		t.Fatalf("decommission: %d %s %v", r.status, r.body, r.res.Header)
	}
	if p := fleetPage(""); p.Total != 2 || p.Counts.Decommissioned != 1 {
		t.Fatalf("after decommission: %+v", p)
	}
	if pl := placements(ids[0]); len(pl) != 1 || pl[0].State != apiv1.TargetNotApproved {
		t.Fatalf("decommissioned placement: %+v", pl)
	}
}
