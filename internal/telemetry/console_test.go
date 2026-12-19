package telemetry

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// consoleAgent is an agent that also reports the v25 console figures.
type consoleAgent struct {
	*agent
	hist   []uint64
	cpu    *float64
	mem    *float64
	usage  map[string][2]uint64
	shares map[string]uint64
}

func newConsoleAgent(n, site int) *consoleAgent {
	return &consoleAgent{agent: newAgent(n, site), hist: make([]uint64, len(apiv1.LatencyBoundsMs)+1),
		usage: map[string][2]uint64{}, shares: map[string]uint64{}}
}

// observe records n requests of msec each (counters and histogram).
func (a *consoleAgent) observe(n uint64, msec float64) {
	a.serve(n, n*100, 0, n*uint64(msec*1000))
	a.hist[apiv1.LatencyBucketIndex(msec)] += n
}

func (a *consoleAgent) send(s *Service, c *clock) {
	hb := a.heartbeat(c.Now())
	hb.Telemetry.Edge.LatencyBuckets = slices.Clone(a.hist)
	if a.cpu != nil || a.mem != nil {
		hb.Telemetry.Host = &apiv1.HostGauge{CPURatio: a.cpu, MemRatio: a.mem}
	}
	for id, u := range a.usage {
		hb.Usage = append(hb.Usage, apiv1.ServiceUsage{ServiceID: id, Requests: u[0], Bytes: u[1]})
	}
	for id, b := range a.shares {
		v := b
		hb.Shares = append(hb.Shares, apiv1.ShareReport{ShareID: id, State: apiv1.MemberActive, ReceivedBytes: &v})
	}
	s.Observe(a.id, a.site, hb, c.Now())
	s.Drain()
}

func f64(v float64) *float64 { return &v }

func TestLatencyQuantile(t *testing.T) {
	h := make([]uint64, len(apiv1.LatencyBoundsMs)+1)
	h[3], h[4] = 90, 10 // 90 at <=10 ms, 10 at (10, 25] ms
	if v, ok := apiv1.LatencyQuantile(h, 0.95); !ok || v != 17.5 {
		t.Fatalf("p95 = %v %v, want 17.5", v, ok)
	}
	if _, ok := apiv1.LatencyQuantile(make([]uint64, 3), 0.95); ok {
		t.Fatal("empty histogram has a quantile")
	}
	h = make([]uint64, len(apiv1.LatencyBoundsMs)+1)
	h[len(h)-1] = 5 // overflow reports the last bound
	if v, _ := apiv1.LatencyQuantile(h, 0.95); v != 10000 {
		t.Fatalf("overflow p95 = %v", v)
	}
}

// 15m range: 60 s buckets, 15 points; counters and p95 per minute; the
// 1h range keeps its 5-minute buckets.
func TestFifteenMinuteRange(t *testing.T) {
	s, c := newTest(t, Options{})
	a := newConsoleAgent(1, 1)
	a.send(s, c) // baseline
	for i := 0; i < 40; i++ {
		c.Add(30 * time.Second)
		a.observe(10, 8) // 10 requests per heartbeat, 8 ms
		a.send(s, c)
	}
	f, err := s.Fleet(apiv1.Range15m)
	if err != nil {
		t.Fatal(err)
	}
	if f.BucketSeconds != 60 || len(f.Points) != 15 || f.Range != apiv1.Range15m {
		t.Fatalf("15m: bucket %d, %d points", f.BucketSeconds, len(f.Points))
	}
	// Each complete minute holds two heartbeats (20 requests); the last
	// point is the partial current minute.
	for i, p := range f.Points[:14] {
		if p.Missing || p.Requests != 20 {
			t.Fatalf("point %d: %+v", i, p)
		}
		if p.LatencyP95Ms == nil || *p.LatencyP95Ms <= 5 || *p.LatencyP95Ms > 10 {
			t.Fatalf("point %d p95 = %v", i, p.LatencyP95Ms)
		}
	}
	n, err := s.Node(a.id, apiv1.Range15m)
	if err != nil || n.BucketSeconds != 60 || len(n.Points) != 15 {
		t.Fatalf("node 15m: %+v %v", n.BucketSeconds, err)
	}
	h, _ := s.Fleet(apiv1.Range1h)
	if h.BucketSeconds != 300 || len(h.Points) != 12 {
		t.Fatalf("1h: bucket %d, %d points", h.BucketSeconds, len(h.Points))
	}
	if _, err := s.Fleet("5m"); err == nil || !strings.Contains(err.Error(), "15m") {
		t.Fatalf("bad range: %v", err)
	}
}

