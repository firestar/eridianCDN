package routing

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/publish"
)

// serverCert issues a server certificate for names from ca (PEM).
func (ca *testCA) serverCert(t *testing.T, names ...string) (certPEM, keyPEM string) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(mrand.Int64N(1 << 60)), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, k.Public(), ca.key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalPKCS8PrivateKey(k)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}))
}

// serveTLS runs the lookup handler on an HTTPS listener with ServerTLS.
func (w *world) serveTLS(files []publish.CertFile) string {
	w.t.Helper()
	tc, err := w.lookup.ServerTLS(files)
	if err != nil {
		w.t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		w.t.Fatal(err)
	}
	srv := &http.Server{Handler: w.lookup.Handler()}
	go srv.Serve(tls.NewListener(ln, tc))
	w.t.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

// httpsClient dials addr for every host, verifying against the test CA
// with SNI = the URL host; redirects are not followed.
func (w *world) httpsClient(addr string) *http.Client {
	pool := x509.NewCertPool()
	pool.AddCert(w.ca.cert)
	d := &net.Dialer{Timeout: 2 * time.Second}
	return &http.Client{Timeout: 5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return d.DialContext(ctx, network, addr)
			}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// handshake attempts a TLS handshake with SNI name (verification off: the
// question is whether the lookup presents a certificate at all).
func handshake(addr, name string) error {
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, &tls.Config{ServerName: name, InsecureSkipVerify: true})
	if err == nil {
		c.Close()
	}
	return err
}

// TestLookupHTTPS (card 13b): a zone request over HTTPS (SNI = zone
// hostname) gets the route's delivered certificate and a 307 to an https
// edge host; handshakes for other names (another domain, an edge host the
// wildcard certificate also covers, no SNI) and for zones whose service
// does not bind https are refused; Host differing from SNI is 421; local
// lookup.certificates files work without a delivered certificate.
func TestLookupHTTPS(t *testing.T) {
	var e1 *testEdge
	w := newWorld(t, false, func(ca *testCA, lid string) []*testEdge {
		e1 = newEdge(t, ca, "sfo-edge-01", siteSFO, lid)
		e1.write("image-01.jpg")
		return []*testEdge{e1}
	})
	crt := apiv1.NewID(apiv1.PrefixCertificate)
	// Wildcard: covers the zone hostname and the edge host alike, so the
	// SNI filter (not the certificate) must keep edge names out.
	cp, kp := w.ca.serverCert(t, "*.cdn.mysite.com")
	otherCP, otherKP := w.ca.serverCert(t, "www.example.org")
	w.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Routes[0].Listeners = []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS}
		s.Routes[0].CertificateID = crt
		s.Certificates = []apiv1.NodeCertificate{
			{CertificateID: apiv1.NewID(apiv1.PrefixCertificate), Version: 1, Fingerprint: "other", CertificatePEM: otherCP, PrivateKeyPEM: otherKP},
			{CertificateID: crt, Version: 1, Fingerprint: "zone", CertificatePEM: cp, PrivateKeyPEM: kp},
		}
	})
	w.waitReady()
	addr := w.serveTLS(nil)
	cl := w.httpsClient(addr)

	const zoneURL = "https://sfo.cdn.mysite.com/share/test/image-01.jpg?v=2"
	var res *http.Response
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var err error
		res, err = cl.Get(zoneURL)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode == http.StatusTemporaryRedirect || time.Now().After(deadline) {
			break
		}
	}
	if res.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("https zone request: %d", res.StatusCode)
	}
	if loc := res.Header.Get("Location"); loc != "https://sfo-edge-01.cdn.mysite.com/share/test/image-01.jpg?v=2" {
		t.Fatalf("Location %q", loc)
	}
	if res.TLS == nil || res.TLS.PeerCertificates[0].DNSNames[0] != "*.cdn.mysite.com" {
		t.Fatal("route certificate not presented")
	}

	// Repeated handshakes for the zone keep working (new connections).
	for range 3 {
		if err := handshake(addr, "sfo.cdn.mysite.com"); err != nil {
			t.Fatalf("repeat handshake: %v", err)
		}
	}
	// SNI must be a zone hostname of an https route.
	for _, name := range []string{"www.example.org", "sfo-edge-01.cdn.mysite.com", "lax.cdn.mysite.com", ""} {
		if err := handshake(addr, name); err == nil {
			t.Fatalf("handshake for SNI %q accepted", name)
		}
	}
	if _, err := cl.Get("https://www.example.org/share/test/image-01.jpg"); err == nil {
		t.Fatal("request with foreign SNI succeeded")
	}

	// Host differing from SNI: 421 (no fronting another name).
	req, _ := http.NewRequest("GET", zoneURL, nil)
	req.Host = "sfo-edge-01.cdn.mysite.com"
	if res, err := cl.Do(req); err != nil || res.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("Host/SNI mismatch: %v %v", res, err)
	} else {
		res.Body.Close()
	}

	// A zone whose service binds http only is refused over TLS (no
	// downgrade from https to an http edge).
	w.snap.update(func(s *apiv1.ClusterSnapshot) { s.Routes[0].Listeners = []apiv1.ListenerKind{apiv1.ListenerHTTP} })
	if err := handshake(addr, "sfo.cdn.mysite.com"); err == nil {
		t.Fatal("http-only zone accepted over TLS")
	}

	// Local files only: no delivered certificate, lookup.certificates
	// covering the zone hostname.
	dir := t.TempDir()
	fcp, fkp := w.ca.serverCert(t, "sfo.cdn.mysite.com")
	files := []publish.CertFile{{CertFile: filepath.Join(dir, "c.pem"), KeyFile: filepath.Join(dir, "k.pem")}}
	if os.WriteFile(files[0].CertFile, []byte(fcp), 0o600) != nil || os.WriteFile(files[0].KeyFile, []byte(fkp), 0o600) != nil {
		t.Fatal("write cert files")
	}
	w.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Routes[0].Listeners = []apiv1.ListenerKind{apiv1.ListenerHTTPS}
		s.Routes[0].CertificateID = ""
		s.Certificates = nil
	})
	addr2 := w.serveTLS(files)
	res, err := w.httpsClient(addr2).Get(zoneURL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusTemporaryRedirect || !strings.HasPrefix(res.Header.Get("Location"), "https://sfo-edge-01.cdn.mysite.com/") {
		t.Fatalf("local file certificate: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	if err := handshake(addr2, "sfo-edge-01.cdn.mysite.com"); err == nil {
		t.Fatal("edge host accepted with local files")
	}

	// A local file that does not load fails the listener at start.
	if _, err := w.lookup.ServerTLS([]publish.CertFile{{CertFile: filepath.Join(dir, "missing.pem"), KeyFile: files[0].KeyFile}}); err == nil {
		t.Fatal("missing certificate file accepted")
	}
}

// TestChooseUnknownIndex (card 13b): when fresh indexes lack the file but
// a serving, healthy edge's index is unknown or expired, the answer is
// 503 (the file may be there), not 404; an unreachable edge's unknown
// index does not hold the answer back.
func TestChooseUnknownIndex(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	l := &Lookup{HealthTTL: 15 * time.Second, ProbeEvery: 5 * time.Second, IndexTTL: 2 * time.Minute, Now: func() time.Time { return now }}
	l.init()
	svc, share := apiv1.NewID(apiv1.PrefixService), apiv1.NewID(apiv1.PrefixShare)
	a, b := apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode)
	rt := &lroute{r: apiv1.NodeRoute{RouteID: apiv1.NewID(apiv1.PrefixZone), SiteID: siteSFO,
		Strategy: apiv1.StrategyLeastConnections, ServiceID: svc, ShareID: share,
		Edges: []apiv1.RouteEdge{
			{NodeID: a, SiteID: siteSFO, Host: "sfo-a.cdn.example.com", State: apiv1.TargetServing},
			{NodeID: b, SiteID: siteSFO, Host: "sfo-b.cdn.example.com", State: apiv1.TargetServing},
		}}}
	for _, id := range []string{a, b} {
		l.edges[id] = &edgeHealth{probedAt: now, status: apiv1.EdgeStatus{NodeID: id, CapacityBytesPerSecond: 100 << 20,
			Services: []apiv1.EdgeServiceStatus{{ServiceID: svc, Serving: true}}}}
	}
	l.pairs[pairKey(a, share)] = &pairState{node: a, share: share, synced: now}
	code := func() (int, string) {
		_, c, msg := l.choose(nil, rt, "sfo.cdn.example.com", "f.jpg", map[string]bool{}, false, now, nil)
		return c, msg
	}
	// b healthy, index never synced: a's fresh index alone proves nothing.
	if c, msg := code(); c != http.StatusServiceUnavailable || !strings.Contains(msg, "not current") {
		t.Fatalf("unknown index of live edge: %d %q", c, msg)
	}
	// b's index expired: same.
	l.pairs[pairKey(b, share)] = &pairState{node: b, share: share, synced: now.Add(-3 * time.Minute)}
	if c, _ := code(); c != http.StatusServiceUnavailable {
		t.Fatalf("expired index of live edge: %d", c)
	}
	// b unreachable (health expired): it could not be used anyway -> 404.
	l.edges[b].probedAt = now.Add(-time.Minute)
	if c, _ := code(); c != http.StatusNotFound {
		t.Fatalf("unknown index of dead edge: %d", c)
	}
	// b live but not serving (held/draining): 404.
	l.edges[b].probedAt = now
	rt.r.Edges[1].State = apiv1.TargetHeld
	if c, _ := code(); c != http.StatusNotFound {
		t.Fatalf("unknown index of held edge: %d", c)
	}
	// Every index fresh and lacking the file: 404.
	rt.r.Edges[1].State = apiv1.TargetServing
	l.pairs[pairKey(b, share)].synced = now
	if c, _ := code(); c != http.StatusNotFound {
		t.Fatalf("all fresh: %d", c)
	}
}
