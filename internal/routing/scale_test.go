package routing

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/inventory"
	"eridian/internal/transfer"
)

// ---- scale fixtures (card 40) ----

// scaleNodes is the edge count of the scale tests: ERIDIAN_SCALE_NODES,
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

func pct(xs []time.Duration) map[string]float64 {
	if len(xs) == 0 {
		return nil
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	q := func(p float64) float64 {
		return float64(s[min(len(s)-1, int(math.Ceil(p*float64(len(s))))-1)].Microseconds()) / 1000
	}
	return map[string]float64{"n": float64(len(s)), "p50_ms": q(.5), "p90_ms": q(.9), "p99_ms": q(.99), "max_ms": q(1)}
}

// scaleEdge is a real edge (EdgeServer over mutual TLS with its own
// inventory) whose every request is delayed by delay, standing in for a
// wide-area round trip.
type scaleEdge struct {
	id, host, site, addr string
	srv                  *http.Server
	ln                   net.Listener
}

func newScaleEdge(t *testing.T, ca *testCA, name, site string, files int, delay time.Duration, lookups []string) *scaleEdge {
	t.Helper()
	id := apiv1.NewID(apiv1.PrefixNode)
	base := t.TempDir()
	root := filepath.Join(base, "share")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for k := range files {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f-%03d.bin", k)), []byte("content "+strconv.Itoa(k)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ix, err := inventory.Open(filepath.Join(base, "inventory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	if err := ix.EnsureShare(context.Background(), testShare, root); err != nil {
		t.Fatal(err)
	}
	sc, err := inventory.NewScanner(ix, testShare, root, inventory.Options{Now: func() time.Time { return time.Now().Add(time.Hour) }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sc.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	e := &scaleEdge{id: id, host: name + ".cdn.mysite.com", site: site}
	snap := &fakeSnap{}
	snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services = []apiv1.NodeService{{ServiceID: testService, ShareID: testShare, LookupNodeIDs: lookups, EdgeHosts: []string{e.host}}}
	})
	es := &EdgeServer{Creds: ca.creds(t, id), Snapshots: snap, Inventory: staticIndex{ix}, Load: &fakeLoad{}, Capacity: 100 << 20}
	mux := http.NewServeMux()
	es.Routes(mux)
	h := http.Handler(mux)
	if delay > 0 {
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(delay)
			mux.ServeHTTP(w, r)
		})
	}
	e.ln, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e.srv = &http.Server{Handler: h}
	go e.srv.Serve(tls.NewListener(e.ln, transfer.ServerTLS(es.Creds)))
	t.Cleanup(func() { e.srv.Close() })
	e.addr = e.ln.Addr().String()
	return e
}

type scaleWorld struct {
	ca      *testCA
	sites   []string
	edges   []*scaleEdge
	bySite  map[string][]*scaleEdge
	routes  []apiv1.NodeRoute
	lookups []string
}

// newScaleWorld builds n edges in 13 sites and one zone route per site
// (its edges plus the next site's as fallback), routed by nLookups
// lookups.
func newScaleWorld(t *testing.T, n, files, nLookups int, delay time.Duration) *scaleWorld {
	t.Helper()
	w := &scaleWorld{ca: newCA(t), bySite: map[string][]*scaleEdge{}}
	for range 13 {
		w.sites = append(w.sites, apiv1.NewID(apiv1.PrefixSite))
	}
	for range nLookups {
		w.lookups = append(w.lookups, apiv1.NewID(apiv1.PrefixNode))
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	w.edges = make([]*scaleEdge, n)
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			site := w.sites[i%13]
			e := newScaleEdge(t, w.ca, fmt.Sprintf("s%02d-edge-%03d", i%13, i), site, files, delay, w.lookups)
			mu.Lock()
			w.edges[i] = e
			w.bySite[site] = append(w.bySite[site], e)
			mu.Unlock()
		}()
	}
	wg.Wait()
	for i, site := range w.sites {
		fb := w.sites[(i+1)%13]
		r := apiv1.NodeRoute{RouteID: apiv1.NewID(apiv1.PrefixZone), Revision: 1, Hostname: fmt.Sprintf("s%02d.cdn.mysite.com", i), SiteID: site,
			FallbackSiteID: fb, Strategy: apiv1.StrategyLeastConnections, ServiceID: testService, ServiceRevision: 1, PathPrefix: "/share/test/",
			Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, ShareID: testShare, PolicyTTLSeconds: 60}
		for _, e := range append(slices.Clone(w.bySite[site]), w.bySite[fb]...) {
			r.Edges = append(r.Edges, apiv1.RouteEdge{NodeID: e.id, SiteID: e.site, Host: e.host, Address: e.addr, State: apiv1.TargetServing})
		}
		w.routes = append(w.routes, r)
	}
	return w
}

