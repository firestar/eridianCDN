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

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/setup"
	"eridian/internal/shares"
	"eridian/internal/store"
)

// wizardEnv is a controller with real enroll, control, shares and setup
// services, its API and its mutual-TLS node listener.
type wizardEnv struct {
	t      *testing.T
	st     *store.Store
	a      *auth.Service
	en     *enroll.Service
	sh     *shares.Service
	api    *httptest.Server
	nodes  string // https URL of the node listener
	local  *enroll.Client
	newSvc func() *setup.Service
}

func newWizardEnv(t *testing.T, withLocal bool) *wizardEnv {
	t.Helper()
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
	t.Cleanup(func() { cstop(); <-cdone })
	<-ctl.Ready()

	nodes := &httpapi.Server{Label: "controller.nodes", Addr: "127.0.0.1:0", TLSConfig: en.ServerTLSConfig(),
		Handler: NodeHandler(httpapi.NewHealth(apiv1.RoleController), en, ControlRoutes(ctl, en)), OnShutdown: ctl.BeginShutdown}
	nctx, nstop := context.WithCancel(ctx)
	ndone := make(chan error, 1)
	go func() { ndone <- nodes.Run(nctx) }()
	t.Cleanup(func() { nstop(); <-ndone })
	var addr net.Addr
	for addr == nil {
		time.Sleep(time.Millisecond)
		addr = nodes.BoundAddr()
	}
	e := &wizardEnv{t: t, st: st, a: a, en: en, sh: sh, nodes: "https://" + addr.String()}
	if withLocal {
		e.local = enroll.NewClient(filepath.Join(dir, "local", "node", enroll.IdentityDir), e.nodes, nil)
	}
	e.newSvc = func() *setup.Service {
		opts := setup.Options{Enroll: en, Shares: sh, NodeListen: addr.String(),
			LocalInfo: enroll.EnrollInfo{Hostname: "ctl-01", Roles: []apiv1.Role{apiv1.RoleAgent}, Version: "test",
				Platform: apiv1.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}}}
		if e.local != nil {
			opts.Local = e.local
		}
		return setup.New(auth.Static(st), opts)
	}
	wiz := e.newSvc()
	e.api = httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		sh.Routes(mux, a)
		wiz.Routes(mux, a)
	}))
	t.Cleanup(e.api.Close)
	return e
}

func (e *wizardEnv) owner() *apiCall {
	e.t.Helper()
	token, err := e.a.EnsureBootstrapToken(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	anon := &apiCall{t: e.t, base: e.api.URL}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	if r.status != 201 {
		e.t.Fatalf("owner setup: %d %s", r.status, r.body)
	}
	return &apiCall{t: e.t, base: e.api.URL, cookie: sessionCookie(e.t, r.res), csrf: decodeSession(e.t, r.body).CSRFToken}
}

func wizardDoc(t *testing.T, r reply) apiv1.SetupWizard {
	t.Helper()
	var w apiv1.SetupWizard
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaSetupWizard, &w) != nil {
		t.Fatalf("wizard: %d %s", r.status, r.body)
	}
	if w.Revision > 0 && r.res.Header.Get("ETag") != apiv1.ETag(w.Revision) {
		t.Fatalf("wizard ETag %q, revision %d", r.res.Header.Get("ETag"), w.Revision)
	}
	return w
}

func joinDoc(t *testing.T, r reply) apiv1.SetupJoin {
	t.Helper()
	var j apiv1.SetupJoin
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaSetupJoin, &j) != nil {
		t.Fatalf("join: %d %s", r.status, r.body)
	}
	return j
}

func stepStates(w apiv1.SetupWizard) string {
	var b strings.Builder
	for _, s := range w.Steps {
		b.WriteString(string(s.ID) + "=" + string(s.State) + " ")
	}
	return strings.TrimSpace(b.String())
}

func ifm(rev uint64) map[string]string { return map[string]string{"If-Match": apiv1.ETag(rev)} }

