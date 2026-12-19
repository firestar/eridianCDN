package telemetry

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// clock is a settable test clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }
func (c *clock) Set(t time.Time)     { c.mu.Lock(); c.t = t; c.mu.Unlock() }

var t0 = time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)

var (
	idMu    sync.Mutex
	idCache = map[string]string{}
)

// fixedID returns the same valid random ID for (prefix, n) in a run.
func fixedID(prefix string, n int) string {
	idMu.Lock()
	defer idMu.Unlock()
	k := fmt.Sprint(prefix, n)
	if id, ok := idCache[k]; ok {
		return id
	}
	id := apiv1.NewID(prefix)
	idCache[k] = id
	return id
}

func nodeID(n int) string { return fixedID(apiv1.PrefixNode, n) }

func siteID(n int) string { return fixedID(apiv1.PrefixSite, n) }

// agent simulates one node's cumulative counters.
type agent struct {
	id, site, boot string
	seq            uint64
	edge           apiv1.EdgeCounters
	repl           apiv1.ReplicationCounters
	links          map[string]*apiv1.LinkCounters
	skew           time.Duration
}

func newAgent(n, site int) *agent {
	return &agent{id: nodeID(n), site: siteID(site), boot: fmt.Sprintf("boot%04d", n), links: map[string]*apiv1.LinkCounters{}}
}

func (a *agent) serve(req, bytes, errs, latUs uint64) {
	a.edge.Requests += req
	a.edge.Bytes += bytes
	a.edge.Errors += errs
	a.edge.LatencyMicros += latUs
}

func (a *agent) pull(peer string, req, fails, bytes, latUs uint64) {
	l := a.links[peer]
	if l == nil {
		l = &apiv1.LinkCounters{PeerID: peer}
		a.links[peer] = l
	}
	l.Requests += req
	l.Failures += fails
	l.Answered += req - fails
	l.Bytes += bytes
	l.LatencyMicros += latUs
	if fails > 0 {
		l.LastError = "peer unreachable"
	}
}

func (a *agent) restart() {
	a.boot += "r"
	a.seq = 0
	a.edge, a.repl = apiv1.EdgeCounters{}, apiv1.ReplicationCounters{}
	a.links = map[string]*apiv1.LinkCounters{}
}

func (a *agent) heartbeat(now time.Time) apiv1.Heartbeat {
	a.seq++
	rep := &apiv1.TelemetryReport{Edge: &a.edge, Replication: &a.repl, Disk: &apiv1.DiskGauge{FreeBytes: 25, TotalBytes: 100}}
	for _, l := range a.links {
		rep.Links = append(rep.Links, *l)
	}
	cp := *rep
	e, r := a.edge, a.repl
	cp.Edge, cp.Replication = &e, &r
	return apiv1.Heartbeat{NodeID: a.id, BootID: a.boot, Seq: a.seq, SentAt: now.Add(a.skew), Telemetry: &cp}
}

func (a *agent) send(s *Service, c *clock) {
	s.Observe(a.id, a.site, a.heartbeat(c.Now()), c.Now())
}

func newTest(t *testing.T, opts Options) (*Service, *clock) {
	t.Helper()
	c := &clock{t: t0}
	opts.Now = c.Now
	return New(opts), c
}

// run starts s.Run until the test ends (before its temp dirs go).
func run(t *testing.T, s *Service) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	<-s.Ready()
}

func sumRequests(pts []apiv1.NodePoint) (n uint64, missing int) {
	for _, p := range pts {
		n += p.Requests
		if p.Missing {
			missing++
		}
	}
	return
}

