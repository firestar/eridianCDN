package controller

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/agentsettings"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
)

func intp(v int) *int { return &v }

// TestAgentSettingsEndToEnd wires the controller like Services with
// three approved agents (two running the real control stream): group
// defaults reach members' snapshots, a second group with settings wins by
// name unless a server picks its defaults group, per-server overrides beat
// group defaults, "inherit all" clears them, and invalid, stale and
// unchanged writes are refused.
func TestAgentSettingsEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond, Heartbeat: 200 * time.Millisecond,
		AgentSettings: agentsettings.Read})
	ags := agentsettings.New(auth.Static(st), agentsettings.Options{Changed: ctl.Notify, Acks: ctl.AgentAcks, Heartbeat: ctl.HeartbeatSeconds})
	cctx, cstop := context.WithCancel(ctx)
	cdone := make(chan struct{})
	go func() { ctl.Run(cctx); close(cdone) }()
	defer func() { cstop(); <-cdone }()
	<-ctl.Ready()

	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		ags.Routes(mux, a)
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
	anon.do("GET", "/api/v1/agent-settings", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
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
	id1, ag1 := enrollNode("ags-01")
	id2, ag2 := enrollNode("ags-02")
	id3, _ := enrollNode("ags-03") // never connects
	actx, astop := context.WithCancel(ctx)
	defer astop()
	go ag1.Run(actx)
	go ag2.Run(actx)

	group := func(name string) string {
		r := owner.do("POST", "/api/v1/groups", apiv1.GroupRequest{Schema: apiv1.SchemaGroupRequest, Name: name}, nil)
		var g apiv1.Group
		if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaGroup, &g) != nil {
			t.Fatalf("group: %d %s", r.status, r.body)
		}
		return g.ID
	}
	core, archive := group("core"), group("archive")
	assign := func(id string, groups ...string) {
		n, err := en.GetNode(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if r := owner.do("POST", "/api/v1/nodes/"+id+"/assignment", apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment, GroupIDs: groups},
			map[string]string{"If-Match": apiv1.ETag(n.Revision)}); r.status != 200 {
			t.Fatalf("assign: %d %s", r.status, r.body)
		}
	}
	assign(id1, core)
	assign(id2, core, archive)
	assign(id3, core)

	nodeView := func(id string) apiv1.NodeAgentSettings {
		t.Helper()
		r := owner.do("GET", "/api/v1/nodes/"+id+"/agent-settings", nil, nil)
		var v apiv1.NodeAgentSettings
		if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaNodeAgentSettings, &v) != nil {
			t.Fatalf("node view: %d %s", r.status, r.body)
		}
		return v
	}
	waitNode := func(what, id string, ok func(apiv1.NodeAgentSettings) bool) apiv1.NodeAgentSettings {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if v := nodeView(id); ok(v) {
				return v
			} else if time.Now().After(deadline) {
				t.Fatalf("%s: %+v", what, v)
			}
		}
	}
	agentOf := func(ag *control.Agent) apiv1.AgentEffective {
		snap, _ := ag.Snapshot()
		if snap.Agent == nil {
			return apiv1.AgentEffective{}
		}
		return *snap.Agent
	}
	settings := func(cap, report, scan *int) apiv1.AgentSettings {
		return apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, TransferCapMiB: cap, ReportIntervalSeconds: report, ScanIntervalMinutes: scan}
	}

	// Nothing set: snapshots carry nothing, the view says agent defaults.
	v := waitNode("defaults applied", id1, func(v apiv1.NodeAgentSettings) bool { return v.State == apiv1.AgentApplied })
	if !v.Effective.IsZero() || v.Sources.TransferCapMiB != apiv1.AgentSourceDefault || v.DefaultsGroup != "" || v.HeartbeatLimit != 1 {
		t.Fatalf("initial %+v", v)
	}

	// Group validation: every problem; then a valid change with the
	// heartbeat warning and every live member affected.
	bad := settings(intp(0), intp(1), intp(5000))
	r = owner.do("POST", "/api/v1/groups/"+core+"/agent-settings/validate", bad, nil)
	var val apiv1.AgentSettingsValidation
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaAgentSettingsValidation, &val) != nil || val.Valid || len(val.Errors) != 3 {
		t.Fatalf("validate bad: %d %s", r.status, r.body)
	}
	coreSet := settings(intp(100), intp(10), intp(30))
	r = owner.do("POST", "/api/v1/groups/"+core+"/agent-settings/validate", coreSet, nil)
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaAgentSettingsValidation, &val) != nil || !val.Valid ||
		len(val.Warnings) != 1 || len(val.Changes) != 3 || val.Affected != 3 || val.BaseRevision != 0 {
		t.Fatalf("validate good: %d %s", r.status, r.body)
	}
	owner.do("PUT", "/api/v1/groups/"+core+"/agent-settings", bad, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	owner.do("PUT", "/api/v1/groups/grp_missing/agent-settings", coreSet, nil).expectErr(t, 404, apiv1.CodeNotFound)
	withGroup := coreSet
	withGroup.DefaultsGroupID = core
	owner.do("PUT", "/api/v1/groups/"+core+"/agent-settings", withGroup, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)

	// First write: no If-Match; reaches both connected members.
	r = owner.do("PUT", "/api/v1/groups/"+core+"/agent-settings", coreSet, nil)
	if r.status != 200 || r.res.Header.Get("ETag") != `"1"` {
		t.Fatalf("put group: %d %s", r.status, r.body)
	}
	want := apiv1.AgentEffective{TransferCapMiB: 100, ReportIntervalSeconds: 10, ScanIntervalMinutes: 30}
	v = waitNode("core applied", id1, func(v apiv1.NodeAgentSettings) bool { return v.State == apiv1.AgentApplied && v.Effective == want })
	wantSources := apiv1.AgentSources{
		TransferCapMiB:        apiv1.AgentSourceGroup,
		ReportIntervalSeconds: apiv1.AgentSourceGroup,
		ScanIntervalMinutes:   apiv1.AgentSourceGroup,
	}
	if v.DefaultsGroup != core || v.Sources != wantSources {
		t.Fatalf("after core %+v", v)
	}
	waitNode("core on node 2", id2, func(v apiv1.NodeAgentSettings) bool { return v.State == apiv1.AgentApplied && v.Effective == want })
	if got := agentOf(ag1); got != want {
		t.Fatalf("agent 1 snapshot %+v", got)
	}
	if v := nodeView(id3); v.State != apiv1.AgentOffline || v.Effective != want {
		t.Fatalf("offline node %+v", v)
	}

	// A second group with settings: node 2 is in both; "archive" sorts
	// first, so it supplies node 2's defaults until node 2 picks core.
	r = owner.do("PUT", "/api/v1/groups/"+archive+"/agent-settings", settings(intp(20), nil, nil), nil)
	if r.status != 200 {
		t.Fatalf("put archive: %d %s", r.status, r.body)
	}
	v = waitNode("archive on node 2", id2, func(v apiv1.NodeAgentSettings) bool {
		return v.State == apiv1.AgentApplied && v.Effective == apiv1.AgentEffective{TransferCapMiB: 20}
	})
	if v.DefaultsGroup != archive || len(v.Groups) != 2 {
		t.Fatalf("node 2 %+v", v)
	}
	pick := settings(nil, nil, intp(5))
	pick.DefaultsGroupID = core
	r = owner.do("PUT", "/api/v1/nodes/"+id2+"/agent-settings", pick, nil)
	if r.status != 200 || r.res.Header.Get("ETag") != `"1"` {
		t.Fatalf("put node 2: %d %s", r.status, r.body)
	}
	v = waitNode("node 2 picks core", id2, func(v apiv1.NodeAgentSettings) bool {
		return v.State == apiv1.AgentApplied && v.Effective == apiv1.AgentEffective{TransferCapMiB: 100, ReportIntervalSeconds: 10, ScanIntervalMinutes: 5}
	})
	if v.Sources.ScanIntervalMinutes != apiv1.AgentSourceNode || v.Sources.TransferCapMiB != apiv1.AgentSourceGroup {
		t.Fatalf("node 2 sources %+v", v.Sources)
	}

	// Node 1: not in archive; override the cap; group view counts it.
	notMember := settings(nil, nil, nil)
	notMember.DefaultsGroupID = archive
	owner.do("PUT", "/api/v1/nodes/"+id1+"/agent-settings", notMember, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	if r := owner.do("PUT", "/api/v1/nodes/"+id1+"/agent-settings", settings(intp(40), nil, nil), nil); r.status != 200 {
		t.Fatalf("override: %d %s", r.status, r.body)
	}
	waitNode("override applied", id1, func(v apiv1.NodeAgentSettings) bool {
		return v.State == apiv1.AgentApplied && v.Effective.TransferCapMiB == 40 && v.Sources.TransferCapMiB == apiv1.AgentSourceNode
	})
	r = owner.do("GET", "/api/v1/groups/"+core+"/agent-settings", nil, nil)
	var gv apiv1.GroupAgentSettings
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaGroupAgentSettings, &gv) != nil ||
		gv.Members != 3 || gv.Inheriting != 3 || gv.Overrides != 2 || gv.Settings.Revision != 1 || r.res.Header.Get("ETag") != `"1"` {
		t.Fatalf("group view: %d %s", r.status, r.body)
	}
	// A group change affects only nodes that do not override that knob.
	r = owner.do("POST", "/api/v1/groups/"+core+"/agent-settings/validate", settings(intp(50), intp(10), intp(30)), nil)
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaAgentSettingsValidation, &val) != nil || val.Affected != 2 {
		t.Fatalf("affected: %d %s", r.status, r.body)
	}

	// Conditional writes: missing/stale If-Match, unchanged values.
	owner.do("PUT", "/api/v1/nodes/"+id1+"/agent-settings", settings(intp(41), nil, nil), nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	owner.do("PUT", "/api/v1/nodes/"+id1+"/agent-settings", settings(intp(41), nil, nil), map[string]string{"If-Match": `"9"`}).
		expectErr(t, 412, apiv1.CodeRevisionMismatch)
	owner.do("PUT", "/api/v1/nodes/"+id1+"/agent-settings", settings(intp(40), nil, nil), map[string]string{"If-Match": `"1"`}).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)

	// Inherit all defaults: empty record, group values return.
	if r := owner.do("PUT", "/api/v1/nodes/"+id1+"/agent-settings", settings(nil, nil, nil), map[string]string{"If-Match": `"1"`}); r.status != 200 ||
		r.res.Header.Get("ETag") != `"2"` {
		t.Fatalf("inherit all: %d %s", r.status, r.body)
	}
	waitNode("inherit all", id1, func(v apiv1.NodeAgentSettings) bool { return v.State == apiv1.AgentApplied && v.Effective == want })
	for deadline := time.Now().Add(5 * time.Second); agentOf(ag1) != want; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("agent 1 after inherit %+v", agentOf(ag1))
		}
	}

	r = owner.do("GET", "/api/v1/agent-settings", nil, nil)
	var list apiv1.AgentSettingsList
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaAgentSettingsList, &list) != nil || len(list.Groups) != 2 || len(list.Nodes) != 2 {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	owner.do("GET", "/api/v1/nodes/node_missing/agent-settings", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
}
