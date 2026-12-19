package telemetry

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
)

// scaleNodes is the fleet size of the scale tests: ERIDIAN_SCALE_NODES,
// else 500 with ERIDIAN_SCALE=1, else small so the suite stays fast.
func scaleNodes(small int) int {
	if v, err := strconv.Atoi(config.Env(nil, "SCALE_NODES")); err == nil && v > 0 {
		return v
	}
	if config.Env(nil, "SCALE") != "" {
		return 500
	}
	return small
}

// writeEvidence stores v as <ERIDIAN_EVIDENCE_DIR>/<name>.json when set.
func writeEvidence(t *testing.T, name string, v any) {
	t.Helper()
	dir := config.Env(nil, "EVIDENCE_DIR")
	if dir == "" {
		return
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".json"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestScale24h (card 40): a fleet in 13 sites heartbeats every 30 s for a
// full day of controller time with two links each, persisted every
// minute. History stays bounded (one ring slot per bucket), every query
// answers fast, nothing is dropped, and a restart reloads the day.
func TestScale24h(t *testing.T) {
	if testing.Short() {
		t.Skip("scale test")
	}
	n := scaleNodes(40)
	const sites, every = 13, 30 * time.Second
	path := filepath.Join(t.TempDir(), FileName)
	s, c := newTest(t, Options{Path: path, FlushEvery: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	<-s.Ready()
	agents := make([]*agent, n)
	for i := range agents {
		agents[i] = newAgent(i, i%sites)
	}
	beat := func() {
		for i, a := range agents {
			a.serve(40, 40*180_000, 0, 40*6000)
			a.pull(agents[(i+sites)%n].id, 12, 0, 8<<20, 12*4000)
			a.pull(agents[(i+1)%n].id, 12, 0, 8<<20, 12*25000)
			a.send(s, c)
		}
		s.Drain()
	}
	beat() // baseline
	var flushes []time.Duration
	t0 := time.Now()
	beats := 0
	for end := t0Clock(c).Add(24 * time.Hour); c.Now().Before(end); {
		c.Add(every)
		beat()
		beats++
		if beats%2 == 0 { // every simulated minute
			ft := time.Now()
			if err := s.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			flushes = append(flushes, time.Since(ft))
		}
	}
	ingest := time.Since(t0)
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	timeQuery := func(f func() error) time.Duration {
		qt := time.Now()
		if err := f(); err != nil {
			t.Fatal(err)
		}
		return time.Since(qt)
	}
	var ft apiv1.FleetTelemetry
	fleetQ := timeQuery(func() (err error) { ft, err = s.Fleet(apiv1.Range24h); return })
	var nt apiv1.NodeTelemetry
	nodeQ := timeQuery(func() (err error) { nt, err = s.Node(agents[7].id, apiv1.Range24h); return })
	var lp apiv1.LinkHealthPage
	linksQ := timeQuery(func() (err error) { lp, err = s.Links(LinkQuery{}, "", 1000); return })
	siteQ := timeQuery(func() (err error) { _, err = s.SiteLinks(LinkQuery{}, "", 1000); return })
	linkQ := timeQuery(func() (err error) { _, err = s.Link(agents[1].id, agents[0].id, apiv1.Range24h); return })

	if want := int(24 * time.Hour / DefaultBucket); len(nt.Points) != want || len(ft.Points) != want {
		t.Fatalf("points node %d fleet %d, want %d", len(nt.Points), len(ft.Points), want)
	}
	if ft.Nodes != n || ft.Reporting != n {
		t.Fatalf("fleet nodes %d reporting %d, want %d", ft.Nodes, ft.Reporting, n)
	}
	if got, missing := sumRequests(nt.Points); missing != 0 || got == 0 {
		t.Fatalf("node history requests %d missing %d", got, missing)
	}
	if len(lp.Items) == 0 {
		t.Fatal("no links")
	}
	dropped, coalesced, faults := s.Stats()
	if dropped != 0 || faults != 0 {
		t.Fatalf("dropped %d faults %d", dropped, faults)
	}
	for _, ns := range s.nodes {
		if len(ns.hist.slots) > s.nb {
			t.Fatalf("ring grew to %d", len(ns.hist.slots))
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var walSize int64
	if wi, err := os.Stat(path + "-wal"); err == nil {
		walSize = wi.Size()
	}

	// Restart: the day comes back from disk.
	lt := time.Now()
	s2 := New(Options{Path: path, Now: c.Now})
	run(t, s2)
	load := time.Since(lt)
	nt2, _ := s2.Node(agents[7].id, apiv1.Range24h)
	a, _ := sumRequests(nt.Points)
	b, _ := sumRequests(nt2.Points)
	if a != b {
		t.Fatalf("restored 24h requests %d, want %d", b, a)
	}

	var fsum time.Duration
	var fmax time.Duration
	for _, f := range flushes {
		fsum += f
		fmax = max(fmax, f)
	}
	ev := map[string]any{
		"nodes": n, "sites": sites, "links": len(lp.Items), "heartbeat_every_s": every.Seconds(), "simulated_h": 24,
		"reports": (beats + 1) * n, "ingest_s": ingest.Seconds(), "ingest_us_per_report": float64(ingest.Microseconds()) / float64((beats+1)*n),
		"flushes": len(flushes), "flush_avg_ms": float64(fsum.Microseconds()) / float64(len(flushes)) / 1000, "flush_max_ms": float64(fmax.Microseconds()) / 1000,
		"heap_alloc_mib": ms.HeapAlloc >> 20, "db_kib": fi.Size() >> 10, "wal_kib": walSize >> 10, "coalesced": coalesced, "dropped": dropped,
		"query_ms":  map[string]float64{"fleet_24h": ms1(fleetQ), "node_24h": ms1(nodeQ), "links_page": ms1(linksQ), "site_links": ms1(siteQ), "link_24h": ms1(linkQ)},
		"reload_ms": ms1(load),
	}
	t.Logf("telemetry 24h scale: %+v", ev)
	writeEvidence(t, "telemetry-24h", ev)
	if fleetQ > time.Second || nodeQ > 100*time.Millisecond || linksQ > time.Second {
		t.Fatalf("queries too slow: fleet %v node %v links %v", fleetQ, nodeQ, linksQ)
	}
}

func ms1(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// t0Clock is the clock's current time (the start of the simulated day).
func t0Clock(c *clock) time.Time { return c.Now() }
