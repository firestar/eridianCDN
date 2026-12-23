package routing

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
	"eridian/internal/publish"
	"eridian/internal/transfer"
)

// ---- fixtures ----

type testCA struct {
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
}

func newCA(t *testing.T) *testCA {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test cluster CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Public(), k)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &testCA{key: k, cert: c}
}

// creds mirrors an enrolled node: CN = node ID, client auth only.
func (ca *testCA) creds(t *testing.T, id string) creds {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(mrand.Int64N(1 << 60)), Subject: pkix.Name{CommonName: id},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, k.Public(), ca.key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	return creds{cert: &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}, ca: ca.cert, id: id}
}

type creds struct {
	cert *tls.Certificate
	ca   *x509.Certificate
	id   string
}

func (c creds) PeerCredentials() (*tls.Certificate, *x509.Certificate, string, bool) {
	return c.cert, c.ca, c.id, c.cert != nil
}

type fakeSnap struct {
	mu sync.Mutex
	s  apiv1.ClusterSnapshot
}

func (f *fakeSnap) Snapshot() (apiv1.ClusterSnapshot, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.s, f.s.Revision > 0
}

// update changes the snapshot. Like a real one it is replaced, not edited:
// fn gets copies of the lists a running lookup or edge may be reading.
func (f *fakeSnap) update(fn func(s *apiv1.ClusterSnapshot)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.s.Services = append([]apiv1.NodeService(nil), f.s.Services...)
	f.s.Routes = append([]apiv1.NodeRoute(nil), f.s.Routes...)
	for i := range f.s.Routes {
		r := &f.s.Routes[i]
		r.Edges = append(r.Edges[:0:0], r.Edges...)
	}
	fn(&f.s)
	f.s.Revision++
	f.s.GeneratedAt = time.Now()
}

type staticIndex struct{ ix *inventory.Index }

func (s staticIndex) Index() *inventory.Index { return s.ix }

type fakeLoad struct {
	inFlight atomic.Int64
	bytes    atomic.Uint64
	down     atomic.Bool
}

func (f *fakeLoad) InFlight() int64     { return f.inFlight.Load() }
func (f *fakeLoad) BytesServed() uint64 { return f.bytes.Load() }
func (f *fakeLoad) ServiceStatus(string) (bool, string) {
	if f.down.Load() {
		return false, "delivery is held on this node"
	}
	return true, ""
}

type testEdge struct {
	t     *testing.T
	id    string
	host  string
	site  string
	root  string
	ix    *inventory.Index
	sc    *inventory.Scanner
	snap  *fakeSnap
	load  *fakeLoad
	srv   *http.Server
	addr  string
	creds creds
}

var (
	testShare   = apiv1.NewID(apiv1.PrefixShare)
	testService = apiv1.NewID(apiv1.PrefixService)
	testRoute   = apiv1.NewID(apiv1.PrefixZone)
	siteSFO     = apiv1.NewID(apiv1.PrefixSite)
	siteLAX     = apiv1.NewID(apiv1.PrefixSite)
)

func newEdge(t *testing.T, ca *testCA, name, site string, lookups ...string) *testEdge {
	t.Helper()
	id := apiv1.NewID(apiv1.PrefixNode)
	base := t.TempDir()
	root := filepath.Join(base, "share")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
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
	e := &testEdge{t: t, id: id, host: name + ".cdn.mysite.com", site: site, root: sc.Root(), ix: ix, sc: sc,
		snap: &fakeSnap{}, load: &fakeLoad{}, creds: ca.creds(t, id)}
	e.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services = []apiv1.NodeService{{ServiceID: testService, ShareID: testShare, LookupNodeIDs: lookups, EdgeHosts: []string{e.host}}}
	})
	es := &EdgeServer{Creds: e.creds, Snapshots: e.snap, Inventory: staticIndex{ix}, Load: e.load, Capacity: 100 << 20}
	mux := http.NewServeMux()
	es.Routes(mux)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e.srv = &http.Server{Handler: mux}
	go e.srv.Serve(tls.NewListener(ln, transfer.ServerTLS(e.creds)))
	t.Cleanup(func() { e.srv.Close() })
	e.addr = ln.Addr().String()
	return e
}

