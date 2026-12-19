package controller

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/control"
	"meridian/internal/enroll"
	"meridian/internal/httpapi"
	"meridian/internal/linkpolicy"
)

// TestLinkPoliciesEndToEnd (card 42c) wires the controller like Services:
// approved agents run the real control stream. A policy reaches both of
// its nodes' snapshots seen from each side; one policy per pair in either
// order; writes are conditional; slow thresholds reach the collector;
// removal clears both snapshots.
func TestLinkPoliciesEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond, Heartbeat: 200 * time.Millisecond,
		LinkPolicies: linkpolicy.Read})
	thresholds := make(chan map[[2]string]time.Duration, 16)
	lp := linkpolicy.New(auth.Static(st), linkpolicy.Options{Changed: ctl.Notify,
		Thresholds: func(m map[[2]string]time.Duration) { thresholds <- m }})
	cctx, cstop := context.WithCancel(ctx)
	cdone := make(chan struct{})
	go func() { ctl.Run(cctx); close(cdone) }()
	defer func() { cstop(); <-cdone }()
	<-ctl.Ready()
	go lp.Run(cctx)
	if m := <-thresholds; len(m) != 0 {
		t.Fatalf("initial thresholds %v", m)
	}

	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		lp.Routes(mux, a)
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
	anon.do("GET", "/api/v1/link-policies", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	enrollNode := func(name string) (string, *control.Agent) {
		inv, err := en.CreateInvitation(ctx, ownerActor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
		if err != nil {
			t.Fatal(err)
		}
		data := filepath.Join(dir, name)
		c := enroll.NewClient(filepath.Join(data, enroll.IdentityDir), "https://"+addr.String(), nil)
		roles := []apiv1.Role{apiv1.RoleAgent}
		e, err := c.Enroll(ctx, inv.Token, enroll.EnrollInfo{Hostname: name, Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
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
		ag := control.NewAgent(c, filepath.Join(data, control.Dir), "test", roles, nil)
		ag.MaxBackoff = 200 * time.Millisecond
		return e.NodeID, ag
	}
	id1, ag1 := enrollNode("lnk-01")
	id2, ag2 := enrollNode("lnk-02")
	id3, ag3 := enrollNode("lnk-03")
	actx, astop := context.WithCancel(ctx)
	defer astop()
	go ag1.Run(actx)
	go ag2.Run(actx)
	go ag3.Run(actx)

	waitSnap := func(what string, ag *control.Agent, ok func([]apiv1.NodeLinkPolicy) bool) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			snap, have := ag.Snapshot()
			if have && ok(snap.LinkPolicies) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %+v", what, snap.LinkPolicies)
			}
		}
	}
	req := func(from, to string) apiv1.LinkPolicyRequest {
		return apiv1.LinkPolicyRequest{Schema: apiv1.SchemaLinkPolicyRequest, LinkPolicySpec: apiv1.LinkPolicySpec{
			FromNodeID: from, ToNodeID: to, Enabled: true, ForwardBytesPerSecond: 10 << 20, SlowMs: 300, MaxAttempts: 5}}
	}
	decode := func(r reply) apiv1.LinkPolicy {
		t.Helper()
		var p apiv1.LinkPolicy
		if err := apiv1.Decode([]byte(r.body), apiv1.SchemaLinkPolicy, &p); err != nil {
			t.Fatalf("decode %d %s: %v", r.status, r.body, err)
		}
		return p
	}

	// Create: 201 with ETag; both ends see it from their side.
	r = owner.do("POST", "/api/v1/link-policies", req(id1, id2), nil)
	if r.status != 201 || r.res.Header.Get("ETag") != `"1"` {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	p := decode(r)
	if p.UpdatedBy != ownerActor.ID || p.Revision != 1 || !p.Enabled {
		t.Fatalf("created %+v", p)
	}
	waitSnap("receiver side", ag2, func(ps []apiv1.NodeLinkPolicy) bool {
		return len(ps) == 1 && ps[0].PeerID == id1 && ps[0].ReceiveBytesPerSecond == 10<<20 && ps[0].SendBytesPerSecond == 0 &&
			ps[0].MaxAttempts == 5 && ps[0].SlowMs == 300 && ps[0].PolicyID == p.ID
	})
	waitSnap("sender side", ag1, func(ps []apiv1.NodeLinkPolicy) bool {
		return len(ps) == 1 && ps[0].PeerID == id2 && ps[0].ReceiveBytesPerSecond == 0 && ps[0].SendBytesPerSecond == 10<<20
	})
	if snap, _ := ag3.Snapshot(); len(snap.LinkPolicies) != 0 {
		t.Fatalf("unrelated node got %+v", snap.LinkPolicies)
	}
	if m := <-thresholds; m[[2]string{id1, id2}] != 300*time.Millisecond || m[[2]string{id2, id1}] != 300*time.Millisecond {
		t.Fatalf("thresholds after create %v", m)
	}

	// One policy per pair, in either order; bad requests.
	r = owner.do("POST", "/api/v1/link-policies", req(id2, id1), nil)
	r.expectErr(t, 409, apiv1.CodeAlreadyExists)
	owner.do("POST", "/api/v1/link-policies", req(id1, id1), nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	owner.do("POST", "/api/v1/link-policies", req(id1, apiv1.NewID(apiv1.PrefixNode)), nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	bad := req(id1, id3)
	bad.MaxAttempts = 99
	owner.do("POST", "/api/v1/link-policies", bad, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)

	// Listing and lookup by pair.
	list := func(q string) apiv1.LinkPolicyPage {
		t.Helper()
		r := owner.do("GET", "/api/v1/link-policies"+q, nil, nil)
		var pg apiv1.LinkPolicyPage
		if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaLinkPolicyPage, &pg) != nil {
			t.Fatalf("list %s: %d %s", q, r.status, r.body)
		}
		return pg
	}
	if n := len(list("").Items); n != 1 {
		t.Fatalf("list all: %d", n)
	}
	if n := len(list("?node=" + id2 + "&peer=" + id1).Items); n != 1 {
		t.Fatalf("pair lookup: %d", n)
	}
	if n := len(list("?node=" + id3).Items); n != 0 {
		t.Fatalf("node filter: %d", n)
	}
	owner.do("GET", "/api/v1/link-policies?peer="+id1, nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	if r := owner.do("GET", "/api/v1/link-policies/"+p.ID, nil, nil); r.status != 200 || r.res.Header.Get("ETag") != `"1"` {
		t.Fatalf("get: %d %s", r.status, r.body)
	}

	// Conditional replacement; the pair is fixed, its order may flip.
	next := req(id2, id1)
	next.Enabled, next.ForwardBytesPerSecond, next.ReverseBytesPerSecond, next.SlowMs = false, 0, 2<<20, 0
	path := "/api/v1/link-policies/" + p.ID
	owner.do("PUT", path, next, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	owner.do("PUT", path, next, map[string]string{"If-Match": `"9"`}).expectErr(t, 412, apiv1.CodeRevisionMismatch)
	owner.do("PUT", path, req(id1, id3), map[string]string{"If-Match": `"1"`}).expectErr(t, 400, apiv1.CodeInvalidArgument)
	if r := owner.do("PUT", path, req(id1, id2), map[string]string{"If-Match": `"1"`}); r.code(t) != apiv1.CodeFailedPrecondition {
		t.Fatalf("unchanged values: %d %s", r.status, r.body)
	}
	r = owner.do("PUT", path, next, map[string]string{"If-Match": `"1"`})
	if r.status != 200 || r.res.Header.Get("ETag") != `"2"` {
		t.Fatalf("put: %d %s", r.status, r.body)
	}
	// Now from = id2: id1 receives the forward (0) and id2 the reverse (2 MiB/s).
	waitSnap("disabled on id1", ag1, func(ps []apiv1.NodeLinkPolicy) bool {
		return len(ps) == 1 && !ps[0].Enabled && ps[0].ReceiveBytesPerSecond == 0 && ps[0].Revision == 2
	})
	waitSnap("disabled on id2", ag2, func(ps []apiv1.NodeLinkPolicy) bool {
		return len(ps) == 1 && !ps[0].Enabled && ps[0].ReceiveBytesPerSecond == 2<<20
	})
	if m := <-thresholds; len(m) != 0 {
		t.Fatalf("thresholds after clearing slow_ms %v", m)
	}

	// Removal restores defaults on both ends; the pair can be added again.
	owner.do("DELETE", path, nil, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	if r := owner.do("DELETE", path, nil, map[string]string{"If-Match": `"2"`}); r.status != 204 {
		t.Fatalf("delete: %d %s", r.status, r.body)
	}
	for _, ag := range []*control.Agent{ag1, ag2} {
		waitSnap("removed", ag, func(ps []apiv1.NodeLinkPolicy) bool { return len(ps) == 0 })
	}
	owner.do("GET", path, nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	if r := owner.do("POST", "/api/v1/link-policies", req(id2, id1), nil); r.status != 201 || decode(r).ID == p.ID {
		t.Fatalf("re-add: %d %s", r.status, r.body)
	}
}