// 24 hours of heartbeats every 30 s: the 24h range has one point per
// 5-minute bucket, history older than 24h is gone, and totals match.
func TestHistory24h(t *testing.T) {
	s, c := newTest(t, Options{})
	a := newAgent(1, 1)
	a.send(s, c) // baseline
	s.Drain()
	for c.Now().Before(t0.Add(25 * time.Hour)) {
		c.Add(30 * time.Second)
		a.serve(10, 1000, 1, 10*2000)
		a.send(s, c)
		s.Drain()
	}
	nt, err := s.Node(a.id, apiv1.Range24h)
	if err != nil {
		t.Fatal(err)
	}
	if want := int(24 * time.Hour / DefaultBucket); len(nt.Points) != want {
		t.Fatalf("points = %d, want %d", len(nt.Points), want)
	}
	if nt.Points[0].At.Before(c.Now().Add(-24 * time.Hour)) {
		t.Fatalf("oldest point %s older than 24h before %s", nt.Points[0].At, c.Now())
	}
	got, missing := sumRequests(nt.Points)
	if missing != 0 {
		t.Fatalf("%d missing points in continuous history", missing)
	}
	// Each full bucket holds 10 heartbeats x 10 requests; the current one
	// is partial.
	full := nt.Points[0]
	if full.Requests != 100 || full.Errors != 10 || full.LatencyMs != 2 || full.DiskUsedRatio != 0.75 {
		t.Fatalf("bucket = %+v", full)
	}
	if want := uint64(287*100) + nt.Points[287].Requests; got != want {
		t.Fatalf("24h requests = %d, want %d", got, want)
	}
	// Ring bounded: one slot per bucket plus the current one.
	if n := len(s.nodes[a.id].hist.slots); n != 289 {
		t.Fatalf("ring slots = %d", n)
	}
	ft, _ := s.Fleet(apiv1.Range1h)
	if len(ft.Points) != 12 || ft.Nodes != 1 || ft.Reporting != 1 || ft.Points[0].Nodes != 1 {
		t.Fatalf("fleet = %+v", ft)
	}
	if _, err := s.Node(a.id, "2d"); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad range: %v", err)
	}
}

// A -> B and B -> A are separate links, each reported by its receiver.
func TestDirectionalLinks(t *testing.T) {
	s, c := newTest(t, Options{})
	a, b := newAgent(1, 1), newAgent(2, 2)
	a.send(s, c)
	b.send(s, c)
	s.Drain()
	for range 10 {
		c.Add(30 * time.Second)
		// B pulls from A fine; A pulling from B mostly fails.
		b.pull(a.id, 20, 0, 1<<20, 20*3000)
		a.pull(b.id, 10, 8, 0, 2*1000)
		a.send(s, c)
		b.send(s, c)
		s.Drain()
	}
	page, err := s.Links(LinkQuery{}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("links = %+v", page.Items)
	}
	byKey := map[linkKey]apiv1.LinkHealth{}
	for _, h := range page.Items {
		byKey[linkKey{h.FromNodeID, h.ToNodeID}] = h
	}
	ab, ba := byKey[linkKey{a.id, b.id}], byKey[linkKey{b.id, a.id}]
	if ab.State != apiv1.LinkHealthy || ab.Requests != 200 || ab.Bytes != 10<<20 || ab.LatencyMs != 3 || ab.FromSiteID != a.site || ab.ToSiteID != b.site {
		t.Fatalf("A->B = %+v", ab)
	}
	if ba.State != apiv1.LinkFailing || ba.Failures != 80 || ba.LastError != "peer unreachable" {
		t.Fatalf("B->A = %+v", ba)
	}
	if page.Counts.Healthy != 1 || page.Counts.Failing != 1 {
		t.Fatalf("counts = %+v", page.Counts)
	}
	// Site links aggregate in the same direction.
	sites, _ := s.SiteLinks(LinkQuery{}, "", 0)
	if len(sites.Items) != 2 {
		t.Fatalf("site links = %+v", sites.Items)
	}
	for _, h := range sites.Items {
		if h.FromSiteID == a.site && h.State != apiv1.LinkHealthy || h.FromSiteID == b.site && h.State != apiv1.LinkFailing {
			t.Fatalf("site link %+v", h)
		}
	}
	// Filters and paging.
	if p, _ := s.Links(LinkQuery{State: apiv1.LinkFailing}, "", 0); len(p.Items) != 1 || p.Items[0].ToNodeID != a.id {
		t.Fatalf("state filter = %+v", p.Items)
	}
	p1, _ := s.Links(LinkQuery{Node: a.id}, "", 1)
	if len(p1.Items) != 1 || p1.NextCursor == "" || p1.Counts.Healthy+p1.Counts.Failing != 2 {
		t.Fatalf("page 1 = %+v", p1)
	}
	p2, _ := s.Links(LinkQuery{Node: a.id}, p1.NextCursor, 1)
	if len(p2.Items) != 1 || p2.NextCursor != "" || p2.Items[0] == p1.Items[0] {
		t.Fatalf("page 2 = %+v", p2)
	}
	// Directional site filters (card 36): from_site matches the sender
	// only, to_site the receiver only.
	if p, _ := s.Links(LinkQuery{FromSite: a.site}, "", 0); len(p.Items) != 1 || p.Items[0].ToNodeID != b.id {
		t.Fatalf("from_site = %+v", p.Items)
	}
	if p, _ := s.Links(LinkQuery{FromSite: a.site, ToSite: a.site}, "", 0); len(p.Items) != 0 {
		t.Fatalf("from_site+to_site = %+v", p.Items)
	}
	if p, _ := s.SiteLinks(LinkQuery{ToSite: a.site}, "", 0); len(p.Items) != 1 || p.Items[0].State != apiv1.LinkFailing {
		t.Fatalf("site to_site = %+v", p.Items)
	}
	if _, err := s.Links(LinkQuery{FromSite: "site_bad"}, "", 0); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad from_site: %v", err)
	}
	// Fleet site summaries: one per site, reporting, with disk gauges.
	ft, _ := s.Fleet(apiv1.Range1h)
	if len(ft.Sites) != 2 || ft.Sites[0].Nodes != 1 || ft.Sites[0].Reporting != 1 || ft.Sites[0].DiskUsedRatio != 0.75 || ft.Sites[0].LastSampleAt == nil {
		t.Fatalf("fleet sites = %+v", ft.Sites)
	}
	lt, err := s.Link(a.id, b.id, apiv1.Range1h)
	if err != nil || lt.Health.State != apiv1.LinkHealthy || len(lt.Points) != 4 {
		t.Fatalf("link history = %+v, %v", lt, err)
	}
	if _, err := s.Link(nodeID(9), a.id, apiv1.Range1h); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("unknown link: %v", err)
	}
	// The receiver going silent makes its inbound links unknown, never
	// healthy; the other direction is unaffected.
	for range 60 {
		c.Add(30 * time.Second)
		a.pull(b.id, 10, 0, 0, 10*1000)
		a.send(s, c)
		s.Drain()
	}
	page, _ = s.Links(LinkQuery{}, "", 0)
	for _, h := range page.Items {
		switch {
		case h.ToNodeID == b.id && h.State != apiv1.LinkUnknown:
			t.Fatalf("link into silent node: %+v", h)
		case h.ToNodeID == a.id && h.State != apiv1.LinkHealthy:
			t.Fatalf("link into reporting node: %+v", h)
		}
	}
}

