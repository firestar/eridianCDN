package control

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/enroll"
	"eridian/internal/store"
)

// clock is real time plus an adjustable offset.
type clock struct {
	mu  sync.Mutex
	off time.Duration
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.off)
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.off += d
	c.mu.Unlock()
}

type fixture struct {
	t     *testing.T
	ctx   context.Context
	dir   string
	clock *clock
	st    *store.Store
	en    *enroll.Service
	svc   *Service
	stop  func()
	addr  string
	url   string
	owner apiv1.Actor
	// tune adjusts the Options of the next startController.
	tune func(*Options)
}

func testOptions(c *clock) Options {
	return Options{Now: c.Now, Heartbeat: 20 * time.Second, StaleAfter: 45 * time.Second, OfflineAfter: 5 * time.Minute,
		Tick: 20 * time.Millisecond, FlushEvery: 50 * time.Millisecond}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: context.Background(), dir: t.TempDir(), clock: &clock{}}
	st, err := store.Open(f.ctx, filepath.Join(f.dir, store.FileName), store.Options{Now: f.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st
	f.en = enroll.New(auth.Static(st), enroll.Options{Now: f.clock.Now, CADir: filepath.Join(f.dir, "ca")})
	if err := f.en.Start(); err != nil {
		t.Fatal(err)
	}
	f.owner = apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}
	f.startController("127.0.0.1:0")
	t.Cleanup(func() { f.stop() })
	return f
}

