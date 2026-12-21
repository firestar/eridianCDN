package controller

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// countingForward accepts TCP connections, counts them and forwards
// each to target: a node dialing through it reaches the real controller
// node listener, and the count shows whether it ever tried.
type countingForward struct {
	ln       net.Listener
	accepted atomic.Int64
}

func startCountingForward(t *testing.T, target string) *countingForward {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &countingForward{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.accepted.Add(1)
			go func() {
				d, err := net.Dial("tcp", target)
				if err != nil {
					c.Close()
					return
				}
				go func() { _, _ = io.Copy(d, c); d.Close() }()
				_, _ = io.Copy(c, d)
				c.Close()
			}()
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return f
}

// TestHybridNodeNeverDialsPrivateController (card PD1 gaps 1 and 3): the
// controller runs a node listener too, and the node is a hybrid node
// (control listener and a controller_url naming that listener, so a dial
// would succeed). Enrolled by the controller dialing it, the node never
// connects to the controller's listener: not while unenrolled, not while
// pending, not after approval (controller_dials), not after a restart
// that lost its persisted snapshot (snapshot-free rule:
// State.ControllerDialed). Only once the operator sets node_dials does it
// dial the listener and hold its control stream there.
func TestHybridNodeNeverDialsPrivateController(t *testing.T) {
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

	// The controller's node listener, reachable from the node only through
	// the counting forwarder.
	nodes := &httpapi.Server{Label: "controller.nodes", Addr: "127.0.0.1:0", TLSConfig: en.ServerTLSConfig(),
		Handler: NodeHandler(httpapi.NewHealth(apiv1.RoleController), en, ControlRoutes(rc.ctl, en)), OnShutdown: rc.ctl.BeginShutdown}
	nctx, nstop := context.WithCancel(ctx)
	ndone := make(chan error, 1)
	go func() { ndone <- nodes.Run(nctx) }()
	defer func() { nstop(); <-ndone }()
	var addr net.Addr
	for addr == nil {
		time.Sleep(time.Millisecond)
		addr = nodes.BoundAddr()
	}
	fwd := startCountingForward(t, addr.String())
	ctlURL := "https://" + fwd.ln.Addr().String()
	noDial := func(when string) {
		t.Helper()
		if n := fwd.accepted.Load(); n != 0 {
			t.Fatalf("%s: node dialed the controller's node listener %d times", when, n)
		}
	}

	anon := &apiCall{t: t, base: rc.api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: rc.api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}

	listen := freeTCP(t)
	ndir := filepath.Join(dir, "node")
	node := startReachNodeURL(t, ndir, listen, pin, ctlURL)
	defer func() { node.close() }()
	time.Sleep(300 * time.Millisecond)
	noDial("unenrolled")

	// Enrollment over the controller's connection; then pending.
	r = owner.do("POST", "/api/v1/reach/enrollments", apiv1.ReachEnroll{Schema: apiv1.SchemaReachEnroll, Address: listen, Name: "edge-hybrid"}, nil)
	var re apiv1.ReachEnrollment
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaReachEnrollment, &re) != nil {
		t.Fatalf("start enrollment: %d %s", r.status, r.body)
	}
	until(t, "enrolled over the controller's connection", 15*time.Second, func() bool {
		r := owner.do("GET", "/api/v1/reach/enrollments/"+re.ID, nil, nil)
		return r.status == 200 && json.Unmarshal([]byte(r.body), &re) == nil && re.State == apiv1.ReachEnrollEnrolled
	})
	nodeID := re.NodeID
	var ns enroll.State
	until(t, "node stored its enrollment", 10*time.Second, func() bool {
		var ok bool
		ns, ok = node.c.State()
		return ok
	})
	if ns.NodeID != nodeID || !ns.ControllerDialed || ns.Membership != apiv1.MembershipPending {
		t.Fatalf("node state %+v", ns)
	}
	taken := node.pool.Taken()
	// Pending: status polls every 100ms, all over controller-opened
	// connections.
	time.Sleep(1500 * time.Millisecond)
	noDial("pending")
	if node.pool.Taken() == taken && !node.pool.Ready() {
		t.Fatal("pending node neither polled over the controller's connections nor holds one")
	}

	// Approval: controller_dials.
	ni, _ := en.GetNode(ctx, nodeID)
	if r := owner.do("POST", "/api/v1/nodes/"+nodeID+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: ni.Fingerprint},
		map[string]string{"If-Match": apiv1.ETag(ni.Revision)}); r.status != 200 {
		t.Fatalf("approve: %d %s", r.status, r.body)
	}
	until(t, "control stream online", 15*time.Second, func() bool { return slices.Contains(rc.ctl.OnlineNodes(), nodeID) })
	until(t, "snapshot says controller_dials", 10*time.Second, func() bool {
		s, ok := node.ag.Snapshot()
		return ok && s.Reach != nil && s.Reach.Mode == apiv1.ReachControllerDials && node.pool.Only()
	})
	noDial("approved")
	if slices.Contains(rc.ctl.NodeListenerOnline(), nodeID) {
		t.Fatal("controller-dialed node counted on the node listener")
	}

	// Restart without the persisted snapshot: before its first snapshot
	// the node still keeps to controller-opened connections.
	node.close()
	if err := os.RemoveAll(filepath.Join(ndir, control.Dir)); err != nil {
		t.Fatal(err)
	}
	startedAt := time.Now()
	node = startReachNodeURL(t, ndir, listen, pin, ctlURL)
	if node.pool.Only() || node.pool.NodeDials() {
		t.Fatal("mode decided without a snapshot")
	}
	until(t, "control stream back after the node restart", 20*time.Second, func() bool {
		h, err := rc.ctl.Health(ctx, nodeID)
		return err == nil && h.Connectivity == apiv1.ConnOnline && h.AgentStartedAt != nil && h.AgentStartedAt.After(startedAt.Add(-time.Second))
	})
	noDial("restart before the first snapshot")

	// The operator switches the node to node_dials: now it dials.
	var rs apiv1.ReachStatus
	if r := owner.do("GET", "/api/v1/nodes/"+nodeID+"/reach", nil, nil); r.status != 200 || json.Unmarshal([]byte(r.body), &rs) != nil {
		t.Fatalf("reach: %d %s", r.status, r.body)
	}
	if r := owner.do("PUT", "/api/v1/nodes/"+nodeID+"/reach", apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest, Mode: apiv1.ReachNodeDials},
		map[string]string{"If-Match": apiv1.ETag(rs.Record.Revision)}); r.status != 200 {
		t.Fatalf("put reach: %d %s", r.status, r.body)
	}
	until(t, "node switched to node_dials", 10*time.Second, func() bool { return node.pool.NodeDials() })
	until(t, "node dials the controller's node listener", 20*time.Second, func() bool { return fwd.accepted.Load() > 0 })
	until(t, "control stream on the node listener", 20*time.Second, func() bool {
		return slices.Contains(rc.ctl.NodeListenerOnline(), nodeID)
	})
	// The handover ends: the controller stops dialing the node, which
	// stays online over the connection it opened.
	until(t, "controller stopped dialing after the handover", 15*time.Second, func() bool {
		_, dialing := rc.rd.Status(nodeID, "")
		return !dialing
	})
	until(t, "node heartbeats over its own connection", 15*time.Second, func() bool {
		o, _ := rc.ctl.ReachObserved(nodeID)
		return o.LastNodeDialed.After(o.LastControllerDialed) && slices.Contains(rc.ctl.OnlineNodes(), nodeID)
	})
}

