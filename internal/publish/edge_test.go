package publish

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

var t0 = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

type fakeSnap struct {
	mu   sync.Mutex
	snap apiv1.ClusterSnapshot
}

func (f *fakeSnap) Snapshot() (apiv1.ClusterSnapshot, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap, f.snap.Revision > 0
}

func (f *fakeSnap) update(fn func(s *apiv1.ClusterSnapshot)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(&f.snap)
	f.snap.Revision++
}

type fakeShares map[string]struct {
	path  string
	state apiv1.MemberState
}

func (f fakeShares) Share(id string) (apiv1.NodeShare, apiv1.MemberState, bool) {
	s, ok := f[id]
	return apiv1.NodeShare{ShareID: id, Path: s.path}, s.state, ok
}

func id(prefix string, n int) string {
	return prefix + "_" + strings.Repeat("0", 25) + string(rune('0'+n))
}

func nodeShare(shareID, path string, excl ...string) apiv1.NodeShare {
	pol := apiv1.DefaultSharePolicy()
	pol.Exclusions = excl
	return apiv1.NodeShare{ShareID: shareID, Name: "s" + shareID[len(shareID)-1:], Role: apiv1.ShareReceiveOnly, Path: path,
		Policy: pol, ShareRevision: 1, MemberRevision: 1}
}

func nodeService(n int, shareID string, domains []string, prefix string, ls ...apiv1.ListenerKind) apiv1.NodeService {
	return apiv1.NodeService{ServiceID: id(apiv1.PrefixService, n), Name: "svc" + string(rune('0'+n)), Revision: 1, Domains: domains,
		PathPrefix: prefix, Listeners: ls, ShareID: shareID, PolicyTTLSeconds: 300}
}

type fixture struct {
	t       *testing.T
	snap    *fakeSnap
	shares  fakeShares
	edge    *Edge
	now     time.Time
	srv     *httptest.Server
	tls     *httptest.Server
	dirA    string
	dirB    string
	outside string
}