// startLookup runs lookup k with production timings over w's routes.
func (w *scaleWorld) startLookup(t *testing.T, k int, indexPath string) (*Lookup, func()) {
	t.Helper()
	snap := &fakeSnap{}
	snap.update(func(s *apiv1.ClusterSnapshot) { s.Routes = w.routes })
	contact := time.Now()
	l := &Lookup{Snapshots: snap, Creds: w.ca.creds(t, w.lookups[k]), IndexPath: indexPath,
		LastContact: func() time.Time { return contact }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()
	<-l.Ready()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(stop)
	return l, stop
}

// health counts edges whose latest probe succeeded within HealthTTL and
// pairs whose index is confirmed and fresh.
func (l *Lookup) scaleHealth() (healthy, synced int) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, h := range l.edges {
		if !h.probedAt.IsZero() && h.fails == 0 && now.Sub(h.probedAt) < l.HealthTTL {
			healthy++
		}
	}
	for _, p := range l.pairs {
		if !p.synced.IsZero() && p.fails == 0 && now.Sub(p.synced) < l.IndexTTL {
			synced++
		}
	}
	return
}

func waitHealthy(t *testing.T, l *Lookup, n int, limit time.Duration) (time.Duration, bool) {
	t.Helper()
	t0 := time.Now()
	for time.Since(t0) < limit {
		if h, s := l.scaleHealth(); h == n && s == n {
			return time.Since(t0), true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return time.Since(t0), false
}

// load sends reqs redirect requests over real HTTP to srvs (round robin,
// conc workers), never following redirects.
func load(t *testing.T, srvs []string, reqs, conc, files int) (lat []time.Duration, codes map[int]int, locs map[string]int) {
	t.Helper()
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{MaxIdleConnsPerHost: conc}, Timeout: 10 * time.Second}
	var (
		mu   sync.Mutex
		next atomic.Int64
		wg   sync.WaitGroup
	)
	codes, locs = map[int]int{}, map[string]int{}
	for range conc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= reqs {
					return
				}
				req, _ := http.NewRequest("GET", fmt.Sprintf("%s/share/test/f-%03d.bin", srvs[i%len(srvs)], i%files), nil)
				req.Host = fmt.Sprintf("s%02d.cdn.mysite.com", i%13)
				t0 := time.Now()
				res, err := hc.Do(req)
				d := time.Since(t0)
				code, loc := 0, ""
				if err == nil {
					code, loc = res.StatusCode, res.Header.Get("Location")
					res.Body.Close()
				}
				mu.Lock()
				codes[code]++
				if code == http.StatusTemporaryRedirect {
					lat = append(lat, d)
					if u := strings.TrimPrefix(loc, "http://"); u != loc {
						locs[strings.SplitN(u, "/", 2)[0]]++
					}
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return
}

// TestLookupScale (card 40): one lookup routing 13 zones over every edge
// of the fleet (the worst case: a lookup normally serves its zone's site
// and fallback). Measures cold start until every edge is probed and every
// replica index synced, redirect latency over real HTTP, warm restart
// from the persisted replica index, loss of one of two lookups (the other
// keeps answering, nothing is shared between them) and loss of a tenth of
// the edges (time until no redirect points at a dead edge).
func TestLookupScale(t *testing.T) {
	if testing.Short() {
		t.Skip("scale test")
	}
	n := scaleNodes(39)
	const files = 50
	reqs := 20 * n
	w := newScaleWorld(t, n, files, 2, 0)
	ev := map[string]any{"edges": n, "sites": 13, "routes": len(w.routes), "files_per_edge": files}

	pathA := filepath.Join(t.TempDir(), IndexFile)
	t0 := time.Now()
	la, stopA := w.startLookup(t, 0, pathA)
	cold, ok := waitHealthy(t, la, n, 2*time.Minute)
	if !ok {
		h, s := la.scaleHealth()
		t.Fatalf("cold start: %d/%d edges healthy, %d/%d indexes after %v", h, n, s, n, cold)
	}
	ev["cold_start_ms"] = cold.Milliseconds()
	ev["open_ms"] = time.Since(t0).Milliseconds() - cold.Milliseconds()
	lb, stopB := w.startLookup(t, 1, filepath.Join(t.TempDir(), IndexFile))
	if _, ok := waitHealthy(t, lb, n, 2*time.Minute); !ok {
		t.Fatal("second lookup never ready")
	}
	srvA, srvB := httptest.NewServer(la.Handler()), httptest.NewServer(lb.Handler())
	defer srvB.Close()

	lat, codes, locs := load(t, []string{srvA.URL, srvB.URL}, reqs, 16, files)
	if codes[http.StatusTemporaryRedirect] != reqs {
		t.Fatalf("answers %v, want %d x 307", codes, reqs)
	}
	ev["redirect_latency"] = pct(lat)
	ev["redirects_per_s"] = float64(reqs) / sumDur(lat).Seconds() * 16
	ev["edges_used"] = len(locs)
	// In-process answer time (no HTTP/TCP): the lookup's own cost.
	var inproc []time.Duration
	h := la.Handler()
	for i := range 2000 {
		req := httptest.NewRequest("GET", fmt.Sprintf("http://s%02d.cdn.mysite.com/share/test/f-%03d.bin", i%13, i%files), nil)
		rec := httptest.NewRecorder()
		t1 := time.Now()
		h.ServeHTTP(rec, req)
		inproc = append(inproc, time.Since(t1))
		if rec.Code != http.StatusTemporaryRedirect {
			t.Fatalf("in-process answer %d", rec.Code)
		}
	}
	ev["answer_latency_in_process"] = pct(inproc)

	// Lookup loss: A goes away; B keeps answering every request.
	stopA()
	srvA.Close()
	lat, codes, _ = load(t, []string{srvB.URL}, reqs/2, 16, files)
	if codes[http.StatusTemporaryRedirect] != reqs/2 {
		t.Fatalf("surviving lookup answers %v", codes)
	}
	ev["lookup_loss"] = map[string]any{"survivor_redirect_latency": pct(lat), "survivor_errors": reqs/2 - codes[http.StatusTemporaryRedirect]}
	// A restarts from its persisted replica index: it redirects as soon as
	// the first probes answer, without re-pulling every index first.
	t2 := time.Now()
	la2, _ := w.startLookup(t, 0, pathA)
	var firstOK time.Duration
	h2 := la2.Handler()
	for firstOK == 0 && time.Since(t2) < time.Minute {
		rec := httptest.NewRecorder()
		h2.ServeHTTP(rec, httptest.NewRequest("GET", "http://s00.cdn.mysite.com/share/test/f-001.bin", nil))
		if rec.Code == http.StatusTemporaryRedirect {
			firstOK = time.Since(t2)
		}
		time.Sleep(5 * time.Millisecond)
	}
	warm, ok := waitHealthy(t, la2, n, 2*time.Minute)
	if !ok {
		t.Fatal("restarted lookup never ready")
	}
	ev["lookup_restart"] = map[string]any{"first_redirect_ms": firstOK.Milliseconds(), "all_ready_ms": warm.Milliseconds()}
	stopB()

	// Edge loss: a tenth of the edges die at once.
	dead := map[string]bool{}
	for i, e := range w.edges {
		if i%10 == 3 {
			e.srv.Close()
			dead[e.host] = true
		}
	}
	tk := time.Now()
	var window time.Duration
	var deadHits, total int
	srv2 := httptest.NewServer(h2)
	defer srv2.Close()
	for time.Since(tk) < 30*time.Second {
		_, codes, locs := load(t, []string{srv2.URL}, 13*20, 8, files)
		bad := 0
		for host, c := range locs {
			if dead[host] {
				bad += c
			}
		}
		deadHits += bad
		total += codes[http.StatusTemporaryRedirect]
		if bad == 0 {
			window = time.Since(tk)
			break
		}
	}
	if window == 0 {
		t.Fatalf("redirects still reach dead edges after 30s")
	}
	ev["edge_loss"] = map[string]any{"dead_edges": len(dead), "window_ms": window.Milliseconds(), "redirects_to_dead": deadHits, "redirects": total}
	if fi, err := os.Stat(pathA); err == nil {
		ev["replica_index_kib"] = fi.Size() >> 10
	}
	t.Logf("lookup scale: %+v", ev)
	writeEvidence(t, "lookup-scale", ev)
	if p := ev["redirect_latency"].(map[string]float64); p["p99_ms"] > 100 {
		t.Fatalf("redirect p99 %.1f ms > 100 ms", p["p99_ms"])
	}
}

// TestLookupProbeCapacity (card 40): with every edge behind a wide-area
// round trip, a lookup covering the whole fleet must still keep every
// edge's health and index fresh (probe every 5 s, health expires after
// 15 s). Before card 40 probes and syncs shared 8 workers, so at 500
// edges and 200 ms per request only 362 of 500 edges were ever healthy.
func TestLookupProbeCapacity(t *testing.T) {
	if testing.Short() {
		t.Skip("scale test")
	}
	n := scaleNodes(39)
	delay := 200 * time.Millisecond
	if v, err := time.ParseDuration(config.Env(nil, "SCALE_EDGE_RTT")); err == nil {
		delay = v
	}
	w := newScaleWorld(t, n, 5, 1, delay)
	l, _ := w.startLookup(t, 0, filepath.Join(t.TempDir(), IndexFile))
	cold, ok := waitHealthy(t, l, n, 2*time.Minute)
	if !ok {
		h, s := l.scaleHealth()
		t.Fatalf("cold start at %v RTT: %d/%d edges healthy, %d/%d indexes after %v", delay, h, n, s, n, cold)
	}
	// Then hold for two health lifetimes: every edge must stay fresh.
	worst := n
	for t0 := time.Now(); time.Since(t0) < 2*DefaultHealthTTL; time.Sleep(200 * time.Millisecond) {
		h, _ := l.scaleHealth()
		worst = min(worst, h)
	}
	ev := map[string]any{"edges": n, "edge_rtt_ms": delay.Milliseconds(), "cold_start_ms": cold.Milliseconds(), "workers": probeWorkers(2 * n),
		"min_healthy_over_30s": worst}
	t.Logf("probe capacity: %+v", ev)
	writeEvidence(t, "lookup-probe-capacity", ev)
	if worst < n {
		t.Fatalf("only %d/%d edges stayed healthy at %v RTT", worst, n, delay)
	}
}

func sumDur(xs []time.Duration) time.Duration {
	var s time.Duration
	for _, x := range xs {
		s += x
	}
	return s
}
