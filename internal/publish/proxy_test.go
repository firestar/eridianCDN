package publish

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// origin is a fake upstream recording what reached it.
type origin struct {
	*httptest.Server
	mu   sync.Mutex
	hits int
	last http.Header
	h    http.HandlerFunc
}

func newOrigin(t *testing.T, h http.HandlerFunc) *origin {
	o := &origin{h: h}
	o.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		o.hits++
		o.last = r.Header.Clone()
		h := o.h
		o.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(o.Close)
	return o
}

func (o *origin) set(h http.HandlerFunc) { o.mu.Lock(); o.h = h; o.mu.Unlock() }
func (o *origin) count() int             { o.mu.Lock(); defer o.mu.Unlock(); return o.hits }
func (o *origin) header() http.Header    { o.mu.Lock(); defer o.mu.Unlock(); return o.last.Clone() }

func upstream(name, url string) apiv1.OriginEndpoint {
	return apiv1.OriginEndpoint{Name: name, Kind: apiv1.EndpointUpstream, URL: url, TimeoutSeconds: 2}
}

func policy(ttl int) *apiv1.CachePolicy {
	return &apiv1.CachePolicy{DefaultTTLSeconds: ttl, MaxTTLSeconds: apiv1.MaxCacheTTL, Query: apiv1.CacheQueryAll,
		MaxObjectBytes: apiv1.DefaultMaxObjectBytes}
}

func proxyService(n int, domain, prefix string, cache *apiv1.CachePolicy, eps ...apiv1.OriginEndpoint) apiv1.NodeService {
	return apiv1.NodeService{ServiceID: id(apiv1.PrefixService, n), Name: fmt.Sprintf("p%d", n), Revision: 1, Domains: []string{domain},
		PathPrefix: prefix, Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, PolicyTTLSeconds: 3600,
		OriginKind: apiv1.OriginProxy, Endpoints: eps, Cache: cache}
}

var loopback = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}

type pfix struct {
	t     *testing.T
	snap  *fakeSnap
	edge  *Edge
	proxy *Proxy
	srv   *httptest.Server
	mu    sync.Mutex
	now   time.Time
}

func (f *pfix) clock() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.now }
func (f *pfix) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func newProxyFixture(t *testing.T, dir string, svcs ...apiv1.NodeService) *pfix {
	f := &pfix{t: t, now: t0}
	f.snap = &fakeSnap{snap: apiv1.ClusterSnapshot{Schema: apiv1.SchemaClusterSnapshot, NodeID: id(apiv1.PrefixNode, 1), Revision: 1, GeneratedAt: t0,
		Node: apiv1.NodeIdentity{ID: id(apiv1.PrefixNode, 1), Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive,
			Roles: []apiv1.Role{apiv1.RoleEdge}},
		Services: svcs}}
	if dir == "" {
		dir = t.TempDir()
	}
	f.proxy = &Proxy{Dir: dir, Allow: loopback, Snapshots: f.snap, Now: f.clock}
	// No Shares at all: proxy services need no share replica.
	f.edge = &Edge{Snapshots: f.snap, Proxy: f.proxy, LastContact: func() time.Time { return t0 }, Now: f.clock}
	f.srv = httptest.NewServer(f.edge.Handler(apiv1.ListenerHTTP))
	t.Cleanup(f.srv.Close)
	t.Cleanup(f.proxy.bg.Wait)
	return f
}

func (f *pfix) do(method, host, path string, hdr ...string) resp {
	f.t.Helper()
	req, _ := http.NewRequest(method, f.srv.URL+path, nil)
	req.Host = host
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{code: res.StatusCode, body: string(b), h: res.Header}
}

func (f *pfix) expect(r resp, code int, body, xcache string) {
	f.t.Helper()
	if r.code != code || (body != "" && r.body != body) || (xcache != "" && r.h.Get("X-Cache") != xcache) {
		f.t.Fatalf("got %d %q X-Cache=%q, want %d %q %q", r.code, r.body, r.h.Get("X-Cache"), code, body, xcache)
	}
}