// startController runs a control Service and the node listener on addr.
func (f *fixture) startController(addr string) {
	f.t.Helper()
	opts := testOptions(f.clock)
	if f.tune != nil {
		f.tune(&opts)
	}
	f.svc = New(auth.Static(f.st), opts)
	if err := f.svc.Start(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	mux := http.NewServeMux()
	f.en.NodeRoutes(mux)
	f.svc.NodeRoutes(mux, f.en, enroll.NodeFrom)
	var (
		ln  net.Listener
		err error
	)
	for i := 0; i < 100; i++ { // the previous listener's port may linger briefly
		if ln, err = net.Listen("tcp", addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	srv.RegisterOnShutdown(f.svc.BeginShutdown)
	go srv.Serve(tlsListener(ln, f.en))
	rctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	svc := f.svc
	go func() { svc.Run(rctx); close(done) }()
	f.addr = ln.Addr().String()
	f.url = "https://" + f.addr
	f.stop = func() {
		srv.Close()
		cancel()
		<-done
	}
}

func (f *fixture) node(name string) (*enroll.Client, apiv1.NodeIdentity) {
	f.t.Helper()
	inv, err := f.en.CreateInvitation(f.ctx, f.owner, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: "t", ExpiresIn: 3600})
	if err != nil {
		f.t.Fatal(err)
	}
	c := enroll.NewClient(filepath.Join(f.dir, "nodes", name, "identity"), f.url, nil)
	c.Now = f.clock.Now
	e, err := c.Enroll(f.ctx, inv.Token, enroll.EnrollInfo{Hostname: name, Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, Version: "0.0.0-test"})
	if err != nil {
		f.t.Fatal(err)
	}
	n, err := f.en.GetNode(f.ctx, e.NodeID)
	if err != nil {
		f.t.Fatal(err)
	}
	if n, err = f.en.Approve(f.ctx, f.owner, n.ID, n.Revision, n.Fingerprint); err != nil {
		f.t.Fatal(err)
	}
	if _, err := c.Refresh(f.ctx); err != nil || c.Certificate() == nil {
		f.t.Fatalf("certificate: %v", err)
	}
	return c, n
}

func (f *fixture) agent(c *enroll.Client, name string) *Agent {
	a := NewAgent(c, filepath.Join(f.dir, "nodes", name, Dir), "0.0.0-test", []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, nil)
	a.MaxBackoff, a.IdlePoll, a.DrainGrace = 200*time.Millisecond, 20*time.Millisecond, 100*time.Millisecond
	return a
}

func run(t *testing.T, a *Agent) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func (f *fixture) current(id string) apiv1.NodeIdentity {
	f.t.Helper()
	n, err := f.en.GetNode(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) health(id string) apiv1.NodeHealth {
	f.t.Helper()
	h, err := f.svc.Health(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := h.Validate(); err != nil {
		f.t.Fatalf("health doc invalid: %v", err)
	}
	return h
}

func (f *fixture) events(typ string) []apiv1.Event {
	f.t.Helper()
	evs, err := f.st.Events(f.ctx, store.EventQuery{Type: typ, Limit: 1000})
	if err != nil {
		f.t.Fatal(err)
	}
	return evs
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func wantCode(t *testing.T, err error, code apiv1.Code) {
	t.Helper()
	if apiv1.CodeOf(err) != code {
		t.Fatalf("got %v, want %s", err, code)
	}
}

func snapshotWhere(a *Agent, cond func(apiv1.ClusterSnapshot) bool) func() bool {
	return func() bool {
		s, ok := a.Snapshot()
		return ok && cond(s)
	}
}

// TestSnapshotsAckAndOperatorChanges: the agent receives its first
// snapshot, acknowledges it, and gets every operator change (site/group
// membership, maintenance, release, drain) pushed through the held poll
// well before the 20s heartbeat would have carried it.
func TestSnapshotsAckAndOperatorChanges(t *testing.T) {
	f := newFixture(t)
	c, n := f.node("sfo-edge-01")
	a := f.agent(c, "sfo-edge-01")
	var inFlight atomic.Int64
	inFlight.Store(3)
	a.InFlight = inFlight.Load
	a.AddProbe(func(context.Context) apiv1.HealthCheck {
		return apiv1.HealthCheck{Name: "disk", Status: apiv1.StatusOK}
	})
	run(t, a)

	waitFor(t, "first snapshot", snapshotWhere(a, func(s apiv1.ClusterSnapshot) bool { return s.Revision >= 1 }))
	waitFor(t, "acknowledgment", func() bool { h := f.health(n.ID); return h.InSync && h.Connectivity == apiv1.ConnOnline })
	h := f.health(n.ID)
	if h.Status != apiv1.StatusOK || len(h.Checks) != 1 || h.Eligible || h.Delivery != apiv1.DeliveryHeld || h.Version != "0.0.0-test" {
		t.Fatalf("health after first contact: %+v", h)
	}
	if len(f.events("node.online")) != 1 {
		t.Fatal("node.online not recorded")
	}
	if st := a.Status(); !st.Connected || st.ControllerBoot != f.svc.Boot() {
		t.Fatalf("agent status %+v", st)
	}
	rev0 := h.DesiredRevision

	// Site and group membership.
	site, err := f.svc.CreateSite(f.ctx, f.owner, apiv1.SiteRequest{Name: "San Francisco"})
	if err != nil {
		t.Fatal(err)
	}
	grp, err := f.svc.CreateGroup(f.ctx, f.owner, apiv1.GroupRequest{Name: "edge-west"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.SetAssignment(f.ctx, f.owner, n.ID, f.current(n.ID).Revision,
		apiv1.NodeAssignment{SiteID: apiv1.NewID(apiv1.PrefixSite)})
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	_, err = f.svc.SetAssignment(f.ctx, f.owner, n.ID, 99, apiv1.NodeAssignment{SiteID: site.ID})
	wantCode(t, err, apiv1.CodeRevisionMismatch)
	start := time.Now()
	if _, err := f.svc.SetAssignment(f.ctx, f.owner, n.ID, f.current(n.ID).Revision,
		apiv1.NodeAssignment{SiteID: site.ID, GroupIDs: []string{grp.ID}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "assignment pushed", snapshotWhere(a, func(s apiv1.ClusterSnapshot) bool {
		return s.Site != nil && s.Site.Name == "San Francisco" && len(s.Groups) == 1 && s.Groups[0].ID == grp.ID
	}))
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("change took %v; the held poll should wake at once", d)
	}
	// Renaming the group reaches the node too.
	if _, err := f.svc.UpdateGroup(f.ctx, f.owner, grp.ID, grp.Revision, apiv1.GroupRequest{Name: "edge-west-2"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "group rename", snapshotWhere(a, func(s apiv1.ClusterSnapshot) bool { return len(s.Groups) == 1 && s.Groups[0].Name == "edge-west-2" }))
	wantCode(t, f.svc.DeleteSite(f.ctx, f.owner, site.ID, site.Revision), apiv1.CodeFailedPrecondition)

	// Maintenance; an unchanged request creates no revision.
	before := f.current(n.ID).Revision
	if _, err := f.svc.SetMaintenance(f.ctx, f.owner, n.ID, before, apiv1.NodeMaintenance{Maintenance: true, Reason: "disk swap"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "maintenance pushed", snapshotWhere(a, func(s apiv1.ClusterSnapshot) bool { return s.Node.Maintenance }))
	m, err := f.svc.SetMaintenance(f.ctx, f.owner, n.ID, before+1, apiv1.NodeMaintenance{Maintenance: true})
	if err != nil || m.Revision != before+1 {
		t.Fatalf("no-op maintenance: rev %d err %v", m.Revision, err)
	}

	// Drain needs an active node.
	_, err = f.svc.SetDelivery(f.ctx, f.owner, n.ID, m.Revision, apiv1.NodeDelivery{Delivery: apiv1.DeliveryDraining})
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	if m, err = f.svc.SetDelivery(f.ctx, f.owner, n.ID, m.Revision, apiv1.NodeDelivery{Delivery: apiv1.DeliveryActive}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "release pushed", snapshotWhere(a, func(s apiv1.ClusterSnapshot) bool { return s.Node.Delivery == apiv1.DeliveryActive }))
	if f.health(n.ID).Eligible {
		t.Fatal("node in maintenance reported eligible")
	}
	if m, err = f.svc.SetMaintenance(f.ctx, f.owner, n.ID, m.Revision, apiv1.NodeMaintenance{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "eligible", func() bool { h := f.health(n.ID); return h.InSync && h.Eligible })

	if m, err = f.svc.SetDelivery(f.ctx, f.owner, n.ID, m.Revision, apiv1.NodeDelivery{Delivery: apiv1.DeliveryDraining, Reason: "kernel update"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "drain pushed", func() bool { h := f.health(n.ID); return h.InSync && h.Delivery == apiv1.DeliveryDraining })
	if h := f.health(n.ID); h.Drained || h.Eligible || h.InFlight != 3 {
		t.Fatalf("draining with in-flight requests: %+v", h)
	}
	inFlight.Store(0)
	a.Nudge()
	waitFor(t, "drained", func() bool { return f.health(n.ID).Drained })
	// The event is persisted right after the in-memory state flips.
	waitFor(t, "node.drained event", func() bool { return len(f.events("node.drained")) >= 1 })
	if len(f.events("node.drained")) != 1 {
		t.Fatal("node.drained recorded more than once")
	}
	if got := f.health(n.ID).DesiredRevision; got <= rev0 {
		t.Fatalf("revision did not advance: %d", got)
	}
	for _, typ := range []string{"node.assignment_changed", "node.maintenance_changed", "node.delivery_changed", "site.created", "group.updated"} {
		if len(f.events(typ)) == 0 {
			t.Errorf("audit log missing %s", typ)
		}
	}

	// Listing filters by connectivity.
	list, _, err := f.svc.ListHealth(f.ctx, "", 0, apiv1.ConnOnline)
	if err != nil || len(list) != 1 || list[0].NodeID != n.ID {
		t.Fatalf("list online: %v %+v", err, list)
	}
	if list, _, _ = f.svc.ListHealth(f.ctx, "", 0, apiv1.ConnOffline); len(list) != 0 {
		t.Fatalf("list offline: %+v", list)
	}
}

func heartbeat(n apiv1.NodeIdentity, boot string, seq, applied uint64) apiv1.Heartbeat {
	now := time.Now().UTC()
	return apiv1.Heartbeat{Schema: apiv1.SchemaHeartbeat, NodeID: n.ID, BootID: boot, Seq: seq, StartedAt: now, SentAt: now,
		Version: "0.0.0-test", Roles: []apiv1.Role{apiv1.RoleAgent}, AppliedRevision: applied, Status: apiv1.StatusOK}
}

// TestLivenessTransitions: missed heartbeats mark a node stale, then
// offline; the next heartbeat brings it back online. Agent restarts,
// status changes and spoofed node IDs are handled.
func TestLivenessTransitions(t *testing.T) {
	f := newFixture(t)
	_, n := f.node("nyc-agent-01")
	resp, err := f.svc.Exchange(f.ctx, n, heartbeat(n, "boot-aaaaaaaa", 1, 0))
	if err != nil || resp.Snapshot == nil || resp.Snapshot.Node.ID != n.ID || resp.Revision != resp.Snapshot.Revision {
		t.Fatalf("first exchange: %v %+v", err, resp)
	}
	if err := resp.Validate(); err != nil {
		t.Fatal(err)
	}
	// Acknowledged: no snapshot in the answer.
	hb := heartbeat(n, "boot-aaaaaaaa", 2, resp.Revision)
	if resp, err = f.svc.Exchange(f.ctx, n, hb); err != nil || resp.Snapshot != nil {
		t.Fatalf("acked exchange: %v %+v", err, resp)
	}
	if h := f.health(n.ID); h.Connectivity != apiv1.ConnOnline || !h.InSync {
		t.Fatalf("health %+v", h)
	}

	f.clock.Advance(46 * time.Second)
	if err := f.svc.CheckLiveness(f.ctx); err != nil {
		t.Fatal(err)
	}
	if h := f.health(n.ID); h.Connectivity != apiv1.ConnStale || h.Eligible {
		t.Fatalf("after 46s: %+v", h)
	}
	f.clock.Advance(5 * time.Minute)
	if err := f.svc.CheckLiveness(f.ctx); err != nil {
		t.Fatal(err)
	}
	if h := f.health(n.ID); h.Connectivity != apiv1.ConnOffline {
		t.Fatalf("after 5m: %+v", h)
	}
	if len(f.events("node.stale")) != 1 || len(f.events("node.offline")) != 1 {
		t.Fatal("stale/offline transitions not recorded once each")
	}
	_ = f.svc.CheckLiveness(f.ctx)
	if len(f.events("node.offline")) != 1 {
		t.Fatal("offline recorded twice")
	}

	// The agent restarted and reports a degraded check.
	hb = heartbeat(n, "boot-bbbbbbbb", 1, resp.Revision)
	hb.Status, hb.Checks = apiv1.StatusDegraded, []apiv1.HealthCheck{{Name: "disk", Status: apiv1.StatusDegraded, Message: "92% full"}}
	if _, err := f.svc.Exchange(f.ctx, n, hb); err != nil {
		t.Fatal(err)
	}
	if h := f.health(n.ID); h.Connectivity != apiv1.ConnOnline || h.Status != apiv1.StatusDegraded || h.BootID != "boot-bbbbbbbb" {
		t.Fatalf("after reconnect: %+v", h)
	}
	if len(f.events("node.online")) != 2 || len(f.events("node.agent_restarted")) != 1 || len(f.events("node.status_changed")) != 1 {
		t.Fatal("reconnect, restart or status change not recorded")
	}

	// A node can only speak for itself.
	other := hb
	other.NodeID = apiv1.NewID(apiv1.PrefixNode)
	_, err = f.svc.Exchange(f.ctx, n, other)
	wantCode(t, err, apiv1.CodePermissionDenied)

	// Heartbeat details are flushed in batches and survive a restart.
	waitFor(t, "flush", func() bool {
		var v string
		_ = f.st.View(f.ctx, func(r *store.ReadTx) error {
			return r.QueryRow(`SELECT status FROM control_nodes WHERE node_id = ?`, n.ID).Scan(&v)
		})
		return v == string(apiv1.StatusDegraded)
	})
}

// TestControllerRestartAndPartition: while the controller is down the
// agent keeps (and persists) its last snapshot and retries; a restarted
// controller keeps the same revision, the agent resumes without a
// redundant snapshot, and later changes still arrive.
func TestControllerRestartAndPartition(t *testing.T) {
	f := newFixture(t)
	c, n := f.node("lon-edge-01")
	a := f.agent(c, "lon-edge-01")
	aclock := &clock{}
	a.Now = aclock.Now
	run(t, a)
	waitFor(t, "acknowledged", func() bool { return f.health(n.ID).InSync })
	rev := f.health(n.ID).DesiredRevision
	oldBoot := f.svc.Boot()

	// Partition / controller down.
	f.stop()
	aclock.Advance(time.Minute)
	if st := a.Status(); st.Connected {
		t.Fatal("agent still connected after stale_after without contact")
	}
	if s, ok := a.Snapshot(); !ok || s.Revision != rev {
		t.Fatalf("agent lost its last known state: %v %d", ok, s.Revision)
	}
	// A restarted agent process reads the persisted snapshot.
	again := f.agent(c, "lon-edge-01")
	if s, ok := again.Snapshot(); !ok || s.Revision != rev || s.Node.ID != n.ID {
		t.Fatal("snapshot not persisted")
	}

	// The controller restarts on the same address.
	aclock.Advance(-time.Minute)
	f.startController(f.addr)
	if f.svc.Boot() == oldBoot {
		t.Fatal("boot ID reused")
	}
	if got := f.health(n.ID); got.DesiredRevision != rev || got.Connectivity != apiv1.ConnOnline || got.LastHeartbeatAt == nil {
		t.Fatalf("state not restored: %+v", got)
	}
	// Restart grace: not flagged stale right after the restart.
	if err := f.svc.CheckLiveness(f.ctx); err != nil || f.health(n.ID).Connectivity != apiv1.ConnOnline {
		t.Fatalf("flagged during restart grace: %v", err)
	}
	waitFor(t, "agent resumed", func() bool { st := a.Status(); return st.Connected && st.ControllerBoot == f.svc.Boot() })
	if got := f.health(n.ID); got.DesiredRevision != rev || !got.InSync {
		t.Fatalf("after resume: %+v", got)
	}
	if s, _ := a.Snapshot(); s.Revision != rev {
		t.Fatalf("redundant snapshot: %d -> %d", rev, s.Revision)
	}
	if _, err := f.svc.SetMaintenance(f.ctx, f.owner, n.ID, f.current(n.ID).Revision, apiv1.NodeMaintenance{Maintenance: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "change after restart", snapshotWhere(a, func(s apiv1.ClusterSnapshot) bool { return s.Revision == rev+1 && s.Node.Maintenance }))
}

// TestRevocationReachesAgent: revoking a node wakes its held poll with a
// revoked snapshot; the agent drops its certificate and stops.
func TestRevocationReachesAgent(t *testing.T) {
	f := newFixture(t)
	c, n := f.node("ams-edge-01")
	a := f.agent(c, "ams-edge-01")
	run(t, a)
	waitFor(t, "acknowledged", func() bool { return f.health(n.ID).InSync })
	if _, err := f.en.Revoke(f.ctx, f.owner, n.ID, f.current(n.ID).Revision); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "revoked snapshot", snapshotWhere(a, func(s apiv1.ClusterSnapshot) bool { return s.Node.Membership == apiv1.MembershipRevoked }))
	waitFor(t, "certificate dropped", func() bool { return c.Certificate() == nil })
	// The node listener now refuses the node.
	_, err := a.Exchange(f.ctx, 0)
	if code := apiv1.CodeOf(err); code != apiv1.CodePermissionDenied && code != apiv1.CodeUnauthenticated {
		t.Fatalf("revoked node exchanged: %v", err)
	}
}

// TestShutdownReleasesPolls: a held poll answers at once when shutdown
// begins.
func TestShutdownReleasesPolls(t *testing.T) {
	f := newFixture(t)
	_, n := f.node("fra-edge-01")
	if err := f.svc.Reconcile(f.ctx); err != nil { // publish the approval first
		t.Fatal(err)
	}
	resp, err := f.svc.Exchange(f.ctx, n, heartbeat(n, "boot-cccccccc", 1, 0))
	if err != nil {
		t.Fatal(err)
	}
	hb := heartbeat(n, "boot-cccccccc", 2, resp.Revision)
	hb.ControllerBoot, hb.WaitSeconds = f.svc.Boot(), 20
	done := make(chan error, 1)
	start := time.Now()
	go func() { _, err := f.svc.Exchange(f.ctx, n, hb); done <- err }()
	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("poll not held: %v", err)
	default:
	}
	f.svc.BeginShutdown()
	if err := <-done; err != nil || time.Since(start) > 5*time.Second {
		t.Fatalf("poll not released: %v after %v", err, time.Since(start))
	}
}

// TestRejectedSnapshotAndBadRequests: a snapshot the agent cannot apply is
// reported back and audited; malformed heartbeats are refused.
func TestRejectedSnapshotAndBadRequests(t *testing.T) {
	f := newFixture(t)
	c, n := f.node("syd-edge-01")
	a := f.agent(c, "syd-edge-01")
	bad := apiv1.ControlResponse{Schema: apiv1.SchemaControl, NodeID: n.ID, ControllerBoot: f.svc.Boot(), Revision: 7,
		HeartbeatSeconds: 1, StaleAfterSeconds: 5,
		Snapshot: &apiv1.ClusterSnapshot{Schema: apiv1.SchemaClusterSnapshot, NodeID: n.ID, Revision: 7}}
	if applied, err := a.handle(f.ctx, bad); applied || err != nil {
		t.Fatalf("invalid snapshot applied: %v %v", applied, err)
	}
	if _, err := a.Exchange(f.ctx, 0); err != nil {
		t.Fatal(err)
	}
	if h := f.health(n.ID); h.ApplyError == "" || len(f.events("node.snapshot_rejected")) != 1 {
		t.Fatalf("rejection not reported: %+v", h)
	}
	// The real snapshot from that exchange was applied and clears the error.
	if s, ok := a.Snapshot(); !ok || s.Node.ID != n.ID {
		t.Fatal("valid snapshot not applied")
	}
	if b, err := os.ReadFile(filepath.Join(a.Dir, snapshotFile)); err != nil || !strings.Contains(string(b), n.ID) {
		t.Fatalf("snapshot file: %v", err)
	}

	tr := &http.Transport{TLSClientConfig: c.TLSConfig()}
	defer tr.CloseIdleConnections()
	post := func(body string) int {
		req, _ := http.NewRequest(http.MethodPost, f.url+"/node/v1/control", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		res, err := (&http.Client{Transport: tr}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := post(`{"schema":"eridian.heartbeat/v1","node_id":"` + n.ID + `"}`); code != http.StatusBadRequest {
		t.Fatalf("incomplete heartbeat: %d", code)
	}
	hb, _ := json.Marshal(heartbeat(n, "boot-dddddddd", 1, 0))
	if code := post(string(hb)); code != http.StatusOK {
		t.Fatalf("valid heartbeat over HTTP: %d", code)
	}
	// Without a node certificate the control route is closed.
	anon := &http.Transport{TLSClientConfig: tlsAnonymous()}
	defer anon.CloseIdleConnections()
	req, _ := http.NewRequest(http.MethodPost, f.url+"/node/v1/control", bytes.NewReader(hb))
	req.Header.Set("Content-Type", "application/json")
	if res, err := (&http.Client{Transport: anon}).Do(req); err == nil {
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			t.Fatal("anonymous control request accepted")
		}
	}
}
