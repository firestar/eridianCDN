package reach

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/control"
	"eridian/internal/enroll"
)

type testCA struct {
	cert *x509.Certificate
	key  crypto.Signer
	pin  string
}

func newCA(t *testing.T) testCA {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Public(), k)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	pin, _ := enroll.Fingerprint(k.Public())
	return testCA{cert: c, key: k, pin: pin}
}

// controllerCert issues a controller certificate (DNS eridian-controller).
func (ca testCA) controllerCert(t *testing.T) *tls.Certificate {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: enroll.ControllerName}, DNSNames: []string{enroll.ControllerName},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, k.Public(), ca.key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	return &tls.Certificate{Certificate: [][]byte{der, ca.cert.Raw}, PrivateKey: k, Leaf: leaf}
}

// fakeNode is a node identity with a self-signed certificate.
type fakeNode struct {
	cert *tls.Certificate
	fp   string
}

func newNode(t *testing.T) *fakeNode {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "eridian-node"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Public(), k)
	leaf, _ := x509.ParseCertificate(der)
	fp, _ := enroll.Fingerprint(k.Public())
	return &fakeNode{cert: &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}, fp: fp}
}

func (n *fakeNode) EnsureKey() (string, error)                    { return n.fp, nil }
func (n *fakeNode) CurrentCertificate() (*tls.Certificate, error) { return n.cert, nil }
func (n *fakeNode) VerifyControllerChain(chain []*x509.Certificate, pin string) error {
	return enroll.VerifyController(chain, apiv1.NormalizeFingerprint(pin), time.Now())
}

func until(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !f(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func startDialer(t *testing.T, ctx context.Context, cert *tls.Certificate, identify Identify, h http.Handler) *Dialer {
	t.Helper()
	d := &Dialer{Handler: h, Cert: func() (*tls.Certificate, error) { return cert, nil }, Identify: identify}
	go d.Run(ctx)
	<-d.Ready()
	return d
}

// TestReverseConnection: the controller dials the node's control
// listener; the node sends HTTP requests over the connection, the
// controller's handler sees them as controller-dialed with the node's
// certificate as the TLS peer; closing a target drops the node's pooled
// connections.
func TestReverseConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ca := newCA(t)
	node := newNode(t)
	pool := NewPool()
	ln := &Listener{Addr: "127.0.0.1:0", ControllerCA: ca.pin, Identity: node, Pool: pool}
	go ln.Run(ctx)
	<-ln.Started()
	addr := ln.BoundAddr().String()

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tgt, _ := TargetFrom(r.Context())
		peer := ""
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			peer, _ = enroll.Fingerprint(r.TLS.PeerCertificates[0].PublicKey)
		}
		fmt.Fprintf(w, "%v|%s|%s", control.ControllerDialed(r.Context()), tgt.NodeID, peer)
	})
	nodeID := apiv1.NewID(apiv1.PrefixNode)
	d := startDialer(t, ctx, ca.controllerCert(t), func(context.Context, *x509.Certificate) (string, error) { return nodeID, nil }, h)
	d.Sync([]Target{{NodeID: nodeID, Address: addr}})
	until(t, "pooled connection", pool.Ready)

	tr := &http.Transport{DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return pool.Take(ctx, func() string { return enroll.CertID(node.cert) })
	}}
	defer tr.CloseIdleConnections()
	for i := range 3 { // reused and fresh connections alike
		res, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(enroll.ReverseBase + "/x")
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if want := "true|" + nodeID + "|" + node.fp; string(b) != want {
			t.Fatalf("request %d: %q, want %q", i, b, want)
		}
	}
	st, ok := d.Status(nodeID, "")
	if !ok || st.LastOK == nil || st.Connections < 1 || st.Failures != 0 || st.Address != addr {
		t.Fatalf("status %+v", st)
	}
	until(t, "a spare is kept ready", pool.Ready)
	if acc, _, _ := ln.Stats(); acc < 2 {
		t.Fatalf("accepted %d", acc)
	}

	// The target goes away: its connections close; pooled ones are dropped.
	tr.CloseIdleConnections()
	d.Sync(nil)
	until(t, "pool emptied", func() bool { return !pool.Ready() })
	if _, ok := d.Status(nodeID, ""); ok {
		t.Fatal("target still known")
	}
	tctx, tcancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer tcancel()
	if _, err := pool.Take(tctx, nil); err == nil {
		t.Fatal("took a connection from an empty pool")
	}
}

