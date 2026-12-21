package publish

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/transfer"
)

// ---- node certificates ----

type syncCA struct {
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
}

func newSyncCA(t *testing.T) *syncCA {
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
	return &syncCA{key: k, cert: c}
}

// syncCreds mirrors an enrolled node: CN = node ID, client auth only.
type syncCreds struct {
	cert *tls.Certificate
	ca   *x509.Certificate
	id   string
}

func (c syncCreds) PeerCredentials() (*tls.Certificate, *x509.Certificate, string, bool) {
	return c.cert, c.ca, c.id, c.cert != nil
}

func (ca *syncCA) creds(t *testing.T, id string) syncCreds {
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
	return syncCreds{cert: &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}, ca: ca.cert, id: id}
}

// ---- three edges in three sites ----

type syncEdge struct {
	id, site string
	creds    syncCreds
	snap     *fakeSnap
	proxy    *Proxy
	edge     *Edge
	cs       *CacheSync
	srv      *httptest.Server // client-facing
	addr     string           // peer listener
}

type syncCluster struct {
	t     *testing.T
	ca    *syncCA
	edges []*syncEdge
	svc   apiv1.NodeService
}

func syncPolicy() *apiv1.CachePolicy {
	p := policy(0)
	p.Sync = &apiv1.CacheSync{Mode: apiv1.CacheSyncPush, MaxObjectBytes: 1 << 20, MinTTLSeconds: 60}
	return p
}

func newSyncCluster(t *testing.T, originURL string, n int) *syncCluster {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	c := &syncCluster{t: t, ca: newSyncCA(t)}
	c.svc = proxyService(4, "cdn.example.test", "/v/", syncPolicy(), upstream("o", originURL)) // 4: a well-formed ID
	for range n {
		// Real IDs: peer certificates carry them and are checked.
		e := &syncEdge{id: apiv1.NewID(apiv1.PrefixNode), site: apiv1.NewID(apiv1.PrefixSite)}
		e.creds = c.ca.creds(t, e.id)
		e.snap = &fakeSnap{}
		e.proxy = &Proxy{Dir: t.TempDir(), Allow: loopback, Snapshots: e.snap}
		e.edge = &Edge{Snapshots: e.snap, Proxy: e.proxy, LastContact: time.Now}
		e.cs = &CacheSync{Creds: e.creds, Snapshots: e.snap, Edge: e.edge}
		e.proxy.Sync = e.cs
		e.srv = httptest.NewServer(e.edge.Handler(apiv1.ListenerHTTP))
		t.Cleanup(e.srv.Close)
		mux := http.NewServeMux()
		e.cs.Routes(mux)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		hs := &http.Server{Handler: mux}
		go hs.Serve(tls.NewListener(ln, transfer.ServerTLS(e.creds)))
		t.Cleanup(func() { hs.Close() })
		e.addr = ln.Addr().String()
		go e.cs.Run(ctx)
		c.edges = append(c.edges, e)
	}
	t.Cleanup(func() {
		cancel()
		for _, e := range c.edges {
			e.proxy.bg.Wait()
		}
	})
	c.publish(func(*apiv1.NodeService) {})
	for _, e := range c.edges {
		waitFor(t, "cache sync running", func() bool { e.cs.mu.Lock(); defer e.cs.mu.Unlock(); return e.cs.ctx != nil })
	}
	return c
}

// publish delivers the service (after mod) to every edge with the others
// as its cache sync peers.
func (c *syncCluster) publish(mod func(*apiv1.NodeService)) {
	mod(&c.svc)
	for _, e := range c.edges {
		sv := c.svc
		sv.CacheSyncPeers = nil
		for _, o := range c.edges {
			if o != e {
				sv.CacheSyncPeers = append(sv.CacheSyncPeers, apiv1.CacheSyncPeer{NodeID: o.id, Name: o.id[len(o.id)-1:], SiteID: o.site, Address: o.addr})
			}
		}
		e.snap.update(func(s *apiv1.ClusterSnapshot) {
			s.Schema, s.NodeID, s.GeneratedAt = apiv1.SchemaClusterSnapshot, e.id, time.Now()
			s.Node = apiv1.NodeIdentity{ID: e.id, SiteID: e.site, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive,
				Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}}
			s.Services = []apiv1.NodeService{sv}
		})
	}
}