func TestProxyCacheKeysAndTenantIsolation(t *testing.T) {
	a := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Cache-Control", "max-age=60")
		fmt.Fprintf(w, "A:%s?%s", r.URL.Path, r.URL.RawQuery)
	})
	b := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "sid=secret")
		fmt.Fprintf(w, "B:%s", r.URL.Path)
	})
	pa := policy(0)
	pa.Query, pa.QueryParams = apiv1.CacheQueryAllowlist, []string{"w"}
	svcA := proxyService(1, "a.example.test", "/v/", pa, upstream("a", a.URL+"/base"))
	svcB := proxyService(2, "b.example.test", "/v/", policy(300), upstream("b", b.URL))
	f := newProxyFixture(t, "", svcA, svcB)

	f.expect(f.do("GET", "a.example.test", "/v/x.txt?w=10&utm=1", "Authorization", "Bearer client", "Cookie", "c=1"), 200, "A:/base/x.txt?w=10", "MISS")
	if h := a.header(); h.Get("Authorization") != "" || h.Get("Cookie") != "" || h.Get("X-Forwarded-Host") != "a.example.test" {
		t.Fatalf("client credentials forwarded or forwarding headers missing: %v", h)
	}
	// Ignored parameters share the entry; allowed ones do not.
	f.expect(f.do("GET", "a.example.test", "/v/x.txt?utm=2&w=10"), 200, "A:/base/x.txt?w=10", "HIT")
	f.expect(f.do("GET", "a.example.test", "/v/x.txt?w=20"), 200, "A:/base/x.txt?w=20", "MISS")
	if a.count() != 2 {
		t.Fatalf("origin A hits %d", a.count())
	}
	// Same path on another service never sees A's entries. Its origin sets
	// a cookie: never cached, never relayed.
	r := f.do("GET", "b.example.test", "/v/x.txt?w=10")
	f.expect(r, 200, "B:/x.txt", "BYPASS")
	if r.h.Get("Set-Cookie") != "" {
		t.Fatal("Set-Cookie relayed")
	}
	f.expect(f.do("GET", "b.example.test", "/v/x.txt?w=10"), 200, "B:/x.txt", "BYPASS")
	if b.count() != 2 {
		t.Fatalf("cookie response was cached: %d hits", b.count())
	}
	// Methods other than GET/HEAD never reach an origin.
	if r := f.do("POST", "a.example.test", "/v/x.txt"); r.code != 405 {
		t.Fatalf("POST: %d", r.code)
	}
	if r := f.do("GET", "a.example.test", "/v/a/../../etc/passwd"); r.code != 404 {
		t.Fatalf("path escape: %d %q", r.code, r.body)
	}
}

func TestProxyRangesAndConditionals(t *testing.T) {
	data := "0123456789abcdef"
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Last-Modified", t0.Format(http.TimeFormat))
		http.ServeContent(w, r, "", t0, strings.NewReader(data))
	})
	cached := proxyService(1, "c.example.test", "/", policy(60), upstream("o", o.URL))
	direct := proxyService(2, "d.example.test", "/", nil, upstream("o", o.URL))
	f := newProxyFixture(t, "", cached, direct)

	// A range on a miss fills the whole object, then answers the range.
	r := f.do("GET", "c.example.test", "/f.bin", "Range", "bytes=2-5")
	f.expect(r, 206, "2345", "MISS")
	if r.h.Get("Content-Range") != "bytes 2-5/16" {
		t.Fatalf("content-range %q", r.h.Get("Content-Range"))
	}
	if o.header().Get("Range") != "" {
		t.Fatal("range forwarded on a cache fill")
	}
	f.expect(f.do("GET", "c.example.test", "/f.bin", "Range", "bytes=-3"), 206, "def", "HIT")
	f.expect(f.do("GET", "c.example.test", "/f.bin", "Range", "bytes=10-"), 206, "abcdef", "HIT")
	f.expect(f.do("GET", "c.example.test", "/f.bin", "Range", "bytes=99-"), 416, "", "HIT")
	f.expect(f.do("GET", "c.example.test", "/f.bin", "If-None-Match", `"v1"`), 304, "", "HIT")
	f.expect(f.do("GET", "c.example.test", "/f.bin", "If-Range", `"old"`, "Range", "bytes=0-1"), 200, data, "HIT")
	f.expect(f.do("HEAD", "c.example.test", "/f.bin"), 200, "", "HIT")
	if o.count() != 1 {
		t.Fatalf("origin hits %d", o.count())
	}
	// Without a cache policy the range goes to the origin and its 206 is
	// relayed.
	r = f.do("GET", "d.example.test", "/f.bin", "Range", "bytes=4-7")
	f.expect(r, 206, "4567", "BYPASS")
	if o.header().Get("Range") != "bytes=4-7" || r.h.Get("Content-Range") != "bytes 4-7/16" {
		t.Fatalf("passthrough range: %v / %v", o.header(), r.h)
	}
}

