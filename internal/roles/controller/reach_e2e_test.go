package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/agentsettings"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/publish"
	"eridian/internal/reach"
	"eridian/internal/store"
	"eridian/internal/tenancy"
)

// reachController is one controller process's services over a shared
// store: no node listener at all, so nothing can dial it; nodes are only
// reached through the reach dialer.
type reachController struct {
	ctl  *control.Service
	pub  *publish.Service
	ags  *agentsettings.Service
	rd   *reach.Dialer
	rs   *reach.Service
	api  *httptest.Server
	stop context.CancelFunc
	done chan struct{}
}

func startReachController(t *testing.T, a *auth.Service, st *store.Store, en *enroll.Service) *reachController {
	return startReachControllerWith(t, a, st, en, nil)
}

// startReachControllerWith also registers extra API routes (they may use
// rc's services).
func startReachControllerWith(t *testing.T, a *auth.Service, st *store.Store, en *enroll.Service, extra func(rc *reachController, mux *http.ServeMux)) *reachController {
	t.Helper()
	rc := &reachController{done: make(chan struct{})}
	rc.ctl = control.New(auth.Static(st), control.Options{Tick: 20 * time.Millisecond, Heartbeat: time.Second,
		StaleAfter: 3 * time.Second, OfflineAfter: 6 * time.Second, Reach: reach.Read, AgentSettings: agentsettings.Read})
	opts := PublishOptions(rc.ctl, slog.New(slog.DiscardHandler))
	opts.RolloutTick, opts.DriftGrace = 50*time.Millisecond, time.Minute
	opts.Tenancy = tenancy.New(auth.Static(st), tenancy.Options{})
	rc.pub = publish.New(auth.Static(st), opts)
	rc.ags = agentsettings.New(auth.Static(st), agentsettings.Options{Changed: rc.ctl.Notify, Acks: rc.ctl.AgentAcks})
	nodeRoutes := NodeHandler(httpapi.NewHealth(apiv1.RoleController), en, ControlRoutes(rc.ctl, en))
	rc.rd = &reach.Dialer{Cert: en.ControllerCertificate, Identify: en.IdentifyKey, OnShutdown: rc.ctl.BeginShutdown, Logger: reachLog(t, "dialer")}
	rc.rs = reach.New(auth.Static(st), reach.Options{Enroll: en, Control: rc.ctl, Dialer: rc.rd, Changed: rc.ctl.Notify,
		SyncEvery: 100 * time.Millisecond})
	rc.rd.Seen, rc.rd.Handler = rc.rs.Seen, rc.rs.NodeHandler(nodeRoutes)
	rc.api = httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		en.Routes(mux, a)
		rc.ctl.Routes(mux, a)
		rc.pub.Routes(mux, a)
		rc.pub.RolloutRoutes(mux, a)
		rc.pub.CacheRoutes(mux, a)
		rc.ags.Routes(mux, a)
		rc.rs.Routes(mux, a)
		if extra != nil {
			extra(rc, mux)
		}
	}))
	ctx, stop := context.WithCancel(context.Background())
	rc.stop = stop
	var wg sync.WaitGroup
	for _, run := range []func(context.Context) error{rc.ctl.Run, rc.pub.Run, rc.rd.Run, rc.rs.Run} {
		wg.Add(1)
		go func() { defer wg.Done(); _ = run(ctx) }()
	}
	go func() { wg.Wait(); close(rc.done) }()
	<-rc.ctl.Ready()
	<-rc.rd.Ready()
	return rc
}

func (rc *reachController) close() {
	rc.stop()
	<-rc.done
	rc.api.Close()
}

// reachNode is one node process: control listener, pool, enrollment
// client (no controller URL), reach enroller and control agent.
type reachNode struct {
	c      *enroll.Client
	pool   *reach.Pool
	ln     *reach.Listener
	ag     *control.Agent
	mu     sync.Mutex
	acts   map[string]apiv1.NodeActionResult
	stop   context.CancelFunc
	done   chan struct{}
	listen string
}

func startReachNode(t *testing.T, dir, listen, caPin string) *reachNode {
	return startReachNodeURL(t, dir, listen, caPin, "")
}

// startReachNodeURL also sets a controller_url (hybrid node) when
// controllerURL is not empty.
func startReachNodeURL(t *testing.T, dir, listen, caPin, controllerURL string) *reachNode {
	return startReachNodeWith(t, dir, listen, caPin, controllerURL, nil)
}