// TestReverseRefusals: the listener refuses a controller of another
// cluster and clients without the reach protocol; the dialer refuses a
// node that answers with another identity or an unpinned key.
func TestReverseRefusals(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ca, other := newCA(t), newCA(t)
	node := newNode(t)
	pool := NewPool()
	ln := &Listener{Addr: "127.0.0.1:0", ControllerCA: ca.pin, Identity: node, Pool: pool}
	go ln.Run(ctx)
	<-ln.Started()
	addr := ln.BoundAddr().String()
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})

	// Another cluster's controller.
	nodeID := apiv1.NewID(apiv1.PrefixNode)
	d1 := startDialer(t, ctx, other.controllerCert(t), func(context.Context, *x509.Certificate) (string, error) { return nodeID, nil }, ok)
	d1.Sync([]Target{{NodeID: nodeID, Address: addr}})
	until(t, "foreign controller refused", func() bool { st, _ := d1.Status(nodeID, ""); return st.Failures > 0 })
	if _, rej, msg := ln.Stats(); rej == 0 || !strings.Contains(msg, "pinned cluster CA") {
		t.Fatalf("listener stats %d %q", rej, msg)
	}
	d1.Sync(nil)

	// A TLS client without the reach protocol.
	c, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true, Certificates: []tls.Certificate{*ca.controllerCert(t)}})
	if err == nil {
		// TLS 1.3: the server's verdict arrives with the first read.
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = c.Read(make([]byte, 1))
		c.Close()
	}
	if err == nil {
		t.Fatal("client without ALPN kept a connection")
	}

	// The right cluster, but the address answers as another node.
	d2 := startDialer(t, ctx, ca.controllerCert(t), func(context.Context, *x509.Certificate) (string, error) {
		return apiv1.NewID(apiv1.PrefixNode), nil
	}, ok)
	d2.Sync([]Target{{NodeID: nodeID, Address: addr}})
	until(t, "identity mismatch", func() bool {
		st, _ := d2.Status(nodeID, "")
		return st.Failures > 0 && strings.Contains(st.LastError, "answers as")
	})
	// An enrollment pinned to another key.
	enrollID := apiv1.NewID(apiv1.PrefixReachEnrollment)
	d2.Sync([]Target{{EnrollID: enrollID, Address: addr, HostKey: "sha256:" + strings.Repeat("ab", 32)}})
	until(t, "host key mismatch", func() bool {
		st, _ := d2.Status("", enrollID)
		return st.Failures > 0 && strings.Contains(st.LastError, "pinned host key")
	})
	if pool.Ready() {
		t.Fatal("a refused connection reached the pool")
	}
}

// TestPoolCertificateChange: connections handshaken with a certificate the
// node no longer presents are dropped on Take.
func TestPoolCertificateChange(t *testing.T) {
	p := NewPool()
	a1, a2 := net.Pipe()
	defer a2.Close()
	p.Put(a1, "old")
	b1, b2 := net.Pipe()
	defer b2.Close()
	p.Put(b1, "new")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c, err := p.Take(ctx, func() string { return "new" })
	if err != nil || c != b1 {
		t.Fatalf("take: %v %v", c, err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	if _, err := p.Take(ctx2, func() string { return "new" }); err == nil {
		t.Fatal("took the connection of the old certificate")
	}
	p.SetMode(apiv1.ReachControllerDials)
	if !p.Only() {
		t.Fatal("mode")
	}
}
