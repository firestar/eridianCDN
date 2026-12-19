package controller

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
)

// TestConsoleDataRoutes covers the v25 console data on the controller
// API: site locations, enrollment direction, user last_active and the
// audited, cluster.edit-only bulk configuration retry.
func TestConsoleDataRoutes(t *testing.T) {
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

	srv := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
	}))
	defer srv.Close()
	nodes := &httpapi.Server{Label: "controller.nodes", Addr: "127.0.0.1:0", TLSConfig: en.ServerTLSConfig(),
		Handler: NodeHandler(httpapi.NewHealth(apiv1.RoleController), en, ControlRoutes(ctl, en)), OnShutdown: ctl.BeginShutdown}
	nctx, nstop := context.WithCancel(ctx)
	ndone := make(chan error, 1)
	go func() { ndone <- nodes.Run(nctx) }()
	defer func() { nstop(); <-ndone }()
	var addr net.Addr
	for addr == nil {
		time.Sleep(time.Millisecond)
		addr = nodes.BoundAddr()
	}

	anon := &apiCall{t: t, base: srv.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	// Sites: built-in location by code, operator override.
	r = owner.do("POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "SFO-1"}, nil)
	var site apiv1.Site
	if r.status != 201 || json.Unmarshal([]byte(r.body), &site) != nil || site.City != "San Francisco" ||
		site.LocationSource != "builtin" || site.Latitude == nil {
		t.Fatalf("create site: %d %s", r.status, r.body)
	}
	lat, lon := 37.0, -122.0
	r = owner.do("PUT", "/api/v1/sites/"+site.ID, apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "SFO-1",
		City: "Palo Alto", Latitude: &lat, Longitude: &lon}, map[string]string{"If-Match": apiv1.ETag(1)})
	if r.status != 200 || json.Unmarshal([]byte(r.body), &site) != nil || site.City != "Palo Alto" || site.LocationSource != "override" || *site.Latitude != 37 {
		t.Fatalf("override site: %d %s", r.status, r.body)
	}
	if r = owner.do("GET", "/api/v1/sites", nil, nil); r.status != 200 || !strings.Contains(r.body, `"city":"Palo Alto"`) {
		t.Fatalf("list sites: %d %s", r.status, r.body)
	}

	// A node enrolled with a handed-out invitation is incoming.
	inv, err := en.CreateInvitation(ctx, ownerActor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
	if err != nil {
		t.Fatal(err)
	}
	c := enroll.NewClient(filepath.Join(dir, "node", enroll.IdentityDir), "https://"+addr.String(), nil)
	e, err := c.Enroll(ctx, inv.Token, enroll.EnrollInfo{Hostname: "sfo-edge-01", Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleEdge}, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var node apiv1.NodeIdentity
	if r = owner.do("GET", "/api/v1/nodes/"+e.NodeID, nil, nil); r.status != 200 || json.Unmarshal([]byte(r.body), &node) != nil ||
		node.EnrollmentDirection != apiv1.EnrollIncoming {
		t.Fatalf("node: %d %s", r.status, r.body)
	}

	// Retry reachable: an unknown (never connected) node is skipped.
	retry := func(call *apiCall, body any) reply {
		return call.do("POST", "/api/v1/config/retry-reachable", body, nil)
	}
	if r := anon.do("POST", "/api/v1/config/retry-reachable", nil, nil); r.status != 401 && r.status != 403 {
		t.Fatalf("anonymous retry: %d %s", r.status, r.body)
	}
	noCSRF := &apiCall{t: t, base: srv.URL, cookie: owner.cookie}
	retry(noCSRF, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	r = retry(owner, apiv1.ConfigRetryRequest{Schema: apiv1.SchemaConfigRetryRequest})
	var res apiv1.ConfigRetryResult
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaConfigRetryResult, &res) != nil ||
		len(res.Retried) != 0 || len(res.Skipped) != 1 || res.Skipped[0].Reason != "unknown" {
		t.Fatalf("retry: %d %s", r.status, r.body)
	}
	retry(owner, apiv1.ConfigRetryRequest{Schema: apiv1.SchemaConfigRetryRequest, NodeIDs: []string{apiv1.NewID(apiv1.PrefixNode)}}).
		expectErr(t, 404, apiv1.CodeNotFound)

	// Online and in sync: skipped as in_sync. The retry is audited.
	if _, err := en.Approve(ctx, ownerActor, e.NodeID, 1, e.Fingerprint); err != nil {
		t.Fatal(err)
	}
	// Publish the approved node's snapshot before its agent starts: the
	// controller otherwise rebuilds on its next tick, and an agent that
	// applied the pre-approval revision first would read as in sync until
	// the retry's own rebuild moves it on (correctly reported as retried).
	if err := ctl.Reconcile(ctx); err != nil {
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
	deadline := time.Now().Add(10 * time.Second)
	for {
		var h apiv1.NodeHealth
		r = owner.do("GET", "/api/v1/nodes/"+e.NodeID+"/health", nil, nil)
		if json.Unmarshal([]byte(r.body), &h) == nil && h.Connectivity == apiv1.ConnOnline && h.InSync {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("node never in sync: %s", r.body)
		}
		time.Sleep(10 * time.Millisecond)
	}
	r = retry(owner, nil) // body optional
	if r.status != 200 || json.Unmarshal([]byte(r.body), &res) != nil || len(res.Skipped) != 1 || res.Skipped[0].Reason != "in_sync" || res.Revision == 0 {
		t.Fatalf("retry in sync: %d %s", r.status, r.body)
	}
	if r = owner.do("GET", "/api/v1/events?type=config.retry_reachable&limit=10", nil, nil); r.status != 200 ||
		strings.Count(r.body, `"config.retry_reachable"`) != 2 || !strings.Contains(r.body, ownerActor.ID) {
		t.Fatalf("audit: %d %s", r.status, r.body)
	}

	// Team table: last_active from the owner's session.
	var users apiv1.Page[apiv1.User]
	if r = owner.do("GET", "/api/v1/users", nil, nil); r.status != 200 || json.Unmarshal([]byte(r.body), &users) != nil ||
		len(users.Items) != 1 || users.Items[0].LastActive == nil {
		t.Fatalf("users: %d %s", r.status, r.body)
	}
}