func (e *syncEdge) get(t *testing.T, path string, hdr ...string) resp {
	t.Helper()
	req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
	req.Host = "cdn.example.test"
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{code: res.StatusCode, body: string(b), h: res.Header}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func counters(e *syncEdge) apiv1.CacheCounters { return e.proxy.CacheCounters() }

// TestCacheSyncThreeSites: a fill at edge A reaches B and C (other sites)
// as synced entries served as HIT with X-Cache-Fill: peer without an
// origin request, with A's expiry; receivers never announce again; a
// purge removes the synced copies; private, cookie and authorized answers
// are not synced.
func TestCacheSyncThreeSites(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cookie.txt":
			w.Header().Set("Set-Cookie", "sid=1")
			w.Header().Set("Cache-Control", "max-age=300")
		case "/private.txt":
			w.Header().Set("Cache-Control", "private, max-age=300")
		default:
			w.Header().Set("Cache-Control", "max-age=300")
			w.Header().Set("ETag", `"v1"`)
		}
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "body of %s", r.URL.Path)
	})
	c := newSyncCluster(t, o.URL, 3)
	a, b, cc := c.edges[0], c.edges[1], c.edges[2]

	r := a.get(t, "/v/a.txt")
	if r.code != 200 || r.h.Get("X-Cache") != "MISS" || r.body != "body of /a.txt" {
		t.Fatalf("A: %d %q %v", r.code, r.body, r.h)
	}
	waitFor(t, "B and C to store the synced entry", func() bool { return counters(b).SyncIn == 1 && counters(cc).SyncIn == 1 })
	for _, e := range []*syncEdge{b, cc} {
		r := e.get(t, "/v/a.txt")
		if r.code != 200 || r.body != "body of /a.txt" || r.h.Get("X-Cache") != "HIT" || r.h.Get(apiv1.HeaderCacheFill) != "peer" ||
			r.h.Get("Etag") != `"v1"` || r.h.Get("Content-Type") != "text/plain" {
			t.Fatalf("%s: %d %q %v", e.id, r.code, r.body, r.h)
		}
	}
	if o.count() != 1 {
		t.Fatalf("origin requests %d, want 1", o.count())
	}
	// Expiry preserved, never extended.
	key := cacheKey(&c.svc, "a.txt", "", http.Header{})
	ma, _ := a.proxy.cache.get(key, time.Now())
	for _, e := range []*syncEdge{b, cc} {
		m, ok := e.proxy.cache.get(key, time.Now())
		if !ok || !m.Synced || !m.FreshTill.Equal(ma.FreshTill) || m.Mark != ma.Mark {
			t.Fatalf("%s entry %+v, announcer %+v", e.id, m, ma)
		}
	}
	// Telemetry; no echo from receivers.
	if ka, kb := counters(a), counters(b); ka.SyncOut != 2 || kb.SyncOut != 0 || counters(cc).SyncOut != 0 || kb.PeerHits != 1 || ka.SyncDropped != 0 {
		t.Fatalf("counters A %+v B %+v", ka, kb)
	}
	// The same key and ETag is not announced twice while fresh.
	info := fillInfo{objPath: "a.txt", shared: true, header: http.Header{}, sha256: strings.Repeat("0", 64)}
	a.cs.filled(&c.svc, ma, info)
	a.cs.mu.Lock()
	queued := len(a.cs.out[b.id].jobs)
	a.cs.mu.Unlock()
	if queued != 0 {
		t.Fatalf("duplicate announcement queued")
	}

	// Not synced: Set-Cookie and private answers (never stored) and fills
	// for requests with credentials.
	a.get(t, "/v/cookie.txt")
	a.get(t, "/v/private.txt")
	if r := a.get(t, "/v/auth.txt", "Authorization", "Bearer x"); r.h.Get("X-Cache") != "MISS" {
		t.Fatalf("auth fill: %v", r.h)
	}
	before := o.count()
	for _, p := range []string{"/v/cookie.txt", "/v/private.txt", "/v/auth.txt"} {
		if r := b.get(t, p); r.h.Get(apiv1.HeaderCacheFill) != "" || r.h.Get("X-Cache") == "HIT" {
			t.Fatalf("%s synced: %v", p, r.h)
		}
	}
	if o.count() != before+3 || counters(a).SyncOut != 2 {
		t.Fatalf("origin %d (want %d), A out %d", o.count(), before+3, counters(a).SyncOut)
	}

	// A purge clears the synced copies: C fetches from the origin again.
	c.publish(func(s *apiv1.NodeService) {
		s.PurgeSeq, s.Purges = 1, []apiv1.NodePurge{{Seq: 1, Paths: []string{"/v/a.txt"}}}
	})
	before = o.count()
	if r := cc.get(t, "/v/a.txt"); r.h.Get("X-Cache") != "MISS" || r.h.Get(apiv1.HeaderCacheFill) != "" {
		t.Fatalf("C after purge: %v", r.h)
	}
	if o.count() != before+1 {
		t.Fatalf("purged synced entry served")
	}
}