func write(t *testing.T, p, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newFixture: share A (svc 1, http, a.example.test, "/", origin "site"
// with index.html) and share B (svc 2, http+https, b.example.test,
// "/files/"), plus share C accepted on the node but never published.
func newFixture(t *testing.T) *fixture {
	root := t.TempDir()
	f := &fixture{t: t, dirA: filepath.Join(root, "a"), dirB: filepath.Join(root, "b"), outside: filepath.Join(root, "outside"), now: t0}
	write(t, filepath.Join(f.dirA, "site", "index.html"), "<h1>A</h1>")
	write(t, filepath.Join(f.dirA, "site", "docs", "guide.txt"), "guide")
	write(t, filepath.Join(f.dirA, "site", "secret.key"), "excluded")
	write(t, filepath.Join(f.dirA, "site", "drafts", "x.txt"), "excluded dir")
	write(t, filepath.Join(f.dirA, "site", inventory.PartialPrefix+"big.bin"), "partial")
	write(t, filepath.Join(f.dirA, "site", ".eridian-state"), "internal")
	write(t, filepath.Join(f.dirA, "root-only.txt"), "outside origin")
	write(t, filepath.Join(f.dirB, "data.bin"), "0123456789abcdef")
	write(t, filepath.Join(root, "c", "c.txt"), "unpublished")
	write(t, filepath.Join(f.outside, "passwd"), "outside share")
	shA, shB, shC := id(apiv1.PrefixShare, 1), id(apiv1.PrefixShare, 2), id(apiv1.PrefixShare, 3)
	svcA := nodeService(1, shA, []string{"a.example.test"}, "/", apiv1.ListenerHTTP)
	svcA.OriginPath, svcA.IndexDocument = "site", "index.html"
	svcB := nodeService(2, shB, []string{"b.example.test"}, "/files/", apiv1.ListenerHTTP, apiv1.ListenerHTTPS)
	f.snap = &fakeSnap{snap: apiv1.ClusterSnapshot{Schema: apiv1.SchemaClusterSnapshot, NodeID: id(apiv1.PrefixNode, 1), Revision: 1, GeneratedAt: t0,
		Node: apiv1.NodeIdentity{ID: id(apiv1.PrefixNode, 1), Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive,
			Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}},
		Shares:   []apiv1.NodeShare{nodeShare(shA, f.dirA, "*.key", "drafts/"), nodeShare(shB, f.dirB), nodeShare(shC, filepath.Join(root, "c"))},
		Services: []apiv1.NodeService{svcA, svcB}}}
	f.shares = fakeShares{shA: {f.dirA, apiv1.MemberActive}, shB: {f.dirB, apiv1.MemberPaused}, shC: {filepath.Join(root, "c"), apiv1.MemberActive}}
	f.edge = &Edge{Snapshots: f.snap, Shares: f.shares, LastContact: func() time.Time { return t0 }, Now: func() time.Time { return f.now }}
	f.srv = httptest.NewServer(f.edge.Handler(apiv1.ListenerHTTP))
	t.Cleanup(f.srv.Close)
	return f
}

type resp struct {
	code int
	body string
	h    http.Header
}

func (f *fixture) do(method, host, path string, hdr ...string) resp {
	f.t.Helper()
	req, err := http.NewRequest(method, f.srv.URL+path, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	req.Host = host
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := cl.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, string(b), res.Header}
}

func TestEdgeServesPublishedContent(t *testing.T) {
	f := newFixture(t)
	if r := f.do("GET", "a.example.test", "/"); r.code != 200 || r.body != "<h1>A</h1>" || !strings.HasPrefix(r.h.Get("Content-Type"), "text/html") {
		t.Fatalf("index: %+v", r)
	}
	if r := f.do("GET", "A.Example.Test:8080", "/docs/guide.txt"); r.code != 200 || r.body != "guide" {
		t.Fatalf("host case/port: %+v", r)
	}
	if r := f.do("GET", "a.example.test", "/docs"); r.code != 301 || r.h.Get("Location") != "/docs/" {
		t.Fatalf("dir redirect: %+v", r)
	}
	if r := f.do("GET", "a.example.test", "/docs/"); r.code != 404 {
		t.Fatalf("dir without index (no listing): %+v", r)
	}
	// HEAD: headers only.
	r := f.do("HEAD", "b.example.test", "/files/data.bin")
	if r.code != 200 || r.body != "" || r.h.Get("Content-Length") != "16" || r.h.Get("Accept-Ranges") != "bytes" || r.h.Get("ETag") == "" {
		t.Fatalf("head: %+v", r)
	}
	etag := r.h.Get("ETag")
	// Ranges: single, suffix, multi, unsatisfiable, If-Range.
	if r := f.do("GET", "b.example.test", "/files/data.bin", "Range", "bytes=2-5"); r.code != 206 || r.body != "2345" || r.h.Get("Content-Range") != "bytes 2-5/16" {
		t.Fatalf("range: %+v", r)
	}
	if r := f.do("GET", "b.example.test", "/files/data.bin", "Range", "bytes=-3"); r.code != 206 || r.body != "def" {
		t.Fatalf("suffix range: %+v", r)
	}
	if r := f.do("GET", "b.example.test", "/files/data.bin", "Range", "bytes=0-0,4-4"); r.code != 206 ||
		!strings.HasPrefix(r.h.Get("Content-Type"), "multipart/byteranges") {
		t.Fatalf("multi range: %+v", r)
	}
	if r := f.do("GET", "b.example.test", "/files/data.bin", "Range", "bytes=99-"); r.code != 416 {
		t.Fatalf("unsatisfiable: %+v", r)
	}
	if r := f.do("GET", "b.example.test", "/files/data.bin", "Range", "bytes=0-1", "If-Range", `"stale"`); r.code != 200 || len(r.body) != 16 {
		t.Fatalf("if-range mismatch must send all: %+v", r)
	}
	if r := f.do("GET", "b.example.test", "/files/data.bin", "If-None-Match", etag); r.code != 304 {
		t.Fatalf("conditional: %+v", r)
	}
	if r := f.do("GET", "b.example.test", "/files"); r.code != 308 || r.h.Get("Location") != "/files/" {
		t.Fatalf("prefix redirect: %+v", r)
	}
	if r := f.do("POST", "b.example.test", "/files/data.bin"); r.code != 405 || r.h.Get("Allow") != "GET, HEAD" {
		t.Fatalf("method: %+v", r)
	}
	if f.edge.InFlight() != 0 {
		t.Fatal("in-flight leak")
	}
}

func TestEdgeIsolationAndConfinement(t *testing.T) {
	f := newFixture(t)
	if err := os.Symlink(filepath.Join(f.outside, "passwd"), filepath.Join(f.dirA, "site", "escape")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	os.Symlink(filepath.Join(f.dirA, "site", "docs", "guide.txt"), filepath.Join(f.dirA, "site", "inner-link"))
	os.Symlink(f.outside, filepath.Join(f.dirA, "site", "escape-dir"))
	for _, c := range []struct{ host, path string }{
		{"unknown.example.test", "/"},               // no service
		{"a.example.test", "/../root-only.txt"},     // outside origin folder
		{"a.example.test", "/%2e%2e/root-only.txt"}, // encoded
		{"a.example.test", "/..%2froot-only.txt"},   // encoded slash
		{"a.example.test", "/docs/..%5c..%5croot-only.txt"},
		{"a.example.test", "//etc/passwd"},
		{"a.example.test", "/escape"},                                 // symlink out of the share
		{"a.example.test", "/escape-dir/passwd"},                      // directory symlink
		{"a.example.test", "/inner-link"},                             // links are refused even inside
		{"a.example.test", "/secret.key"},                             // share exclusion
		{"a.example.test", "/drafts/x.txt"},                           // excluded directory
		{"a.example.test", "/" + inventory.PartialPrefix + "big.bin"}, // transfer in progress
		{"a.example.test", "/.eridian-state"},
		{"a.example.test", "/files/data.bin"}, // share B's path on A's host
		{"b.example.test", "/files/../../a/site/index.html"},
		{"b.example.test", "/index.html"}, // outside B's prefix
		{"a.example.test", "/c.txt"},      // unpublished share C
	} {
		if r := f.do("GET", c.host, c.path); r.code != 404 {
			t.Errorf("%s %s: %d %q", c.host, c.path, r.code, r.body)
		}
	}
	// HTTPS-only binding is not served on the HTTP listener.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[1].Listeners = []apiv1.ListenerKind{apiv1.ListenerHTTPS} })
	if r := f.do("GET", "b.example.test", "/files/data.bin"); r.code != 404 {
		t.Fatalf("https-only on http: %d", r.code)
	}
}

func TestEdgeGates(t *testing.T) {
	f := newFixture(t)
	ok := func(want int) {
		t.Helper()
		if r := f.do("GET", "a.example.test", "/docs/guide.txt"); r.code != want {
			t.Fatalf("want %d, got %d %s", want, r.code, r.body)
		} else if want == 503 && r.h.Get("Retry-After") == "" {
			t.Fatal("503 without Retry-After")
		}
	}
	ok(200)
	for _, c := range []struct {
		name string
		fn   func(n *apiv1.NodeIdentity)
	}{
		{"held", func(n *apiv1.NodeIdentity) { n.Delivery = apiv1.DeliveryHeld }},
		{"draining", func(n *apiv1.NodeIdentity) { n.Delivery = apiv1.DeliveryDraining }},
		{"maintenance", func(n *apiv1.NodeIdentity) { n.Maintenance = true }},
		{"revoked", func(n *apiv1.NodeIdentity) { n.Membership = apiv1.MembershipRevoked; n.Delivery = apiv1.DeliveryHeld }},
	} {
		prev := f.snap.snap.Node
		f.snap.update(func(s *apiv1.ClusterSnapshot) { c.fn(&s.Node) })
		ok(503)
		f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Node = prev })
		ok(200)
	}

	// Stale policy: no controller contact for longer than the TTL.
	f.now = t0.Add(299 * time.Second)
	ok(200)
	f.now = t0.Add(301 * time.Second)
	ok(503)
	f.edge.LastContact = func() time.Time { return f.now.Add(-time.Second) }
	ok(200)
	// Without a known contact the snapshot's generation time counts, unless
	// it is in the future (the clock was set back).
	f.edge.LastContact = func() time.Time { return time.Time{} }
	ok(503)
	f.now = t0.Add(-time.Minute)
	ok(503)
	f.now = t0.Add(time.Minute)
	ok(200)

	// The node's folder is rejected or unavailable: nothing served.
	shA := id(apiv1.PrefixShare, 1)
	for _, st := range []apiv1.MemberState{apiv1.MemberRejected, apiv1.MemberUnavailable, apiv1.MemberPending} {
		f.shares[shA] = struct {
			path  string
			state apiv1.MemberState
		}{f.dirA, st}
		ok(503)
	}
	delete(f.shares, shA)
	ok(503)
	f.shares[shA] = struct {
		path  string
		state apiv1.MemberState
	}{f.dirA, apiv1.MemberActive}
	ok(200)

	// Unpublished: a new snapshot without the service stops it at once.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services = s.Services[1:] })
	ok(404)

	// No local shares (edge without agent role): nothing served.
	e := &Edge{Snapshots: f.snap, Now: f.edge.Now}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/files/data.bin", nil)
	req.Host = "b.example.test"
	e.Handler(apiv1.ListenerHTTP).ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Fatalf("no shares: %d", rec.Code)
	}
}