// startReachNodeWith also runs what setup returns (it may wire the
// node's agent before it starts).
func startReachNodeWith(t *testing.T, dir, listen, caPin, controllerURL string, setup func(n *reachNode) []func(context.Context) error) *reachNode {
	t.Helper()
	n := &reachNode{done: make(chan struct{}), listen: listen, acts: map[string]apiv1.NodeActionResult{}}
	n.pool = reach.NewPool()
	n.c = enroll.NewClient(filepath.Join(dir, enroll.IdentityDir), controllerURL, nil)
	n.c.Reverse = n.pool
	n.c.PendingPoll, n.c.MaxBackoff, n.c.IdlePoll = 100*time.Millisecond, 200*time.Millisecond, 100*time.Millisecond
	n.ln = &reach.Listener{Addr: listen, ControllerCA: caPin, Identity: n.c, Pool: n.pool, Logger: reachLog(t, "listener")}
	roles := []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}
	en := &reach.Enroller{Client: n.c, Pool: n.pool, ControllerCA: caPin, Poll: 50 * time.Millisecond, Logger: reachLog(t, "enroller"),
		Info: func() (enroll.EnrollInfo, error) {
			return enroll.EnrollInfo{Hostname: "edge-private", Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}, Roles: roles, Version: "test"}, nil
		}}
	n.ag = control.NewAgent(n.c, filepath.Join(dir, control.Dir), "test", roles, nil)
	n.ag.MaxBackoff, n.ag.IdlePoll = 200*time.Millisecond, 100*time.Millisecond
	n.ag.ControlListen = listen
	n.ag.ReachMode = n.pool.SetMode
	n.ag.LoadReachMode()
	// Node actions (card 37b): every delivered action is reported done.
	n.ag.NodeActionResults = func() []apiv1.NodeActionResult {
		snap, _ := n.ag.Snapshot()
		n.mu.Lock()
		defer n.mu.Unlock()
		var out []apiv1.NodeActionResult
		for _, a := range snap.Actions {
			r, ok := n.acts[a.ID]
			if !ok {
				r = apiv1.NodeActionResult{ID: a.ID, State: apiv1.ActionDone, Message: "rescanned", At: time.Now().UTC()}
				n.acts[a.ID] = r
			}
			out = append(out, r)
		}
		return out
	}
	runs := []func(context.Context) error{n.ln.Run, en.Run, n.c.Run, n.ag.Run}
	if setup != nil {
		runs = append(runs, setup(n)...)
	}
	ctx, stop := context.WithCancel(context.Background())
	n.stop = stop
	var wg sync.WaitGroup
	for _, run := range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := run(ctx); err != nil && ctx.Err() == nil {
				t.Errorf("node service stopped early: %v", err)
			}
		}()
	}
	go func() { wg.Wait(); close(n.done) }()
	<-n.ln.Started()
	return n
}

func (n *reachNode) close() {
	n.stop()
	<-n.done
}