// TestCacheSyncRejects: unknown announcers and digest mismatches never
// reach the cache.
func TestCacheSyncRejects(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=300")
		fmt.Fprintf(w, "body of %s", r.URL.Path)
	})
	c := newSyncCluster(t, o.URL, 2)
	a, b := c.edges[0], c.edges[1]

	// A filled with credentials: stored, not announced.
	a.get(t, "/v/b.txt", "Authorization", "Bearer x")
	key := cacheKey(&c.svc, "b.txt", "", http.Header{})
	m, ok := a.proxy.cache.get(key, time.Now())
	if !ok {
		t.Fatal("A did not store")
	}
	ann := apiv1.CacheAnnounce{Schema: apiv1.SchemaCacheAnnounce, ServiceID: c.svc.ServiceID, Key: key, Path: "/v/b.txt",
		ObjectPath: "b.txt", Size: m.Size, SHA256: strings.Repeat("ab", 32), Header: m.Header,
		StoredAt: m.StoredAt, ExpiresAt: m.FreshTill, PurgeMark: m.Mark}
	body, _ := json.Marshal(ann)

	// An enrolled node that is not a cache sync peer of the service.
	stranger := c.ca.creds(t, apiv1.NewID(apiv1.PrefixNode))
	post := func(cr transfer.Credentials) int {
		cl := &http.Client{Transport: &http.Transport{TLSClientConfig: transfer.ClientTLS(cr, b.id, time.Now)}}
		res, err := cl.Post("https://"+b.addr+apiv1.PeerCacheAnnouncePath, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := post(stranger); code != http.StatusForbidden {
		t.Fatalf("stranger announce: %d", code)
	}
	// Nor may it read objects.
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: transfer.ClientTLS(stranger, a.id, time.Now)}}
	res, err := cl.Get("https://" + a.addr + apiv1.PeerCacheObjectsPath + c.svc.ServiceID + "/" + key)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("stranger object read: %d", res.StatusCode)
	}

	// A peer announcing a digest its body does not match: pulled, rejected.
	if code := post(a.creds); code != http.StatusAccepted {
		t.Fatalf("peer announce: %d", code)
	}
	waitFor(t, "B to drop the mismatching pull", func() bool { return counters(b).SyncDropped == 1 })
	if _, ok := b.proxy.cache.get(key, time.Now()); ok || counters(b).SyncIn != 0 {
		t.Fatal("entry with a wrong digest stored")
	}
	// The right digest is stored.
	f, _, _ := a.proxy.cache.open(key)
	sum := sha256.New()
	io.Copy(sum, f)
	f.Close()
	ann.SHA256 = hex.EncodeToString(sum.Sum(nil))
	body, _ = json.Marshal(ann)
	if code := post(a.creds); code != http.StatusAccepted {
		t.Fatalf("peer announce: %d", code)
	}
	waitFor(t, "B to store", func() bool { return counters(b).SyncIn == 1 })
}

