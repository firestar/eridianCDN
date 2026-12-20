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
	"eridian/internal/clustersettings"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
)

// TestClusterSettingsEndToEnd wires the controller like Services with two
// approved agents on the real control stream. With no document the
// agents' snapshots carry no settings and their revision does not move
// when the settings delivery is switched on (hash stable on upgrade). A
// PUT reaches both snapshots and their acknowledgments turn them
// "applied"; If-Match conflicts and rollback behave like transport
// settings; the live consumer (origins.allow_networks) follows at once.
func TestClusterSettingsEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond, Heartbeat: 200 * time.Millisecond,
		Settings: clustersettings.Read})
	cset := clustersettings.New(auth.Static(st), clustersettings.Options{Changed: ctl.Notify, Acks: ctl.SettingsAcks})
	cctx, cstop := context.WithCancel(ctx)
	cdone := make(chan struct{})
	go func() { ctl.Run(cctx); close(cdone) }()
	defer func() { cstop(); <-cdone }()
	<-ctl.Ready()
	sctx, sstop := context.WithCancel(ctx)
	sdone := make(chan struct{})
	go func() { cset.Run(sctx); close(sdone) }()
	defer func() { sstop(); <-sdone }()

	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		cset.Routes(mux, a)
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
	anon.do("GET", "/api/v1/settings/cluster", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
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
	id1, ag1 := enrollNode("set-01")
	_, ag2 := enrollNode("set-02")
	id3, _ := enrollNode("set-03") // never connects
	actx, astop := context.WithCancel(ctx)
	defer astop()
	go ag1.Run(actx)
	go ag2.Run(actx)

	view := func() apiv1.Settings {
		t.Helper()
		r := owner.do("GET", "/api/v1/settings/cluster", nil, nil)
		var v apiv1.Settings
		if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaSettings, &v) != nil {
			t.Fatalf("view: %d %s", r.status, r.body)
		}
		return v
	}
	waitView := func(what string, ok func(apiv1.Settings) bool) apiv1.Settings {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if v := view(); ok(v) {
				return v
			} else if time.Now().After(deadline) {
				t.Fatalf("%s: %+v", what, v)
			}
		}
	}
	state := func(v apiv1.Settings, id string) apiv1.TransportNodeState {
		for _, n := range v.Nodes {
			if n.NodeID == id {
				return n.State
			}
		}
		return ""
	}

	// No document: revision 0, applied by connected nodes, nothing in
	// their snapshots, and rebuilding does not change the snapshot
	// revision (the hash is the pre-settings one).
	v := waitView("no document applied", func(v apiv1.Settings) bool { return v.Counts.Applied == 2 && v.Counts.Offline == 1 })
	if v.Current.Revision != 0 || len(v.History) != 0 || state(v, id3) != apiv1.TransportOffline {
		t.Fatalf("initial view %+v", v)
	}
	snap1, ok := ag1.Snapshot()
	if !ok || snap1.Settings != nil {
		t.Fatalf("snapshot settings before any write: %+v", snap1.Settings)
	}
	ctl.Notify()
	time.Sleep(300 * time.Millisecond)
	if again, _ := ag1.Snapshot(); again.Revision != snap1.Revision {
		t.Fatalf("snapshot revision moved without a document: %d -> %d", snap1.Revision, again.Revision)
	}

	// Catalog lists the sample key with its file key.
	r = owner.do("GET", "/api/v1/settings/catalog", nil, nil)
	var cat apiv1.SettingsCatalog
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaSettingsCatalog, &cat) != nil || len(cat.Keys) == 0 ||
		cat.Keys[0].FileKey != "controller.allow_origin_networks" {
		t.Fatalf("catalog: %d %s", r.status, r.body)
	}

	mk := func(nets string) apiv1.SettingsDocument {
		return apiv1.SettingsDocument{Schema: apiv1.SchemaSettingsDocument, Scope: apiv1.SettingsScopeCluster,
			Values: map[string]json.RawMessage{"origins.allow_networks": json.RawMessage(nets)}}
	}
	// Validate writes nothing.
	r = owner.do("POST", "/api/v1/settings/cluster/validate", mk(`["bad"]`), nil)
	var val apiv1.SettingsValidation
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaSettingsValidation, &val) != nil || val.Valid || len(val.Errors) != 1 ||
		val.Targets != 3 || val.Offline != 1 {
		t.Fatalf("validate: %d %s", r.status, r.body)
	}
	owner.do("PUT", "/api/v1/settings/cluster", mk(`["bad"]`), nil).expectErr(t, 400, apiv1.CodeInvalidArgument)

	// First write: no If-Match; delivered and acknowledged by both agents.
	r = owner.do("PUT", "/api/v1/settings/cluster", mk(`["10.0.0.0/8"]`), nil)
	if r.status != 200 || r.res.Header.Get("ETag") != `"1"` {
		t.Fatalf("put: %d %s", r.status, r.body)
	}
	v = waitView("r1 applied", func(v apiv1.Settings) bool { return v.Current.Revision == 1 && v.Counts.Applied == 2 })
	if state(v, id1) != apiv1.TransportApplied || state(v, id3) != apiv1.TransportOffline || v.Current.UpdatedBy != ownerActor.ID {
		t.Fatalf("after put %+v", v)
	}
	for _, ag := range []*control.Agent{ag1, ag2} {
		snap, ok := ag.Snapshot()
		if !ok || snap.Settings == nil || snap.Settings.Revision != 1 {
			t.Fatalf("agent snapshot settings %+v", snap.Settings)
		}
	}
	if nets := cset.OriginNetworks(); len(nets) != 1 || nets[0].String() != "10.0.0.0/8" {
		t.Fatalf("live consumer %v", nets)
	}

	// Conditional writes.
	owner.do("PUT", "/api/v1/settings/cluster", mk(`["172.16.0.0/12"]`), nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	owner.do("PUT", "/api/v1/settings/cluster", mk(`["172.16.0.0/12"]`), map[string]string{"If-Match": `"7"`}).expectErr(t, 412, apiv1.CodeRevisionMismatch)
	if r := owner.do("PUT", "/api/v1/settings/cluster", mk(`["172.16.0.0/12"]`), map[string]string{"If-Match": `"1"`}); r.status != 200 {
		t.Fatalf("put r2: %d %s", r.status, r.body)
	}
	// Rollback to r1 becomes r3 and is applied by both agents.
	rb := apiv1.SettingsRollback{Schema: apiv1.SchemaSettingsRollback, Revision: 1}
	owner.do("POST", "/api/v1/settings/cluster/rollback", rb, map[string]string{"If-Match": `"1"`}).expectErr(t, 412, apiv1.CodeRevisionMismatch)
	if r := owner.do("POST", "/api/v1/settings/cluster/rollback", rb, map[string]string{"If-Match": `"2"`}); r.status != 200 {
		t.Fatalf("rollback: %d %s", r.status, r.body)
	}
	v = waitView("r3 applied", func(v apiv1.Settings) bool { return v.Current.Revision == 3 && v.Counts.Applied == 2 })
	if string(v.Current.Values["origins.allow_networks"]) != `["10.0.0.0/8"]` || len(v.History) != 2 || v.Current.Note != "rollback to r1" {
		t.Fatalf("after rollback %+v", v)
	}
	if nets := cset.OriginNetworks(); len(nets) != 1 || nets[0].String() != "10.0.0.0/8" {
		t.Fatalf("live consumer after rollback %v", nets)
	}
}