func (e *testEdge) write(rel string) {
	e.t.Helper()
	p := filepath.Join(e.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("content of "+rel), 0o644); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.sc.Scan(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *testEdge) routeEdge() apiv1.RouteEdge {
	return apiv1.RouteEdge{NodeID: e.id, SiteID: e.site, Host: e.host, Address: e.addr, State: apiv1.TargetServing}
}

type world struct {
	t       *testing.T
	ca      *testCA
	lookup  *Lookup
	snap    *fakeSnap
	contact atomic.Int64 // unix nanos of the last controller contact
	edges   []*testEdge
	stop    func()
}

func newWorld(t *testing.T, fallback bool, edges func(ca *testCA, lookupID string) []*testEdge, opts ...func(*Lookup)) *world {
	t.Helper()
	w := &world{t: t, ca: newCA(t), snap: &fakeSnap{}}
	lid := apiv1.NewID(apiv1.PrefixNode)
	w.edges = edges(w.ca, lid)
	route := apiv1.NodeRoute{RouteID: testRoute, Revision: 1, Hostname: "sfo.cdn.mysite.com", SiteID: siteSFO,
		Strategy: apiv1.StrategyLeastConnections, ServiceID: testService, ServiceRevision: 1, PathPrefix: "/share/test/",
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, ShareID: testShare, IndexDocument: "index.html",
		Exclusions: []string{"*.tmp"}, PolicyTTLSeconds: 60}
	if fallback {
		route.FallbackSiteID = siteLAX
	}
	for _, e := range w.edges {
		route.Edges = append(route.Edges, e.routeEdge())
	}
	w.snap.update(func(s *apiv1.ClusterSnapshot) { s.Routes = []apiv1.NodeRoute{route} })
	w.contact.Store(time.Now().UnixNano())
	w.lookup = &Lookup{Snapshots: w.snap, Creds: w.ca.creds(t, lid), IndexPath: filepath.Join(t.TempDir(), IndexFile),
		LastContact: func() time.Time { return time.Unix(0, w.contact.Load()) },
		ProbeEvery:  50 * time.Millisecond, HealthTTL: 500 * time.Millisecond, SyncEvery: 50 * time.Millisecond, IndexTTL: 3 * time.Second}
	for _, o := range opts {
		o(w.lookup)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.lookup.Run(ctx) }()
	w.stop = func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(w.stop)
	<-w.lookup.Ready()
	return w
}

// get asks the lookup for url (Host taken from it).
func (w *world) get(method, rawURL string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, rawURL, nil)
	rec := httptest.NewRecorder()
	w.lookup.Handler().ServeHTTP(rec, req)
	return rec
}