// hybridRig is TestHybridNodeNeverDialsPrivateController's setup for the
// stranding tests: a controller with a node listener (behind a counting
// forwarder; its handler follows controller restarts) and a hybrid node
// enrolled over a controller-opened connection, left pending.
type hybridRig struct {
	t      *testing.T
	ctx    context.Context
	a      *auth.Service
	st     *store.Store
	en     *enroll.Service
	pin    string
	rc     *reachController
	fwd    *countingForward
	owner  *apiCall
	node   *reachNode
	ndir   string
	listen string
	ctlURL string
	nodeID string
	nodeH  atomic.Pointer[http.Handler]
}

func newHybridRig(t *testing.T) *hybridRig {
	t.Helper()
	h := &hybridRig{t: t, ctx: context.Background()}
	dir := t.TempDir()
	h.a, h.st = testAuth(t, dir)
	h.en = enroll.New(auth.Static(h.st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := h.en.Start(); err != nil {
		t.Fatal(err)
	}
	var err error
	if h.pin, err = h.en.CAPin(); err != nil {
		t.Fatal(err)
	}
	h.rc = startReachController(t, h.a, h.st, h.en)
	t.Cleanup(func() { h.rc.close() })
	h.setNodeHandler()
	nodes := &httpapi.Server{Label: "controller.nodes", Addr: "127.0.0.1:0", TLSConfig: h.en.ServerTLSConfig(),
		Handler:    http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*h.nodeH.Load()).ServeHTTP(w, r) }),
		OnShutdown: func() { h.rc.ctl.BeginShutdown() }}
	nctx, nstop := context.WithCancel(h.ctx)
	ndone := make(chan error, 1)
	go func() { ndone <- nodes.Run(nctx) }()
	t.Cleanup(func() { nstop(); <-ndone })
	var addr net.Addr
	for addr == nil {
		time.Sleep(time.Millisecond)
		addr = nodes.BoundAddr()
	}
	h.fwd = startCountingForward(t, addr.String())
	h.ctlURL = "https://" + h.fwd.ln.Addr().String()

	anon := &apiCall{t: t, base: h.rc.api.URL}
	token, err := h.a.EnsureBootstrapToken(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	h.owner = &apiCall{t: t, base: h.rc.api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}

	h.listen = freeTCP(t)
	h.ndir = filepath.Join(dir, "node")
	h.node = startReachNodeURL(t, h.ndir, h.listen, h.pin, h.ctlURL)
	t.Cleanup(func() { h.node.close() })

	r = h.owner.do("POST", "/api/v1/reach/enrollments", apiv1.ReachEnroll{Schema: apiv1.SchemaReachEnroll, Address: h.listen, Name: "edge-hybrid"}, nil)
	var re apiv1.ReachEnrollment
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaReachEnrollment, &re) != nil {
		t.Fatalf("start enrollment: %d %s", r.status, r.body)
	}
	until(t, "enrolled over the controller's connection", 15*time.Second, func() bool {
		r := h.owner.do("GET", "/api/v1/reach/enrollments/"+re.ID, nil, nil)
		return r.status == 200 && json.Unmarshal([]byte(r.body), &re) == nil && re.State == apiv1.ReachEnrollEnrolled
	})
	h.nodeID = re.NodeID
	until(t, "node stored its pending enrollment", 10*time.Second, func() bool {
		ns, ok := h.node.c.State()
		return ok && ns.NodeID == h.nodeID && ns.ControllerDialed && ns.Membership == apiv1.MembershipPending
	})
	return h
}

