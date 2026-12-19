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
	"meridian/internal/tenancy"
)

// TestTenancyEndToEnd runs two customers on one shared agent+edge node,
// wired like Services: ownership rules are enforced on every write, each
// customer's domain serves only its own share, suspending one customer
// refuses only its service on the edge (with a reason) while the other
// keeps serving, edge usage reaches the controller through heartbeats,
// and a quota with action "suspend" stops delivery until it is raised.
func TestTenancyEndToEnd(t *testing.T) {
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
	var ten *tenancy.Service
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond,
		Usage: func(n, b string, u []apiv1.ServiceUsage) { ten.Record(n, b, u) }})
	ten = tenancy.New(auth.Static(st), tenancy.Options{Changed: ctl.Notify, FlushEvery: time.Hour})
	sh := shares.New(auth.Static(st), shares.Options{Reports: ctl, Changed: ctl.Notify})
	pubOpts := PublishOptions(ctl, slog.New(slog.DiscardHandler))
	pubOpts.Tenancy = ten
	pub := publish.New(auth.Static(st), pubOpts)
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
		ten.Routes(mux, a)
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
	anon.do("GET", "/api/v1/customers", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	// One shared agent+edge node.
	inv, err := en.CreateInvitation(ctx, ownerActor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
	if err != nil {
		t.Fatal(err)
	}
	nodeData := filepath.Join(dir, "nodedata")
	c := enroll.NewClient(filepath.Join(nodeData, "node", enroll.IdentityDir), "https://"+addr.String(), nil)
	roles := []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}
	e, err := c.Enroll(ctx, inv.Token, enroll.EnrollInfo{Hostname: "shared-edge-01", Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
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
	ag.Usage = edge.Usage
	actx, astop := context.WithCancel(ctx)
	defer astop()
	go ag.Run(actx)
	go mgr.Run(actx)
	edgeSrv := httptest.NewServer(edge.Handler(apiv1.ListenerHTTP))
	defer edgeSrv.Close()

	get := func(host, path string) (int, string) {
		req, _ := http.NewRequest("GET", edgeSrv.URL+path, nil)
		req.Host = host
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	waitStatus := func(want int, host, path string) string {
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			code, body := get(host, path)
			if code == want {
				return body
			}
			if time.Now().After(deadline) {
				t.Fatalf("GET %s%s: want %d, got %d %s", host, path, want, code, body)
			}
		}
	}
	reason := func(body string) string {
		var env apiv1.ErrorEnvelope
		if json.Unmarshal([]byte(body), &env) != nil || env.Error == nil {
			t.Fatalf("not an error envelope: %s", body)
		}
		return env.Error.Details["reason"]
	}

	// Two shares on the same server, one per customer.
	mkShare := func(name, file, content string) apiv1.Share {
		folder := filepath.Join(dir, "srv", name)
		os.MkdirAll(folder, 0o755)
		os.WriteFile(filepath.Join(folder, file), []byte(content), 0o644)
		r := owner.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: name}, nil)
		var share apiv1.Share
		if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaShare, &share) != nil {
			t.Fatalf("create share: %d %s", r.status, r.body)
		}
		if r = owner.do("POST", "/api/v1/shares/"+share.ID+"/assignments", apiv1.ShareAssignment{Schema: apiv1.SchemaShareAssignment,
			Assign: []apiv1.ShareAssignmentItem{{NodeID: e.NodeID, Role: apiv1.ShareReceiveOnly, Path: folder}}}, nil); r.status != 200 {
			t.Fatalf("assign: %d %s", r.status, r.body)
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, st, ok := mgr.Share(share.ID); ok && st == apiv1.MemberActive {
				return share
			}
			if time.Now().After(deadline) {
				t.Fatal("share folder not accepted")
			}
		}
	}
	alphaShare := mkShare("alpha", "a.txt", "alpha content")
	betaShare := mkShare("beta", "b.txt", "beta content")

	decodeCustomer := func(r reply) apiv1.Customer {
		t.Helper()
		var cu apiv1.Customer
		if (r.status != 200 && r.status != 201) || apiv1.Decode([]byte(r.body), apiv1.SchemaCustomer, &cu) != nil {
			t.Fatalf("customer: %d %s", r.status, r.body)
		}
		return cu
	}
	custReq := func(name, domain, shareID string, q apiv1.CustomerQuota) apiv1.CustomerRequest {
		return apiv1.CustomerRequest{Schema: apiv1.SchemaCustomerRequest, Name: name, Email: "ops@" + domain,
			Domains: []string{domain}, ShareIDs: []string{shareID}, Quota: q}
	}
	custA := decodeCustomer(owner.do("POST", "/api/v1/customers", custReq("Alpha Co", "alpha.test", alphaShare.ID, apiv1.CustomerQuota{}), nil))
	betaReq := custReq("Beta Co", "beta.test", betaShare.ID, apiv1.CustomerQuota{})
	custB := decodeCustomer(owner.do("POST", "/api/v1/customers", betaReq, nil))
	if custA.State != apiv1.CustomerActive || custA.Usage == nil || custA.Quota.Action != apiv1.QuotaAdvisory {
		t.Fatalf("new customer: %+v", custA)
	}
	// Claims never overlap; links need existing shares.
	owner.do("POST", "/api/v1/customers", custReq("Squatter", "cdn.alpha.test", betaShare.ID, apiv1.CustomerQuota{}), nil).
		expectErr(t, 409, apiv1.CodeAlreadyExists)
	owner.do("POST", "/api/v1/customers", custReq("Ghost", "ghost.test", apiv1.NewID(apiv1.PrefixShare), apiv1.CustomerQuota{}), nil).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)

	svcReq := func(name, domain, shareID, cust string) apiv1.ServiceRequest {
		return apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: name, Domains: []string{domain},
			Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{ShareID: shareID},
			Targets: apiv1.ServiceTargets{NodeIDs: []string{e.NodeID}}, CustomerID: cust}
	}
	// Ownership: claimed domains only for their owner, owned services only
	// on the owner's claims and linked shares.
	for _, bad := range []apiv1.ServiceRequest{
		svcReq("unowned", "cdn.alpha.test", alphaShare.ID, ""),
		svcReq("stolen", "cdn.alpha.test", alphaShare.ID, custB.ID),
		svcReq("unclaimed", "cdn.other.test", alphaShare.ID, custA.ID),
		svcReq("unlinked", "cdn.alpha.test", betaShare.ID, custA.ID),
		svcReq("nobody", "cdn.alpha.test", alphaShare.ID, apiv1.NewID(apiv1.PrefixCustomer)),
	} {
		if r := owner.do("POST", "/api/v1/services", bad, nil); r.status != 422 {
			t.Errorf("%s: %d %s", bad.Name, r.status, r.body)
		}
	}
	createSvc := func(req apiv1.ServiceRequest) apiv1.Service {
		r := owner.do("POST", "/api/v1/services", req, nil)
		var sv apiv1.Service
		if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaService, &sv) != nil {
			t.Fatalf("create service: %d %s", r.status, r.body)
		}
		return sv
	}
	svcA := createSvc(svcReq("alpha_site", "cdn.alpha.test", alphaShare.ID, custA.ID))
	svcB := createSvc(svcReq("beta_site", "cdn.beta.test", betaShare.ID, custB.ID))
	if svcA.CustomerID != custA.ID {
		t.Fatalf("owner not stored: %+v", svcA)
	}
	// A customer cannot drop a claim or link its services use, nor be
	// deleted while it owns services.
	dropped := custReq("Alpha Co", "alpha2.test", alphaShare.ID, apiv1.CustomerQuota{})
	owner.do("PUT", "/api/v1/customers/"+custA.ID, dropped, map[string]string{"If-Match": apiv1.ETag(1)}).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	owner.do("DELETE", "/api/v1/customers/"+custA.ID, nil, map[string]string{"If-Match": apiv1.ETag(1)}).expectErr(t, 422, apiv1.CodeFailedPrecondition)

	if r := owner.do("POST", "/api/v1/nodes/"+e.NodeID+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryActive},
		map[string]string{"If-Match": apiv1.ETag(2)}); r.status != 200 {
		t.Fatalf("delivery: %d %s", r.status, r.body)
	}
	if body := waitStatus(200, "cdn.alpha.test", "/a.txt"); body != "alpha content" {
		t.Fatalf("alpha: %q", body)
	}
	if body := waitStatus(200, "cdn.beta.test", "/b.txt"); body != "beta content" {
		t.Fatalf("beta: %q", body)
	}
	// Isolation on the shared server: each domain reaches only its share.
	if code, _ := get("cdn.alpha.test", "/b.txt"); code != 404 {
		t.Fatalf("alpha domain served beta's file: %d", code)
	}
	if code, _ := get("cdn.beta.test", "/a.txt"); code != 404 {
		t.Fatalf("beta domain served alpha's file: %d", code)
	}

	// Operator suspension: only alpha is refused, with a reason.
	susp := func(id string, rev uint64, on bool, why string) apiv1.Customer {
		return decodeCustomer(owner.do("POST", "/api/v1/customers/"+id+"/suspension",
			apiv1.CustomerSuspension{Schema: apiv1.SchemaCustomerSuspension, Suspended: on, Reason: why}, map[string]string{"If-Match": apiv1.ETag(rev)}))
	}
	if cu := susp(custA.ID, 1, true, "invoice overdue"); cu.State != apiv1.CustomerSuspended || cu.Revision != 2 {
		t.Fatalf("suspended: %+v", cu)
	}
	if got := reason(waitStatus(403, "cdn.alpha.test", "/a.txt")); got != string(apiv1.SuspendedByOperator) {
		t.Fatalf("suspension reason %q", got)
	}
	if code, _ := get("cdn.beta.test", "/b.txt"); code != 200 {
		t.Fatalf("other customer affected by suspension: %d", code)
	}
	var res apiv1.ServiceResolution
	if r := owner.do("GET", "/api/v1/services/"+svcA.ID+"/targets", nil, nil); r.status != 200 ||
		apiv1.Decode([]byte(r.body), apiv1.SchemaServiceResolution, &res) != nil || res.Suspended != apiv1.SuspendedByOperator {
		t.Fatalf("resolution: %d %s", r.status, r.body)
	}
	if cu := susp(custA.ID, 2, false, ""); cu.State != apiv1.CustomerActive {
		t.Fatalf("resumed: %+v", cu)
	}
	waitStatus(200, "cdn.alpha.test", "/a.txt")

	// Metering and a quota with action suspend for beta.
	betaReq.Quota = apiv1.CustomerQuota{Requests: 5, Action: apiv1.QuotaSuspend}
	decodeCustomer(owner.do("PUT", "/api/v1/customers/"+custB.ID, betaReq, map[string]string{"If-Match": apiv1.ETag(1)}))
	for i := 0; i < 6; i++ {
		if code, _ := get("cdn.beta.test", "/b.txt"); code != 200 {
			t.Fatalf("beta request %d: %d", i, code)
		}
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		ag.Nudge()
		if err := ten.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if cu := decodeCustomer(owner.do("GET", "/api/v1/customers/"+custB.ID, nil, nil)); cu.State == apiv1.CustomerOverQuota {
			if cu.Usage.Requests < 6 || cu.Usage.ExceededAt == nil {
				t.Fatalf("usage: %+v", cu.Usage)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("quota never exceeded")
		}
	}
	if got := reason(waitStatus(403, "cdn.beta.test", "/b.txt")); got != string(apiv1.SuspendedOverQuota) {
		t.Fatalf("quota reason %q", got)
	}
	if code, _ := get("cdn.alpha.test", "/a.txt"); code != 200 {
		t.Fatalf("alpha affected by beta's quota: %d", code)
	}
	var usage apiv1.CustomerUsage
	if r := owner.do("GET", "/api/v1/customers/"+custB.ID+"/usage", nil, nil); r.status != 200 ||
		apiv1.Decode([]byte(r.body), apiv1.SchemaCustomerUsage, &usage) != nil || len(usage.Services) != 1 ||
		usage.Services[0].ServiceID != svcB.ID || usage.Bytes < 6*uint64(len("beta content")) {
		t.Fatalf("usage detail: %d %s", r.status, r.body)
	}
	// Alpha's usage is metered separately.
	if r := owner.do("GET", "/api/v1/customers/"+custA.ID+"/usage", nil, nil); r.status != 200 ||
		apiv1.Decode([]byte(r.body), apiv1.SchemaCustomerUsage, &usage) != nil || usage.Requests == 0 || usage.Services[0].ServiceID != svcA.ID {
		t.Fatalf("alpha usage: %d %s", r.status, r.body)
	}
	// Raising the quota lifts the suspension at once.
	betaReq.Quota.Requests = 0
	if cu := decodeCustomer(owner.do("PUT", "/api/v1/customers/"+custB.ID, betaReq, map[string]string{"If-Match": apiv1.ETag(2)})); cu.State != apiv1.CustomerActive {
		t.Fatalf("after raise: %+v", cu)
	}
	waitStatus(200, "cdn.beta.test", "/b.txt")

	var evs apiv1.Page[apiv1.Event]
	r = owner.do("GET", "/api/v1/events?type=customer.&limit=100", nil, nil)
	if json.Unmarshal([]byte(r.body), &evs) != nil {
		t.Fatalf("events: %s", r.body)
	}
	seen := map[string]bool{}
	for _, ev := range evs.Items {
		seen[ev.Type] = true
	}
	for _, typ := range []string{"customer.created", "customer.suspended", "customer.resumed", "customer.quota_exceeded", "customer.quota_cleared"} {
		if !seen[typ] {
			t.Errorf("missing event %s: %v", typ, seen)
		}
	}
}
