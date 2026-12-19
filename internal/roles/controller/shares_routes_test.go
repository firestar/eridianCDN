package controller

import (
	"context"
	"encoding/json"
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
	"meridian/internal/store"
)

// TestSharesEndToEnd drives the share API exactly as Services wires it and
// a real agent (control stream, membership manager, inventory): a share is
// created and assigned, the node accepts the folder and indexes it with the
// share's exclusions, a folder inside the node's data directory is
// rejected on the node and reported back, pause reaches the node, and none
// of it touches the node's delivery state.
func TestSharesEndToEnd(t *testing.T) {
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
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond})
	sh := shares.New(auth.Static(st), shares.Options{Reports: ctl, Changed: ctl.Notify})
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
	anon.do("GET", "/api/v1/shares", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	// A node enrolls, is approved and runs the agent side.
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
	index.Source, ag.ShareReports = mgr, mgr.Reports
	ag.AddProbe(mgr.Probe)
	actx, astop := context.WithCancel(ctx)
	defer astop()
	for _, run := range []func(context.Context) error{ag.Run, index.Run, mgr.Run} {
		go run(actx)
	}

	// Create a share with a policy, then assign the node.
	web := filepath.Join(dir, "srv", "web")
	os.MkdirAll(web, 0o755)
	os.WriteFile(filepath.Join(web, "index.html"), []byte("<h1>hi</h1>"), 0o644)
	os.WriteFile(filepath.Join(web, "draft.tmp"), []byte("x"), 0o644)
	pol := apiv1.DefaultSharePolicy()
	pol.Exclusions = []string{"*.tmp"}
	pol.Bandwidth.PerTransfer = 8 << 20
	r = owner.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web", Policy: &pol}, nil)
	var share apiv1.Share
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaShare, &share) != nil || r.res.Header.Get("ETag") != apiv1.ETag(1) {
		t.Fatalf("create share: %d %s", r.status, r.body)
	}
	owner.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "Web"}, nil).expectErr(t, 409, apiv1.CodeAlreadyExists)
	bad := apiv1.SharePolicy{Schedule: apiv1.ShareSchedule{Mode: apiv1.ScheduleContinuous}, Bandwidth: apiv1.ShareBandwidth{PerNode: 10}}
	owner.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "slow", Policy: &bad}, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)

	assign := func(shareID string, items ...apiv1.ShareAssignmentItem) reply {
		return owner.do("POST", "/api/v1/shares/"+shareID+"/assignments", apiv1.ShareAssignment{Schema: apiv1.SchemaShareAssignment, Assign: items}, nil)
	}
	r = assign(share.ID, apiv1.ShareAssignmentItem{NodeID: e.NodeID, Role: apiv1.ShareReadWrite, Path: web})
	var res apiv1.ShareAssignmentResult
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaShareAssignmentResult, &res) != nil || len(res.Members) != 1 {
		t.Fatalf("assign: %d %s", r.status, r.body)
	}
	member := func(shareID string) apiv1.ShareMember {
		r := owner.do("GET", "/api/v1/shares/"+shareID+"/members/"+e.NodeID, nil, nil)
		var m apiv1.ShareMember
		if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaShareMember, &m) != nil {
			t.Fatalf("member: %d %s", r.status, r.body)
		}
		return m
	}
	waitState := func(shareID string, want apiv1.MemberState) apiv1.ShareMember {
		deadline := time.Now().Add(10 * time.Second)
		for {
			m := member(shareID)
			if m.Status != nil && m.Status.State == want {
				return m
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s: %+v", want, m.Status)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitState(share.ID, apiv1.MemberActive)

	// The accepted folder is indexed, without excluded files.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if ix := index.Index(); ix != nil {
			if doc, err := ix.Inventory(ctx, e.NodeID, share.ID, 0); err == nil {
				names := map[string]bool{}
				for _, en := range doc.Entries {
					names[en.Path] = true
				}
				if names["index.html"] && !names["draft.tmp"] {
					break
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("share folder was not indexed")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Overlapping folders are refused by the controller before anything
	// reaches the node; a folder the controller cannot judge (inside the
	// node's data directory) is rejected on the node and reported back.
	r = owner.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "img"}, nil)
	var img apiv1.Share
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaShare, &img) != nil {
		t.Fatalf("create img: %d %s", r.status, r.body)
	}
	assign(img.ID, apiv1.ShareAssignmentItem{NodeID: e.NodeID, Role: apiv1.ShareReceiveOnly, Path: filepath.Join(web, "img")}).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)
	owner.do("PUT", "/api/v1/shares/"+img.ID+"/members/"+e.NodeID, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
		Role: apiv1.ShareReceiveOnly, Path: "relative/img"}, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	r = owner.do("PUT", "/api/v1/shares/"+img.ID+"/members/"+e.NodeID, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
		Role: apiv1.ShareReceiveOnly, Path: filepath.Join(nodeData, "img")}, nil)
	if r.status != 201 || r.res.Header.Get("ETag") != apiv1.ETag(1) {
		t.Fatalf("put member: %d %s", r.status, r.body)
	}
	m := waitState(img.ID, apiv1.MemberRejected)
	if !strings.Contains(m.Status.Message, "data directory") || m.Status.ReportedRevision != 1 {
		t.Fatalf("rejection: %+v", m.Status)
	}
	if _, err := os.Stat(filepath.Join(nodeData, "img")); err == nil {
		t.Fatal("rejected folder was created")
	}
	// The status is updated in memory before the heartbeat's events are
	// persisted, so wait for the audit event.
	var evs []apiv1.Event
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		evs, err = st.Events(ctx, store.EventQuery{Type: "share_member.state_changed", Limit: 100})
		if err == nil && len(evs) > 0 && evs[len(evs)-1].Subject.ID == apiv1.ShareMemberID(e.NodeID, img.ID) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("state event: %+v %v", evs, err)
		}
	}
	var h apiv1.NodeHealth
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		r = owner.do("GET", "/api/v1/nodes/"+e.NodeID+"/health", nil, nil)
		json.Unmarshal([]byte(r.body), &h)
		if h.Status == apiv1.StatusDegraded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("shares check not degraded: %+v", h)
		}
	}
	// Moving the folder to a valid place is accepted (and created: the
	// role receives and the parent exists).
	if r = owner.do("PUT", "/api/v1/shares/"+img.ID+"/members/"+e.NodeID, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
		Role: apiv1.ShareReceiveOnly, Path: filepath.Join(dir, "srv", "img")}, map[string]string{"If-Match": apiv1.ETag(1)}); r.status != 200 {
		t.Fatalf("move member: %d %s", r.status, r.body)
	}
	waitState(img.ID, apiv1.MemberActive)

	// Pausing the share reaches the node; the node lists both memberships.
	if r = owner.do("POST", "/api/v1/shares/"+share.ID+"/pause", apiv1.SharePause{Schema: apiv1.SchemaSharePause, Paused: true, Reason: "audit"},
		map[string]string{"If-Match": apiv1.ETag(1)}); r.status != 200 || r.res.Header.Get("ETag") != apiv1.ETag(2) {
		t.Fatalf("pause: %d %s", r.status, r.body)
	}
	waitState(share.ID, apiv1.MemberPaused)
	if mgr.TransfersAllowed(share.ID, time.Now()) || !mgr.TransfersAllowed(img.ID, time.Now()) {
		t.Fatal("pause not applied on the node")
	}
	var page apiv1.Page[apiv1.ShareMember]
	if r = owner.do("GET", "/api/v1/nodes/"+e.NodeID+"/shares", nil, nil); r.status != 200 || json.Unmarshal([]byte(r.body), &page) != nil || len(page.Items) != 2 {
		t.Fatalf("node shares: %d %s", r.status, r.body)
	}
	if r = owner.do("GET", "/api/v1/shares/"+share.ID+"/members", nil, nil); r.status != 200 || json.Unmarshal([]byte(r.body), &page) != nil || len(page.Items) != 1 {
		t.Fatalf("share members: %d %s", r.status, r.body)
	}
	owner.do("DELETE", "/api/v1/shares/"+share.ID, nil, map[string]string{"If-Match": apiv1.ETag(2)}).expectErr(t, 422, apiv1.CodeFailedPrecondition)

	// Membership never published anything: the node is still held and
	// not eligible, and its record never changed after approval.
	r = owner.do("GET", "/api/v1/nodes/"+e.NodeID, nil, nil)
	var n apiv1.NodeIdentity
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaNode, &n) != nil {
		t.Fatalf("node: %d %s", r.status, r.body)
	}
	if n.Delivery != apiv1.DeliveryHeld || n.Revision != 2 || h.Eligible {
		t.Fatalf("membership changed delivery: %+v eligible=%v", n, h.Eligible)
	}
	if snap, ok := ag.Snapshot(); !ok || len(snap.Shares) != 2 || snap.Node.Delivery != apiv1.DeliveryHeld {
		t.Fatalf("agent snapshot: %+v", snap)
	}

	// Removing the membership stops indexing; files stay.
	if r = owner.do("DELETE", "/api/v1/shares/"+share.ID+"/members/"+e.NodeID, nil, map[string]string{"If-Match": apiv1.ETag(1)}); r.status != 204 {
		t.Fatalf("remove member: %d %s", r.status, r.body)
	}
	if r = owner.do("DELETE", "/api/v1/shares/"+share.ID, nil, map[string]string{"If-Match": apiv1.ETag(2)}); r.status != 204 {
		t.Fatalf("delete share: %d %s", r.status, r.body)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if ix := index.Index(); ix != nil {
			if s, err := ix.Share(ctx, share.ID); err == nil && s.Root == "" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("removed membership still indexed")
		}
	}
	if _, err := os.Stat(filepath.Join(web, "index.html")); err != nil {
		t.Fatal("removing the membership deleted files")
	}
}