func (h *hybridRig) setNodeHandler() {
	var hd http.Handler = NodeHandler(httpapi.NewHealth(apiv1.RoleController), h.en, ControlRoutes(h.rc.ctl, h.en))
	h.nodeH.Store(&hd)
}

func (h *hybridRig) noDial(when string) {
	h.t.Helper()
	if n := h.fwd.accepted.Load(); n != 0 {
		h.t.Fatalf("%s: node dialed the controller's node listener %d times", when, n)
	}
}

// restartController stops the controller process and starts a new one
// over the same store: everything held in memory is gone.
func (h *hybridRig) restartController() {
	h.t.Helper()
	h.rc.close()
	h.rc = startReachController(h.t, h.a, h.st, h.en)
	h.setNodeHandler()
	h.owner.base = h.rc.api.URL
}

func (h *hybridRig) dialing() bool {
	_, ok := h.rc.rd.Status(h.nodeID, "")
	return ok
}

func (h *hybridRig) putNodeDials() {
	h.t.Helper()
	var rs apiv1.ReachStatus
	if r := h.owner.do("GET", "/api/v1/nodes/"+h.nodeID+"/reach", nil, nil); r.status != 200 || json.Unmarshal([]byte(r.body), &rs) != nil {
		h.t.Fatalf("reach: %d %s", r.status, r.body)
	}
	if r := h.owner.do("PUT", "/api/v1/nodes/"+h.nodeID+"/reach", apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest, Mode: apiv1.ReachNodeDials},
		map[string]string{"If-Match": apiv1.ETag(rs.Record.Revision)}); r.status != 200 {
		h.t.Fatalf("put reach: %d %s", r.status, r.body)
	}
}

