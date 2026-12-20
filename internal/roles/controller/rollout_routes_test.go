package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/publish"
)

// TestRolloutEndToEnd drives staged rollouts through the API exactly as
// Services wires them, against three real agents on the control stream:
// drafts are validated and previewed, invalid ones are refused before
// activation, the first stage reaches only its node (partial deployment)
// and is acknowledged per node, direct edits are refused meanwhile, a
// disconnected node does not hold the last stage back and applies the new
// revision when it reconnects (drift heals), rollback restores the
// previous spec on every node, and drift reconciliation re-sends
// snapshots that are re-applied.
func TestRolloutEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond, Heartbeat: time.Second,
		StaleAfter: 2 * time.Second, OfflineAfter: 4 * time.Second})
	opts := PublishOptions(ctl, slog.New(slog.DiscardHandler))
	opts.RolloutTick, opts.DriftGrace = 50*time.Millisecond, time.Minute
	pub := publish.New(auth.Static(st), opts)
	cctx, cstop := context.WithCancel(ctx)
	cdone := make(chan struct{}, 2)
	go func() { ctl.Run(cctx); cdone <- struct{}{} }()
	go func() { pub.Run(cctx); cdone <- struct{}{} }()
	defer func() { cstop(); <-cdone; <-cdone }()
	<-ctl.Ready()

	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		pub.Routes(mux, a)
		pub.RolloutRoutes(mux, a)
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

	// Three agent+edge nodes, each with its own agent we can stop.
	roles := []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}
	type node struct {
		id    string
		c     *enroll.Client
		dir   string
		ag    *control.Agent
		stop  context.CancelFunc
		ended chan struct{}
	}
	start := func(n *node) {
		n.ag = control.NewAgent(n.c, filepath.Join(n.dir, "node", control.Dir), "test", roles, nil)
		n.ag.MaxBackoff = 200 * time.Millisecond
		actx, stop := context.WithCancel(ctx)
		n.stop, n.ended = stop, make(chan struct{})
		go func() { n.ag.Run(actx); close(n.ended) }()
	}
	var ns []*node
	for i := 0; i < 3; i++ {
		inv, err := en.CreateInvitation(ctx, ownerActor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
		if err != nil {
			t.Fatal(err)
		}
		d := filepath.Join(dir, fmt.Sprintf("node%d", i))
		c := enroll.NewClient(filepath.Join(d, "node", enroll.IdentityDir), "https://"+addr.String(), nil)
		e, err := c.Enroll(ctx, inv.Token, enroll.EnrollInfo{Hostname: fmt.Sprintf("sfo-edge-%02d", i), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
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
		n := &node{id: e.NodeID, c: c, dir: d}
		start(n)
		ns = append(ns, n)
	}
	defer func() {
		for _, n := range ns {
			n.stop()
			<-n.ended
		}
	}()
	slices.SortFunc(ns, func(x, y *node) int {
		switch {
		case x.id < y.id:
			return -1
		case x.id > y.id:
			return 1
		}
		return 0
	})
	ids := []string{ns[0].id, ns[1].id, ns[2].id}
	// applied returns the service revision and domains node n applied.
	applied := func(n *node, svc string) (uint64, []string) {
		snap, ok := n.ag.Snapshot()
		if !ok {
			return 0, nil
		}
		for _, s := range snap.Services {
			if s.ServiceID == svc {
				return s.Revision, s.Domains
			}
		}
		return 0, nil
	}
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	spec := func(domains ...string) apiv1.ServiceRequest {
		return apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "media", Domains: domains,
			Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
			Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{
				{Name: "primary", Kind: apiv1.EndpointUpstream, URL: "https://origin.example.test"}}},
			Targets: apiv1.ServiceTargets{NodeIDs: ids}}
	}
	r = owner.do("POST", "/api/v1/services", spec("v1.example.test"), nil)
	var svc apiv1.Service
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaService, &svc) != nil {
		t.Fatalf("create service: %d %s", r.status, r.body)
	}
	waitFor("revision 1 everywhere", func() bool {
		for _, n := range ns {
			if rev, _ := applied(n, svc.ID); rev != 1 {
				return false
			}
		}
		return true
	})
	getRollout := func() apiv1.ServiceRollout {
		t.Helper()
		r := owner.do("GET", "/api/v1/services/"+svc.ID+"/rollout", nil, nil)
		var ro apiv1.ServiceRollout
		if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaServiceRollout, &ro) != nil {
			t.Fatalf("rollout: %d %s", r.status, r.body)
		}
		return ro
	}
	newDraft := func(req apiv1.ServiceRequest) apiv1.ServiceDraft {
		t.Helper()
		r := owner.do("POST", "/api/v1/drafts", apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: svc.ID, Spec: &req}, nil)
		var d apiv1.ServiceDraft
		if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaServiceDraft, &d) != nil || d.BaseRevision == 0 {
			t.Fatalf("draft: %d %s", r.status, r.body)
		}
		return d
	}
	preview := func(d apiv1.ServiceDraft) apiv1.ServicePreview {
		t.Helper()
		r := owner.do("GET", "/api/v1/drafts/"+d.ID+"/preview", nil, nil)
		var pv apiv1.ServicePreview
		if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaServicePreview, &pv) != nil {
			t.Fatalf("preview: %d %s", r.status, r.body)
		}
		return pv
	}
	rollout := func(d apiv1.ServiceDraft, strat apiv1.RolloutStrategy) apiv1.ServiceRollout {
		t.Helper()
		r := owner.do("POST", "/api/v1/drafts/"+d.ID+"/rollout", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest, Strategy: strat},
			map[string]string{"If-Match": apiv1.ETag(d.Revision)})
		var ro apiv1.ServiceRollout
		if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaServiceRollout, &ro) != nil {
			t.Fatalf("start rollout: %d %s", r.status, r.body)
		}
		return ro
	}
	act := func(action string, rev uint64) apiv1.ServiceRollout {
		t.Helper()
		r := owner.do("POST", "/api/v1/services/"+svc.ID+"/rollout/"+action, nil, map[string]string{"If-Match": apiv1.ETag(rev)})
		var ro apiv1.ServiceRollout
		if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaServiceRollout, &ro) != nil {
			t.Fatalf("%s: %d %s", action, r.status, r.body)
		}
		return ro
	}

	// Invalid drafts are reported and refused before activation.
	bad := spec("v2.example.test")
	bad.Targets.SiteIDs = []string{apiv1.NewID(apiv1.PrefixSite)}
	bd := newDraft(bad)
	if pv := preview(bd); pv.Valid || len(pv.Problems) != 1 || pv.Problems[0].Field != "targets.site_ids[0]" {
		t.Fatalf("invalid preview: %+v", pv)
	}
	owner.do("POST", "/api/v1/drafts/"+bd.ID+"/rollout", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest},
		map[string]string{"If-Match": apiv1.ETag(bd.Revision)}).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	owner.do("POST", "/api/v1/drafts/"+bd.ID+"/rollout", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest,
		Strategy: apiv1.RolloutStrategy{Stages: []apiv1.RolloutStage{{Percent: 50}}}},
		map[string]string{"If-Match": apiv1.ETag(bd.Revision)}).expectErr(t, 400, apiv1.CodeInvalidArgument)
	if cur, _ := pub.GetService(ctx, svc.ID); cur.Revision != 1 {
		t.Fatalf("invalid draft changed the service: %+v", cur)
	}

	// Stage 1 = the first node only; manual advance.
	d := newDraft(spec("v1.example.test", "v2.example.test"))
	if pv := preview(d); !pv.Valid || pv.Summary.Update != 3 || len(pv.Changes) != 1 || pv.Changes[0] != "domains" {
		t.Fatalf("preview: %+v", pv)
	}
	strat := apiv1.RolloutStrategy{Stages: []apiv1.RolloutStage{{NodeIDs: []string{ids[0]}}, {Percent: 100}}, Manual: true}
	// Dry run (card PG5): the plan the rollout will freeze; nothing stored.
	pr := owner.do("POST", "/api/v1/drafts/"+d.ID+"/rollout/preview", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest, Strategy: strat}, nil)
	var plan apiv1.RolloutPlan
	if pr.status != 200 || apiv1.Decode([]byte(pr.body), apiv1.SchemaRolloutPlan, &plan) != nil || !plan.Valid || len(plan.Nodes) != 3 ||
		plan.Stages[0].Nodes != 1 || plan.Stages[1].Cumulative != 3 || plan.DraftRevision != d.Revision {
		t.Fatalf("rollout preview: %d %s", pr.status, pr.body)
	}
	owner.do("POST", "/api/v1/drafts/"+d.ID+"/rollout/preview", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest,
		Strategy: apiv1.RolloutStrategy{Stages: []apiv1.RolloutStage{{Percent: 50}}}}, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	bp := owner.do("POST", "/api/v1/drafts/"+bd.ID+"/rollout/preview", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest}, nil)
	var blocked apiv1.RolloutPlan
	if bp.status != 200 || apiv1.Decode([]byte(bp.body), apiv1.SchemaRolloutPlan, &blocked) != nil || blocked.Valid || blocked.Blocked == "" {
		t.Fatalf("blocked preview: %d %s", bp.status, bp.body)
	}
	if cur, _ := pub.GetService(ctx, svc.ID); cur.Revision != 1 {
		t.Fatalf("preview changed the service: %+v", cur)
	}
	ro := rollout(d, strat)
	if ro.Nodes[0].NodeID != ids[0] || ro.Nodes[0].Stage != 0 || ro.Nodes[1].Stage != 1 {
		t.Fatalf("plan: %+v", ro.Nodes)
	}
	for i, n := range ro.Nodes {
		if n.NodeID != plan.Nodes[i].NodeID || n.Stage != plan.Nodes[i].Stage {
			t.Fatalf("node %d: rollout %+v, preview %+v", i, n, plan.Nodes[i])
		}
	}
	waitFor("stage 1 acknowledged", func() bool {
		ro = getRollout()
		return ro.StageCompleteAt != nil
	})
	if ro.Progress.Applied != 1 || ro.Progress.Pending != 2 || ro.Nodes[0].Status != apiv1.NodeApplied || ro.Nodes[0].AppliedRevision != 2 {
		t.Fatalf("stage 1: %+v", ro)
	}
	if rev, dom := applied(ns[0], svc.ID); rev != 2 || len(dom) != 2 {
		t.Fatalf("canary: %d %v", rev, dom)
	}
	time.Sleep(200 * time.Millisecond) // several runner ticks: manual stays put
	for _, n := range ns[1:] {
		if rev, _ := applied(n, svc.ID); rev != 1 {
			t.Fatalf("unreleased node %s on revision %d", n.id, rev)
		}
	}
	if ro = getRollout(); ro.Stage != 0 {
		t.Fatalf("manual rollout advanced: %+v", ro)
	}
	owner.do("PUT", "/api/v1/services/"+svc.ID, spec("v9.example.test"), map[string]string{"If-Match": apiv1.ETag(2)}).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)

	// The third node disconnects; advancing completes without it.
	ns[2].stop()
	<-ns[2].ended
	waitFor("node 3 stale", func() bool {
		_, acks := ctl.ServiceAcks(svc.ID)
		return acks[ids[2]].Conn != apiv1.ConnOnline
	})
	ro = act("advance", ro.Revision)
	waitFor("rollout complete", func() bool {
		ro = getRollout()
		return ro.State == apiv1.RolloutCompleted
	})
	if ro.Progress.Applied != 2 || ro.Progress.Disconnected != 1 || ro.Nodes[2].Status != apiv1.NodeDisconnected {
		t.Fatalf("completed: %+v", ro)
	}
	var drift apiv1.ServiceDrift
	r = owner.do("GET", "/api/v1/services/"+svc.ID+"/drift", nil, nil)
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaServiceDrift, &drift) != nil || drift.InSync != 2 || drift.Drifted != 1 {
		t.Fatalf("drift: %d %s", r.status, r.body)
	}
	// Reconnect: the node applies revision 2 on its own.
	start(ns[2])
	waitFor("reconnected node applied", func() bool {
		rev, _ := applied(ns[2], svc.ID)
		return rev == 2 && getRollout().Progress.Applied == 3
	})
	r = owner.do("GET", "/api/v1/services/"+svc.ID+"/drift", nil, nil)
	if apiv1.Decode([]byte(r.body), apiv1.SchemaServiceDrift, &drift) != nil || drift.InSync != 3 || drift.Drifted != 0 {
		t.Fatalf("drift after reconnect: %s", r.body)
	}

	// Revision 3 everywhere, then rolled back: revision 4 = revision 2's spec.
	ro = rollout(newDraft(spec("v3.example.test")), apiv1.RolloutStrategy{})
	waitFor("revision 3 complete", func() bool { return getRollout().State == apiv1.RolloutCompleted })
	ro = act("rollback", getRollout().Revision)
	if ro.State != apiv1.RolloutRolledBack || ro.RollbackRevision != 4 {
		t.Fatalf("rollback: %+v", ro)
	}
	waitFor("rollback applied everywhere", func() bool {
		for _, n := range ns {
			if rev, dom := applied(n, svc.ID); rev != 4 || len(dom) != 2 || dom[1] != "v2.example.test" {
				return false
			}
		}
		return getRollout().Progress.Applied == 3
	})

	// Reconcile: nothing drifted, nothing re-sent; a forced re-send is
	// re-applied under a new snapshot revision.
	r = owner.do("POST", "/api/v1/services/"+svc.ID+"/drift/reconcile", nil, nil)
	if apiv1.Decode([]byte(r.body), apiv1.SchemaServiceDrift, &drift) != nil || len(drift.Redelivered) != 0 || drift.InSync != 3 {
		t.Fatalf("reconcile: %d %s", r.status, r.body)
	}
	before := ns[0].ag.Status().Revision
	if got, err := ctl.Redeliver(ctx, []string{ids[0]}); err != nil || len(got) != 1 {
		t.Fatalf("redeliver: %v %v", got, err)
	}
	waitFor("re-sent snapshot applied", func() bool {
		h, err := ctl.Health(ctx, ids[0])
		return ns[0].ag.Status().Revision > before && err == nil && h.InSync
	})

	// The audit log has the rollout lifecycle.
	var evs apiv1.Page[apiv1.Event]
	r = owner.do("GET", "/api/v1/events?type=service_rollout.&limit=100", nil, nil)
	if json.Unmarshal([]byte(r.body), &evs) != nil || len(evs.Items) < 5 {
		t.Fatalf("rollout events: %s", r.body)
	}
}