// TestPrivateControllerEndToEnd (card PD1): a controller with no node
// listener (nothing can dial it) and a node reachable only through its
// control listener. The controller dials the node, delivers the
// invitation and CA, collects the node key (enrollment), and after
// approval holds the control stream over connections it opened:
// settings apply, a staged rollout, a purge and a node action reach the
// node and are acknowledged; both a controller restart and a node restart
// reconnect by themselves.
func TestPrivateControllerEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	pin, err := en.CAPin()
	if err != nil {
		t.Fatal(err)
	}
	rc := startReachController(t, a, st, en)
	defer func() { rc.close() }()

	anon := &apiCall{t: t, base: rc.api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: rc.api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	ownerActor := apiv1.Actor{Kind: apiv1.ActorUser, ID: decodeSession(t, r.body).User.ID}

	// The node: control listener on loopback, no controller URL.
	listen := freeTCP(t)
	ndir := filepath.Join(dir, "node")
	node := startReachNode(t, ndir, listen, pin)
	defer func() { node.close() }()
	if _, ok := node.c.State(); ok {
		t.Fatal("node enrolled before the controller dialed it")
	}

	// 1. Enrollment over a controller-opened connection.
	r = owner.do("POST", "/api/v1/reach/enrollments", apiv1.ReachEnroll{Schema: apiv1.SchemaReachEnroll, Address: listen, Name: "edge-private"}, nil)
	var re apiv1.ReachEnrollment
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaReachEnrollment, &re) != nil || re.State != apiv1.ReachEnrollDialing {
		t.Fatalf("start enrollment: %d %s", r.status, r.body)
	}
	owner.do("POST", "/api/v1/reach/enrollments", apiv1.ReachEnroll{Schema: apiv1.SchemaReachEnroll, Address: listen}, nil).
		expectErr(t, 409, apiv1.CodeAlreadyExists)
	until(t, "enrolled over the controller's connection", 15*time.Second, func() bool {
		r := owner.do("GET", "/api/v1/reach/enrollments/"+re.ID, nil, nil)
		return r.status == 200 && json.Unmarshal([]byte(r.body), &re) == nil && re.State == apiv1.ReachEnrollEnrolled
	})
	nodeID := re.NodeID
	// The controller records the enrollment before the node has read its
	// response (enrollments.go wraps the enroll handler); wait for it.
	var ns enroll.State
	until(t, "node saved its enrollment", 10*time.Second, func() bool {
		s, ok := node.c.State()
		ns = s
		return ok
	})
	if ns.NodeID != nodeID || ns.Membership != apiv1.MembershipPending || re.Fingerprint != ns.Fingerprint {
		t.Fatalf("node state %+v, enrollment %+v", ns, re)
	}
	ni, err := en.GetNode(ctx, nodeID)
	if err != nil || ni.Name != "edge-private" || ni.EnrollmentDirection != apiv1.EnrollOutgoing {
		t.Fatalf("node %+v %v", ni, err)
	}
	var rs apiv1.ReachStatus
	if r := owner.do("GET", "/api/v1/nodes/"+nodeID+"/reach", nil, nil); r.status != 200 || json.Unmarshal([]byte(r.body), &rs) != nil ||
		rs.Mode != apiv1.ReachControllerDials || rs.ModeFrom != "node" || len(rs.Addresses) != 1 || rs.Addresses[0].LAN != listen {
		t.Fatalf("reach after enrollment: %d %s", r.status, r.body)
	}

	// 2. Approval: the certificate is fetched over controller-opened
	// connections; the control stream comes up on them.
	ni, _ = en.GetNode(ctx, nodeID)
	if r := owner.do("POST", "/api/v1/nodes/"+nodeID+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: ni.Fingerprint},
		map[string]string{"If-Match": apiv1.ETag(ni.Revision)}); r.status != 200 {
		t.Fatalf("approve: %d %s", r.status, r.body)
	}
	until(t, "certificate issued", 15*time.Second, func() bool { return node.c.Certificate() != nil })
	until(t, "control stream online", 15*time.Second, func() bool { return slices.Contains(rc.ctl.OnlineNodes(), nodeID) })
	until(t, "snapshot says controller_dials", 10*time.Second, func() bool {
		s, ok := node.ag.Snapshot()
		return ok && s.Reach != nil && s.Reach.Mode == apiv1.ReachControllerDials && node.pool.Only()
	})
	if got := rc.ctl.NodeListenerOnline(); slices.Contains(got, nodeID) {
		t.Fatalf("controller-dialed node counted on the node listener: %v", got)
	}
	until(t, "reach status shows the controller's dials", 10*time.Second, func() bool {
		r := owner.do("GET", "/api/v1/nodes/"+nodeID+"/reach", nil, nil)
		return json.Unmarshal([]byte(r.body), &rs) == nil && rs.ControllerDials.LastOK != nil && rs.ControllerDials.Connections >= 1 &&
			rs.ControlListen == listen && rs.NodeDials.LastOK == nil
	})

	// 3. Settings apply.
	scan := 45
	r = owner.do("PUT", "/api/v1/nodes/"+nodeID+"/agent-settings", apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, ScanIntervalMinutes: &scan}, nil)
	if r.status != 200 {
		t.Fatalf("agent settings: %d %s", r.status, r.body)
	}
	until(t, "agent settings applied", 10*time.Second, func() bool {
		s, _ := node.ag.Snapshot()
		acks := rc.ctl.AgentAcks()[nodeID]
		return s.Agent != nil && s.Agent.ScanIntervalMinutes == 45 && acks.AppliedKnown && acks.Applied.ScanIntervalMinutes == 45
	})

	// 4. A staged rollout.
	spec := func(domains ...string) apiv1.ServiceRequest {
		return apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "media", Domains: domains,
			Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
			Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{
				{Name: "primary", Kind: apiv1.EndpointUpstream, URL: "https://origin.example.test"}}},
			Targets: apiv1.ServiceTargets{NodeIDs: []string{nodeID}}, Cache: &apiv1.CachePolicy{DefaultTTLSeconds: 60}}
	}
	r = owner.do("POST", "/api/v1/services", spec("v1.example.test"), nil)
	var svc apiv1.Service
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaService, &svc) != nil {
		t.Fatalf("create service: %d %s", r.status, r.body)
	}
	applied := func() (uint64, []string, uint64) {
		s, _ := node.ag.Snapshot()
		for _, sv := range s.Services {
			if sv.ServiceID == svc.ID {
				return sv.Revision, sv.Domains, sv.PurgeSeq
			}
		}
		return 0, nil, 0
	}
	until(t, "service delivered", 10*time.Second, func() bool { rev, _, _ := applied(); return rev == 1 })
	req := spec("v1.example.test", "v2.example.test")
	r = owner.do("POST", "/api/v1/drafts", apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: svc.ID, Spec: &req}, nil)
	var d apiv1.ServiceDraft
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaServiceDraft, &d) != nil {
		t.Fatalf("draft: %d %s", r.status, r.body)
	}
	r = owner.do("POST", "/api/v1/drafts/"+d.ID+"/rollout", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest,
		Strategy: apiv1.RolloutStrategy{Stages: []apiv1.RolloutStage{{Percent: 100}}}}, map[string]string{"If-Match": apiv1.ETag(d.Revision)})
	if r.status != 201 {
		t.Fatalf("rollout: %d %s", r.status, r.body)
	}
	until(t, "rollout applied and acknowledged", 15*time.Second, func() bool {
		r := owner.do("GET", "/api/v1/services/"+svc.ID+"/rollout", nil, nil)
		var ro apiv1.ServiceRollout
		rev, dom, _ := applied()
		return r.status == 200 && apiv1.Decode([]byte(r.body), apiv1.SchemaServiceRollout, &ro) == nil && ro.Progress.Applied == 1 &&
			rev == 2 && len(dom) == 2
	})

	// 5. A purge.
	if r := owner.do("POST", "/api/v1/services/"+svc.ID+"/purges", apiv1.CachePurgeRequest{Schema: apiv1.SchemaCachePurgeRequest,
		Paths: []string{"/assets/app.js"}}, nil); r.status != 202 {
		t.Fatalf("purge: %d %s", r.status, r.body)
	}
	until(t, "purge delivered", 10*time.Second, func() bool { _, _, seq := applied(); return seq == 1 })

	// 6. A node action.
	rec, err := rc.ctl.RequestNodeAction(ctx, ownerActor, nodeID, "", apiv1.NodeAction{Kind: apiv1.NodeRescan})
	if err != nil {
		t.Fatal(err)
	}
	until(t, "node action done", 10*time.Second, func() bool {
		l, err := rc.ctl.NodeActions(ctx, nodeID)
		return err == nil && len(l.Items) > 0 && l.Items[0].Action.ID == rec.Action.ID && l.Items[0].State == apiv1.ActionDone
	})

	// 7. Controller restart: the new process dials the node again.
	boot := node.ag.Status().ControllerBoot
	rc.close()
	rc = startReachController(t, a, st, en)
	owner.base = rc.api.URL
	until(t, "control stream back after the controller restart", 20*time.Second, func() bool {
		return slices.Contains(rc.ctl.OnlineNodes(), nodeID) && node.ag.Status().ControllerBoot != boot && node.ag.Status().Connected
	})

	// 8. Node restart (same data directory and listener address).
	node.close()
	startedAt := time.Now()
	node = startReachNode(t, ndir, listen, pin)
	until(t, "control stream back after the node restart", 20*time.Second, func() bool {
		h, err := rc.ctl.Health(ctx, nodeID)
		return err == nil && h.Connectivity == apiv1.ConnOnline && h.AgentStartedAt != nil && h.AgentStartedAt.After(startedAt.Add(-time.Second))
	})
	if s, _ := node.ag.Snapshot(); s.Agent == nil || s.Agent.ScanIntervalMinutes != 45 {
		t.Fatalf("settings after the node restart: %+v", s.Agent)
	}
	o, _ := rc.ctl.ReachObserved(nodeID)
	if !o.LastNodeDialed.IsZero() || o.LastControllerDialed.IsZero() {
		t.Fatalf("directions: %+v", o)
	}
	// Explicit addresses replace guesses: the node never dials.
	r = owner.do("PUT", "/api/v1/nodes/"+nodeID+"/reach", apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest, Mode: apiv1.ReachControllerDials,
		Addresses:      []apiv1.ReachAddress{{Role: apiv1.ReachRoleControl, LAN: listen}, {Role: apiv1.ReachRolePeer, Public: "203.0.113.7:7401"}},
		ControllerURLs: []string{"https://ctl.example.test:7404"}}, map[string]string{"If-Match": apiv1.ETag(rs.Record.Revision)})
	if r.status != 200 {
		t.Fatalf("put reach: %d %s", r.status, r.body)
	}
	until(t, "per-node controller URL delivered", 10*time.Second, func() bool {
		s, _ := node.ag.Snapshot()
		return s.Controller != nil && slices.Equal(s.Controller.URLs, []string{"https://ctl.example.test:7404"}) && s.Reach != nil
	})
	if !node.pool.Only() {
		t.Fatal("controller_dials node would dial the pushed controller URL")
	}
	// A node ID on the group path (or a group ID on the node path) never
	// deletes the other scope's record.
	var nr apiv1.NodeReach
	if json.Unmarshal([]byte(r.body), &nr) != nil || nr.Revision == 0 {
		t.Fatalf("put reach body: %s", r.body)
	}
	owner.do("DELETE", "/api/v1/groups/"+nodeID+"/reach", nil, map[string]string{"If-Match": apiv1.ETag(nr.Revision)}).
		expectErr(t, 400, apiv1.CodeInvalidArgument)
	owner.do("DELETE", "/api/v1/nodes/grp_0123456789abcdef/reach", nil, map[string]string{"If-Match": apiv1.ETag(1)}).
		expectErr(t, 400, apiv1.CodeInvalidArgument)
	if r := owner.do("GET", "/api/v1/nodes/"+nodeID+"/reach", nil, nil); json.Unmarshal([]byte(r.body), &rs) != nil || rs.Record.Revision != nr.Revision {
		t.Fatalf("node record after a group-path delete: %d %s", r.status, r.body)
	}
	fmt.Fprintf(testWriter{t}, "reach status after restarts: %+v\n", rs.ControllerDials)
	// Reset then set again (review fix): reset tombstones the record, and
	// the next PUT (no If-Match, as for a new record) must revive it with
	// the next revision instead of failing as a conflict forever.
	if r := owner.do("DELETE", "/api/v1/nodes/"+nodeID+"/reach", nil, map[string]string{"If-Match": apiv1.ETag(nr.Revision)}); r.status/100 != 2 {
		t.Fatalf("reset reach: %d %s", r.status, r.body)
	}
	rs.Record = apiv1.NodeReach{}
	if r := owner.do("GET", "/api/v1/nodes/"+nodeID+"/reach", nil, nil); json.Unmarshal([]byte(r.body), &rs) != nil ||
		rs.Record.Revision != 0 || rs.Record.Mode != "" || len(rs.Record.Addresses) != 0 {
		t.Fatalf("record after reset: %d %s", r.status, r.body)
	}
	r = owner.do("PUT", "/api/v1/nodes/"+nodeID+"/reach", apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest, Mode: apiv1.ReachControllerDials,
		Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleControl, LAN: listen}}}, nil)
	var again apiv1.NodeReach
	if r.status != 200 || json.Unmarshal([]byte(r.body), &again) != nil || again.Revision != nr.Revision+2 {
		t.Fatalf("put reach after reset: %d %s", r.status, r.body)
	}
	if r := owner.do("GET", "/api/v1/nodes/"+nodeID+"/reach", nil, nil); json.Unmarshal([]byte(r.body), &rs) != nil ||
		rs.Record.Revision != again.Revision || rs.Record.Mode != apiv1.ReachControllerDials {
		t.Fatalf("record after re-set: %d %s", r.status, r.body)
	}
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) { w.t.Log(string(b)); return len(b), nil }

func reachLog(t *testing.T, name string) *slog.Logger {
	return slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug})).With("c", name)
}