func (w *world) waitStatus(want int, rawURL string) *httptest.ResponseRecorder {
	w.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec := w.get("GET", rawURL)
		if rec.Code == want {
			return rec
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("GET %s: want %d, got %d %s", rawURL, want, rec.Code, rec.Body.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitReady waits until every edge was probed and its index synced.
func (w *world) waitReady() {
	w.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		w.lookup.mu.Lock()
		ok := len(w.lookup.edges) == len(w.edges)
		for _, h := range w.lookup.edges {
			ok = ok && !h.probedAt.IsZero()
		}
		for _, p := range w.lookup.pairs {
			ok = ok && !p.synced.IsZero() && p.fails == 0
		}
		w.lookup.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatal("lookup never synced its edges")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func location(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("want 307, got %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("redirect cacheable: %q", rec.Header().Get("Cache-Control"))
	}
	return rec.Header().Get("Location")
}

// ---- tests ----

// TestLookupRedirects covers the card 13 behaviors on real edges over
// mutual TLS: SFO answers 307 to an edge host under cdn.mysite.com with
// path and query preserved, only edges holding the file are chosen, 404
// for files no fresh index lists vs 503 when holders exist but none is
// ready, explicit fallback (never without it), health expiry, no loops,
// suspension and controller outage.
func TestLookupRedirects(t *testing.T) {
	var e1, e2, e3 *testEdge
	w := newWorld(t, true, func(ca *testCA, lid string) []*testEdge {
		e1 = newEdge(t, ca, "sfo-edge-01", siteSFO, lid)
		e2 = newEdge(t, ca, "sfo-edge-02", siteSFO, lid)
		e3 = newEdge(t, ca, "lax-edge-01", siteLAX, lid)
		for _, e := range []*testEdge{e1, e2, e3} {
			e.write("image-01.jpg")
			e.write("docs/index.html")
			e.write("a b/ü.jpg")
		}
		e2.write("only-two.jpg")  // hashed placement: one SFO holder
		e3.write("only-lax.jpg")  // only the fallback zone has it
		e1.write("cache.tmp")     // excluded by the share
		e1.load.inFlight.Store(5) // least connections prefers e2, then both
		return []*testEdge{e1, e2, e3}
	})
	w.waitReady()

	rec := w.waitStatus(http.StatusTemporaryRedirect, "http://sfo.cdn.mysite.com/share/test/image-01.jpg?v=2&x=%2F")
	if loc := location(t, rec); loc != "http://sfo-edge-02.cdn.mysite.com/share/test/image-01.jpg?v=2&x=%2F" {
		t.Fatalf("Location %q", loc)
	}
	// The redirects this lookup issued count as connections until the
	// next status report, so a burst spreads over both local edges.
	seen := map[string]bool{}
	for i := 0; i < 60; i++ {
		u, _ := http.NewRequest("GET", location(t, w.get("GET", "http://sfo.cdn.mysite.com/share/test/image-01.jpg")), nil)
		seen[u.URL.Host] = true
		if strings.HasPrefix(u.URL.Host, "lax-") {
			t.Fatal("fallback used while local edges are ready")
		}
	}
	if !seen["sfo-edge-01.cdn.mysite.com"] || !seen["sfo-edge-02.cdn.mysite.com"] {
		t.Fatalf("burst stayed on one edge: %v", seen)
	}
	// Escaped paths are preserved byte for byte.
	if loc := location(t, w.get("GET", "http://sfo.cdn.mysite.com/share/test/a%20b/%C3%BC.jpg")); !strings.HasSuffix(loc, ".cdn.mysite.com/share/test/a%20b/%C3%BC.jpg") {
		t.Fatalf("escaped path changed: %q", loc)
	}
	// Directory requests need the index document on the edge.
	if loc := location(t, w.get("HEAD", "http://sfo.cdn.mysite.com/share/test/docs/")); !strings.HasSuffix(loc, "/share/test/docs/") {
		t.Fatalf("directory redirect %q", loc)
	}
	if loc := location(t, w.get("GET", "http://sfo.cdn.mysite.com/share/test/docs")); !strings.HasSuffix(loc, "/share/test/docs") {
		t.Fatalf("directory without slash %q", loc)
	}
	// Only the edge holding the file.
	for i := 0; i < 5; i++ {
		if loc := location(t, w.get("GET", "http://sfo.cdn.mysite.com/share/test/only-two.jpg")); loc != "http://sfo-edge-02.cdn.mysite.com/share/test/only-two.jpg" {
			t.Fatalf("only-two went to %q", loc)
		}
	}
	// No local holder: the explicit fallback zone serves.
	if loc := location(t, w.get("GET", "http://sfo.cdn.mysite.com/share/test/only-lax.jpg")); loc != "http://lax-edge-01.cdn.mysite.com/share/test/only-lax.jpg" {
		t.Fatalf("fallback went to %q", loc)
	}

	// 404: unknown host, path outside the prefix, absent, hidden, excluded.
	for _, u := range []string{
		"http://cdn.mysite.com/share/test/image-01.jpg",
		"http://sfo-edge-01.cdn.mysite.com/share/test/image-01.jpg", // an edge host is no zone: no loop
		"http://sfo.cdn.mysite.com/other/image-01.jpg",
		"http://sfo.cdn.mysite.com/share/test/missing.jpg",
		"http://sfo.cdn.mysite.com/share/test/.eridian-partial-x",
		"http://sfo.cdn.mysite.com/share/test/cache.tmp",
	} {
		if rec := w.get("GET", u); rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: want 404, got %d %s", u, rec.Code, rec.Body.String())
		}
	}
	if rec := w.get("POST", "http://sfo.cdn.mysite.com/share/test/image-01.jpg"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", rec.Code)
	}

	// e2 stops serving: its only file is held but no holder is ready -> 503
	// (no fallback copy), shared files go to e1.
	e2.load.down.Store(true)
	rec = w.waitStatus(http.StatusServiceUnavailable, "http://sfo.cdn.mysite.com/share/test/only-two.jpg")
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("503 without Retry-After")
	}
	for i := 0; i < 5; i++ {
		if loc := location(t, w.get("GET", "http://sfo.cdn.mysite.com/share/test/image-01.jpg")); !strings.Contains(loc, "sfo-edge-01") {
			t.Fatalf("not-serving edge selected: %q", loc)
		}
	}
	e2.load.down.Store(false)
	w.waitStatus(http.StatusTemporaryRedirect, "http://sfo.cdn.mysite.com/share/test/only-two.jpg")

	// Health expiry: both local edges unreachable -> fallback after the
	// health TTL; the fallback zone is the explicit LAX one only.
	e1.srv.Close()
	e2.srv.Close()
	rec = w.waitStatus(http.StatusTemporaryRedirect, "http://sfo.cdn.mysite.com/share/test/image-01.jpg")
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(location(t, rec), "lax-edge-01"); {
		if time.Now().After(deadline) {
			t.Fatal("unreachable local edges never expired")
		}
		time.Sleep(20 * time.Millisecond)
		rec = w.get("GET", "http://sfo.cdn.mysite.com/share/test/image-01.jpg")
	}
	if rec := w.waitStatus(http.StatusServiceUnavailable, "http://sfo.cdn.mysite.com/share/test/only-two.jpg"); rec.Code != 503 {
		t.Fatal("unreachable only holder")
	}

	// Controller outage: the lookup keeps routing from its last snapshot
	// within the policy TTL, then refuses (503) instead of guessing.
	w.contact.Store(time.Now().Add(-50 * time.Second).UnixNano())
	location(t, w.get("GET", "http://sfo.cdn.mysite.com/share/test/only-lax.jpg"))
	w.contact.Store(time.Now().Add(-2 * time.Minute).UnixNano())
	if rec := w.get("GET", "http://sfo.cdn.mysite.com/share/test/only-lax.jpg"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("stale policy: %d", rec.Code)
	}
	w.contact.Store(time.Now().UnixNano())

	// Unknown contact: the snapshot's generation time counts, unless it is
	// in the future (the clock was set back).
	contact := w.lookup.LastContact
	w.lookup.LastContact = nil
	location(t, w.get("GET", "http://sfo.cdn.mysite.com/share/test/only-lax.jpg"))
	w.snap.mu.Lock()
	w.snap.s.GeneratedAt = time.Now().Add(time.Minute)
	w.snap.mu.Unlock()
	if rec := w.get("GET", "http://sfo.cdn.mysite.com/share/test/only-lax.jpg"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("snapshot from the future: %d", rec.Code)
	}
	w.lookup.LastContact = contact

	// Suspension wins over everything else.
	w.snap.update(func(s *apiv1.ClusterSnapshot) { s.Routes[0].Suspended = apiv1.SuspendedByOperator })
	rec = w.get("GET", "http://sfo.cdn.mysite.com/share/test/only-lax.jpg")
	var env apiv1.ErrorEnvelope
	if rec.Code != http.StatusForbidden || json.Unmarshal(rec.Body.Bytes(), &env) != nil || env.Error.Details["reason"] != string(apiv1.SuspendedByOperator) {
		t.Fatalf("suspended: %d %s", rec.Code, rec.Body.String())
	}
}

// TestLookupLocalOnly: without a fallback zone a file held only by
// another zone is not found locally (404) and an unready local holder
// gives 503; nothing is ever routed outside the site. Before any index
// is fresh the lookup answers 503, not 404.
func TestLookupLocalOnly(t *testing.T) {
	var e1, e3 *testEdge
	w := newWorld(t, false, func(ca *testCA, lid string) []*testEdge {
		e1 = newEdge(t, ca, "sfo-edge-01", siteSFO, lid)
		e3 = newEdge(t, ca, "lax-edge-01", siteLAX, lid)
		return []*testEdge{e1}
	})
	e3.write("only-lax.jpg") // in LAX, but this route has no fallback
	e1.write("image-01.jpg")
	w.waitStatus(http.StatusTemporaryRedirect, "http://sfo.cdn.mysite.com/share/test/image-01.jpg")
	if rec := w.get("GET", "http://sfo.cdn.mysite.com/share/test/only-lax.jpg"); rec.Code != http.StatusNotFound {
		t.Fatalf("other-zone file: %d", rec.Code)
	}
	e1.load.down.Store(true)
	w.waitStatus(http.StatusServiceUnavailable, "http://sfo.cdn.mysite.com/share/test/image-01.jpg")

	// A fresh lookup without any synced index yet: 503 for everything.
	w2 := &Lookup{Snapshots: w.snap, Creds: w.ca.creds(t, apiv1.NewID(apiv1.PrefixNode)), IndexPath: filepath.Join(t.TempDir(), IndexFile),
		LastContact: time.Now}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w2.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	<-w2.Ready()
	rec := httptest.NewRecorder()
	w2.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://sfo.cdn.mysite.com/share/test/missing.jpg", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no index yet: %d", rec.Code)
	}
}

// TestEdgeAuthorization: an edge answers only the lookups listed for its
// services, and accepts redirected requests only for its own edge host
// (destination authorization), never for another edge's host.
func TestEdgeAuthorization(t *testing.T) {
	ca := newCA(t)
	lid := apiv1.NewID(apiv1.PrefixNode)
	e := newEdge(t, ca, "sfo-edge-01", siteSFO, lid)
	call := func(c creds, p string) int {
		tr := &http.Transport{TLSClientConfig: transfer.ClientTLS(c, e.id, time.Now)}
		defer tr.CloseIdleConnections()
		res, err := (&http.Client{Transport: tr}).Get("https://" + e.addr + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := call(ca.creds(t, lid), "/peer/v1/routing/status"); code != http.StatusOK {
		t.Fatalf("listed lookup: %d", code)
	}
	stranger := ca.creds(t, apiv1.NewID(apiv1.PrefixNode))
	for _, p := range []string{"/peer/v1/routing/status", "/peer/v1/routing/shares/" + testShare + "/inventory"} {
		if code := call(stranger, p); code != http.StatusForbidden {
			t.Fatalf("unlisted lookup %s: %d", p, code)
		}
	}
	if code := call(ca.creds(t, lid), "/peer/v1/routing/shares/"+apiv1.NewID(apiv1.PrefixShare)+"/inventory"); code != http.StatusForbidden {
		t.Fatalf("other share: %d", code)
	}

	// The edge content server: its own host is accepted, a sibling's is not.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "image-01.jpg"), []byte("jpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap := &fakeSnap{}
	snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Node = apiv1.NodeIdentity{ID: e.id, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive}
		s.Shares = []apiv1.NodeShare{{ShareID: testShare, Path: dir}}
		s.Services = []apiv1.NodeService{{ServiceID: testService, Name: "t", Revision: 1, Domains: []string{"cdn.example.com"},
			PathPrefix: "/share/test/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, ShareID: testShare,
			PolicyTTLSeconds: 3600, EdgeHosts: []string{"sfo-edge-01.cdn.mysite.com"}, LookupNodeIDs: []string{lid}}}
	})
	edge := &publish.Edge{Snapshots: snap, Shares: shareFolder{dir}, LastContact: time.Now}
	var _ EdgeLoad = edge // publish.Edge reports load and serving state
	for host, want := range map[string]int{"sfo-edge-01.cdn.mysite.com": 200, "sfo-edge-02.cdn.mysite.com": 404, "cdn.example.com": 200} {
		rec := httptest.NewRecorder()
		edge.Handler(apiv1.ListenerHTTP).ServeHTTP(rec, httptest.NewRequest("GET", "http://"+host+"/share/test/image-01.jpg", nil))
		if rec.Code != want {
			t.Fatalf("edge Host %s: want %d, got %d", host, want, rec.Code)
		}
	}
	if ok, reason := edge.ServiceStatus(testService); !ok {
		t.Fatalf("edge status: %s", reason)
	}
}

type shareFolder struct{ dir string }

func (s shareFolder) Share(id string) (apiv1.NodeShare, apiv1.MemberState, bool) {
	return apiv1.NodeShare{ShareID: id, Path: s.dir}, apiv1.MemberActive, id == testShare
}
