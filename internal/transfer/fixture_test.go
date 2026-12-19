package transfer

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/inventory"
)

// ---- certificates ----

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

// issue mirrors enrollment: CN = node ID, client auth only.
func (ca *testCA) issue(t *testing.T, id string) *tls.Certificate {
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
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}
}

type creds struct {
	cert *tls.Certificate
	ca   *x509.Certificate
	id   string
}

func (c creds) PeerCredentials() (*tls.Certificate, *x509.Certificate, string, bool) {
	return c.cert, c.ca, c.id, c.cert != nil
}

// ---- memberships ----

type fakeShares struct {
	mu     sync.Mutex
	shares map[string]apiv1.NodeShare
	paused bool
}

func (f *fakeShares) set(sh apiv1.NodeShare) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.shares == nil {
		f.shares = map[string]apiv1.NodeShare{}
	}
	f.shares[sh.ShareID] = sh
}

func (f *fakeShares) setPaused(p bool) {
	f.mu.Lock()
	f.paused = p
	f.mu.Unlock()
}

func (f *fakeShares) Share(id string) (apiv1.NodeShare, apiv1.MemberState, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sh, ok := f.shares[id]
	st := apiv1.MemberActive
	if f.paused {
		st = apiv1.MemberPaused
	}
	return sh, st, ok
}

func (f *fakeShares) TransfersAllowed(id string, _ time.Time) bool {
	_, st, ok := f.Share(id)
	return ok && st == apiv1.MemberActive
}

type fakeSnap struct {
	mu sync.Mutex
	s  apiv1.ClusterSnapshot
	ch chan struct{}
}

func (f *fakeSnap) Snapshot() (apiv1.ClusterSnapshot, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.s, true
}

func (f *fakeSnap) Changed() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ch == nil {
		f.ch = make(chan struct{})
	}
	return f.ch
}

type staticIndex struct{ ix *inventory.Index }

func (s staticIndex) Index() *inventory.Index { return s.ix }

// ---- nodes ----

type node struct {
	t         *testing.T
	id        string
	root      string
	ix        *inventory.Index
	sc        *inventory.Scanner
	ca        *testCA
	creds     creds
	shares    *fakeShares
	srv       *Server
	addr      string
	chunkReqs atomic.Int64
}

func newNode(t *testing.T, ca *testCA, share string) *node {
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
	if err := ix.EnsureShare(context.Background(), share, root); err != nil {
		t.Fatal(err)
	}
	// Files written by the test are settled at once.
	sc, err := inventory.NewScanner(ix, share, root, inventory.Options{Now: func() time.Time { return time.Now().Add(time.Hour) }})
	if err != nil {
		t.Fatal(err)
	}
	return &node{t: t, ca: ca, id: id, root: sc.Root(), ix: ix, sc: sc, creds: creds{cert: ca.issue(t, id), ca: ca.cert, id: id}, shares: &fakeShares{}}
}

func (n *node) scan() {
	n.t.Helper()
	if _, err := n.sc.Scan(context.Background()); err != nil {
		n.t.Fatal(err)
	}
}

func (n *node) write(rel string, data []byte) {
	n.t.Helper()
	p := filepath.Join(n.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		n.t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		n.t.Fatal(err)
	}
}

func (n *node) read(rel string) ([]byte, error) {
	return os.ReadFile(filepath.Join(n.root, filepath.FromSlash(rel)))
}

// serve starts the peer endpoints on a loopback TLS listener.
func (n *node) serve() {
	n.t.Helper()
	n.srv = &Server{Creds: n.creds, Shares: n.shares, Inventory: staticIndex{n.ix}}
	mux := http.NewServeMux()
	n.srv.Routes(mux)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/chunk") {
			n.chunkReqs.Add(1)
		}
		mux.ServeHTTP(w, r)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		n.t.Fatal(err)
	}
	hs := &http.Server{Handler: h}
	go hs.Serve(tls.NewListener(ln, ServerTLS(n.creds)))
	n.t.Cleanup(func() { hs.Close() })
	n.addr = ln.Addr().String()
}

func (n *node) peer(role apiv1.ShareRole) apiv1.SharePeer {
	return apiv1.SharePeer{NodeID: n.id, Role: role, Address: n.addr}
}

func nodeShare(id string, role apiv1.ShareRole, path string, peers ...apiv1.SharePeer) apiv1.NodeShare {
	return apiv1.NodeShare{ShareID: id, Name: "web", Role: role, Path: path, Policy: apiv1.DefaultSharePolicy(),
		ShareRevision: 1, MemberRevision: 1, Peers: peers}
}

// pair builds a read_write source a (serving) and a receive_only
// receiver b for one share.
func pair(t *testing.T) (share string, a, b *node) {
	t.Helper()
	ca := newCA(t)
	share = apiv1.NewID(apiv1.PrefixShare)
	a, b = newNode(t, ca, share), newNode(t, ca, share)
	a.serve()
	a.shares.set(nodeShare(share, apiv1.ShareReadWrite, a.root, b.peer(apiv1.ShareReceiveOnly)))
	b.shares.set(nodeShare(share, apiv1.ShareReceiveOnly, b.root, a.peer(apiv1.ShareReadWrite)))
	return share, a, b
}

func randomData(n int, seed uint64) []byte {
	r := mrand.New(mrand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	b := make([]byte, n)
	for i := 0; i+8 <= n; i += 8 {
		v := r.Uint64()
		for k := 0; k < 8; k++ {
			b[i+k] = byte(v >> (8 * k))
		}
	}
	return b
}

func newReceiver(b *node) *receiver {
	return &receiver{client: newPeerClient(b.creds, time.Now), shares: b.shares, now: time.Now, stats: &counters{},
		limiters: func(job, string) []*Limiter { return nil }}
}

// jobFor plans fetching a's indexed version of rel into b.
func jobFor(t *testing.T, share string, a, b *node, rel string) job {
	t.Helper()
	row, ok, err := a.ix.Get(context.Background(), share, rel)
	if err != nil || !ok {
		t.Fatalf("source row %s: %v %v", rel, ok, err)
	}
	sh, _, _ := b.shares.Share(share)
	j := job{share: sh, root: b.root, path: rel, sources: []apiv1.SharePeer{a.peer(apiv1.ShareReadWrite)},
		want: version{node: a.id, kind: row.Kind, size: row.Size, mode: row.Mode, mtimeNs: row.MtimeNs, hash: row.Hash}}
	if lr, ok, _ := b.ix.Get(context.Background(), share, rel); ok {
		j.local, j.hasLocal = lr, true
	}
	return j
}

func reasonCode(err error) (apiv1.Code, string) {
	var e *apiv1.Error
	if errors.As(err, &e) {
		return e.Code, e.Details["reason"]
	}
	return "", ""
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