func TestEdgeInFlight(t *testing.T) {
	f := newFixture(t)
	big := strings.Repeat("x", 32<<20) // more than loopback socket buffers
	write(t, filepath.Join(f.dirB, "big.bin"), big)
	req, _ := http.NewRequest("GET", f.srv.URL+"/files/big.bin", nil)
	req.Host = "b.example.test"
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1)
	if _, err := res.Body.Read(buf); err != nil {
		t.Fatal(err)
	}
	if f.edge.InFlight() != 1 {
		t.Fatalf("in flight while streaming: %d", f.edge.InFlight())
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	for deadline := time.Now().Add(5 * time.Second); f.edge.InFlight() != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("in-flight not released")
		}
	}
}

func selfSigned(t *testing.T, dir, name string, dns ...string) CertFile {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: dns[0]}, DNSNames: dns,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalPKCS8PrivateKey(key)
	cf := CertFile{CertFile: filepath.Join(dir, name+".crt"), KeyFile: filepath.Join(dir, name+".key")}
	os.WriteFile(cf.CertFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(cf.KeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600)
	return cf
}

func TestEdgeTLS(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	cfg, err := TLSConfig([]CertFile{selfSigned(t, dir, "a", "a.example.test"), selfSigned(t, dir, "b", "*.example.org", "b.example.test")})
	if err != nil {
		t.Fatal(err)
	}
	// Not httptest.StartTLS: it adds a default certificate, which Go uses
	// for handshakes without SNI.
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: f.edge.Handler(apiv1.ListenerHTTPS), ErrorLog: log.New(io.Discard, "", 0)}
	go srv.Serve(ln)
	defer srv.Close()
	base := "https://" + ln.Addr().String()
	get := func(sni, host, path string) (int, error) {
		cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{ServerName: sni, InsecureSkipVerify: true}}}
		req, _ := http.NewRequest("GET", base+path, nil)
		req.Host = host
		res, err := cl.Do(req)
		if err != nil {
			return 0, err
		}
		res.Body.Close()
		if sni != "" && res.TLS != nil {
			if err := res.TLS.PeerCertificates[0].VerifyHostname(sni); err != nil {
				return 0, err
			}
		}
		return res.StatusCode, nil
	}
	if code, err := get("b.example.test", "b.example.test", "/files/data.bin"); err != nil || code != 200 {
		t.Fatalf("https: %d %v", code, err)
	}
	// Service A is bound to http only.
	if code, err := get("a.example.test", "a.example.test", "/"); err != nil || code != 404 {
		t.Fatalf("http-only on https: %d %v", code, err)
	}
	// Host must match SNI.
	if code, err := get("a.example.test", "b.example.test", "/files/data.bin"); err != nil || code != 421 {
		t.Fatalf("misdirected: %d %v", code, err)
	}
	// Unknown names and no SNI fail the handshake.
	if _, err := get("evil.example.net", "evil.example.net", "/"); err == nil {
		t.Fatal("handshake for unknown name succeeded")
	}
	// Without SNI (IP address) the server aborts the handshake; with TLS 1.3
	// the client sees that on its first read.
	conn, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{InsecureSkipVerify: true})
	if err == nil {
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		conn.Write([]byte("GET / HTTP/1.1\r\nHost: b.example.test\r\n\r\n"))
		_, err = conn.Read(make([]byte, 64))
		conn.Close()
	}
	if err == nil {
		t.Fatal("handshake without SNI succeeded")
	}
	if !covers([]string{"*.example.org"}, "x.example.org") || covers([]string{"*.example.org"}, "a.b.example.org") || covers([]string{"*.example.org"}, "example.org") {
		t.Fatal("wildcard matching")
	}
	if _, err := TLSConfig([]CertFile{{CertFile: filepath.Join(dir, "missing.crt"), KeyFile: filepath.Join(dir, "missing.key")}}); err == nil {
		t.Fatal("missing certificate accepted")
	}
}