// Fleet p95 comes from the summed histograms, not an average of p95s;
// sites get their own.
func TestP95Aggregation(t *testing.T) {
	s, c := newTest(t, Options{})
	fast, slow := newConsoleAgent(1, 1), newConsoleAgent(2, 2)
	fast.send(s, c)
	slow.send(s, c)
	c.Add(30 * time.Second)
	fast.observe(90, 8)  // slot <=10 ms
	slow.observe(10, 20) // slot (10, 25] ms
	fast.send(s, c)
	slow.send(s, c)
	f, _ := s.Fleet(apiv1.Range15m)
	var p *float64
	for _, pt := range f.Points {
		if pt.LatencyP95Ms != nil {
			p = pt.LatencyP95Ms
		}
	}
	if p == nil || *p != 17.5 {
		t.Fatalf("fleet p95 = %v, want 17.5", p)
	}
	got := map[string]*float64{}
	for _, st := range f.Sites {
		got[st.SiteID] = st.LatencyP95Ms
	}
	if v := got[siteID(1)]; v == nil || *v != 9.75 { // 85.5th of 90 in (5, 10]
		t.Fatalf("fast site p95 = %v", v)
	}
	if v := got[siteID(2)]; v == nil || *v != 24.25 { // 9.5th of 10 in (10, 25]
		t.Fatalf("slow site p95 = %v", v)
	}
}

// Nodes that report no histogram, host gauge, usage or share counter
// leave every new field out (never zero).
func TestConsoleFieldsOmittedWhenNotReported(t *testing.T) {
	s, c := newTest(t, Options{})
	a := newAgent(1, 1)
	a.send(s, c)
	s.Drain()
	c.Add(30 * time.Second)
	a.serve(10, 1000, 0, 10*2000)
	a.send(s, c)
	s.Drain()
	c.Add(6 * time.Minute)
	for _, r := range []apiv1.TelemetryRange{apiv1.Range15m, apiv1.Range1h} {
		f, _ := s.Fleet(r)
		n, _ := s.Node(a.id, r)
		b, _ := json.Marshal([]any{f, n})
		for _, k := range []string{"latency_p95_ms", "cpu_ratio", "mem_ratio"} {
			if strings.Contains(string(b), k) {
				t.Fatalf("%s: %s present without reports: %s", r, k, b)
			}
		}
	}
	if r := s.ServiceRates(); len(r.Items) != 0 {
		t.Fatalf("service rates without usage: %+v", r)
	}
	if r := s.ShareRates(); len(r.Items) != 0 {
		t.Fatalf("share rates without counters: %+v", r)
	}
	if _, ok := s.ServiceRate(fixedID(apiv1.PrefixService, 1)); ok {
		t.Fatal("service rate without usage")
	}
}

func TestHostGauges(t *testing.T) {
	s, c := newTest(t, Options{})
	a, b := newConsoleAgent(1, 1), newConsoleAgent(2, 1)
	a.cpu, a.mem = f64(0.2), f64(0.5)
	b.cpu = f64(0.4) // no memory gauge
	a.send(s, c)
	b.send(s, c)
	n, _ := s.Node(a.id, apiv1.Range15m)
	last := n.Points[len(n.Points)-1]
	if last.CPURatio == nil || *last.CPURatio != 0.2 || last.MemRatio == nil || *last.MemRatio != 0.5 {
		t.Fatalf("node gauges: %+v", last)
	}
	f, _ := s.Fleet(apiv1.Range15m)
	fl := f.Points[len(f.Points)-1]
	if fl.CPURatio == nil || *fl.CPURatio != 0.3 || fl.MemRatio == nil || *fl.MemRatio != 0.5 {
		t.Fatalf("fleet gauges (mean of reporting nodes): cpu %v mem %v", fl.CPURatio, fl.MemRatio)
	}
}

