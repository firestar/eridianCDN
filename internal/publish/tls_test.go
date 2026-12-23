package publish

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go/http3"

	apiv1 "eridian/api/v1"
)

// localCA issues test certificates (local fixtures, no public CA/DNS).
type localCA struct {
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
	pool *x509.CertPool
}

func newLocalCA(t *testing.T) *localCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Edge Test CA"}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	p := x509.NewCertPool()
	p.AddCert(c)
	return &localCA{key: key, cert: c, pool: p}
}

var serial int64 = 100

// issue returns chain PEM, key PEM and the leaf fingerprint.
func (ca *localCA) issue(t *testing.T, nb, na time.Time, dns ...string) (string, string, string) {
	t.Helper()
	serial++
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: dns[0]}, DNSNames: dns, NotBefore: nb, NotAfter: na,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalPKCS8PrivateKey(key)
	sum := sha256.Sum256(der)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd})), hex.EncodeToString(sum[:])
}

func (ca *localCA) nodeCert(t *testing.T, id string, v int, nb, na time.Time, dns ...string) apiv1.NodeCertificate {
	c, k, fp := ca.issue(t, nb, na, dns...)
	return apiv1.NodeCertificate{CertificateID: id, Version: v, Fingerprint: fp, CertificatePEM: c, PrivateKeyPEM: k}
}

func fp(c *x509.Certificate) string {
	sum := sha256.Sum256(c.Raw)
	return hex.EncodeToString(sum[:])
}

