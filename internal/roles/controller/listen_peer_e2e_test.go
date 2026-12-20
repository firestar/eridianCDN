package controller

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/clustersettings"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/listenctl"
	"eridian/internal/listenslot"
)

// TestListenPeerProbeAndOfflineNode (ST5 follow-up) runs the controller's
// listeners in slots with two real agents:
//   - a node listener trial reported by n1 is probed by n2 (a peer asked
//     over the control stream, its poll woken like "retry reachable") and
//     the peer's result shows in GET /api/v1/settings/listen;
//   - n2 is offline while the node listener moves; after confirmation the
//     previous node listener stays open, n2 reconnects on it, learns the
//     new URL and moves, and only then the previous listener closes.
func TestListenPeerProbeAndOfflineNode(t *testing.T) {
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
		StaleAfter: 2500 * time.Millisecond, OfflineAfter: 5 * time.Second,
		Endpoint: func() *apiv1.ControllerEndpoint { return lsvc.Endpoint() },
		Observed: func(ctx context.Context, n apiv1.NodeIdentity, hb apiv1.Heartbeat, remote string) {
			lsvc.Observed(ctx, n, hb, remote)
		},
		ListenProbes: func(id string) []apiv1.ListenProbeRequest { return lsvc.ListenProbes(id) }})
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
		ProbePeers: ctl.ListenProbePeers, WakeNodes: ctl.WakeNodes, Known: ctl.KnownNodes})
	if err := lsvc.Load(ctx); err != nil {
		t.Fatal(err)
	}
	apiTmpl.Handler = Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		ctl.Routes(mux, a)
		lsvc.Routes(mux, a)
		// The console's settings page loads the cluster settings too.
		clustersettings.New(auth.Static(st), clustersettings.Options{Changed: ctl.Notify, Acks: ctl.SettingsAcks}).Routes(mux, a)
	})
	for _, s := range []struct {
		slot *listenslot.Slot
		addr string
	}{{apiSlot, file.Listen}, {nodesSlot, file.NodeListen}} {
		go s.slot.Run(ctx, s.addr)
		<-s.slot.Started()
	}

	base := "http://" + file.Listen
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := (&apiCall{t: t, base: base}).do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: base, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}
	signIn := func() *apiCall {
		t.Helper()
		r := (&apiCall{t: t, base: base}).do("POST", "/api/v1/session",
			apiv1.Login{Schema: apiv1.SchemaLogin, Email: "owner@example.com", Password: "correct horse battery"}, nil)
		if r.status != 200 && r.status != 201 {
			t.Fatalf("sign in: %d %s", r.status, r.body)
		}
		return &apiCall{t: t, base: base, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	}
	get := func() apiv1.ListenSettings {
		t.Helper()
		r := owner.do("GET", "/api/v1/settings/listen", nil, nil)
		var v apiv1.ListenSettings
		if r.status != 200 || json.Unmarshal([]byte(r.body), &v) != nil {
			t.Fatalf("GET listen: %d %s", r.status, r.body)
		}
		return v
	}

	roles := []apiv1.Role{apiv1.RoleAgent}
	enrollNode := func(name string) (*enroll.Client, string, string) {
		t.Helper()
		inv, err := en.CreateInvitation(ctx, ownerActor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest})
		if err != nil {
			t.Fatal(err)
		}
		ndir := filepath.Join(dir, name)
		c := enroll.NewClient(filepath.Join(ndir, enroll.IdentityDir), "https://"+file.NodeListen, nil)
		e, err := c.Enroll(ctx, inv.Token, enroll.EnrollInfo{Hostname: name, Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: roles, Version: "test"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := en.Approve(ctx, ownerActor, e.NodeID, 1, e.Fingerprint); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		return c, e.NodeID, ndir
	}
	c1, n1, dir1 := enrollNode("n1")
	c2, n2, dir2 := enrollNode("n2")

	// n1's new edge listener (a node settings trial) is this test listener.
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		for {
			c, err := target.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	trialAt := time.Now().UTC()
	ag1 := control.NewAgent(c1, filepath.Join(dir1, control.Dir), "test", roles, nil)
	ag1.MaxBackoff = 200 * time.Millisecond
	ag1.ListenTrials = func() []apiv1.NodeListenTrialReport {
		return []apiv1.NodeListenTrialReport{{Key: apiv1.NodeKeyListenEdge, From: ":8080", To: target.Addr().String(),
			State: apiv1.NodeListenTrial, At: trialAt}}
	}
	go ag1.Run(ctx)
	ctx2, stop2 := context.WithCancel(ctx)
	ag2 := control.NewAgent(c2, filepath.Join(dir2, control.Dir), "test", roles, nil)
	ag2.MaxBackoff = 200 * time.Millisecond
	done2 := make(chan struct{})
	go func() { ag2.Run(ctx2); close(done2) }()
	until(t, "both nodes online", 10*time.Second, func() bool {
		on := ctl.OnlineNodes()
		return slices.Contains(on, n1) && slices.Contains(on, n2)
	})

	// 1. The peer probe: n2 dials n1's new address and reports.
	var peer apiv1.NodeListenPeerProbe
	until(t, "peer probe result", 10*time.Second, func() bool {
		for _, nt := range get().NodeTrials {
			if nt.NodeID == n1 && len(nt.PeerProbes) == 1 && nt.PeerProbes[0].State != apiv1.ListenProbePending &&
				strings.HasPrefix(nt.Probe, "reachable") {
				peer = nt.PeerProbes[0]
				return true
			}
		}
		return false
	})
	if peer.PeerNodeID != n2 || peer.State != apiv1.ListenProbeReachable || peer.Addr != target.Addr().String() || peer.At == nil {
		t.Fatalf("peer probe %+v", peer)
	}

	// 2. n2 goes offline; the node listener moves without it.
	stop2()
	<-done2
	until(t, "n2 not online", 10*time.Second, func() bool { return !slices.Contains(ctl.OnlineNodes(), n2) })
	next := file
	next.NodeListen = freeTCP(t)
	r = owner.do("POST", "/api/v1/settings/listen/validate", apiv1.ListenChange{Schema: apiv1.SchemaListenChange, Values: next}, nil)
	if r.status != 200 || !strings.Contains(r.body, "old node listener stays open after confirmation") {
		t.Fatalf("validate: %d %s", r.status, r.body)
	}
	r = owner.do("POST", "/api/v1/settings/listen", apiv1.ListenChange{Schema: apiv1.SchemaListenChange, Values: next}, nil)
	var trial apiv1.ListenSettings
	if r.status != 200 || json.Unmarshal([]byte(r.body), &trial) != nil || trial.Pending == nil || trial.Pending.NodesOnline != 1 {
		t.Fatalf("apply: %d %s", r.status, r.body)
	}
	until(t, "n1 reconnected on the new listener", 10*time.Second, func() bool {
		v := get()
		return v.Pending != nil && v.Pending.Ready
	})
	decision := apiv1.ListenDecision{Schema: apiv1.SchemaListenDecision, TrialID: trial.Pending.ID}
	if r = owner.do("POST", "/api/v1/settings/listen/confirm", decision, nil); r.status != 200 {
		t.Fatalf("confirm: %d %s", r.status, r.body)
	}
	owner = signIn()
	v := get()
	if v.Retiring == nil || v.Retiring.NodeListen != file.NodeListen || !slices.Equal(v.Retiring.Pending, []string{n2}) ||
		!slices.Contains(v.Bound.Nodes, file.NodeListen) || !slices.Contains(v.Bound.Nodes, next.NodeListen) {
		t.Fatalf("after confirm: retiring %+v bound %v", v.Retiring, v.Bound.Nodes)
	}
	// Another node listener change waits for the previous one to close.
	next2 := next
	next2.NodeListen = freeTCP(t)
	r = owner.do("POST", "/api/v1/settings/listen/validate", apiv1.ListenChange{Schema: apiv1.SchemaListenChange, Values: next2}, nil)
	var val apiv1.ListenValidation
	if r.status != 200 || json.Unmarshal([]byte(r.body), &val) != nil || val.OK || !strings.Contains(r.body, "previous_listener") {
		t.Fatalf("validate while retiring: %d %s", r.status, r.body)
	}
	// Manual console check: ERIDIAN_LISTEN_DEMO=<file> writes the console URL
	// there and holds this state (peer probes + previous listener open)
	// until the file is removed (at most 10 minutes).
	if f := os.Getenv("ERIDIAN_LISTEN_DEMO"); f != "" {
		if err := os.WriteFile(f, []byte(base+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(10 * time.Minute); time.Now().Before(end); time.Sleep(time.Second) {
			if _, err := os.Stat(f); err != nil {
				break
			}
		}
		owner = signIn()
	}

	// 3. n2 comes back on the previous listener, learns the new URL, moves.
	ag2b := control.NewAgent(c2, filepath.Join(dir2, control.Dir), "test", roles, nil)
	ag2b.MaxBackoff = 200 * time.Millisecond
	go ag2b.Run(ctx)
	until(t, "previous node listener closed after n2 moved", 15*time.Second, func() bool {
		v := get()
		return v.Retiring == nil && slices.Equal(v.Bound.Nodes, []string{next.NodeListen})
	})
	if got := c2.ControllerBase(); got != "https://"+next.NodeListen {
		t.Fatalf("n2 uses %s", got)
	}
	until(t, "n2 online on the new listener", 10*time.Second, func() bool {
		return ag2b.Status().Connected && slices.Contains(ctl.OnlineNodes(), n2)
	})
	r = owner.do("GET", "/api/v1/events?type=settings.listen_previous_closed&limit=5", nil, nil)
	if r.status != 200 || !strings.Contains(r.body, "every server moved") {
		t.Fatalf("events: %d %s", r.status, r.body)
	}
}
