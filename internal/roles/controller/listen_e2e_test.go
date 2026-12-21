package controller

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/listenctl"
	"eridian/internal/listenslot"
)

func freeTCP(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func until(t *testing.T, what string, d time.Duration, f func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(25 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestListenSettingsEndToEnd (card ST5) runs the controller's API and node
// listeners in slots with the listen settings service and a real agent:
// moving the node listener pushes the new URL to the node in its snapshot
// first, the agent reconnects on it, confirmation closes the old listener
// and signs users out; moving the API listener is confirmed only on the
// new address; an unconfirmed change reverts by itself.
func TestListenSettingsEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	file := apiv1.ListenValues{Listen: freeTCP(t), NodeListen: freeTCP(t)}
	var lsvc *listenctl.Service
	ctl := control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond, Heartbeat: 200 * time.Millisecond,
		Endpoint: func() *apiv1.ControllerEndpoint { return lsvc.Endpoint() },
		Observed: func(ctx context.Context, n apiv1.NodeIdentity, hb apiv1.Heartbeat, remote string) {
			lsvc.Observed(ctx, n, hb, remote)
		}})
	cdone := make(chan struct{})
	go func() { ctl.Run(ctx); close(cdone) }()
	defer func() { cancel(); <-cdone }()
	<-ctl.Ready()

	apiTmpl := &httpapi.Server{Label: "controller.api", Addr: file.Listen}
	apiSlot := listenslot.HTTP(apiTmpl)
	nodesTmpl := &httpapi.Server{Label: "controller.nodes", Addr: file.NodeListen, TLSConfig: en.ServerTLSConfig(),
		Handler: NodeHandler(httpapi.NewHealth(apiv1.RoleController), en, ControlRoutes(ctl, en)), OnShutdown: ctl.BeginShutdown}
	nodesSlot := listenslot.HTTP(nodesTmpl)
	lsvc = listenctl.New(auth.Static(st), listenctl.Options{Dir: dir, File: file, API: apiSlot, Nodes: nodesSlot,
		Changed: ctl.Notify, Online: ctl.OnlineNodes, Auth: a,
		Wake: func(ctx context.Context) {
			_, _ = ctl.RetryReachable(ctx, apiv1.Actor{Kind: apiv1.ActorSystem, ID: "listen_trial"}, nil)
		},
		TrialDuration: func(s int) time.Duration {
			if s == 15 {
				return 500 * time.Millisecond // the revert case below
			}
			return time.Duration(s) * time.Second
		}})
	if err := lsvc.Load(ctx); err != nil {
		t.Fatal(err)
	}
	apiTmpl.Handler = Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		lsvc.Routes(mux, a)
	})
	for _, s := range []struct {
		slot *listenslot.Slot
		addr string
	}{{apiSlot, file.Listen}, {nodesSlot, file.NodeListen}} {
		go s.slot.Run(ctx, s.addr)
		<-s.slot.Started()
	}

	base := "http://" + file.Listen
	anon := &apiCall{t: t, base: base}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: base, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	// One enrolled, approved node running the real control stream.
	inv, err := en.CreateInvitation(ctx, ownerActor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
	if err != nil {
		t.Fatal(err)
	}
	ndir := filepath.Join(dir, "node")
	c := enroll.NewClient(filepath.Join(ndir, enroll.IdentityDir), "https://"+file.NodeListen, nil)
	roles := []apiv1.Role{apiv1.RoleAgent}
	e, err := c.Enroll(ctx, inv.Token, enroll.EnrollInfo{Hostname: "n1", Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: roles, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := en.Approve(ctx, ownerActor, e.NodeID, 1, e.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	ag := control.NewAgent(c, filepath.Join(ndir, control.Dir), "test", roles, nil)
	ag.MaxBackoff = 200 * time.Millisecond
	go ag.Run(ctx)
	until(t, "node online", 10*time.Second, func() bool { return slices.Contains(ctl.OnlineNodes(), e.NodeID) })

	get := func(call *apiCall) apiv1.ListenSettings {
		t.Helper()
		r := call.do("GET", "/api/v1/settings/listen", nil, nil)
		var v apiv1.ListenSettings
		if r.status != 200 || json.Unmarshal([]byte(r.body), &v) != nil {
			t.Fatalf("GET listen: %d %s", r.status, r.body)
		}
		return v
	}
	if v := get(owner); v.Effective != file || v.Pending != nil || v.History[0].Outcome != "imported" {
		t.Fatalf("initial %+v", v)
	}

	// 1. Node listener: the new URL is pushed first; the agent moves.
	next := file
	next.NodeListen = freeTCP(t)
	newPort := apiv1.PortOf(next.NodeListen)
	r = owner.do("POST", "/api/v1/settings/listen/validate", apiv1.ListenChange{Schema: apiv1.SchemaListenChange, Values: next}, nil)
	var val apiv1.ListenValidation
	if r.status != 200 || json.Unmarshal([]byte(r.body), &val) != nil || !val.OK || !val.Reauth {
		t.Fatalf("validate: %d %s", r.status, r.body)
	}
	r = owner.do("POST", "/api/v1/settings/listen", apiv1.ListenChange{Schema: apiv1.SchemaListenChange, Values: next}, nil)
	var trial apiv1.ListenSettings
	if r.status != 200 || json.Unmarshal([]byte(r.body), &trial) != nil || trial.Pending == nil || trial.Pending.NodesOnline != 1 {
		t.Fatalf("apply: %d %s", r.status, r.body)
	}
	until(t, "node snapshot with the new port", 10*time.Second, func() bool {
		s, ok := ag.Snapshot()
		return ok && s.Controller != nil && slices.Equal(s.Controller.Ports, []int{newPort, apiv1.PortOf(file.NodeListen)})
	})
	until(t, "node reconnected on the new listener", 10*time.Second, func() bool {
		v := get(owner)
		return v.Pending != nil && v.Pending.Ready && v.Pending.NodesReconnected == 1
	})
	if got := c.ControllerBase(); got != "https://"+next.NodeListen {
		t.Fatalf("agent uses %s", got)
	}
	decision := apiv1.ListenDecision{Schema: apiv1.SchemaListenDecision, TrialID: trial.Pending.ID}
	if r = owner.do("POST", "/api/v1/settings/listen/confirm", decision, nil); r.status != 200 {
		t.Fatalf("confirm: %d %s", r.status, r.body)
	}
	if !slices.Equal(nodesSlot.Addrs(), []string{next.NodeListen}) {
		t.Fatalf("node listeners %v", nodesSlot.Addrs())
	}
	// Re-authentication: the session ended.
	owner.do("GET", "/api/v1/settings/listen", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	signIn := func(base string) *apiCall {
		t.Helper()
		r := (&apiCall{t: t, base: base}).do("POST", "/api/v1/session",
			apiv1.Login{Schema: apiv1.SchemaLogin, Email: "owner@example.com", Password: "correct horse battery"}, nil)
		if r.status != 200 && r.status != 201 {
			t.Fatalf("sign in: %d %s", r.status, r.body)
		}
		return &apiCall{t: t, base: base, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	}
	owner = signIn(base)
	// The node stays connected on the new listener; its state keeps the
	// pushed URL across restarts.
	until(t, "node still online", 10*time.Second, func() bool {
		return ag.Status().Connected && slices.Contains(ctl.OnlineNodes(), e.NodeID)
	})
	b, _ := os.ReadFile(filepath.Join(ndir, enroll.IdentityDir, "state.json"))
	var ns enroll.State
	if json.Unmarshal(b, &ns) != nil || ns.ControllerURLs[0] != "https://"+next.NodeListen {
		t.Fatalf("node state %s", b)
	}

	// 2. API listener: confirm only from the new address.
	next2 := get(owner).Effective
	next2.Listen = freeTCP(t)
	r = owner.do("POST", "/api/v1/settings/listen", apiv1.ListenChange{Schema: apiv1.SchemaListenChange, Values: next2}, nil)
	if r.status != 200 || json.Unmarshal([]byte(r.body), &trial) != nil || trial.Pending == nil {
		t.Fatalf("apply listen: %d %s", r.status, r.body)
	}
	decision.TrialID = trial.Pending.ID
	r = owner.do("POST", "/api/v1/settings/listen/confirm", decision, nil)
	if r.status != 412 && r.status != 400 {
		r.expectErr(t, r.status, apiv1.CodeFailedPrecondition)
	}
	if r.code(t) != apiv1.CodeFailedPrecondition {
		t.Fatalf("confirm on the old address: %d %s", r.status, r.body)
	}
	onNew := &apiCall{t: t, base: "http://" + next2.Listen, cookie: owner.cookie, csrf: owner.csrf}
	if r = onNew.do("POST", "/api/v1/settings/listen/confirm", decision, nil); r.status != 200 {
		t.Fatalf("confirm on the new address: %d %s", r.status, r.body)
	}
	until(t, "old API listener closed", 10*time.Second, func() bool { return slices.Equal(apiSlot.Addrs(), []string{next2.Listen}) })
	owner = onNew

	// 3. An unconfirmed change reverts by itself.
	next3 := get(owner).Effective
	next3.Listen = freeTCP(t)
	r = owner.do("POST", "/api/v1/settings/listen", apiv1.ListenChange{Schema: apiv1.SchemaListenChange, Values: next3, TimeoutSeconds: 15}, nil)
	if r.status != 200 {
		t.Fatalf("apply: %d %s", r.status, r.body)
	}
	until(t, "revert", 10*time.Second, func() bool {
		v := get(owner)
		return v.Pending == nil && v.LastOutcome != nil && v.LastOutcome.Outcome == apiv1.ListenTrialReverted
	})
	if v := get(owner); v.Effective.Listen != next2.Listen || !slices.Equal(v.Bound.API, []string{next2.Listen}) {
		t.Fatalf("after revert %+v", v)
	}
	// The audit trail has the trial events.
	r = owner.do("GET", "/api/v1/events?type=settings.listen_reverted&limit=5", nil, nil)
	if r.status != 200 || !json.Valid([]byte(r.body)) || !contains(r.body, "settings.listen_reverted") {
		t.Fatalf("events: %d %s", r.status, r.body)
	}

	// 4. public_url (ST5 gap): a typo is refused from the old address, MCP
	// and API clients (no Origin) and reverts; only a browser that signed in
	// on the new URL can keep it. The URL is served by a TLS-terminating
	// proxy here, simulated by the Origin header a browser on it sends.
	applyPublic := func(u string, timeout int) string {
		t.Helper()
		next := get(owner).Effective
		next.PublicURL = u
		r := owner.do("POST", "/api/v1/settings/listen", apiv1.ListenChange{Schema: apiv1.SchemaListenChange, Values: next, TimeoutSeconds: timeout}, nil)
		var s apiv1.ListenSettings
		if r.status != 200 || json.Unmarshal([]byte(r.body), &s) != nil || s.Pending == nil || s.Pending.ConfirmURL != u+"/settings#listen" {
			t.Fatalf("apply public_url: %d %s", r.status, r.body)
		}
		return s.Pending.ID
	}
	confirmRefused := func(call *apiCall, id string, hdr map[string]string) {
		t.Helper()
		r := call.do("POST", "/api/v1/settings/listen/confirm", apiv1.ListenDecision{Schema: apiv1.SchemaListenDecision, TrialID: id}, hdr)
		if r.status == 200 || r.code(t) != apiv1.CodeFailedPrecondition || !contains(r.body, "confirm_on_new_public_url") {
			t.Fatalf("confirm refused expected: %d %s", r.status, r.body)
		}
	}
	typo := "https://typo.example.test"
	id := applyPublic(typo, 0)
	confirmRefused(owner, id, nil)                                                   // API client / MCP: no Origin
	confirmRefused(owner, id, map[string]string{"Origin": "http://" + next2.Listen}) // browser on the old address
	if r = owner.do("POST", "/api/v1/settings/listen/revert", apiv1.ListenDecision{Schema: apiv1.SchemaListenDecision, TrialID: id}, nil); r.status != 200 {
		t.Fatalf("revert: %d %s", r.status, r.body)
	}
	// The old origin and cookie still work; the typo origin is no longer trusted.
	if v := get(owner); v.Effective.PublicURL != "" {
		t.Fatalf("public_url after revert %+v", v.Effective)
	}
	login := apiv1.Login{Schema: apiv1.SchemaLogin, Email: "owner@example.com", Password: "correct horse battery"}
	(&apiCall{t: t, base: owner.base}).do("POST", "/api/v1/session", login, map[string]string{"Origin": typo}).
		expectErr(t, 403, apiv1.CodePermissionDenied)

	pub := "https://console.example.test"
	id = applyPublic(pub, 0)
	confirmRefused(owner, id, nil)
	// Sign in via the new URL (accepted during the trial; Secure cookie as
	// the https URL will use), then keep the change from there.
	r = (&apiCall{t: t, base: owner.base}).do("POST", "/api/v1/session", login, map[string]string{"Origin": pub})
	if r.status != 200 && r.status != 201 {
		t.Fatalf("sign in on the new public URL: %d %s", r.status, r.body)
	}
	var sc *http.Cookie
	for _, c := range r.res.Cookies() {
		if c.Name == auth.SecureCookieName && c.Secure && c.Value != "" {
			sc = c
		}
	}
	if sc == nil {
		t.Fatalf("no Secure session cookie on the new URL: %v", r.res.Header["Set-Cookie"])
	}
	viaPub := &apiCall{t: t, base: owner.base, cookie: sc, csrf: decodeSession(t, r.body).CSRFToken}
	if v := get(viaPub); v.Pending == nil || v.Pending.ID != id || !contains(v.Pending.Waiting[0], pub) {
		t.Fatalf("trial via the new URL %+v", v.Pending)
	}
	r = viaPub.do("POST", "/api/v1/settings/listen/confirm", apiv1.ListenDecision{Schema: apiv1.SchemaListenDecision, TrialID: id},
		map[string]string{"Origin": pub})
	if r.status != 200 {
		t.Fatalf("confirm on the new public URL: %d %s", r.status, r.body)
	}
	// Everyone signs in again; the new URL works with its Secure cookie.
	viaPub.do("GET", "/api/v1/settings/listen", nil, nil).expectErr(t, 401, apiv1.CodeUnauthenticated)
	r = (&apiCall{t: t, base: owner.base}).do("POST", "/api/v1/session", login, map[string]string{"Origin": pub})
	if r.status != 200 && r.status != 201 {
		t.Fatalf("sign in after confirm: %d %s", r.status, r.body)
	}
	sc = nil
	for _, c := range r.res.Cookies() {
		if c.Name == auth.SecureCookieName && c.Secure {
			sc = c
		}
	}
	viaPub = &apiCall{t: t, base: owner.base, cookie: sc, csrf: decodeSession(t, r.body).CSRFToken}
	if sc == nil || get(viaPub).Effective.PublicURL != pub {
		t.Fatalf("after confirm: cookie %v", sc)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