func TestServiceAndShareRates(t *testing.T) {
	s, c := newTest(t, Options{})
	svc, share := fixedID(apiv1.PrefixService, 1), fixedID(apiv1.PrefixShare, 1)
	a, b := newConsoleAgent(1, 1), newConsoleAgent(2, 2)
	for _, x := range []*consoleAgent{a, b} {
		x.usage[svc] = [2]uint64{1000, 1 << 20} // cumulative since boot: baseline only
		x.shares[share] = 5000
		x.send(s, c)
	}
	// 6 minutes: each node serves 30 requests / 3000 bytes per minute and
	// receives 6000 share bytes per minute.
	for i := 0; i < 12; i++ {
		c.Add(30 * time.Second)
		for _, x := range []*consoleAgent{a, b} {
			u := x.usage[svc]
			x.usage[svc] = [2]uint64{u[0] + 15, u[1] + 1500}
			x.shares[share] += 3000
			x.send(s, c)
		}
	}
	r, ok := s.ServiceRate(svc)
	if !ok || r.RPS != 1 || r.EgressBps != 100 || r.WindowSeconds != 300 {
		t.Fatalf("service rate = %+v %v, want 1 rps (60 req/min fleet) and 100 B/s", r, ok)
	}
	if l := s.ServiceRates(); len(l.Items) != 1 || l.Items[0] != r {
		t.Fatalf("service rates = %+v", l)
	}
	if v, ok := s.ShareRate(share); !ok || v != 200 {
		t.Fatalf("share rate = %v %v, want 200 B/s", v, ok)
	}
	// Idle past the window: rates disappear (unknown), not zero.
	c.Add(10 * time.Minute)
	if _, ok := s.ServiceRate(svc); ok {
		t.Fatal("stale service rate still reported")
	}
}

func TestLatencyIncidents(t *testing.T) {
	s, c := newTest(t, Options{DegradedLatency: 500 * time.Millisecond})
	a := newAgent(1, 1) // no histogram: judged by mean latency
	a.send(s, c)
	s.Drain()
	c.Add(15 * time.Second)
	// minute sends two heartbeats inside one clock minute (:15 and :45).
	minute := func(msec uint64) {
		for i := 0; i < 2; i++ {
			a.serve(10, 1000, 0, 10*msec*1000)
			a.send(s, c)
			s.Drain()
			c.Add(30 * time.Second)
		}
	}
	minute(10)   // healthy
	minute(600)  // warning: open
	minute(700)  // still warning: no event
	minute(1200) // critical: escalate
	minute(20)   // recover
	c.Add(time.Minute)
	page, err := s.Events("", 0)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range page.Items {
		kinds = append(kinds, e.Kind+"/"+e.Severity)
		if e.SiteID != siteID(1) || e.Requests != 20 || e.LatencyP95Ms != nil {
			t.Fatalf("event %+v", e)
		}
	}
	want := []string{"latency.recover/info", "latency.escalate/critical", "latency.open/warning"}
	if !slices.Equal(kinds, want) {
		t.Fatalf("events newest first = %v, want %v", kinds, want)
	}
	if page.Items[1].ThresholdMs != 1000 || page.Items[2].ThresholdMs != 500 || page.Items[2].LatencyMs != 600 {
		t.Fatalf("thresholds: %+v", page.Items)
	}
	// Paging: one per page, cursor continues, newest first.
	p1, _ := s.Events("", 1)
	p2, _ := s.Events(p1.NextCursor, 1)
	if len(p1.Items) != 1 || p1.NextCursor == "" || len(p2.Items) != 1 || p2.Items[0].ID != page.Items[1].ID {
		t.Fatalf("paging: %+v / %+v", p1, p2)
	}
}

func TestShareMovedAt(t *testing.T) {
	s, c := newTest(t, Options{})
	share := fixedID(apiv1.PrefixShare, 1)
	a := newConsoleAgent(1, 1)
	if _, ok := s.ShareMovedAt(a.id, share); ok {
		t.Fatal("moved before any report")
	}
	a.shares[share] = 100
	a.send(s, c) // first report starts the clock
	if at, ok := s.ShareMovedAt(a.id, share); !ok || !at.Equal(t0) {
		t.Fatalf("first report: %v %v", at, ok)
	}
	c.Add(30 * time.Second)
	a.shares[share] += 10
	a.send(s, c)
	moved := c.Now()
	c.Add(30 * time.Second)
	a.send(s, c) // no progress
	if at, _ := s.ShareMovedAt(a.id, share); !at.Equal(moved) {
		t.Fatalf("moved at %v, want %v", at, moved)
	}
}
