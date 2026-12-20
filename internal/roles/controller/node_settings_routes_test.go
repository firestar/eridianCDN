package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/agentsettings"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/logx"
	"eridian/internal/nodesettings"
)

// TestNodeSettingsEndToEnd (card ST3) wires controller and two agents
// running the real control stream: file values reported by a node are
// imported once into its record (and only where they change the
// outcome); the cluster default record (/api/v1/settings/node) reaches
// every server; a group overrides it and a server overrides its group;
// each change is delivered in snapshots, applied live by the node's
// applier and acknowledged; a later file change stays a seed (shadowed).
func TestNodeSettingsEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	var ags *agentsettings.Service
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond, Heartbeat: 200 * time.Millisecond,
		AgentSettings: agentsettings.Read,
		ConfigReported: func(ctx context.Context, node string, rep apiv1.NodeConfigReport) {
			(&ConfigImporter{Agent: ags, Log: slog.New(slog.DiscardHandler)}).Reported(ctx, node, rep)
		}})
	ags = agentsettings.New(auth.Static(st), agentsettings.Options{Changed: ctl.Notify, Acks: ctl.AgentAcks,
		Heartbeat: ctl.HeartbeatSeconds, Config: ctl.NodeConfig})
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
	anon.do("GET", "/api/v1/settings/node", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	// Node 1's file sets log.level debug (differs from the default:
	// imported) and log.format text (the default: only marked imported).
	report1 := &apiv1.NodeConfigReport{FileSettings: map[string]json.RawMessage{
		apiv1.NodeKeyLogLevel: raw(`"debug"`), apiv1.NodeKeyLogFormat: raw(`"text"`), apiv1.NodeKeyScanIntervalMins: raw(`15`)},
		CertificateFiles: 1}
	enrollNode := func(name string, rep *apiv1.NodeConfigReport) (string, *control.Agent) {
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
		if rep != nil {
			ag.Config = func() *apiv1.NodeConfigReport { return rep }
		}
		return e.NodeID, ag
	}
	id1, ag1 := enrollNode("ns-01", report1)
	id2, ag2 := enrollNode("ns-02", nil)
	// Node 1 runs the real applier with a log switch: values apply live.
	sw := logx.New(&bytes.Buffer{}, "info", "text")
	ap := &nodesettings.Applier{Snapshots: ag1, Logs: sw}
	actx, astop := context.WithCancel(ctx)
	defer astop()
	go ag1.Run(actx)
	go ag2.Run(actx)
	go ap.Run(actx)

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
	valueOf := func(ag *control.Agent, key string) string {
		snap, _ := ag.Snapshot()
		if snap.NodeSettings == nil {
			return ""
		}
		return string(snap.NodeSettings.Values[key])
	}

	// One-time import of node 1's file values.
	v := waitNode("import applied", id1, func(v apiv1.NodeAgentSettings) bool {
		return v.State == apiv1.AgentApplied && string(v.Values[apiv1.NodeKeyLogLevel]) == `"debug"`
	})
	if v.Override.UpdatedBy != apiv1.SettingsImportUpdater || len(v.Override.Imported) != 3 || v.Effective.ScanIntervalMinutes != 15 ||
		v.ValueSources[apiv1.NodeKeyLogLevel] != apiv1.AgentSourceNode {
		t.Fatalf("import %+v", v)
	}
	if _, set := v.Override.Values[apiv1.NodeKeyLogFormat]; set {
		t.Fatal("file value equal to the default was set")
	}
	if !v.File.Reported || v.File.CertificateFiles != 1 || len(v.File.Shadowed) != 0 {
		t.Fatalf("file state %+v", v.File)
	}
	waitLevel := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if lv, _ := sw.Current(); lv == want {
				return
			} else if time.Now().After(deadline) {
				t.Fatalf("log level %s, want %s", lv, want)
			}
		}
	}
	waitLevel("DEBUG")

	// Cluster default: validate, then PUT; reaches node 2 (nothing of its
	// own) but node 1's own value wins.
	def := apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{
		apiv1.NodeKeyLogLevel: raw(`"warn"`), apiv1.NodeKeyCapacity: raw(`250000000`)}}
	var val apiv1.AgentSettingsValidation
	bad := apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{apiv1.NodeKeyLogLevel: raw(`"loud"`)}}
	r = owner.do("POST", "/api/v1/settings/node/validate", bad, nil)
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaAgentSettingsValidation, &val) != nil || val.Valid {
		t.Fatalf("validate bad: %d %s", r.status, r.body)
	}
	owner.do("PUT", "/api/v1/settings/node", bad, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	r = owner.do("POST", "/api/v1/settings/node/validate", def, nil)
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaAgentSettingsValidation, &val) != nil || !val.Valid || val.Affected != 2 {
		t.Fatalf("validate: %d %s", r.status, r.body)
	}
	r = owner.do("PUT", "/api/v1/settings/node", def, nil)
	var nd apiv1.NodeDefaults
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaNodeDefaults, &nd) != nil || nd.Servers != 2 || nd.Inheriting != 2 ||
		r.res.Header.Get("ETag") != `"1"` {
		t.Fatalf("put defaults: %d %s", r.status, r.body)
	}
	owner.do("PUT", "/api/v1/settings/node", def, map[string]string{"If-Match": `"7"`}).expectErr(t, 412, apiv1.CodeRevisionMismatch)
	v = waitNode("cluster default on node 2", id2, func(v apiv1.NodeAgentSettings) bool {
		return v.State == apiv1.AgentApplied && string(v.Values[apiv1.NodeKeyLogLevel]) == `"warn"`
	})
	if v.ValueSources[apiv1.NodeKeyLogLevel] != apiv1.AgentSourceCluster || valueOf(ag2, apiv1.NodeKeyCapacity) != `250000000` {
		t.Fatalf("node 2 %+v", v)
	}
	v = waitNode("node 1 keeps its own", id1, func(v apiv1.NodeAgentSettings) bool {
		return v.State == apiv1.AgentApplied && string(v.Values[apiv1.NodeKeyCapacity]) == `250000000`
	})
	if string(v.Values[apiv1.NodeKeyLogLevel]) != `"debug"` {
		t.Fatalf("node override lost: %+v", v.Values)
	}

	// Group over cluster: node 2 in group "edge" with log.level error.
	r = owner.do("POST", "/api/v1/groups", apiv1.GroupRequest{Schema: apiv1.SchemaGroupRequest, Name: "edge"}, nil)
	var g apiv1.Group
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaGroup, &g) != nil {
		t.Fatalf("group: %d %s", r.status, r.body)
	}
	n2, _ := en.GetNode(ctx, id2)
	if r := owner.do("POST", "/api/v1/nodes/"+id2+"/assignment", apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment, GroupIDs: []string{g.ID}},
		map[string]string{"If-Match": apiv1.ETag(n2.Revision)}); r.status != 200 {
		t.Fatalf("assign: %d %s", r.status, r.body)
	}
	grp := apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{apiv1.NodeKeyLogLevel: raw(`"error"`)}}
	if r := owner.do("PUT", "/api/v1/groups/"+g.ID+"/agent-settings", grp, nil); r.status != 200 {
		t.Fatalf("group put: %d %s", r.status, r.body)
	}
	v = waitNode("group over cluster", id2, func(v apiv1.NodeAgentSettings) bool {
		return v.State == apiv1.AgentApplied && string(v.Values[apiv1.NodeKeyLogLevel]) == `"error"`
	})
	if v.ValueSources[apiv1.NodeKeyLogLevel] != apiv1.AgentSourceGroup || v.ValueSources[apiv1.NodeKeyCapacity] != apiv1.AgentSourceCluster {
		t.Fatalf("sources %+v", v.ValueSources)
	}

	// Server over group; then clearing node 1's record goes back to the
	// cluster default (warn) and the applier follows live.
	cur := nodeView(id1).Override
	clear := apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings}
	if r := owner.do("PUT", "/api/v1/nodes/"+id1+"/agent-settings", clear, map[string]string{"If-Match": apiv1.ETag(cur.Revision)}); r.status != 200 {
		t.Fatalf("clear: %d %s", r.status, r.body)
	}
	v = waitNode("node 1 inherits", id1, func(v apiv1.NodeAgentSettings) bool {
		return v.State == apiv1.AgentApplied && string(v.Values[apiv1.NodeKeyLogLevel]) == `"warn"`
	})
	// The file still says debug: shadowed, never re-imported.
	if !slices.Contains(v.File.Shadowed, apiv1.NodeKeyLogLevel) || len(v.Override.Imported) != 3 {
		t.Fatalf("shadowed/imported %+v %+v", v.File, v.Override.Imported)
	}
	waitLevel("WARN")
	time.Sleep(300 * time.Millisecond)
	if v := nodeView(id1); string(v.Override.Values[apiv1.NodeKeyLogLevel]) != "" {
		t.Fatalf("file value re-imported: %+v", v.Override)
	}
}
