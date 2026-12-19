package controller

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/control"
	"meridian/internal/enroll"
	"meridian/internal/httpapi"
	"meridian/internal/publish"
	"meridian/internal/shares"
)

// TestPublishEndToEnd publishes a share through the service API exactly as
// Services wires it, to a real enrolled agent+edge node (control stream,
// membership manager, publish.Edge): nothing is served before publication
// or while delivery is held, content flows once delivery is active, the
// resolution explains every state, draining and exclusion stop serving,
// the share cannot be deleted while published, and unpublishing stops the
// edge at the next snapshot.
func TestPublishEndToEnd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("enrolls a linux node with linux paths")
	}
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond})
	sh := shares.New(auth.Static(st), shares.Options{Reports: ctl, Changed: ctl.Notify})
	pub := publish.New(auth.Static(st), PublishOptions(ctl, slog.New(slog.DiscardHandler)))
	cctx, cstop := context.WithCancel(ctx)
	cdone := make(chan struct{})
	go func() { ctl.Run(cctx); close(cdone) }()
	defer func() { cstop(); <-cdone }()
	<-ctl.Ready()

	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		sh.Routes(mux, a)
		pub.Routes(mux, a)
	}))
	defer api.Close()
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

	anon := &apiCall{t: t, base: api.URL}
	anon.do("GET", "/api/v1/services", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	// An agent+edge node enrolls, is approved (delivery stays held).
	inv, err := en.CreateInvitation(ctx, ownerActor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
	if err != nil {
		t.Fatal(err)
	}
	nodeData := filepath.Join(dir, "nodedata")
	c := enroll.NewClient(filepath.Join(nodeData, "node", enroll.IdentityDir), "https://"+addr.String(), nil)
	roles := []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}
	e, err := c.Enroll(ctx, inv.Token, enroll.EnrollInfo{Hostname: "fra-edge-01", Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: roles, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := en.Approve(ctx, ownerActor, e.NodeID, 1, e.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	ag := control.NewAgent(c, filepath.Join(nodeData, "node", control.Dir), "test", roles, nil)
	ag.MaxBackoff = 200 * time.Millisecond
	mgr := &shares.Node{DataDir: nodeData, Snapshots: ag, Nudge: ag.Nudge}
	ag.ShareReports = mgr.Reports
	edge := &publish.Edge{Snapshots: ag, Shares: mgr, LastContact: func() time.Time { return ag.Status().LastContact }}
	ag.InFlight = edge.InFlight
	actx, astop := context.WithCancel(ctx)
	defer astop()
	go ag.Run(actx)
	go mgr.Run(actx)
	edgeSrv := httptest.NewServer(edge.Handler(apiv1.ListenerHTTP))
	defer edgeSrv.Close()

	get := func(host, path string, hdr map[string]string) (int, string, http.Header) {
		req, _ := http.NewRequest("GET", edgeSrv.URL+path, nil)
		req.Host = host
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b), res.Header
	}
	waitStatus := func(want int, path string) string {
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			code, body, _ := get("cdn.example.test", path, nil)
			if code == want {
				return body
			}
			if time.Now().After(deadline) {
				t.Fatalf("GET %s: want %d, got %d %s", path, want, code, body)
			}
		}
	}

	web := filepath.Join(dir, "srv", "web")
	os.MkdirAll(filepath.Join(web, "public"), 0o755)
	os.WriteFile(filepath.Join(web, "public", "app.js"), []byte("console.log('meridian')"), 0o644)
	os.WriteFile(filepath.Join(web, "private.txt"), []byte("not published"), 0o644)
	r = owner.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web"}, nil)
	var share apiv1.Share
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaShare, &share) != nil {
		t.Fatalf("create share: %d %s", r.status, r.body)
	}
	if r = owner.do("POST", "/api/v1/shares/"+share.ID+"/assignments", apiv1.ShareAssignment{Schema: apiv1.SchemaShareAssignment,
		Assign: []apiv1.ShareAssignmentItem{{NodeID: e.NodeID, Role: apiv1.ShareReceiveOnly, Path: web}}}, nil); r.status != 200 {
		t.Fatalf("assign: %d %s", r.status, r.body)
	}

	// Replication alone publishes nothing.
	waitFolder := func() {
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, st, ok := mgr.Share(share.ID); ok && st == apiv1.MemberActive {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("share folder not accepted")
			}
		}
	}
	waitFolder()
	if code, _, _ := get("cdn.example.test", "/static/app.js", nil); code != 404 {
		t.Fatalf("unpublished share served: %d", code)
	}

	req := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "site", Domains: []string{"CDN.example.test."},
		PathPrefix: "/static/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{ShareID: share.ID, Path: "public"},
		Targets: apiv1.ServiceTargets{NodeIDs: []string{e.NodeID}}}
	bad := req
	bad.Origin.ShareID = apiv1.NewID(apiv1.PrefixShare)
	owner.do("POST", "/api/v1/services", bad, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	r = owner.do("POST", "/api/v1/services", req, nil)
	var svc apiv1.Service
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaService, &svc) != nil || svc.Domains[0] != "cdn.example.test" ||
		svc.PolicyTTLSeconds != apiv1.DefaultPolicyTTL {
		t.Fatalf("create service: %d %s", r.status, r.body)
	}
	// Same binding again is refused; another prefix on the same domain is fine.
	dup := req
	dup.Name = "site2"
	owner.do("POST", "/api/v1/services", dup, nil).expectErr(t, 409, apiv1.CodeAlreadyExists)

	resolution := func() apiv1.ServiceResolution {
		r := owner.do("GET", "/api/v1/services/"+svc.ID+"/targets", nil, nil)
		var res apiv1.ServiceResolution
		if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaServiceResolution, &res) != nil || len(res.Targets) != 1 {
			t.Fatalf("targets: %d %s", r.status, r.body)
		}
		return res
	}
	if res := resolution(); res.Targets[0].State != apiv1.TargetHeld || !res.Targets[0].Delivered || res.Serving != 0 || res.Targets[0].Path != web {
		t.Fatalf("held resolution: %+v", res)
	}
	// Delivered but held: the edge refuses.
	waitStatus(503, "/static/app.js")

	delivery := func(state apiv1.DeliveryState, rev uint64) {
		if r := owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: state},
			map[string]string{"If-Match": apiv1.ETag(rev)}); r.status != 200 {
			t.Fatalf("delivery %s: %d %s", state, r.status, r.body)
		}
	}
	delivery(apiv1.DeliveryActive, 2)
	if body := waitStatus(200, "/static/app.js"); body != "console.log('meridian')" {
		t.Fatalf("content: %q", body)
	}
	if code, body, h := get("cdn.example.test", "/static/app.js", map[string]string{"Range": "bytes=0-6"}); code != 206 || body != "console" ||
		h.Get("Content-Range") != "bytes 0-6/23" {
		t.Fatalf("range: %d %q %v", code, body, h)
	}
	// Outside the origin subfolder, other hosts and other prefixes: 404.
	for _, c := range []struct{ host, path string }{
		{"cdn.example.test", "/static/../private.txt"}, {"cdn.example.test", "/static/%2e%2e/private.txt"},
		{"cdn.example.test", "/private.txt"}, {"other.example.test", "/static/app.js"},
	} {
		if code, _, _ := get(c.host, c.path, nil); code != 404 && code != 301 {
			t.Errorf("%s%s: %d", c.host, c.path, code)
		}
	}
	if res := resolution(); res.Targets[0].State != apiv1.TargetServing || res.Serving != 1 {
		t.Fatalf("serving resolution: %+v", res)
	}
	if edge.InFlight() != 0 {
		t.Fatal("in-flight not back to zero")
	}

	// A published share cannot be deleted.
	owner.do("DELETE", "/api/v1/shares/"+share.ID, nil, map[string]string{"If-Match": apiv1.ETag(1)}).expectErr(t, 422, apiv1.CodeFailedPrecondition)

	// Draining stops new requests.
	delivery(apiv1.DeliveryDraining, 3)
	waitStatus(503, "/static/app.js")
	if res := resolution(); res.Targets[0].State != apiv1.TargetDraining {
		t.Fatalf("draining resolution: %+v", res)
	}
	delivery(apiv1.DeliveryActive, 4)
	waitStatus(200, "/static/app.js")

	// Excluding the node withdraws the binding from its snapshot.
	excl := req
	excl.Targets.ExcludeNodeIDs = []string{e.NodeID}
	if r = owner.do("PUT", "/api/v1/services/"+svc.ID, excl, map[string]string{"If-Match": apiv1.ETag(1)}); r.status != 200 ||
		r.res.Header.Get("ETag") != apiv1.ETag(2) {
		t.Fatalf("exclude: %d %s", r.status, r.body)
	}
	waitStatus(404, "/static/app.js")
	if res := resolution(); res.Targets[0].State != apiv1.TargetExcluded || res.Targets[0].Delivered {
		t.Fatalf("excluded resolution: %+v", res)
	}
	if r = owner.do("PUT", "/api/v1/services/"+svc.ID, req, map[string]string{"If-Match": apiv1.ETag(2)}); r.status != 200 {
		t.Fatalf("include: %d %s", r.status, r.body)
	}
	waitStatus(200, "/static/app.js")

	// Unpublishing stops the edge; the audit log has the lifecycle.
	if r = owner.do("DELETE", "/api/v1/services/"+svc.ID, nil, map[string]string{"If-Match": apiv1.ETag(3)}); r.status != 204 {
		t.Fatalf("unpublish: %d %s", r.status, r.body)
	}
	waitStatus(404, "/static/app.js")
	var evs apiv1.Page[apiv1.Event]
	r = owner.do("GET", "/api/v1/events?type=service.&limit=100", nil, nil)
	if json.Unmarshal([]byte(r.body), &evs) != nil || len(evs.Items) != 4 {
		t.Fatalf("service events: %s", r.body)
	}
	if r = owner.do("DELETE", "/api/v1/shares/"+share.ID+"/members/"+e.NodeID, nil, map[string]string{"If-Match": apiv1.ETag(1)}); r.status != 204 {
		t.Fatalf("remove member: %d %s", r.status, r.body)
	}
	if r = owner.do("DELETE", "/api/v1/shares/"+share.ID, nil, map[string]string{"If-Match": apiv1.ETag(1)}); r.status != 204 {
		t.Fatalf("delete unpublished share: %d %s", r.status, r.body)
	}
}