// Missing heartbeats show as missing points, not zero; the first report
// after the gap carries the whole difference, flagged as a gap.
func TestMissingSamplesAndGaps(t *testing.T) {
	s, c := newTest(t, Options{})
	a := newAgent(1, 1)
	a.send(s, c)
	s.Drain()
	c.Add(time.Minute)
	a.serve(5, 0, 0, 0)
	a.send(s, c)
	s.Drain()
	// 30 minutes without heartbeats while the edge keeps serving.
	a.serve(60, 0, 0, 0)
	c.Add(30 * time.Minute)
	a.send(s, c)
	s.Drain()
	nt, _ := s.Node(a.id, apiv1.Range1h)
	got, missing := sumRequests(nt.Points)
	if got != 65 {
		t.Fatalf("requests = %d, want 65 (no loss across the gap)", got)
	}
	if missing < 5 {
		t.Fatalf("missing = %d, want the silent buckets", missing)
	}
	last := nt.Points[len(nt.Points)-1]
	if !last.Gap || last.Requests != 60 {
		t.Fatalf("last = %+v", last)
	}
	ft, _ := s.Fleet(apiv1.Range1h)
	if _, fm := sumRequests(ft.Points); fm != missing {
		t.Fatalf("fleet missing = %d, node %d", fm, missing)
	}
}

// Node clocks never place samples; offsets are reported and flagged. A
// controller clock stepped back does not overwrite newer buckets.
func TestClockDrift(t *testing.T) {
	s, c := newTest(t, Options{})
	a := newAgent(1, 1)
	a.skew = 10 * time.Minute // node clock ahead
	a.send(s, c)
	s.Drain()
	c.Add(time.Minute)
	a.serve(7, 0, 0, 0)
	a.send(s, c)
	s.Drain()
	nt, _ := s.Node(a.id, apiv1.Range1h)
	if !nt.ClockSkewed || nt.ClockOffsetMs != (10*time.Minute).Milliseconds() {
		t.Fatalf("skew = %v %d", nt.ClockSkewed, nt.ClockOffsetMs)
	}
	if last := nt.Points[len(nt.Points)-1]; last.Requests != 7 || !last.At.Equal(epochStart(epochOf(c.Now(), DefaultBucket), DefaultBucket)) {
		t.Fatalf("sample placed by node clock: %+v", last)
	}
	if ft, _ := s.Fleet(apiv1.Range1h); ft.ClockSkewed != 1 {
		t.Fatalf("fleet skewed = %d", ft.ClockSkewed)
	}
	// Controller clock steps back an hour: the sample joins the latest
	// bucket rather than an hour-old slot.
	c.Add(-time.Hour)
	a.serve(3, 0, 0, 0)
	a.skew = 0
	a.send(s, c)
	s.Drain()
	c.Add(time.Hour)
	nt, _ = s.Node(a.id, apiv1.Range1h)
	if got, _ := sumRequests(nt.Points); got != 10 {
		t.Fatalf("requests after clock step = %d", got)
	}
	if nt.ClockSkewed {
		t.Fatal("skew flag should follow the last report")
	}
}