func (r reply) expectReason(t *testing.T, status int, code apiv1.Code, reason string) {
	t.Helper()
	var env apiv1.ErrorEnvelope
	if err := json.Unmarshal([]byte(r.body), &env); err != nil || env.Error == nil || r.status != status ||
		env.Error.Code != code || env.Error.Details["reason"] != reason {
		t.Fatalf("got %d %s, want %d %s reason %s", r.status, r.body, status, code, reason)
	}
}

// TestSetupWizardSingleHost drives the whole first-install wizard through
// the real routes with the in-process agent: name, single-host join (the
// token never leaves the controller), identity approval, a first share
// whose first attempt fails part-way, finish — and checks every step
// refuses to run again afterwards, also from a fresh service instance.
func TestSetupWizardSingleHost(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("places a share at a linux path")
	}
	e := newWizardEnv(t, true)
	anon := &apiCall{t: t, base: e.api.URL}
	anon.do("GET", "/api/v1/setup/wizard", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	o := e.owner()

	w := wizardDoc(t, o.do("GET", "/api/v1/setup/wizard", nil, nil))
	if w.Completed || w.Current != apiv1.StepCluster || w.Cluster != nil || !w.LocalNode.Available || !w.NodeListener ||
		stepStates(w) != "owner=done cluster=current join=pending approve=pending share=pending finish=pending" {
		t.Fatalf("initial wizard: %+v", w)
	}
	if !strings.HasPrefix(w.ControllerURL, "https://127.0.0.1:") {
		t.Fatalf("controller url %q", w.ControllerURL)
	}

	// Steps out of order are refused with a reason the console can show.
	o.do("POST", "/api/v1/setup/join", apiv1.SetupJoinRequest{Schema: apiv1.SchemaSetupJoinRequest, Mode: apiv1.SetupSingleHost}, nil).
		expectReason(t, 422, apiv1.CodeFailedPrecondition, "cluster_unnamed")
	o.do("POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete, SkipServers: true}, nil).
		expectReason(t, 422, apiv1.CodeFailedPrecondition, "cluster_unnamed")
	o.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: " bad"}, nil).
		expectErr(t, 400, apiv1.CodeInvalidArgument)

	// Name the cluster; the same name again makes no revision; a stale
	// revision is refused.
	w = wizardDoc(t, o.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Eridian West"}, nil))
	if w.Cluster == nil || w.Cluster.Name != "Eridian West" || w.Revision != 1 || w.Current != apiv1.StepJoin {
		t.Fatalf("named: %+v", w)
	}
	w = wizardDoc(t, o.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Eridian West"}, ifm(1)))
	if w.Revision != 1 {
		t.Fatalf("no-op rename made revision %d", w.Revision)
	}
	o.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Other"}, nil).
		expectErr(t, 422, apiv1.CodeFailedPrecondition)
	o.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Other"}, ifm(7)).
		expectErr(t, 412, apiv1.CodeRevisionMismatch)

	// Single-host join enrolls the local agent: pending, delivery held.
	j := joinDoc(t, o.do("POST", "/api/v1/setup/join", apiv1.SetupJoinRequest{Schema: apiv1.SchemaSetupJoinRequest,
		Mode: apiv1.SetupSingleHost, Name: "ctl-01"}, ifm(w.Revision)))
	w = j.Wizard
	if j.Token != "" || len(j.Commands) != 0 || strings.Contains(j.Wizard.Invitation.Token, "erdn1") {
		t.Fatalf("single-host join leaked a token: %+v", j)
	}
	if w.Node == nil || w.Node.Membership != apiv1.MembershipPending || w.Node.Delivery != apiv1.DeliveryHeld ||
		w.Invitation.State != apiv1.InvitationUsed || w.Current != apiv1.StepApprove || w.Cluster.Setup.Mode != apiv1.SetupSingleHost {
		t.Fatalf("after join: %s %+v", stepStates(w), w)
	}
	local, ok := e.local.State()
	if !ok || local.NodeID != w.Node.ID || local.Fingerprint != w.Node.Fingerprint {
		t.Fatalf("local identity %+v vs node %+v", local, w.Node)
	}
	o.do("POST", "/api/v1/setup/join", apiv1.SetupJoinRequest{Schema: apiv1.SchemaSetupJoinRequest, Mode: apiv1.SetupSingleHost}, ifm(w.Revision)).
		expectReason(t, 422, apiv1.CodeFailedPrecondition, "server_joined")

	// The share step needs an approved server.
	shareReq := apiv1.SetupShareRequest{Schema: apiv1.SchemaSetupShareRequest, Name: "web", Path: "relative/path"}
	o.do("POST", "/api/v1/setup/share", shareReq, ifm(w.Revision)).expectReason(t, 422, apiv1.CodeFailedPrecondition, "server_not_approved")

	// Identity approval: the wrong fingerprint is refused, the right one
	// approves; delivery stays held.
	approve := func(fp string) reply {
		return o.do("POST", "/api/v1/nodes/"+w.Node.ID+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: fp}, ifm(w.Node.Revision))
	}
	approve("sha256:"+strings.Repeat("0", 64)).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	if r := approve(w.Node.Fingerprint); r.status != 200 {
		t.Fatalf("approve: %d %s", r.status, r.body)
	}
	w = wizardDoc(t, o.do("GET", "/api/v1/setup/wizard", nil, nil))
	if w.Current != apiv1.StepShare || w.Node.Membership != apiv1.MembershipApproved || w.Node.Delivery != apiv1.DeliveryHeld {
		t.Fatalf("after approval: %s %+v", stepStates(w), w.Node)
	}

	// First attempt: the share is created, the folder is rejected. The
	// retry reuses the share instead of creating a second one.
	o.do("POST", "/api/v1/setup/share", shareReq, ifm(w.Revision)).expectErr(t, 400, apiv1.CodeInvalidArgument)
	w = wizardDoc(t, o.do("GET", "/api/v1/setup/wizard", nil, nil))
	if w.Share == nil || w.Member != nil || w.Current != apiv1.StepShare {
		t.Fatalf("after failed share: %s %+v", stepStates(w), w)
	}
	firstShare := w.Share.ID
	folder := filepath.Join(t.TempDir(), "web")
	os.MkdirAll(folder, 0o755)
	shareReq.Path = folder
	o.do("POST", "/api/v1/setup/share", shareReq, ifm(w.Revision-1)).expectErr(t, 412, apiv1.CodeRevisionMismatch)
	w = wizardDoc(t, o.do("POST", "/api/v1/setup/share", shareReq, ifm(w.Revision)))
	if w.Share == nil || w.Share.ID != firstShare || w.Member == nil || w.Member.Path != folder || w.Current != apiv1.StepFinish {
		t.Fatalf("after share: %s %+v", stepStates(w), w)
	}
	list, _ := e.sh.ListShares(context.Background(), "", 0)
	if len(list) != 1 {
		t.Fatalf("shares: %+v", list)
	}
	// Repeating the share step is idempotent.
	w = wizardDoc(t, o.do("POST", "/api/v1/setup/share", shareReq, ifm(w.Revision)))
	if w.Member == nil || w.Member.Revision != 1 {
		t.Fatalf("repeat share changed membership: %+v", w.Member)
	}

	// Finish. Everything after that is refused, including on a new
	// service instance (controller restart) over the same database.
	w = wizardDoc(t, o.do("POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete}, ifm(w.Revision)))
	if !w.Completed || w.Cluster.Setup.SkippedServers || w.Cluster.Setup.CompletedAt == nil ||
		stepStates(w) != "owner=done cluster=done join=done approve=done share=done finish=done" {
		t.Fatalf("completed: %s %+v", stepStates(w), w)
	}
	rev := w.Revision
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Again"}},
		{"POST", "/api/v1/setup/join", apiv1.SetupJoinRequest{Schema: apiv1.SchemaSetupJoinRequest, Mode: apiv1.SetupInvitation}},
		{"POST", "/api/v1/setup/share", shareReq},
		{"POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete}},
	} {
		o.do(c.method, c.path, c.body, ifm(rev)).expectReason(t, 422, apiv1.CodeFailedPrecondition, "setup_completed")
	}
	fresh, err := e.newSvc().Wizard(context.Background(), "")
	if err != nil || !fresh.Completed || fresh.Revision != rev || fresh.Current != apiv1.StepFinish {
		t.Fatalf("fresh service: %+v %v", fresh, err)
	}
	if _, err := e.newSvc().NameCluster(context.Background(), apiv1.Actor{Kind: apiv1.ActorUser, ID: w.Cluster.Setup.CompletedBy}, rev,
		apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Again"}); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("rename after completion: %v", err)
	}
	evs, _ := e.st.Events(context.Background(), store.EventQuery{Type: "setup."})
	var types []string
	for _, ev := range evs {
		types = append(types, ev.Type)
		if strings.Contains(string(ev.Data), "erdn1.") {
			t.Fatalf("token in event %s", ev.Type)
		}
	}
	if got := strings.Join(types, ","); !strings.Contains(got, "setup.cluster_named,setup.join_started,setup.share_created,setup.finished") {
		t.Fatalf("setup events: %s", got)
	}
}

// TestSetupWizardInvitation covers the incoming path: the token appears
// only in the join response and its commands, re-issuing revokes the
// previous invitation, the node that used it is found from the invitation
// alone (resume without the node recorded), and finishing without servers
// revokes an unused invitation.
func TestSetupWizardInvitation(t *testing.T) {
	e := newWizardEnv(t, false)
	o := e.owner()
	w := wizardDoc(t, o.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Edge fleet"}, nil))
	if w.LocalNode.Available || w.LocalNode.Reason == "" {
		t.Fatalf("local node: %+v", w.LocalNode)
	}
	o.do("POST", "/api/v1/setup/join", apiv1.SetupJoinRequest{Schema: apiv1.SchemaSetupJoinRequest, Mode: apiv1.SetupSingleHost}, ifm(w.Revision)).
		expectReason(t, 422, apiv1.CodeFailedPrecondition, "no_local_agent")

	join := func(rev uint64) apiv1.SetupJoin {
		return joinDoc(t, o.do("POST", "/api/v1/setup/join", apiv1.SetupJoinRequest{Schema: apiv1.SchemaSetupJoinRequest,
			Mode: apiv1.SetupInvitation, ExpiresIn: 600}, ifm(rev)))
	}
	j1 := join(w.Revision)
	if !strings.HasPrefix(j1.Token, "erdn1.") || j1.Wizard.Invitation == nil || j1.Wizard.Invitation.Token != "" {
		t.Fatalf("join 1: %+v", j1)
	}
	var enrollCmd, winCmd string
	for _, c := range j1.Commands {
		if c.Purpose != "enroll" {
			t.Fatalf("join response carries non-enroll command %+v", c)
		}
		switch c.ID {
		case "linux-enroll":
			enrollCmd = c.Command
		case "windows-enroll":
			winCmd = c.Command
		}
		if strings.Contains(c.Command, "--token") {
			t.Fatalf("copy command passes the token as an argument: %q", c.Command)
		}
	}
	if enrollCmd != "sudo -u eridian env ERIDIAN_ENROLL_TOKEN='"+j1.Token+"' eridian enroll" {
		t.Fatalf("enroll command %q", enrollCmd)
	}
	if winCmd != "$env:ERIDIAN_ENROLL_TOKEN='"+j1.Token+"'; & 'C:\\Program Files\\Eridian\\eridian.exe' enroll; Remove-Item Env:ERIDIAN_ENROLL_TOKEN" {
		t.Fatalf("windows enroll command %q", winCmd)
	}
	for _, c := range j1.Wizard.Commands {
		if strings.Contains(c.Command, j1.Token) {
			t.Fatalf("wizard command carries the token: %+v", c)
		}
	}
	// Lost the token (reload): issue a new one; the old one is revoked.
	j2 := join(j1.Wizard.Revision)
	if j2.Token == j1.Token {
		t.Fatal("token reused")
	}
	old, _ := e.en.GetInvitation(context.Background(), j1.Wizard.Invitation.ID)
	if old.State != apiv1.InvitationRevoked {
		t.Fatalf("old invitation %s", old.State)
	}
	c := enroll.NewClient(filepath.Join(t.TempDir(), "identity"), e.nodes, nil)
	info := enroll.EnrollInfo{Hostname: "fra-01", Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: []apiv1.Role{apiv1.RoleAgent}, Version: "test"}
	if _, err := c.Enroll(context.Background(), j1.Token, info); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("revoked token enrolled: %v", err)
	}
	en, err := c.Enroll(context.Background(), j2.Token, info)
	if err != nil {
		t.Fatal(err)
	}
	w = wizardDoc(t, o.do("GET", "/api/v1/setup/wizard", nil, nil))
	if w.Node == nil || w.Node.ID != en.NodeID || w.Cluster.Setup.NodeID != "" || w.Current != apiv1.StepApprove {
		t.Fatalf("node from invitation: %s %+v", stepStates(w), w)
	}

	// Revoking the joined node reopens the join step.
	o.do("POST", "/api/v1/nodes/"+w.Node.ID+"/revoke", nil, ifm(w.Node.Revision))
	w = wizardDoc(t, o.do("GET", "/api/v1/setup/wizard", nil, nil))
	if w.Current != apiv1.StepJoin {
		t.Fatalf("after revoke: %s", stepStates(w))
	}
	j3 := join(w.Revision)
	o.do("POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete}, ifm(j3.Wizard.Revision)).
		expectReason(t, 422, apiv1.CodeFailedPrecondition, "steps_incomplete")
	w = wizardDoc(t, o.do("POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete, SkipServers: true}, ifm(j3.Wizard.Revision)))
	if !w.Completed || !w.Cluster.Setup.SkippedServers ||
		stepStates(w) != "owner=done cluster=done join=skipped approve=skipped share=skipped finish=done" {
		t.Fatalf("skip: %s %+v", stepStates(w), w)
	}
	if inv, _ := e.en.GetInvitation(context.Background(), j3.Wizard.Invitation.ID); inv.State != apiv1.InvitationRevoked {
		t.Fatalf("unused invitation left %s", inv.State)
	}
}

// TestSetupAdoptsEnrolledLocalNode: a crash after the in-process agent
// enrolled (or a manual `eridian enroll`) leaves an identity the wizard
// adopts instead of discarding it.
func TestSetupAdoptsEnrolledLocalNode(t *testing.T) {
	e := newWizardEnv(t, true)
	o := e.owner()
	w := wizardDoc(t, o.do("PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "Solo"}, nil))
	inv, err := e.en.CreateInvitation(context.Background(), apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)},
		apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
	if err != nil {
		t.Fatal(err)
	}
	en, err := e.local.Enroll(context.Background(), inv.Token, enroll.EnrollInfo{Hostname: "ctl-01",
		Platform: apiv1.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}, Roles: []apiv1.Role{apiv1.RoleAgent}, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	w = wizardDoc(t, o.do("GET", "/api/v1/setup/wizard", nil, nil))
	if w.LocalNode.NodeID != en.NodeID || w.Node != nil {
		t.Fatalf("local node: %+v", w.LocalNode)
	}
	j := joinDoc(t, o.do("POST", "/api/v1/setup/join", apiv1.SetupJoinRequest{Schema: apiv1.SchemaSetupJoinRequest, Mode: apiv1.SetupSingleHost}, ifm(w.Revision)))
	if j.Wizard.Node == nil || j.Wizard.Node.ID != en.NodeID || j.Wizard.Invitation != nil || j.Wizard.Current != apiv1.StepApprove {
		t.Fatalf("adopt: %+v", j.Wizard)
	}
}
