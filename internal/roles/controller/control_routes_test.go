package controller

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// TestControlThroughControllerRoutes wires the control stream exactly as
// Services does (node listener route, OnShutdown) and drives the operator
// API: sites, groups, assignment, maintenance, delivery and node health.
func TestControlThroughControllerRoutes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond})
	cctx, cstop := context.WithCancel(ctx)
	cdone := make(chan struct{})
	go func() { ctl.Run(cctx); close(cdone) }()
	defer func() { cstop(); <-cdone }()
	<-ctl.Ready()

	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
	}))
	defer api.Close()
	nodes := &httpapi.Server{Label: "controller.nodes", Addr: "127.0.0.1:0", TLSConfig: en.ServerTLSConfig(),
		Handler: NodeHandler(httpapi.NewHealth(apiv1.RoleController), en, ControlRoutes(ctl, en)), OnShutdown: ctl.BeginShutdown}
	nctx, nstop := context.WithCancel(ctx)
	ndone := make(chan error, 1)
	go func() { ndone <- nodes.Run(nctx) }()
	var addr net.Addr
	for addr == nil {
		time.Sleep(time.Millisecond)
		addr = nodes.BoundAddr()
	}

	anon := &apiCall{t: t, base: api.URL}
	anon.do("GET", "/api/v1/sites", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	anon.do("GET", "/api/v1/node-health", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	// Sites and groups.
	r = owner.do("POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "Frankfurt"}, nil)
	var site apiv1.Site
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaSite, &site) != nil || r.res.Header.Get("ETag") != apiv1.ETag(1) {
		t.Fatalf("create site: %d %s", r.status, r.body)
	}
	owner.do("POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest}, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	owner.do("PUT", "/api/v1/sites/"+site.ID, apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "FRA"}, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	r = owner.do("PUT", "/api/v1/sites/"+site.ID, apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "FRA"}, map[string]string{"If-Match": apiv1.ETag(1)})
	if r.status != 200 || r.res.Header.Get("ETag") != apiv1.ETag(2) {
		t.Fatalf("update site: %d %s", r.status, r.body)
	}
	r = owner.do("POST", "/api/v1/groups", apiv1.GroupRequest{Schema: apiv1.SchemaGroupRequest, Name: "edge-eu"}, nil)
	var grp apiv1.Group
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaGroup, &grp) != nil {
		t.Fatalf("create group: %d %s", r.status, r.body)
	}
	var groups apiv1.Page[apiv1.Group]
	if r = owner.do("GET", "/api/v1/groups", nil, nil); r.status != 200 || json.Unmarshal([]byte(r.body), &groups) != nil || len(groups.Items) != 1 {
		t.Fatalf("list groups: %d %s", r.status, r.body)
	}

	// An approved node runs the control stream through the node listener.
	inv, err := en.CreateInvitation(ctx, ownerActor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
	if err != nil {
		t.Fatal(err)
	}
	c := enroll.NewClient(filepath.Join(dir, "node", enroll.IdentityDir), "https://"+addr.String(), nil)
	e, err := c.Enroll(ctx, inv.Token, enroll.EnrollInfo{Hostname: "fra-edge-01", Platform: apiv1.Platform{OS: "windows", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleEdge}, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := en.Approve(ctx, ownerActor, e.NodeID, 1, e.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	ag := control.NewAgent(c, filepath.Join(dir, "node", control.Dir), "test", []apiv1.Role{apiv1.RoleEdge}, nil)
	actx, astop := context.WithCancel(ctx)
	adone := make(chan struct{})
	go func() { ag.Run(actx); close(adone) }()
	defer func() { astop(); <-adone }()

	health := func() apiv1.NodeHealth {
		r := owner.do("GET", "/api/v1/nodes/"+e.NodeID+"/health", nil, nil)
		var h apiv1.NodeHealth
		if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaNodeHealth, &h) != nil {
			t.Fatalf("health: %d %s", r.status, r.body)
		}
		return h
	}
	wait := func(what string, cond func(apiv1.NodeHealth) bool) apiv1.NodeHealth {
		deadline := time.Now().Add(10 * time.Second)
		for {
			if h := health(); cond(h) {
				return h
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s: %+v", what, health())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait("online and in sync", func(h apiv1.NodeHealth) bool { return h.Connectivity == apiv1.ConnOnline && h.InSync })

	etag := func() string { return owner.do("GET", "/api/v1/nodes/"+e.NodeID, nil, nil).res.Header.Get("ETag") }
	r = owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/assignment", apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment,
		SiteID: site.ID, GroupIDs: []string{grp.ID}}, map[string]string{"If-Match": etag()})
	if r.status != 200 || r.res.Header.Get("ETag") == "" {
		t.Fatalf("assignment: %d %s", r.status, r.body)
	}
	owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryDraining},
		map[string]string{"If-Match": etag()}).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	if r = owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryActive},
		map[string]string{"If-Match": etag()}); r.status != 200 {
		t.Fatalf("release: %d %s", r.status, r.body)
	}
	h := wait("eligible in site", func(h apiv1.NodeHealth) bool { return h.InSync && h.Eligible && h.SiteID == site.ID })
	if s, ok := ag.Snapshot(); !ok || s.Site == nil || s.Site.Name != "FRA" || s.Node.Delivery != apiv1.DeliveryActive {
		t.Fatalf("agent snapshot %+v", s)
	}
	if r = owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/maintenance", apiv1.NodeMaintenance{Schema: apiv1.SchemaNodeMaintenance, Maintenance: true},
		map[string]string{"If-Match": etag()}); r.status != 200 {
		t.Fatalf("maintenance: %d %s", r.status, r.body)
	}
	wait("maintenance applied", func(x apiv1.NodeHealth) bool {
		return x.InSync && x.Maintenance && !x.Eligible && x.DesiredRevision > h.DesiredRevision
	})
	// Rename (If-Match; the edge label follows the name).
	owner.do("PUT", "/api/v1/nodes/"+e.NodeID+"/name", apiv1.NodeRename{Schema: apiv1.SchemaNodeRename, Name: "fra-01"}, nil).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)
	owner.do("PUT", "/api/v1/nodes/"+e.NodeID+"/name", apiv1.NodeRename{Schema: apiv1.SchemaNodeRename, Name: "two\nlines"},
		map[string]string{"If-Match": etag()}).expectErr(t, 400, apiv1.CodeInvalidArgument)
	owner.do("PUT", "/api/v1/nodes/"+e.NodeID+"/name", apiv1.NodeRename{Schema: apiv1.SchemaNodeRename, Name: " "},
		map[string]string{"If-Match": etag()}).expectErr(t, 400, apiv1.CodeInvalidArgument)
	r = owner.do("PUT", "/api/v1/nodes/"+e.NodeID+"/name", apiv1.NodeRename{Schema: apiv1.SchemaNodeRename, Name: "fra-01"},
		map[string]string{"If-Match": etag()})
	var renamed apiv1.NodeIdentity
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaNode, &renamed) != nil || renamed.Name != "fra-01" ||
		apiv1.EdgeLabel(renamed) != "fra-01" {
		t.Fatalf("rename: %d %s", r.status, r.body)
	}
	if evs, err := st.Events(ctx, store.EventQuery{Type: "node.renamed"}); err != nil || len(evs) != 1 ||
		evs[0].Subject.ID != e.NodeID || evs[0].Actor != ownerActor {
		t.Fatalf("node.renamed not audited: %v %+v", err, evs)
	}

	var page apiv1.Page[apiv1.NodeHealth]
	if r = owner.do("GET", "/api/v1/node-health?connectivity=online", nil, nil); r.status != 200 || json.Unmarshal([]byte(r.body), &page) != nil || len(page.Items) != 1 {
		t.Fatalf("node-health: %d %s", r.status, r.body)
	}
	owner.do("GET", "/api/v1/node-health?connectivity=gone", nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)

	// The site is in use; once the node leaves it, it can be deleted.
	owner.do("DELETE", "/api/v1/sites/"+site.ID, nil, map[string]string{"If-Match": apiv1.ETag(2)}).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	if r = owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/assignment", apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment},
		map[string]string{"If-Match": etag()}); r.status != 200 {
		t.Fatalf("unassign: %d %s", r.status, r.body)
	}
	if r = owner.do("DELETE", "/api/v1/sites/"+site.ID, nil, map[string]string{"If-Match": apiv1.ETag(2)}); r.status != 204 {
		t.Fatalf("delete site: %d %s", r.status, r.body)
	}

	// Shutdown of the node listener releases the agent's held poll quickly.
	start := time.Now()
	nstop()
	if err := <-ndone; err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("node listener shutdown took %v", d)
	}
}