func TestProxyRevalidationAndStalePolicy(t *testing.T) {
	var vmu sync.Mutex
	version := "v1"
	setVersion := func(v string) { vmu.Lock(); version = v; vmu.Unlock() }
	o := newOrigin(t, nil)
	serve := func(w http.ResponseWriter, r *http.Request) {
		vmu.Lock()
		v := version
		vmu.Unlock()
		w.Header().Set("Cache-Control", "max-age=10")
		w.Header().Set("ETag", `"`+v+`"`)
		if r.Header.Get("If-None-Match") == `"`+v+`"` {
			w.WriteHeader(304)
			return
		}
		io.WriteString(w, "body-"+v)
	}
	o.set(serve)
	pol := policy(0)
	pol.StaleIfErrorSeconds = 60
	sie := proxyService(1, "s.example.test", "/", pol, upstream("o", o.URL))
	pol2 := policy(0)
	pol2.StaleWhileRevalidateSeconds = 30
	swr := proxyService(2, "w.example.test", "/", pol2, upstream("o", o.URL))
	f := newProxyFixture(t, "", sie, swr)

	f.expect(f.do("GET", "s.example.test", "/a"), 200, "body-v1", "MISS")
	f.advance(11 * time.Second)
	// Expired, unchanged: one conditional request, entry refreshed.
	f.expect(f.do("GET", "s.example.test", "/a"), 200, "body-v1", "REVALIDATED")
	if o.header().Get("If-None-Match") != `"v1"` {
		t.Fatalf("not conditional: %v", o.header())
	}
	f.expect(f.do("GET", "s.example.test", "/a"), 200, "body-v1", "HIT")
	// Origin fails after expiry: stale within stale_if_error, then 502.
	o.set(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	f.advance(11 * time.Second)
	f.expect(f.do("GET", "s.example.test", "/a"), 200, "body-v1", "STALE")
	f.advance(61 * time.Second)
	if r := f.do("GET", "s.example.test", "/a"); r.code != 502 || r.h.Get("Retry-After") == "" {
		t.Fatalf("beyond stale window: %d %v", r.code, r.h)
	}
	// Recovery: the origin is back with new content.
	setVersion("v2")
	o.set(serve)
	f.expect(f.do("GET", "s.example.test", "/a"), 200, "body-v2", "MISS")

	// stale-while-revalidate: the stale copy is served at once and one
	// background request refreshes it.
	f.expect(f.do("GET", "w.example.test", "/b"), 200, "body-v2", "MISS")
	setVersion("v3")
	f.advance(15 * time.Second)
	f.expect(f.do("GET", "w.example.test", "/b"), 200, "body-v2", "STALE")
	f.proxy.bg.Wait()
	f.expect(f.do("GET", "w.example.test", "/b"), 200, "body-v3", "HIT")
}

func TestProxyNotCacheable(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nostore":
			w.Header().Set("Cache-Control", "no-store")
		case "/private":
			w.Header().Set("Cache-Control", "private, max-age=60")
		case "/vary":
			w.Header().Set("Cache-Control", "max-age=60")
			w.Header().Set("Vary", "User-Agent")
		case "/big":
			w.Header().Set("Cache-Control", "max-age=60")
		case "/stream":
			w.Header().Set("Cache-Control", "max-age=60")
			w.(http.Flusher).Flush() // chunked: no Content-Length
		case "/missing":
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, strings.Repeat("x", 100))
	})
	pol := policy(60)
	pol.MaxObjectBytes = 50
	f := newProxyFixture(t, "", proxyService(1, "n.example.test", "/", pol, upstream("o", o.URL)))
	for _, p := range []string{"/nostore", "/private", "/vary", "/big", "/stream"} {
		for i := 0; i < 2; i++ {
			r := f.do("GET", "n.example.test", p)
			if r.code != 200 || len(r.body) != 100 || r.h.Get("X-Cache") != "BYPASS" {
				t.Fatalf("%s: %d len %d %q", p, r.code, len(r.body), r.h.Get("X-Cache"))
			}
		}
	}
	if n, _ := f.proxy.CacheStats(); n != 0 {
		t.Fatalf("%d entries cached", n)
	}
	if r := f.do("GET", "n.example.test", "/missing"); r.code != 404 {
		t.Fatalf("404 relayed as %d", r.code)
	}
	if left, _ := os.ReadDir(filepath.Join(f.proxy.Dir, "tmp")); len(left) != 0 {
		t.Fatalf("temporary files left: %d", len(left))
	}
}

