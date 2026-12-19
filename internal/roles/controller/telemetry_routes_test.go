package controller

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/control"
	"meridian/internal/enroll"
	"meridian/internal/httpapi"
	"meridian/internal/telemetry"
)

// TestTelemetryEndToEnd wires the controller like Services: two enrolled
// agents send telemetry in real heartbeats over mutual TLS; the API shows
// per-node history and both directions of the link between them with
// independent health (n1 -> n2 healthy, n2 -> n1 failing).
func TestTelemetryEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	// Share filter (card 42c): members by share, filled once nodes enroll.
	shareMembers := map[string]map[string]bool{}
	var smu sync.Mutex
	tel := telemetry.New(telemetry.Options{Path: filepath.Join(dir, telemetry.FileName),
		ShareMembers: func(_ context.Context, id string) (map[string]bool, error) {
			smu.Lock()
			defer smu.Unlock()
			if m, ok := shareMembers[id]; ok {
				return m, nil
			}
			return nil, apiv1.Errorf(apiv1.CodeNotFound, "share %s not found", id)
		}})
	tctx, tstop := context.WithCancel(ctx)
	tdone := make(chan error, 1)
	go func() { tdone <- tel.Run(tctx) }()
	defer func() { tstop(); <-tdone }()
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond, Heartbeat: 200 * time.Millisecond,
		Telemetry: func(n apiv1.NodeIdentity, hb apiv1.Heartbeat, at time.Time) { tel.Observe(n.ID, n.SiteID, hb, at) }})
	cctx, cstop := context.WithCancel(ctx)
	cdone := make(chan struct{})
	go func() { ctl.Run(cctx); close(cdone) }()
	defer func() { cstop(); <-cdone }()
	<-ctl.Ready()

	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		tel.Routes(mux, a)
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
	anon.do("GET", "/api/v1/telemetry", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	type sim struct {
		id string
		ag *control.Agent
		mu sync.Mutex
		n  uint64
	}
	enrollNode := func(name string) *sim {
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
		return &sim{id: e.NodeID, ag: ag}
	}
	n1, n2 := enrollNode("tel-01"), enrollNode("tel-02")
	// Simulated replication: n2 pulls from n1 fine, n1 pulling from n2
	// fails (an asymmetric outage).
	contribute := func(self, peer *sim, fails bool) {
		self.ag.AddTelemetry(func(t *apiv1.TelemetryReport) {
			self.mu.Lock()
			self.n++
			n := self.n
			self.mu.Unlock()
			t.Replication = &apiv1.ReplicationCounters{Files: n, Bytes: n << 20}
			l := apiv1.LinkCounters{PeerID: peer.id, Requests: 10 * n, Answered: 10 * n, Bytes: n << 20, LatencyMicros: 10 * n * 5000}
			if fails {
				l.Answered, l.Failures, l.Bytes, l.LatencyMicros, l.LastError = 0, 10*n, 0, 0, "peer unreachable"
			}
			t.Links = []apiv1.LinkCounters{l}
		})
	}
	contribute(n2, n1, false)
	contribute(n1, n2, true)
	actx, astop := context.WithCancel(ctx)
	defer astop()
	go n1.ag.Run(actx)
	go n2.ag.Run(actx)

	var page apiv1.LinkHealthPage
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		r := owner.do("GET", "/api/v1/telemetry/links", nil, nil)
		if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaLinkHealthPage, &page) != nil {
			t.Fatalf("links: %d %s", r.status, r.body)
		}
		if page.Counts.Healthy == 1 && page.Counts.Failing == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("links never showed both directions: %+v", page)
		}
	}
	for _, h := range page.Items {
		switch {
		case h.FromNodeID == n1.id && h.ToNodeID == n2.id && h.State == apiv1.LinkHealthy && h.LatencyMs == 5:
		case h.FromNodeID == n2.id && h.ToNodeID == n1.id && h.State == apiv1.LinkFailing && h.LastError == "peer unreachable":
		default:
			t.Fatalf("unexpected link %+v", h)
		}
	}
	r = owner.do("GET", "/api/v1/nodes/"+n2.id+"/telemetry?range=6h", nil, nil)
	var nt apiv1.NodeTelemetry
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaNodeTelemetry, &nt) != nil {
		t.Fatalf("node telemetry: %d %s", r.status, r.body)
	}
	if last := nt.Points[len(nt.Points)-1]; len(nt.Points) != 72 || nt.LastSampleAt == nil || last.ReplicatedFiles == 0 || last.Missing {
		t.Fatalf("node telemetry %d points, last %+v", len(nt.Points), nt.Points[len(nt.Points)-1])
	}
	r = owner.do("GET", "/api/v1/telemetry?range=24h", nil, nil)
	var ft apiv1.FleetTelemetry
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaFleetTelemetry, &ft) != nil || ft.Nodes != 2 || ft.Reporting != 2 || len(ft.Points) != 288 {
		t.Fatalf("fleet: %d %+v", r.status, ft.Nodes)
	}
	r = owner.do("GET", "/api/v1/telemetry/links/"+n2.id+"/"+n1.id+"?range=1h", nil, nil)
	var lt apiv1.LinkTelemetry
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaLinkTelemetry, &lt) != nil || lt.Health.State != apiv1.LinkFailing {
		t.Fatalf("link history: %d %s", r.status, r.body)
	}
	if r = owner.do("GET", "/api/v1/telemetry/site-links", nil, nil); r.status != 200 {
		t.Fatalf("site links: %d %s", r.status, r.body)
	}
	owner.do("GET", "/api/v1/telemetry?range=7d", nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	owner.do("GET", "/api/v1/telemetry/links?state=flapping", nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	// ?share= keeps links between two members of the share.
	both, one := apiv1.NewID(apiv1.PrefixShare), apiv1.NewID(apiv1.PrefixShare)
	smu.Lock()
	shareMembers[both] = map[string]bool{n1.id: true, n2.id: true}
	shareMembers[one] = map[string]bool{n1.id: true}
	smu.Unlock()
	for share, want := range map[string]int{both: 2, one: 0} {
		r := owner.do("GET", "/api/v1/telemetry/links?share="+share, nil, nil)
		var pg apiv1.LinkHealthPage
		if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaLinkHealthPage, &pg) != nil || len(pg.Items) != want {
			t.Fatalf("share filter %d: %d %s", want, r.status, r.body)
		}
	}
	owner.do("GET", "/api/v1/telemetry/links?share="+apiv1.NewID(apiv1.PrefixShare), nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	owner.do("GET", "/api/v1/telemetry/links?share=share_bad", nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	owner.do("GET", "/api/v1/telemetry/links/"+n1.id+"/"+apiv1.NewID(apiv1.PrefixNode), nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
}