// Duplicate and reordered heartbeats are ignored; agent restarts and
// counter resets never produce negative or double counts.
func TestDeltasAcrossRestarts(t *testing.T) {
	s, c := newTest(t, Options{})
	a := newAgent(1, 1)
	a.serve(1000, 0, 0, 0) // history from before the controller saw it
	a.send(s, c)
	s.Drain()
	c.Add(time.Minute)
	a.serve(4, 0, 0, 0)
	hb := a.heartbeat(c.Now())
	s.Observe(a.id, a.site, hb, c.Now())
	s.Drain()
	s.Observe(a.id, a.site, hb, c.Now()) // duplicate
	s.Drain()
	c.Add(time.Minute)
	a.restart()
	a.serve(2, 0, 0, 0)
	a.send(s, c)
	s.Drain()
	nt, _ := s.Node(a.id, apiv1.Range1h)
	if got, _ := sumRequests(nt.Points); got != 6 {
		t.Fatalf("requests = %d, want 6 (first report is a baseline, restart counts in full)", got)
	}
}

// A heartbeat whose links were dropped for size keeps the link baselines,
// so the next full report is not counted again from zero.
func TestDroppedLinksKeepBaseline(t *testing.T) {
	s, c := newTest(t, Options{})
	b := newAgent(2, 1)
	peer := nodeID(1)
	b.pull(peer, 100, 0, 1000, 0)
	b.send(s, c) // baseline
	s.Drain()
	c.Add(time.Minute)
	b.pull(peer, 5, 0, 50, 0)
	b.send(s, c)
	s.Drain()
	c.Add(time.Minute)
	hb := b.heartbeat(c.Now())
	hb.Telemetry.Links = nil // agent dropped links: heartbeat too large
	s.Observe(b.id, b.site, hb, c.Now())
	s.Drain()
	c.Add(time.Minute)
	b.pull(peer, 3, 0, 30, 0)
	b.send(s, c)
	s.Drain()
	lt, err := s.Link(peer, b.id, apiv1.Range1h)
	if err != nil {
		t.Fatal(err)
	}
	var req uint64
	for _, p := range lt.Points {
		req += p.Requests
	}
	if req != 8 {
		t.Fatalf("link requests = %d, want 8", req)
	}
}

// Backpressure: reports wait one per node, newer replacing older without
// losing counts; past MaxPending nodes they are dropped and counted.
func TestBackpressure(t *testing.T) {
	s, c := newTest(t, Options{MaxPending: 2})
	a, b, d := newAgent(1, 1), newAgent(2, 1), newAgent(3, 1)
	for _, x := range []*agent{a, b} {
		x.send(s, c)
	}
	s.Drain()
	for range 50 {
		c.Add(time.Second)
		a.serve(1, 0, 0, 0)
		a.send(s, c)
		b.send(s, c)
	}
	d.send(s, c) // third node while two are pending
	if n := s.Drain(); n != 2 {
		t.Fatalf("drained %d reports, want 2 (coalesced)", n)
	}
	dropped, coalesced, _ := s.Stats()
	if dropped != 1 || coalesced != 98 {
		t.Fatalf("dropped %d coalesced %d", dropped, coalesced)
	}
	nt, _ := s.Node(a.id, apiv1.Range1h)
	if got, _ := sumRequests(nt.Points); got != 50 {
		t.Fatalf("requests = %d, want 50 after coalescing", got)
	}
	// Node bound.
	s2, c2 := newTest(t, Options{MaxNodes: 1})
	a.send(s2, c2)
	b.send(s2, c2)
	s2.Drain()
	if dropped, _, _ := s2.Stats(); dropped != 1 || len(s2.nodes) != 1 {
		t.Fatalf("node bound: dropped %d nodes %d", dropped, len(s2.nodes))
	}
	// Link bound: new links are untracked while every tracked one is
	// active; site links still count them.
	s3, c3 := newTest(t, Options{MaxLinks: 1})
	x := newAgent(5, 1)
	x.send(s3, c3)
	s3.Drain()
	c3.Add(time.Second)
	x.pull(a.id, 1, 0, 0, 0)
	x.pull(b.id, 1, 0, 0, 0)
	x.send(s3, c3)
	s3.Drain()
	p, _ := s3.Links(LinkQuery{}, "", 0)
	if len(p.Items) != 1 || p.Untracked != 1 {
		t.Fatalf("link bound: %+v", p)
	}
}