func TestProxyFallbackAndHealthChecks(t *testing.T) {
	primaryUp := false
	var mu sync.Mutex
	primary := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		up := primaryUp
		mu.Unlock()
		if !up {
			w.WriteHeader(503)
			return
		}
		io.WriteString(w, "primary")
	})
	backup := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "backup") })
	setUp := func(v bool) { mu.Lock(); primaryUp = v; mu.Unlock() }

	// Passive checks only: the primary is skipped after 3 failures, then
	// retried once per interval (half-open) until it recovers.
	passive := proxyService(1, "p.example.test", "/", nil, upstream("primary", primary.URL), upstream("backup", backup.URL))
	active := proxyService(2, "a.example.test", "/", nil, upstream("primary", primary.URL), upstream("backup", backup.URL))
	active.HealthCheck = &apiv1.OriginHealthCheck{Path: "healthz", IntervalSeconds: 5, TimeoutSeconds: 2, UnhealthyThreshold: 2, HealthyThreshold: 2}
	f := newProxyFixture(t, "", passive, active)

	for i := 0; i < 5; i++ {
		f.expect(f.do("GET", "p.example.test", "/x"), 200, "backup", "BYPASS")
	}
	if primary.count() != 3 {
		t.Fatalf("primary tried %d times, want 3 (unhealthy_threshold)", primary.count())
	}
	st := f.proxy.Status(&f.snap.snap)
	if st[0].Healthy || st[0].Failures != 3 || st[0].LastError != "status 503" || !st[1].Healthy {
		t.Fatalf("status: %+v", st)
	}
	setUp(true)
	f.expect(f.do("GET", "p.example.test", "/x"), 200, "backup", "")
	f.advance(11 * time.Second) // past the retry interval
	f.expect(f.do("GET", "p.example.test", "/x"), 200, "primary", "")
	f.advance(11 * time.Second)
	f.expect(f.do("GET", "p.example.test", "/x"), 200, "primary", "") // second success: healthy again
	f.expect(f.do("GET", "p.example.test", "/x"), 200, "primary", "")

	// Active checks: probes mark the primary down and back up without
	// client traffic.
	setUp(false)
	var last time.Time
	seen := map[string]uint64{}
	for i := 0; i < 2; i++ {
		f.proxy.tick(t.Context(), &f.snap.snap, &last, seen)
		f.proxy.bg.Wait()
		f.advance(6 * time.Second)
	}
	before := primary.count()
	f.expect(f.do("GET", "a.example.test", "/y"), 200, "backup", "")
	if primary.count() != before {
		t.Fatal("down primary received a request")
	}
	setUp(true)
	for i := 0; i < 2; i++ {
		f.proxy.tick(t.Context(), &f.snap.snap, &last, seen)
		f.proxy.bg.Wait()
		f.advance(6 * time.Second)
	}
	f.expect(f.do("GET", "a.example.test", "/y"), 200, "primary", "")

	// Every endpoint failing: 502, never a hang.
	primary.Close()
	backup.Close()
	if r := f.do("GET", "p.example.test", "/z"); r.code != 502 {
		t.Fatalf("all endpoints down: %d", r.code)
	}
}

func TestProxyTimeoutFailsOver(t *testing.T) {
	slow := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	fast := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "fast") })
	ep := upstream("slow", slow.URL)
	ep.TimeoutSeconds = 1
	f := newProxyFixture(t, "", proxyService(1, "t.example.test", "/", nil, ep, upstream("fast", fast.URL)))
	start := time.Now()
	f.expect(f.do("GET", "t.example.test", "/x"), 200, "fast", "")
	if time.Since(start) > 4*time.Second {
		t.Fatal("timeout not applied")
	}
	only := proxyService(2, "u.example.test", "/", nil, ep)
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services = append(s.Services, only) })
	if r := f.do("GET", "u.example.test", "/x"); r.code != 504 {
		t.Fatalf("timeout status %d", r.code)
	}
}

