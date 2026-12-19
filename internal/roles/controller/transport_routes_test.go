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
	"meridian/internal/transport"
)

// TestTransportSettingsEndToEnd wires the controller like Services: two
// approved agents run the real control stream. A validated change reaches
// both nodes' snapshots and their acknowledgments turn them "applied"; an
// offline node shows as offline; invalid and stale writes are refused;
// rollback restores an earlier version as a new revision.
func TestTransportSettingsEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond, Heartbeat: 200 * time.Millisecond,
		Transport: transport.Read})
	trn := transport.New(auth.Static(st), transport.Options{Changed: ctl.Notify, Acks: ctl.TransportAcks})
	cctx, cstop := context.WithCancel(ctx)
	cdone := make(chan struct{})
	go func() { ctl.Run(cctx); close(cdone) }()
	defer func() { cstop(); <-cdone }()
	<-ctl.Ready()

	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		trn.Routes(mux, a)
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
	anon.do("GET", "/api/v1/transport", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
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
	id1, ag1 := enrollNode("trn-01")
	id2, ag2 := enrollNode("trn-02")
	id3, _ := enrollNode("trn-03") // never connects
	actx, astop := context.WithCancel(ctx)
	defer astop()
	go ag1.Run(actx)
	go ag2.Run(actx)

	view := func() apiv1.Transport {
		t.Helper()
		r := owner.do("GET", "/api/v1/transport", nil, nil)
		var v apiv1.Transport
		if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaTransport, &v) != nil {
			t.Fatalf("view: %d %s", r.status, r.body)
		}
		return v
	}
	waitView := func(what string, ok func(apiv1.Transport) bool) apiv1.Transport {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if v := view(); ok(v) {
				return v
			} else if time.Now().After(deadline) {
				t.Fatalf("%s: %+v", what, v)
			}
		}
	}
	state := func(v apiv1.Transport, id string) apiv1.TransportNodeState {
		for _, n := range v.Nodes {
			if n.NodeID == id {
				return n.State
			}
		}
		return ""
	}
	// Defaults: revision 0, delivered as "absent", applied by the
	// connected nodes; the never-connected one is offline.
	v := waitView("defaults applied", func(v apiv1.Transport) bool { return v.Counts.Applied == 2 && v.Counts.Offline == 1 })
	if v.Current.Revision != 0 || !v.Current.SameValues(&v.Defaults) || len(v.History) != 0 || state(v, id3) != apiv1.TransportOffline {
		t.Fatalf("initial view %+v", v)
	}

	// Validation reports every problem and writes nothing.
	bad := apiv1.DefaultTransportSettings()
	bad.Concurrency, bad.PollIntervalSeconds = 0, 1
	r = owner.do("POST", "/api/v1/transport/validate", bad, nil)
	var val apiv1.TransportValidation
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaTransportValidation, &val) != nil || val.Valid || len(val.Errors) != 2 {
		t.Fatalf("validate bad: %d %s", r.status, r.body)
	}
	next := apiv1.DefaultTransportSettings()
	next.Concurrency, next.IdleTimeoutSeconds, next.Note = 8, 5, "catch up faster"
	r = owner.do("POST", "/api/v1/transport/validate", next, nil)
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaTransportValidation, &val) != nil || !val.Valid ||
		len(val.Warnings) != 1 || len(val.Changes) != 2 || val.Targets != 3 || val.Offline != 1 || val.BaseRevision != 0 {
		t.Fatalf("validate good: %d %s", r.status, r.body)
	}
	owner.do("PUT", "/api/v1/transport", bad, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	if view().Current.Revision != 0 {
		t.Fatal("invalid settings stored")
	}

	// First write needs no If-Match; it reaches both connected agents.
	r = owner.do("PUT", "/api/v1/transport", next, nil)
	if r.status != 200 || r.res.Header.Get("ETag") != `"1"` {
		t.Fatalf("put: %d %s", r.status, r.body)
	}
	v = waitView("r1 applied", func(v apiv1.Transport) bool { return v.Current.Revision == 1 && v.Counts.Applied == 2 })
	if v.Current.Concurrency != 8 || v.Current.UpdatedBy != ownerActor.ID || len(v.History) != 1 || v.History[0].Revision != 0 ||
		state(v, id1) != apiv1.TransportApplied || state(v, id2) != apiv1.TransportApplied || state(v, id3) != apiv1.TransportOffline {
		t.Fatalf("after put %+v", v)
	}
	for _, ag := range []*control.Agent{ag1, ag2} {
		snap, ok := ag.Snapshot()
		if !ok || snap.Transport == nil || snap.Transport.Revision != 1 || snap.Transport.Concurrency != 8 {
			t.Fatalf("agent snapshot transport %+v", snap.Transport)
		}
	}
	// Conditional writes: missing or stale If-Match, unchanged values.
	next.Concurrency = 6
	owner.do("PUT", "/api/v1/transport", next, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	owner.do("PUT", "/api/v1/transport", next, map[string]string{"If-Match": `"7"`}).expectErr(t, 412, apiv1.CodeRevisionMismatch)
	same := v.Current
	if r := owner.do("PUT", "/api/v1/transport", same, map[string]string{"If-Match": `"1"`}); r.code(t) != apiv1.CodeFailedPrecondition {
		t.Fatalf("unchanged values: %d %s", r.status, r.body)
	}
	if r := owner.do("PUT", "/api/v1/transport", next, map[string]string{"If-Match": `"1"`}); r.status != 200 {
		t.Fatalf("put r2: %d %s", r.status, r.body)
	}

	// Rollback to the built-in defaults (r0) becomes r3.
	rb := apiv1.TransportRollback{Schema: apiv1.SchemaTransportRollback, Revision: 0}
	owner.do("POST", "/api/v1/transport/rollback", apiv1.TransportRollback{Schema: apiv1.SchemaTransportRollback, Revision: 99},
		map[string]string{"If-Match": `"2"`}).expectErr(t, 404, apiv1.CodeNotFound)
	owner.do("POST", "/api/v1/transport/rollback", rb, map[string]string{"If-Match": `"1"`}).expectErr(t, 412, apiv1.CodeRevisionMismatch)
	if r := owner.do("POST", "/api/v1/transport/rollback", rb, map[string]string{"If-Match": `"2"`}); r.status != 200 {
		t.Fatalf("rollback: %d %s", r.status, r.body)
	}
	v = waitView("r3 applied", func(v apiv1.Transport) bool { return v.Current.Revision == 3 && v.Counts.Applied == 2 })
	if !v.Current.SameValues(&v.Defaults) || v.Current.Note != "rollback to r0" || len(v.History) != 3 ||
		v.History[0].Revision != 2 || v.History[1].Revision != 1 || v.History[2].Revision != 0 {
		t.Fatalf("after rollback %+v", v)
	}
	// Rolling back to r1 restores its values.
	if r := owner.do("POST", "/api/v1/transport/rollback", apiv1.TransportRollback{Schema: apiv1.SchemaTransportRollback, Revision: 1, Note: "again"},
		map[string]string{"If-Match": `"3"`}); r.status != 200 {
		t.Fatalf("rollback r1: %d %s", r.status, r.body)
	}
	if v = view(); v.Current.Revision != 4 || v.Current.Concurrency != 8 || v.Current.IdleTimeoutSeconds != 5 || v.Current.Note != "again" {
		t.Fatalf("after rollback to r1 %+v", v.Current)
	}
}
