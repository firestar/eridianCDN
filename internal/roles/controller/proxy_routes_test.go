package controller

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/publish"
	"eridian/internal/store"
	"eridian/internal/tenancy"
)

func proxyReq(name, domain, url, cust string, cache *apiv1.CachePolicy) apiv1.ServiceRequest {
	return apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: name, Domains: []string{domain}, PathPrefix: "/assets/",
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, CustomerID: cust, Cache: cache,
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{
			{Name: "origin", Kind: apiv1.EndpointUpstream, URL: url}}}}
}

// TestProxyServicesAndScopedPurge drives card 26's controller API: proxy
// services need no share, private IP origins are refused, purges are
// numbered and bounded, and customer-scoped users purge only services
// their customers own.
func TestProxyServicesAndScopedPurge(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	ten := tenancy.New(auth.Static(st), tenancy.Options{})
	pub := publish.New(auth.Static(st), publish.Options{Tenancy: ten})
	srv := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		pub.Routes(mux, a)
		pub.CacheRoutes(mux, a)
		ten.Routes(mux, a)
	}))
	defer srv.Close()
	anon := &apiCall{t: t, base: srv.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	decode := func(r reply, schema string, v any) {
		t.Helper()
		if (r.status != 200 && r.status != 201 && r.status != 202) || apiv1.Decode([]byte(r.body), schema, v) != nil {
			t.Fatalf("%s: %d %s", schema, r.status, r.body)
		}
	}
	var custA, custB apiv1.Customer
	decode(owner.do("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: "Alpha",
		Email: "ops@alpha.test", Domains: []string{"alpha.test"}}, nil), apiv1.SchemaCustomer, &custA)
	decode(owner.do("POST", "/api/v1/customers", apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: "Beta",
		Email: "ops@beta.test", Domains: []string{"beta.test"}}, nil), apiv1.SchemaCustomer, &custB)

	// Literal non-public origins are refused (no allow_origin_networks).
	for _, u := range []string{"http://127.0.0.1:8080", "http://169.254.169.254", "http://[fd00::1]", "http://10.1.2.3"} {
		owner.do("POST", "/api/v1/services", proxyReq("bad", "cdn.alpha.test", u, custA.ID, nil), nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	}
	// Ownership still applies to proxy services; no share link is needed.
	owner.do("POST", "/api/v1/services", proxyReq("steal", "cdn.beta.test", "https://origin.alpha.test", custA.ID, nil), nil).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)
	cache := &apiv1.CachePolicy{DefaultTTLSeconds: 60}
	var svcA, svcB, plain apiv1.Service
	decode(owner.do("POST", "/api/v1/services", proxyReq("alpha", "cdn.alpha.test", "https://origin.alpha.test/base/", custA.ID, cache), nil),
		apiv1.SchemaService, &svcA)
	decode(owner.do("POST", "/api/v1/services", proxyReq("beta", "cdn.beta.test", "https://origin.beta.test", custB.ID, cache), nil),
		apiv1.SchemaService, &svcB)
	decode(owner.do("POST", "/api/v1/services", proxyReq("plain", "plain.example.test", "https://origin.example.test", "", nil), nil),
		apiv1.SchemaService, &plain)
	if svcA.Origin.ShareID != "" || svcA.Cache.MaxTTLSeconds != apiv1.MaxCacheTTL || svcA.Origin.Endpoints[0].URL != "https://origin.alpha.test/base" {
		t.Fatalf("normalized service: %+v", svcA)
	}

	purge := func(c *apiCall, id string, req apiv1.CachePurgeRequest) reply {
		req.Schema = apiv1.SchemaCachePurgeRequest
		return c.do("POST", "/api/v1/services/"+id+"/purges", req, nil)
	}
	var p apiv1.CachePurge
	decode(purge(owner, svcA.ID, apiv1.CachePurgeRequest{Paths: []string{"/assets/app.js"}}), apiv1.SchemaCachePurge, &p)
	if p.Seq != 1 || p.ServiceID != svcA.ID {
		t.Fatalf("purge: %+v", p)
	}
	purge(owner, plain.ID, apiv1.CachePurgeRequest{All: true}).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	purge(owner, svcA.ID, apiv1.CachePurgeRequest{}).expectErr(t, 400, apiv1.CodeInvalidArgument)

	// Retention: the latest MaxRetainedPurges stay, older fold into the floor.
	for i := 0; i < apiv1.MaxRetainedPurges+5; i++ {
		if _, err := pub.PurgeCache(ctx, apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}, svcB.ID,
			apiv1.CachePurgeRequest{Schema: apiv1.SchemaCachePurgeRequest, Prefixes: []string{"/assets/"}}); err != nil {
			t.Fatal(err)
		}
	}
	c, err := pub.ServiceCache(ctx, svcB.ID)
	if err != nil || c.Seq != 69 || c.Floor != 5 || len(c.Purges) != apiv1.MaxRetainedPurges || c.Purges[0].Seq != 6 {
		t.Fatalf("retention: seq %d floor %d n %d (%v)", c.Seq, c.Floor, len(c.Purges), err)
	}
	// Dry run (card PG4): scope, next sequence and folding, writing nothing.
	dry := func(c *apiCall, id, q string, req apiv1.CachePurgeRequest) reply {
		req.Schema = apiv1.SchemaCachePurgeRequest
		return c.do("POST", "/api/v1/services/"+id+"/purges?dry_run="+q, req, nil)
	}
	var pv apiv1.CachePurgePreview
	if r = dry(owner, svcB.ID, "1", apiv1.CachePurgeRequest{All: true}); r.status != 200 {
		t.Fatalf("dry run status %d %s", r.status, r.body)
	}
	decode(r, apiv1.SchemaCachePurgePreview, &pv)
	if !pv.Applies || pv.Scope != apiv1.PurgeScopeAll || pv.CurrentSeq != 69 || pv.NextSeq != 70 || pv.Folded != apiv1.MaxRetainedPurges ||
		pv.ServiceID != svcB.ID || len(pv.Summary) == 0 || len(pv.Warnings) != 0 {
		t.Fatalf("dry run all: %+v", pv)
	}
	pv = apiv1.CachePurgePreview{}
	decode(dry(owner, svcB.ID, "true", apiv1.CachePurgeRequest{Paths: []string{"/b/x.js", "/a/y.js"}}), apiv1.SchemaCachePurgePreview, &pv)
	if pv.Scope != apiv1.PurgeScopePaths || pv.Paths[0] != "/a/y.js" || pv.Folded != 1 || pv.NextSeq != 70 {
		t.Fatalf("dry run paths: %+v", pv)
	}
	pv = apiv1.CachePurgePreview{}
	decode(dry(owner, plain.ID, "1", apiv1.CachePurgeRequest{All: true}), apiv1.SchemaCachePurgePreview, &pv)
	if pv.Applies || pv.NextSeq != 0 || len(pv.Warnings) != 1 || !strings.Contains(pv.Warnings[0], "no cache policy") {
		t.Fatalf("dry run uncached: %+v", pv)
	}
	dry(owner, svcB.ID, "1", apiv1.CachePurgeRequest{}).expectErr(t, 400, apiv1.CodeInvalidArgument)
	dry(owner, svcB.ID, "maybe", apiv1.CachePurgeRequest{All: true}).expectErr(t, 400, apiv1.CodeInvalidArgument)
	if c2, err := pub.ServiceCache(ctx, svcB.ID); err != nil || c2.Seq != c.Seq || c2.Revision != c.Revision || len(c2.Purges) != len(c.Purges) {
		t.Fatalf("dry run changed purge state: %+v (%v)", c2, err)
	}
	decode(purge(owner, svcB.ID, apiv1.CachePurgeRequest{All: true}), apiv1.SchemaCachePurge, &p)
	if c, _ = pub.ServiceCache(ctx, svcB.ID); c.Floor != 69 || len(c.Purges) != 1 || !c.Purges[0].All {
		t.Fatalf("purge all: %+v", c)
	}

	// A customer-scoped operator of Alpha purges Alpha only; Beta is not
	// found (no probing), and the denial is audited.
	var inv apiv1.TeamInvitation
	decode(owner.do("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest,
		Email: "op@alpha.test", DisplayName: "Alpha Op", Role: apiv1.UserOperator, Scope: apiv1.ScopeCustomers,
		CustomerIDs: []string{custA.ID}}, nil), apiv1.SchemaTeamInvitation, &inv)
	r = anon.do("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept,
		Token: inv.Token, Password: "another horse battery"}, nil)
	if r.status != 201 {
		t.Fatalf("accept: %d %s", r.status, r.body)
	}
	scoped := &apiCall{t: t, base: srv.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	decode(purge(scoped, svcA.ID, apiv1.CachePurgeRequest{Prefixes: []string{"/assets/img/"}}), apiv1.SchemaCachePurge, &p)
	if p.Seq != 2 {
		t.Fatalf("scoped purge seq %d", p.Seq)
	}
	purge(scoped, svcB.ID, apiv1.CachePurgeRequest{All: true}).expectErr(t, 404, apiv1.CodeNotFound)
	dry(scoped, svcB.ID, "1", apiv1.CachePurgeRequest{All: true}).expectErr(t, 404, apiv1.CodeNotFound)
	scoped.do("GET", "/api/v1/services/"+svcB.ID+"/purges", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	purge(scoped, plain.ID, apiv1.CachePurgeRequest{All: true}).expectErr(t, 404, apiv1.CodeNotFound)
	var sc apiv1.ServiceCache
	decode(scoped.do("GET", "/api/v1/services/"+svcA.ID+"/purges", nil, nil), apiv1.SchemaServiceCache, &sc)
	if sc.Seq != 2 || len(sc.Purges) != 2 {
		t.Fatalf("service cache: %+v", sc)
	}
	var denied int
	st.View(ctx, func(rt *store.ReadTx) error {
		evs, _ := rt.Events(store.EventQuery{Type: "access.denied", Limit: 100})
		denied = len(evs)
		return nil
	})
	if denied == 0 {
		t.Fatal("out-of-scope purge not audited")
	}

	// Unpublishing drops the purge state with the service.
	if r := owner.do("DELETE", "/api/v1/services/"+svcA.ID, nil, map[string]string{"If-Match": apiv1.ETag(1)}); r.status != 204 {
		t.Fatalf("delete: %d %s", r.status, r.body)
	}
	owner.do("GET", "/api/v1/services/"+svcA.ID+"/purges", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	if err := st.View(ctx, func(rt *store.ReadTx) error {
		_, err := rt.Get(apiv1.ResourceServiceCache, svcA.ID)
		return err
	}); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("service cache kept: %v", err)
	}
}

// TestProxyEndToEnd publishes an upstream origin to an enrolled edge-only
// node (no agent role, no share) through the real control stream: content
// is fetched and cached by the edge, and a purge through the API reaches
// the edge's snapshot and invalidates exactly the purged path.
func TestProxyEndToEnd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("enrolls a linux node")
	}
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond})
	pub := publish.New(auth.Static(st), PublishOptions(ctl, slog.New(slog.DiscardHandler)))
	cctx, cstop := context.WithCancel(ctx)
	cdone := make(chan struct{})
	go func() { ctl.Run(cctx); close(cdone) }()
	defer func() { cstop(); <-cdone }()
	<-ctl.Ready()
	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		ctl.Routes(mux, a)
		pub.Routes(mux, a)
		pub.CacheRoutes(mux, a)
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
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	inv, err := en.CreateInvitation(ctx, ownerActor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
	if err != nil {
		t.Fatal(err)
	}
	nodeData := filepath.Join(dir, "nodedata")
	c := enroll.NewClient(filepath.Join(nodeData, "node", enroll.IdentityDir), "https://"+addr.String(), nil)
	roles := []apiv1.Role{apiv1.RoleEdge}
	e, err := c.Enroll(ctx, inv.Token, enroll.EnrollInfo{Hostname: "edge-only-01", Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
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
	proxy := &publish.Proxy{Dir: filepath.Join(nodeData, "edge", "cache"), Snapshots: ag,
		Allow: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}}
	edge := &publish.Edge{Snapshots: ag, Proxy: proxy, LastContact: func() time.Time { return ag.Status().LastContact }}
	ag.InFlight = edge.InFlight
	actx, astop := context.WithCancel(ctx)
	defer astop()
	go ag.Run(actx)
	go proxy.Run(actx)
	edgeSrv := httptest.NewServer(edge.Handler(apiv1.ListenerHTTP))
	defer edgeSrv.Close()

	var mu sync.Mutex
	version, hits := "v1", 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		v := version
		mu.Unlock()
		w.Header().Set("Cache-Control", "max-age=3600")
		io.WriteString(w, v+":"+r.URL.Path)
	}))
	defer up.Close()
	_, port, _ := strings.Cut(strings.TrimPrefix(up.URL, "http://"), ":")
	req := proxyReq("edge_proxy", "cdn.example.test", "http://localhost:"+port+"/origin", "", &apiv1.CachePolicy{})
	req.Targets = apiv1.ServiceTargets{NodeIDs: []string{e.NodeID}}
	var svc apiv1.Service
	if r = owner.do("POST", "/api/v1/services", req, nil); r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaService, &svc) != nil {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	if r := owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryActive},
		map[string]string{"If-Match": apiv1.ETag(2)}); r.status != 200 {
		t.Fatalf("delivery: %d %s", r.status, r.body)
	}
	get := func(path string) (int, string, string) {
		rq, _ := http.NewRequest("GET", edgeSrv.URL+path, nil)
		rq.Host = "cdn.example.test"
		res, err := http.DefaultClient.Do(rq)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b), res.Header.Get("X-Cache")
	}
	waitFor := func(path, body, xcache string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			code, b, x := get(path)
			if code == 200 && b == body && (xcache == "" || x == xcache) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("GET %s: %d %q %q, want %q %q", path, code, b, x, body, xcache)
			}
		}
	}
	waitFor("/assets/app.js", "v1:/origin/app.js", "")
	waitFor("/assets/app.js", "v1:/origin/app.js", "HIT")
	waitFor("/assets/style.css", "v1:/origin/style.css", "")
	var res apiv1.ServiceResolution
	if r := owner.do("GET", "/api/v1/services/"+svc.ID+"/targets", nil, nil); r.status != 200 ||
		apiv1.Decode([]byte(r.body), apiv1.SchemaServiceResolution, &res) != nil || res.Serving != 1 || res.Targets[0].State != apiv1.TargetServing {
		t.Fatalf("resolution: %d %s", r.status, r.body)
	}

	mu.Lock()
	version = "v2"
	mu.Unlock()
	if r := owner.do("POST", "/api/v1/services/"+svc.ID+"/purges", apiv1.CachePurgeRequest{Schema: apiv1.SchemaCachePurgeRequest,
		Paths: []string{"/assets/app.js"}}, nil); r.status != 202 {
		t.Fatalf("purge: %d %s", r.status, r.body)
	}
	waitFor("/assets/app.js", "v2:/origin/app.js", "")
	if _, b, x := get("/assets/style.css"); b != "v1:/origin/style.css" || x != "HIT" {
		t.Fatalf("unpurged path: %q %q", b, x)
	}
	if snap, _ := ag.Snapshot(); len(snap.Services) != 1 || snap.Services[0].PurgeSeq != 1 || len(snap.Shares) != 0 {
		t.Fatalf("snapshot: %+v", snap.Services)
	}
}
