package controller

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/control"
	"meridian/internal/enroll"
	"meridian/internal/httpapi"
	"meridian/internal/inventory"
	"meridian/internal/shares"
	"meridian/internal/transfer"
)

// TestShareActionsEndToEnd (card 24): an operator's restore request is
// stored, delivered in the member's snapshot to its real replicator,
// executed there (here: refused, the version is unknown on that member)
// and its outcome reported back in heartbeats settles the action, which
// then leaves the snapshot. The conflict and version views answer from
// the members' reports.
func TestShareActionsEndToEnd(t *testing.T) {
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
	var sh *shares.Service
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond,
		ShareActions: func(ctx context.Context, node string, res map[string][]apiv1.ShareActionResult) {
			sh.RecordActionResults(ctx, node, res)
		}})
	sh = shares.New(auth.Static(st), shares.Options{Reports: ctl, Changed: ctl.Notify})
	cctx, cstop := context.WithCancel(ctx)
	cdone := make(chan struct{})
	go func() { ctl.Run(cctx); close(cdone) }()
	defer func() { cstop(); <-cdone }()
	<-ctl.Ready()

	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		sh.Routes(mux, a)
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
	e, err := c.Enroll(ctx, inv.Token, enroll.EnrollInfo{Hostname: "fra-agent-01", Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleAgent}, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := en.Approve(ctx, ownerActor, e.NodeID, 1, e.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	ag := control.NewAgent(c, filepath.Join(nodeData, "node", control.Dir), "test", []apiv1.Role{apiv1.RoleAgent}, nil)
	ag.MaxBackoff = 200 * time.Millisecond
	index := &inventory.Service{IndexPath: filepath.Join(nodeData, "node", inventory.IndexFile), Interval: time.Hour}
	mgr := &shares.Node{DataDir: nodeData, Snapshots: ag, Nudge: ag.Nudge, StateFile: filepath.Join(nodeData, "node", "shares.json")}
	rep := &transfer.Replicator{Creds: c, Snapshots: ag, Shares: mgr, Inventory: index,
		StatePath: filepath.Join(nodeData, "node", transfer.StateFile), MaintainInterval: 20 * time.Millisecond, Nudge: ag.Nudge}
	index.Source, ag.ShareReports = mgr, rep.Reports(mgr.Reports)
	actx, astop := context.WithCancel(ctx)
	defer astop()
	for _, run := range []func(context.Context) error{ag.Run, index.Run, mgr.Run, rep.Run} {
		go run(actx)
	}

	docs := filepath.Join(dir, "srv", "docs")
	os.MkdirAll(docs, 0o755)
	os.WriteFile(filepath.Join(docs, "a.txt"), []byte("a"), 0o644)
	r = owner.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "docs"}, nil)
	var share apiv1.Share
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaShare, &share) != nil {
		t.Fatalf("create share: %d %s", r.status, r.body)
	}
	r = owner.do("POST", "/api/v1/shares/"+share.ID+"/assignments", apiv1.ShareAssignment{Schema: apiv1.SchemaShareAssignment,
		Assign: []apiv1.ShareAssignmentItem{{NodeID: e.NodeID, Role: apiv1.ShareReadWrite, Path: docs}}}, nil)
	if r.status != 200 {
		t.Fatalf("assign: %d %s", r.status, r.body)
	}

	// Validation happens before anything is stored.
	owner.do("POST", "/api/v1/shares/"+share.ID+"/actions", apiv1.ShareActionRequest{Schema: apiv1.SchemaShareActionRequest,
		NodeID: e.NodeID, Kind: apiv1.ActionResolve, Path: "a.txt", ConflictID: "c1", Resolution: "pick"}, nil).
		expectErr(t, 400, apiv1.CodeInvalidArgument)
	anon.do("GET", "/api/v1/shares/"+share.ID+"/conflicts", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)

	r = owner.do("POST", "/api/v1/shares/"+share.ID+"/actions", apiv1.ShareActionRequest{Schema: apiv1.SchemaShareActionRequest,
		NodeID: e.NodeID, Kind: apiv1.ActionRestore, Path: "a.txt", VersionID: "0123456789abcdef01234567"}, nil)
	var rec apiv1.ShareActionRecord
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaShareAction, &rec) != nil || rec.State != apiv1.ActionPending {
		t.Fatalf("create action: %d %s", r.status, r.body)
	}
	// The node executes it and reports; the action settles as failed.
	deadline := time.Now().Add(20 * time.Second)
	for {
		r = owner.do("GET", "/api/v1/shares/"+share.ID+"/actions/"+rec.Action.ID, nil, nil)
		var got apiv1.ShareActionRecord
		if r.status == 200 && apiv1.Decode([]byte(r.body), apiv1.SchemaShareAction, &got) == nil && got.State != apiv1.ActionPending {
			if got.State != apiv1.ActionFailed || !strings.Contains(got.Message, "no retained version") || got.FinishedAt == nil {
				t.Fatalf("settled %+v", got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("action never settled: %s", r.body)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// It leaves the member's snapshot.
	for {
		snap, ok := ag.Snapshot()
		if ok && len(snap.Shares) == 1 && len(snap.Shares[0].Actions) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("action still delivered: %+v", snap.Shares)
		}
		time.Sleep(20 * time.Millisecond)
	}
	r = owner.do("GET", "/api/v1/shares/"+share.ID+"/actions", nil, nil)
	var list apiv1.ShareActionList
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaShareActionList, &list) != nil || len(list.Items) != 1 {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	for _, p := range []string{"conflicts", "versions?node_id=" + e.NodeID} {
		r = owner.do("GET", "/api/v1/shares/"+share.ID+"/"+p, nil, nil)
		if r.status != 200 || !strings.Contains(r.body, `"total":0`) {
			t.Fatalf("%s: %d %s", p, r.status, r.body)
		}
	}
}