// TestEdgeManagedCertificatesAndProtocols: the HTTPS listener presents
// the snapshot certificate a service references (rotating when the
// snapshot does), falls back to local files (reloaded on change, a broken
// file keeps the last good one), offers h2 only for http2 services, and
// http3 services are served over QUIC and advertised with Alt-Svc. The
// HTTP listener redirects redirect_http services to https and answers
// ACME challenges first.
func TestEdgeManagedCertificatesAndProtocols(t *testing.T) {
	f := newFixture(t)
	ca := newLocalCA(t)
	now := time.Now()
	crt := id(apiv1.PrefixCertificate, 1)
	v1 := ca.nodeCert(t, crt, 1, now.Add(-time.Hour), now.Add(time.Hour), "b.example.test")
	token := strings.Repeat("T", 43)
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[1].TLS = &apiv1.ServiceTLS{CertificateID: crt, RedirectHTTP: true, HTTP2: true, HTTP3: true}
		s.Certificates = []apiv1.NodeCertificate{v1}
		s.Challenges = []apiv1.NodeChallenge{{Domain: "b.example.test", Token: token, KeyAuthorization: token + ".thumb"}}
	})
	// Service A gets https too (no http2) with a local file certificate.
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[0].Listeners = []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS}
	})
	dir := t.TempDir()
	fileCert := CertFile{CertFile: filepath.Join(dir, "a.crt"), KeyFile: filepath.Join(dir, "a.key")}
	writePair := func(dns ...string) string {
		c, k, p := ca.issue(t, now.Add(-time.Hour), now.Add(time.Hour), dns...)
		os.WriteFile(fileCert.CertFile, []byte(c), 0o600)
		os.WriteFile(fileCert.KeyFile, []byte(k), 0o600)
		return p
	}
	fileFP := writePair("a.example.test")
	var mu sync.Mutex
	tlsNow := now
	et := &EdgeTLS{Snapshots: f.snap, Files: []CertFile{fileCert}, Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return tlsNow }}
	if err := et.Load(); err != nil {
		t.Fatal(err)
	}
	f.edge.HTTPSPort, f.edge.AltSvc = 8443, `h3=":8443"; ma=86400`
	ln, err := tls.Listen("tcp", "127.0.0.1:0", et.ServerConfig())
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: f.edge.Handler(apiv1.ListenerHTTPS), ErrorLog: log.New(io.Discard, "", 0)}
	go srv.Serve(ln)
	defer srv.Close()

	get := func(host, path string) (*http.Response, string, error) {
		tr := &http.Transport{TLSClientConfig: &tls.Config{ServerName: host, RootCAs: ca.pool}, ForceAttemptHTTP2: true}
		defer tr.CloseIdleConnections()
		req, _ := http.NewRequest("GET", "https://"+ln.Addr().String()+path, nil)
		req.Host = host
		res, err := (&http.Client{Transport: tr}).Do(req)
		if err != nil {
			return nil, "", err
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, string(b), nil
	}
	res, body, err := get("b.example.test", "/files/data.bin")
	if err != nil || res.StatusCode != 200 || body != "0123456789abcdef" {
		t.Fatalf("managed https: %v %+v", err, res)
	}
	if fp(res.TLS.PeerCertificates[0]) != v1.Fingerprint || res.Proto != "HTTP/2.0" || res.Header.Get("Alt-Svc") != f.edge.AltSvc {
		t.Fatalf("b: fingerprint/proto/alt-svc %s %s %q", fp(res.TLS.PeerCertificates[0]), res.Proto, res.Header.Get("Alt-Svc"))
	}
	res, _, err = get("a.example.test", "/docs/guide.txt")
	if err != nil || res.StatusCode != 200 || fp(res.TLS.PeerCertificates[0]) != fileFP || res.Proto != "HTTP/1.1" || res.Header.Get("Alt-Svc") != "" {
		t.Fatalf("file cert, http/1.1 only: %v %+v", err, res)
	}
	// Renewal delivered in the snapshot: new handshakes get v2.
	v2 := ca.nodeCert(t, crt, 2, now.Add(-time.Minute), now.Add(2*time.Hour), "b.example.test")
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Certificates = []apiv1.NodeCertificate{v2} })
	if res, _, err = get("b.example.test", "/files/data.bin"); err != nil || fp(res.TLS.PeerCertificates[0]) != v2.Fingerprint {
		t.Fatalf("rotated: %v", err)
	}
	// An expired snapshot version loses to a valid covering file cert.
	expired := ca.nodeCert(t, crt, 3, now.Add(-3*time.Hour), now.Add(-time.Hour), "b.example.test", "a.example.test")
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Certificates = []apiv1.NodeCertificate{expired} })
	if res, _, err = get("a.example.test", "/docs/guide.txt"); err != nil || fp(res.TLS.PeerCertificates[0]) != fileFP {
		t.Fatalf("valid file preferred over expired: %v", err)
	}
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Certificates = []apiv1.NodeCertificate{v2} })

	// Local file renewed on disk: picked up after the reload interval; a
	// broken file keeps the previous certificate.
	time.Sleep(10 * time.Millisecond) // distinct mtime
	newFP := writePair("a.example.test")
	if res, _, _ = get("a.example.test", "/"); fp(res.TLS.PeerCertificates[0]) != fileFP {
		t.Fatal("reloaded before the interval")
	}
	mu.Lock()
	tlsNow = tlsNow.Add(fileReload + time.Second)
	mu.Unlock()
	if res, _, _ = get("a.example.test", "/"); fp(res.TLS.PeerCertificates[0]) != newFP {
		t.Fatal("file not reloaded")
	}
	time.Sleep(10 * time.Millisecond)
	os.WriteFile(fileCert.CertFile, []byte("broken"), 0o600)
	mu.Lock()
	tlsNow = tlsNow.Add(fileReload + time.Second)
	mu.Unlock()
	if res, _, err = get("a.example.test", "/"); err != nil || fp(res.TLS.PeerCertificates[0]) != newFP {
		t.Fatalf("broken file replaced the good certificate: %v", err)
	}
	if _, _, err := get("unknown.example.test", "/"); err == nil {
		t.Fatal("handshake for an uncovered name succeeded")
	}

	// HTTP listener: ACME challenge, then redirect for b; a still served.
	r := f.do("GET", "b.example.test", apiv1.ACMEChallengePath+token)
	if r.code != 200 || r.body != token+".thumb" {
		t.Fatalf("challenge: %+v", r)
	}
	if r := f.do("GET", "a.example.test", apiv1.ACMEChallengePath+token); r.code != 404 {
		t.Fatalf("challenge for another host: %+v", r)
	}
	r = f.do("GET", "b.example.test", "/files/data.bin?x=1")
	if r.code != 308 || r.h.Get("Location") != "https://b.example.test:8443/files/data.bin?x=1" {
		t.Fatalf("redirect: %+v", r)
	}
	if r := f.do("GET", "a.example.test", "/docs/guide.txt"); r.code != 200 {
		t.Fatalf("http service without redirect: %+v", r)
	}

	// HTTP/3 over QUIC for the http3 service only.
	h3 := &H3{Addr: "127.0.0.1:0", TLS: et, Handler: f.edge.Handler(apiv1.ListenerHTTPS)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h3.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("h3 shutdown: %v", err)
		}
	}()
	for deadline := time.Now().Add(5 * time.Second); h3.BoundAddr() == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("h3 not listening")
		}
	}
	get3 := func(host string) (*http.Response, error) {
		tr := &http3.Transport{TLSClientConfig: &tls.Config{ServerName: host, RootCAs: ca.pool}}
		defer tr.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", "https://"+h3.BoundAddr().(*net.UDPAddr).String()+"/files/data.bin", nil)
		req.Host = host
		res, err := tr.RoundTrip(req)
		if err == nil {
			io.ReadAll(res.Body)
			res.Body.Close()
		}
		return res, err
	}
	res, err = get3("b.example.test")
	if err != nil || res.StatusCode != 200 || res.ProtoMajor != 3 {
		t.Fatalf("http3: %v %+v", err, res)
	}
	if _, err := get3("a.example.test"); err == nil {
		t.Fatal("http3 handshake for a service without http3 succeeded")
	}
	// Access rules see the address of the QUIC connection.
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services = slices.Clone(s.Services) // an earlier handshake may still read them
		s.Services[1].Access = &apiv1.AccessRules{AllowIPs: []string{"127.0.0.1"}}
	})
	if res, err = get3("b.example.test"); err != nil || res.StatusCode != 200 {
		t.Errorf("http3 from an allowed address: %v %+v", err, res)
	}
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services = slices.Clone(s.Services) // an earlier handshake may still read them
		s.Services[1].Access = &apiv1.AccessRules{DenyIPs: []string{"127.0.0.1"}}
	})
	if res, err = get3("b.example.test"); err != nil || res.StatusCode != 403 {
		t.Errorf("http3 from a denied address: %v %+v", err, res)
	}
}