func TestProxyScopedPurge(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=3600")
		io.WriteString(w, r.URL.Path)
	})
	svc := proxyService(1, "p.example.test", "/", policy(0), upstream("o", o.URL))
	other := proxyService(2, "q.example.test", "/", policy(0), upstream("o", o.URL))
	f := newProxyFixture(t, "", svc, other)
	fill := func() {
		for _, p := range []string{"/a.txt", "/b.txt", "/img/1.png", "/img/2.png"} {
			f.do("GET", "p.example.test", p)
		}
		f.do("GET", "q.example.test", "/a.txt")
	}
	fill()
	purge := func(seq, floor uint64, ps ...apiv1.NodePurge) {
		f.snap.update(func(s *apiv1.ClusterSnapshot) {
			s.Services[0].PurgeSeq, s.Services[0].PurgeFloor, s.Services[0].Purges = seq, floor, ps
		})
	}
	state := func(host, path string) string { return f.do("GET", host, path).h.Get("X-Cache") }

	purge(1, 0, apiv1.NodePurge{Seq: 1, Paths: []string{"/a.txt"}})
	if state("p.example.test", "/a.txt") != "MISS" || state("p.example.test", "/b.txt") != "HIT" ||
		state("q.example.test", "/a.txt") != "HIT" {
		t.Fatal("path purge not scoped")
	}
	// The refetched entry carries the new sequence: the same purge does
	// not hit it again.
	if state("p.example.test", "/a.txt") != "HIT" {
		t.Fatal("refetched entry purged again")
	}
	purge(2, 0, apiv1.NodePurge{Seq: 1, Paths: []string{"/a.txt"}}, apiv1.NodePurge{Seq: 2, Prefixes: []string{"/img/"}})
	if state("p.example.test", "/img/1.png") != "MISS" || state("p.example.test", "/a.txt") != "HIT" {
		t.Fatal("prefix purge")
	}
	// Run's sweep removes purged entries from disk too.
	var last time.Time
	seen := map[string]uint64{}
	f.proxy.tick(t.Context(), &f.snap.snap, &last, seen)
	n0, _ := f.proxy.CacheStats()
	purge(3, 2, apiv1.NodePurge{Seq: 3, All: true})
	f.proxy.tick(t.Context(), &f.snap.snap, &last, seen)
	n1, _ := f.proxy.CacheStats()
	if n0 != 4 || n1 != 1 { // img/2 swept by the prefix purge; then only q's entry survives
		t.Fatalf("entries before %d after %d", n0, n1)
	}
	if state("p.example.test", "/b.txt") != "MISS" || state("q.example.test", "/a.txt") != "HIT" {
		t.Fatal("purge all")
	}
	// Unpublishing a service drops its entries.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services = s.Services[:1] })
	last = time.Time{}
	f.proxy.tick(t.Context(), &f.snap.snap, &last, seen)
	f.proxy.cache.mu.Lock()
	for _, e := range f.proxy.cache.idx {
		if e.meta.ServiceID == other.ServiceID {
			t.Error("unpublished service's entry kept")
		}
	}
	f.proxy.cache.mu.Unlock()
}

func TestProxyCacheSurvivesRestart(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=3600")
		w.Header().Set("Content-Type", "image/png")
		io.WriteString(w, "persisted")
	})
	dir := t.TempDir()
	svc := proxyService(1, "r.example.test", "/", policy(0), upstream("o", o.URL))
	f := newProxyFixture(t, dir, svc)
	f.expect(f.do("GET", "r.example.test", "/k"), 200, "persisted", "MISS")
	// Leftovers of a crash: a temp file, an orphan body, a corrupt meta.
	os.WriteFile(filepath.Join(dir, "tmp", "deadbeef"), []byte("partial"), 0o600)
	os.MkdirAll(filepath.Join(dir, "ab"), 0o700)
	orphan := filepath.Join(dir, "ab", strings.Repeat("ab", 32)+"-1"+bodySuffix)
	os.WriteFile(orphan, []byte("orphan"), 0o600)
	bad := filepath.Join(dir, "ab", strings.Repeat("ab", 32)+metaSuffix)
	os.WriteFile(bad, []byte("{not json"), 0o600)

	g := newProxyFixture(t, dir, svc)
	r := g.do("GET", "r.example.test", "/k")
	g.expect(r, 200, "persisted", "HIT")
	if r.h.Get("Content-Type") != "image/png" || o.count() != 1 {
		t.Fatalf("restored entry: %v hits %d", r.h, o.count())
	}
	for _, p := range []string{orphan, bad, filepath.Join(dir, "tmp", "deadbeef")} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s not cleaned", p)
		}
	}
}