func (h *hybridRig) approve() {
	h.t.Helper()
	ni, err := h.en.GetNode(h.ctx, h.nodeID)
	if err != nil {
		h.t.Fatal(err)
	}
	if r := h.owner.do("POST", "/api/v1/nodes/"+h.nodeID+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: ni.Fingerprint},
		map[string]string{"If-Match": apiv1.ETag(ni.Revision)}); r.status != 200 {
		h.t.Fatalf("approve: %d %s", r.status, r.body)
	}
}

// handedOver waits until the node dials the controller's node listener,
// holds its control stream there and the controller stops dialing it.
func (h *hybridRig) handedOver() {
	h.t.Helper()
	until(h.t, "node switched to node_dials", 20*time.Second, func() bool { return h.node.pool.NodeDials() })
	until(h.t, "node dials the controller's node listener", 20*time.Second, func() bool { return h.fwd.accepted.Load() > 0 })
	until(h.t, "control stream on the node listener", 20*time.Second, func() bool {
		return slices.Contains(h.rc.ctl.NodeListenerOnline(), h.nodeID)
	})
	until(h.t, "node heartbeats over its own connection", 15*time.Second, func() bool {
		o, _ := h.rc.ctl.ReachObserved(h.nodeID)
		return o.LastNodeDialed.After(o.LastControllerDialed) && slices.Contains(h.rc.ctl.OnlineNodes(), h.nodeID)
	})
	until(h.t, "controller stopped dialing after the handover", 15*time.Second, func() bool { return !h.dialing() })
	until(h.t, "dial mark dropped", 10*time.Second, func() bool {
		_, err := h.st.Get(h.ctx, apiv1.ResourceReachDialed, h.nodeID)
		return apiv1.CodeOf(err) == apiv1.CodeNotFound
	})
}

// TestHybridNodeSwitchedWhilePending (PD1 gap): the operator sets
// node_dials while the controller-dialed node is still pending. The node
// has no heartbeats (it only polls its status) and never dials before an
// approved snapshot, so the controller must keep dialing it, also across a
// controller restart, until approval tells it node_dials and it dials in.
func TestHybridNodeSwitchedWhilePending(t *testing.T) {
	h := newHybridRig(t)
	until(t, "dial mark recorded", 10*time.Second, func() bool {
		_, err := h.st.Get(h.ctx, apiv1.ResourceReachDialed, h.nodeID)
		return err == nil
	})
	h.putNodeDials()
	time.Sleep(time.Second)
	h.noDial("pending after node_dials")
	if !h.dialing() {
		t.Fatal("controller stopped dialing the pending node switched to node_dials")
	}
	taken := h.node.pool.Taken()

	// A controller restart loses every observation; the dial mark keeps
	// the pending node dialed.
	h.restartController()
	until(t, "controller dials the pending node again after its restart", 10*time.Second, h.dialing)
	until(t, "pending node polls over the new controller's connections", 10*time.Second, func() bool {
		return h.node.pool.Taken() > taken
	})
	h.noDial("pending after the controller restart")

	h.approve()
	h.handedOver()
}

// TestHybridHandoverSurvivesControllerRestart (PD1 gap): an approved
// controller_dials node is switched to node_dials while it cannot learn
// of it (stopped), and the controller restarts before it does. The
// restarted controller has no handover state in memory; the dial mark
// keeps it dialing the node, which then learns node_dials and dials in.
func TestHybridHandoverSurvivesControllerRestart(t *testing.T) {
	h := newHybridRig(t)
	h.approve()
	until(t, "snapshot says controller_dials", 15*time.Second, func() bool {
		s, ok := h.node.ag.Snapshot()
		return ok && s.Reach != nil && s.Reach.Mode == apiv1.ReachControllerDials && h.node.pool.Only()
	})
	until(t, "control stream online", 15*time.Second, func() bool { return slices.Contains(h.rc.ctl.OnlineNodes(), h.nodeID) })
	h.noDial("approved")

	h.node.close()
	h.putNodeDials()
	h.restartController()
	h.node = startReachNodeURL(t, h.ndir, h.listen, h.pin, h.ctlURL)
	if !h.node.pool.Only() {
		t.Fatal("restarted node does not keep to controller-opened connections from its persisted snapshot")
	}
	until(t, "restarted controller dials the node mid-handover", 10*time.Second, h.dialing)
	h.handedOver()
}