func TestCacheSyncFilters(t *testing.T) {
	now := t0
	svc := proxyService(1, "cdn.example.test", "/v/", syncPolicy(), upstream("o", "http://127.0.0.1:1"))
	svc.Cache.KeyHeaders = []string{"Accept-Language"}
	base := func() (cacheMeta, fillInfo) {
		return cacheMeta{Key: strings.Repeat("a", 64), Size: 10, FreshTill: now.Add(5 * time.Minute), Header: http.Header{}},
			fillInfo{shared: true, header: http.Header{"Cache-Control": {"max-age=300"}}}
	}
	if m, f := base(); !must(syncable(&svc, &m, &f, now)) {
		t.Fatal("plain fill not syncable")
	}
	for name, mod := range map[string]func(*apiv1.NodeService, *cacheMeta, *fillInfo){
		"off":      func(s *apiv1.NodeService, _ *cacheMeta, _ *fillInfo) { s.Cache = policy(0) },
		"synced":   func(_ *apiv1.NodeService, m *cacheMeta, _ *fillInfo) { m.Synced = true },
		"auth":     func(_ *apiv1.NodeService, _ *cacheMeta, f *fillInfo) { f.shared = false },
		"cookie":   func(_ *apiv1.NodeService, _ *cacheMeta, f *fillInfo) { f.header.Set("Set-Cookie", "a=1") },
		"private":  func(_ *apiv1.NodeService, _ *cacheMeta, f *fillInfo) { f.header.Set("Cache-Control", "private") },
		"no-store": func(_ *apiv1.NodeService, _ *cacheMeta, f *fillInfo) { f.header.Set("Cache-Control", "no-store") },
		"vary": func(_ *apiv1.NodeService, _ *cacheMeta, f *fillInfo) {
			f.header.Set("Vary", "Accept-Language, User-Agent")
		},
		"vary star":    func(_ *apiv1.NodeService, _ *cacheMeta, f *fillInfo) { f.header.Set("Vary", "*") },
		"too large":    func(_ *apiv1.NodeService, m *cacheMeta, _ *fillInfo) { m.Size = 2 << 20 },
		"short expiry": func(_ *apiv1.NodeService, m *cacheMeta, _ *fillInfo) { m.FreshTill = now.Add(59 * time.Second) },
	} {
		s := svc
		c := *svc.Cache
		s.Cache = &c
		m, f := base()
		mod(&s, &m, &f)
		if ok, _ := syncable(&s, &m, &f, now); ok {
			t.Errorf("%s: syncable", name)
		}
	}
	if m, f := base(); true {
		f.header.Set("Vary", "Accept-Encoding, Accept-Language")
		if !must(syncable(&svc, &m, &f, now)) {
			t.Error("Vary on key headers refused")
		}
	}

	// Receiver: the purge floor and later purges apply to the announced
	// mark; expiry and size limits apply; the key must match.
	cs := &CacheSync{Now: func() time.Time { return now }}
	key := cacheKey(&svc, "a.txt", "", http.Header{})
	ann := func() apiv1.CacheAnnounce {
		return apiv1.CacheAnnounce{Key: key, Path: "/v/a.txt", ObjectPath: "a.txt", Size: 10, StoredAt: now,
			ExpiresAt: now.Add(5 * time.Minute), PurgeMark: 3, Header: http.Header{}}
	}
	svc.PurgeSeq, svc.PurgeFloor = 5, 2
	svc.Purges = []apiv1.NodePurge{{Seq: 4, Prefixes: []string{"/v/old/"}}}
	if a := ann(); cs.storable(&svc, &a, now) != "" {
		t.Fatalf("storable: %s", cs.storable(&svc, &a, now))
	}
	for name, mod := range map[string]func(*apiv1.CacheAnnounce){
		"floor":    func(a *apiv1.CacheAnnounce) { a.PurgeMark = 1 },
		"ahead":    func(a *apiv1.CacheAnnounce) { a.PurgeMark = 6 },
		"key":      func(a *apiv1.CacheAnnounce) { a.Query = "x=1" },
		"mismatch": func(a *apiv1.CacheAnnounce) { a.Path = "/v/b.txt" },
		"expiry":   func(a *apiv1.CacheAnnounce) { a.ExpiresAt = now.Add(time.Second) },
		"size":     func(a *apiv1.CacheAnnounce) { a.Size = 2 << 20 },
		"private":  func(a *apiv1.CacheAnnounce) { a.Header.Set("Cache-Control", "private") },
		"outside":  func(a *apiv1.CacheAnnounce) { a.Path = "/w/a.txt" },
	} {
		a := ann()
		mod(&a)
		if cs.storable(&svc, &a, now) == "" {
			t.Errorf("%s: storable", name)
		}
	}
	a := ann()
	a.Path, a.ObjectPath = "/v/old/x.txt", "old/x.txt"
	a.Key = cacheKey(&svc, a.ObjectPath, "", http.Header{})
	if cs.storable(&svc, &a, now) != "purged" {
		t.Error("later prefix purge not applied")
	}
}

func must(ok bool, _ string) bool { return ok }

// TestCacheSyncQueueDropsOldest: a full per-peer queue drops its oldest
// announcement and counts it.
func TestCacheSyncQueueDropsOldest(t *testing.T) {
	cs := &CacheSync{QueueLimit: 2}
	cs.init()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	block := make(chan struct{})
	cs.mu.Lock()
	cs.ctx = ctx
	cs.mu.Unlock()
	var ran []string
	fn := func(_ context.Context, j syncJob) { <-block; ran = append(ran, j.ann.Key) }
	peer := apiv1.CacheSyncPeer{NodeID: id(apiv1.PrefixNode, 2)}
	queued := func() int { cs.mu.Lock(); defer cs.mu.Unlock(); return len(cs.out[peer.NodeID].jobs) }
	for i, k := range []string{"k1", "k2", "k3", "k4"} {
		cs.enqueue(false, syncJob{peer: peer, ann: apiv1.CacheAnnounce{Key: k}}, fn)
		if i == 0 {
			waitFor(t, "the worker to take k1", func() bool { return queued() == 0 })
		}
	}
	// k1 is running; k2 was dropped for k4.
	close(block)
	cs.wg.Wait()
	if _, _, dropped := cs.Counters(); dropped != 1 || strings.Join(ran, ",") != "k1,k3,k4" {
		t.Fatalf("dropped %d ran %v", dropped, ran)
	}
}