func TestProxyOriginRestrictions(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "internal") })
	_, port, _ := strings.Cut(strings.TrimPrefix(o.URL, "http://"), ":")
	svcs := []apiv1.NodeService{
		proxyService(1, "ip.example.test", "/", nil, upstream("o", o.URL)),
		// A host name resolving to loopback is refused on the resolved
		// address (no DNS rebinding around the restriction).
		proxyService(2, "dns.example.test", "/", nil, upstream("o", "http://localhost:"+port)),
	}
	f := newProxyFixture(t, "", svcs...)
	f.proxy.Allow = nil // before first use: public addresses only
	for _, h := range []string{"ip.example.test", "dns.example.test"} {
		r := f.do("GET", h, "/secret")
		if r.code != 502 || !strings.Contains(r.body, "origin restrictions") {
			t.Fatalf("%s: %d %s", h, r.code, r.body)
		}
	}
	if o.count() != 0 {
		t.Fatal("restricted origin was contacted")
	}
}

func TestProxyNotEnabledAndGates(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	f := newProxyFixture(t, "", proxyService(1, "g.example.test", "/", nil, upstream("o", o.URL)))
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Node.Delivery = apiv1.DeliveryHeld })
	if r := f.do("GET", "g.example.test", "/x"); r.code != 503 {
		t.Fatalf("held: %d", r.code)
	}
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Node.Delivery = apiv1.DeliveryActive
		s.Services[0].Suspended = apiv1.SuspensionReason("operator")
	})
	if r := f.do("GET", "g.example.test", "/x"); r.code != 403 {
		t.Fatalf("suspended: %d", r.code)
	}
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[0].Suspended = "" })
	f.advance(2 * time.Hour) // beyond the 3600 s policy TTL without contact
	if r := f.do("GET", "g.example.test", "/x"); r.code != 503 {
		t.Fatalf("stale policy: %d", r.code)
	}
	if o.count() != 0 {
		t.Fatal("gated request reached the origin")
	}
	e := &Edge{Snapshots: f.snap, LastContact: func() time.Time { return t0 }, Now: func() time.Time { return t0 }}
	srv := httptest.NewServer(e.Handler(apiv1.ListenerHTTP))
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/x", nil)
	req.Host = "g.example.test"
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 503 {
		t.Fatalf("edge without proxy: %d", res.StatusCode)
	}
}

// ---- object storage ----