// Many concurrent senders never block and lose nothing.
func TestConcurrentObserve(t *testing.T) {
	s, c := newTest(t, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	<-s.Ready()
	var wg sync.WaitGroup
	agents := make([]*agent, 50)
	for i := range agents {
		agents[i] = newAgent(i+1, i%5)
		agents[i].send(s, c)
	}
	s.Drain()
	for _, a := range agents {
		wg.Add(1)
		go func(a *agent) {
			defer wg.Done()
			for range 100 {
				a.serve(1, 10, 0, 0)
				s.Observe(a.id, a.site, a.heartbeat(c.Now()), c.Now())
			}
		}(a)
	}
	wg.Wait()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ft, _ := s.Fleet(apiv1.Range1h)
	if got, _ := sumRequests(ft.Points); got != 50*100 {
		t.Fatalf("fleet requests = %d", got)
	}
}

// Collector recovery: history and baselines survive a controller restart
// (no double counting of the next same-boot report), and a faulty report
// is dropped without stopping the collector.
func TestRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	s, c := newTest(t, Options{Path: path})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	<-s.Ready()
	a, b := newAgent(1, 1), newAgent(2, 1)
	a.send(s, c)
	b.send(s, c)
	s.Drain()
	for range 20 {
		c.Add(time.Minute)
		a.serve(3, 0, 0, 0)
		a.pull(b.id, 2, 1, 100, 0)
		a.send(s, c)
		b.send(s, c)
		s.Drain()
	}
	if err := s.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	c.Add(time.Minute)
	a.serve(3, 0, 0, 0)
	a.send(s, c) // unflushed: Run's shutdown persists it
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	s2 := New(Options{Path: path, Now: c.Now})
	run(t, s2)
	nt, _ := s2.Node(a.id, apiv1.Range1h)
	if got, _ := sumRequests(nt.Points); got != 63 {
		t.Fatalf("restored requests = %d, want 63", got)
	}
	lt, err := s2.Link(b.id, a.id, apiv1.Range1h)
	if err != nil || lt.Health.Requests != 0 && lt.Health.Failures == 0 {
		t.Fatalf("restored link = %+v %v", lt, err)
	}
	var lreq uint64
	for _, p := range lt.Points {
		lreq += p.Requests
	}
	if lreq != 40 {
		t.Fatalf("restored link requests = %d, want 40", lreq)
	}
	// Next same-boot report: only the new difference counts.
	c.Add(time.Minute)
	a.serve(1, 0, 0, 0)
	a.send(s2, c)
	s2.Drain()
	nt, _ = s2.Node(a.id, apiv1.Range1h)
	if got, _ := sumRequests(nt.Points); got != 64 {
		t.Fatalf("requests after restart = %d, want 64", got)
	}
	// A faulty report is dropped, the collector keeps going.
	s2.mu.Lock()
	s2.applySafe(&sample{node: nodeID(7), boot: "bootfault", seq: 1, at: c.Now()})
	s2.mu.Unlock()
	if _, _, faults := s2.Stats(); faults != 1 {
		t.Fatalf("faults = %d", faults)
	}
	c.Add(time.Minute)
	a.serve(1, 0, 0, 0)
	a.send(s2, c)
	s2.Drain()
	if nt, _ = s2.Node(a.id, apiv1.Range1h); func() uint64 { n, _ := sumRequests(nt.Points); return n }() != 65 {
		t.Fatal("collector stopped after a fault")
	}
}

// History past retention is pruned from memory and disk.
func TestRetentionPrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	s, c := newTest(t, Options{Path: path})
	ctx := context.Background()
	run(t, s)
	a, b := newAgent(1, 1), newAgent(2, 1)
	a.send(s, c)
	b.send(s, c)
	s.Drain()
	s.Flush(ctx)
	c.Add(25 * time.Hour)
	b.send(s, c)
	s.Drain()
	if err := s.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.nodes[a.id]; ok {
		t.Fatal("silent node kept past retention")
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM nodes`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("persisted nodes = %d %v", n, err)
	}
}