func TestSigV4KnownVector(t *testing.T) {
	// AWS documentation example (IAM ListUsers, 2015-08-30).
	req, _ := http.NewRequest("GET", "https://iam.amazonaws.com/?Action=ListUsers&Version=2010-05-08", nil)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	signV4(req, awsCredential{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"},
		"us-east-1", "iam", time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC), emptySHA256)
	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/iam/aws4_request, SignedHeaders=content-type;host;x-amz-date, " +
		"Signature=5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// fakeS3 checks SigV4 on every request by re-signing what arrived.
type fakeS3 struct {
	t       *testing.T
	secret  string
	objects map[string]string // "/bucket/key" -> body
	mu      sync.Mutex
	paths   []string
	queries []string
}

func (s *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.paths = append(s.paths, r.URL.EscapedPath())
	s.queries = append(s.queries, r.URL.RawQuery)
	secret := s.secret
	s.mu.Unlock()
	auth := r.Header.Get("Authorization")
	if auth != "" {
		check, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
		for _, k := range []string{"X-Amz-Content-Sha256", "X-Amz-Security-Token"} {
			if v := r.Header.Get(k); v != "" {
				check.Header.Set(k, v)
			}
		}
		at, _ := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
		_, akid, _ := strings.Cut(strings.Split(auth, "/")[0], "Credential=")
		signV4(check, awsCredential{AccessKeyID: akid, SecretAccessKey: secret}, "eu-west-1", "s3", at, r.Header.Get("X-Amz-Content-Sha256"))
		if check.Header.Get("Authorization") != auth {
			w.WriteHeader(403)
			io.WriteString(w, "<Error><Code>SignatureDoesNotMatch</Code></Error>")
			return
		}
	} else if !strings.HasPrefix(r.URL.Path, "/public/") {
		w.WriteHeader(403)
		return
	}
	body, ok := s.objects[r.URL.Path]
	if !ok {
		w.WriteHeader(403) // S3 without ListBucket: missing keys are 403
		io.WriteString(w, "<Error><Code>AccessDenied</Code><RequestId>leak</RequestId></Error>")
		return
	}
	w.Header().Set("ETag", `"`+hex.EncodeToString(func() []byte { s := sha256.Sum256([]byte(body)); return s[:4] }())+`"`)
	w.Header().Set("x-amz-request-id", "internal")
	http.ServeContent(w, r, "", t0, strings.NewReader(body))
}

func TestProxyObjectStorage(t *testing.T) {
	s3 := &fakeS3{t: t, secret: "secret-1", objects: map[string]string{
		"/media/v1/clips/a b.txt": "object body", "/public/logo.svg": "<svg/>"}}
	srv := httptest.NewServer(s3)
	defer srv.Close()
	credDir := t.TempDir()
	credFile := filepath.Join(credDir, "media.json")
	writeCred := func(secret string) {
		b, _ := json.Marshal(awsCredential{AccessKeyID: "AKIDTEST", SecretAccessKey: secret})
		os.WriteFile(credFile, b, 0o600)
	}
	writeCred("secret-1")
	private := proxyService(1, "m.example.test", "/m/", policy(60), apiv1.OriginEndpoint{Name: "s3", Kind: apiv1.EndpointObject,
		URL: srv.URL, Bucket: "media", Region: "eu-west-1", KeyPrefix: "v1", CredentialRef: "media", TimeoutSeconds: 2})
	public := proxyService(2, "pub.example.test", "/", nil, apiv1.OriginEndpoint{Name: "s3", Kind: apiv1.EndpointObject,
		URL: srv.URL, Bucket: "public", Region: "eu-west-1", TimeoutSeconds: 2})
	missingCred := proxyService(3, "x.example.test", "/", nil, apiv1.OriginEndpoint{Name: "s3", Kind: apiv1.EndpointObject,
		URL: srv.URL, Bucket: "media", Region: "eu-west-1", CredentialRef: "unknown", TimeoutSeconds: 2})
	f := newProxyFixture(t, "", private, public, missingCred)
	f.proxy.Credentials = map[string]string{"media": credFile}

	r := f.do("GET", "m.example.test", "/m/clips/a%20b.txt?acl&list-type=2", "Range", "bytes=0-5")
	f.expect(r, 206, "object", "MISS")
	if r.h.Get("X-Amz-Request-Id") != "" {
		t.Fatal("object storage headers relayed")
	}
	s3.mu.Lock()
	gotPath, gotQuery := s3.paths[0], s3.queries[0]
	s3.mu.Unlock()
	if gotPath != "/media/v1/clips/a%20b.txt" || gotQuery != "" {
		t.Fatalf("object request %q ?%q (query must never reach object storage)", gotPath, gotQuery)
	}
	f.expect(f.do("GET", "pub.example.test", "/logo.svg"), 200, "<svg/>", "BYPASS")
	// Missing keys (403 from S3) are a plain 404; S3's body is not relayed.
	r = f.do("GET", "m.example.test", "/m/clips/none.txt")
	if r.code != 404 || strings.Contains(r.body, "RequestId") {
		t.Fatalf("missing key: %d %s", r.code, r.body)
	}
	// Directory requests never become bucket listings.
	if r := f.do("GET", "m.example.test", "/m/"); r.code != 404 {
		t.Fatalf("bucket root: %d", r.code)
	}
	// Rotated key file is picked up without restart.
	s3.mu.Lock()
	s3.secret = "secret-2"
	s3.mu.Unlock()
	writeCred("secret-2")
	future := time.Now().Add(time.Minute)
	os.Chtimes(credFile, future, future)
	f.advance(2 * time.Minute)
	f.expect(f.do("GET", "m.example.test", "/m/clips/a%20b.txt"), 200, "object body", "REVALIDATED")
	// An unknown credential_ref fails closed.
	if r := f.do("GET", "x.example.test", "/k"); r.code != 502 {
		t.Fatalf("unknown credential: %d", r.code)
	}
}
