package routing

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/transfer"
)

// Card PD3: internal edges, edges without a path and edges read over
// reversed connections.

const (
	publicClient  = "203.0.113.9:5555"
	privateClient = "10.20.30.40:5555"
	imageURL      = "http://sfo.cdn.mysite.com/share/test/image-01.jpg"
)

func (w *world) getFrom(remote, rawURL string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, rawURL, nil)
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	w.lookup.Handler().ServeHTTP(rec, req)
	return rec
}

// setRoute replaces the delivered route (a copy: the lookup reads the old
// one concurrently).
func (w *world) setRoute(fn func(r *apiv1.NodeRoute), links ...apiv1.PeerLink) {
	w.snap.update(func(s *apiv1.ClusterSnapshot) {
		r := s.Routes[0]
		r.Edges = slices.Clone(r.Edges)
		fn(&r)
		s.Routes = []apiv1.NodeRoute{r}
		if links != nil {
			s.PeerLinks = links
		}
	})
}

// TestLookupInternalEdgesEveryStrategy: whatever the strategy, a public
// client is only ever sent to public edges, a private client may get any;
// a file only internal edges hold is 404 for public clients.
func TestLookupInternalEdgesEveryStrategy(t *testing.T) {
	var e1, e2, e3 *testEdge
	w := newWorld(t, false, func(ca *testCA, lid string) []*testEdge {
		e1 = newEdge(t, ca, "sfo-int-01", siteSFO, lid)
		e2 = newEdge(t, ca, "sfo-pub-01", siteSFO, lid)
		e3 = newEdge(t, ca, "sfo-int-02", siteSFO, lid)
		for _, e := range []*testEdge{e1, e2, e3} {
			e.write("image-01.jpg")
		}
		e1.write("lan-only.jpg")
		e3.write("lan-only.jpg")
		return []*testEdge{e1, e2, e3}
	})
	w.waitReady()
	for _, st := range apiv1.RoutingStrategies {
		w.setRoute(func(r *apiv1.NodeRoute) {
			r.Strategy = st
			for i := range r.Edges {
				r.Edges[i].Internal = r.Edges[i].NodeID != e2.id
			}
		})
		seen := map[string]bool{}
		for i := 0; i < 30; i++ {
			// Vary the path for consistent_hash (missing files are 404).
			rec := w.getFrom(publicClient, imageURL+"?n="+string(rune('a'+i%26)))
			loc := location(t, rec)
			if !strings.Contains(loc, e2.host) {
				t.Fatalf("%s: public client sent to %s", st, loc)
			}
			rec = w.getFrom(privateClient, imageURL)
			seen[strings.SplitN(strings.TrimPrefix(location(t, rec), "http://"), "/", 2)[0]] = true
		}
		if st != apiv1.StrategyConsistentHash && len(seen) < 2 {
			t.Errorf("%s: private clients only reached %v", st, seen)
		}
		if rec := w.getFrom(publicClient, "http://sfo.cdn.mysite.com/share/test/lan-only.jpg"); rec.Code != http.StatusNotFound {
			t.Errorf("%s: public client for an internal-only file: %d %s", st, rec.Code, rec.Body.String())
		}
		if loc := location(t, w.getFrom(privateClient, "http://sfo.cdn.mysite.com/share/test/lan-only.jpg")); strings.Contains(loc, e2.host) {
			t.Errorf("%s: internal file sent to the public edge: %s", st, loc)
		}
	}
	// Only internal edges at all: public clients get 404, not 503.
	w.setRoute(func(r *apiv1.NodeRoute) {
		for i := range r.Edges {
			r.Edges[i].Internal = true
		}
	})
	if rec := w.getFrom(publicClient, imageURL); rec.Code != http.StatusNotFound {
		t.Errorf("all-internal route for a public client: %d", rec.Code)
	}
	location(t, w.getFrom(privateClient, imageURL))
}

// TestLookupNoPathEdge: an edge the controller says this lookup cannot
// reach is never probed, never marked failed, and not routed to.
func TestLookupNoPathEdge(t *testing.T) {
	var e1, e2 *testEdge
	w := newWorld(t, false, func(ca *testCA, lid string) []*testEdge {
		e1 = newEdge(t, ca, "lan-edge-01", siteSFO, lid)
		e2 = newEdge(t, ca, "cloud-edge-01", siteSFO, lid)
		e1.write("image-01.jpg")
		e2.write("image-01.jpg")
		return []*testEdge{e1, e2}
	}, func(l *Lookup) {
		// Delivered before the lookup starts: it never tries the edge.
		l.Snapshots.(*fakeSnap).update(func(s *apiv1.ClusterSnapshot) {
			s.PeerLinks = []apiv1.PeerLink{{PeerID: e1.id, Pull: apiv1.LinkNone, Reason: "lan-edge-01 is on the private network"}}
		})
	})
	for i := 0; i < 20; i++ {
		if loc := location(t, w.waitStatus(http.StatusTemporaryRedirect, imageURL)); !strings.Contains(loc, e2.host) {
			t.Fatalf("routed to the unreachable edge: %s", loc)
		}
	}
	w.lookup.mu.Lock()
	h := w.lookup.edges[e1.id]
	probed, fails, mode := !h.probedAt.IsZero(), h.fails, h.mode
	w.lookup.mu.Unlock()
	if probed || fails != 0 || mode != apiv1.LinkNone {
		t.Errorf("no-path edge probed=%v fails=%d mode=%s", probed, fails, mode)
	}
}

type changedSnap struct{ *fakeSnap }

func (changedSnap) Changed() <-chan struct{} { return nil }

// TestLookupReversedEdge: a cloud lookup reads a LAN edge's status and
// replica index over the connections the edge opens to the lookup's peer
// listener; the edge's own address is never dialed. The listener is the
// one a lookup-only node runs (card PD3 gap: Reverse.PeerMux via
// agent.LookupPeer, no agent role); the edge is internal-only with a
// LAN address only, so a private client is routed to it and a public
// client gets 404.
func TestLookupReversedEdge(t *testing.T) {
	var e1 *testEdge
	var lid string
	rev := &transfer.Reverse{}
	w := newWorld(t, false, func(ca *testCA, l string) []*testEdge {
		lid = l
		e1 = newEdge(t, ca, "lan-edge-01", siteSFO, l)
		e1.write("image-01.jpg")
		return []*testEdge{e1}
	}, func(l *Lookup) { l.Reverse = rev })
	// The lookup-only node's peer listener (agent.LookupPeer).
	rev.Creds, rev.Snapshots = w.lookup.Creds, changedSnap{w.snap}
	mux := rev.PeerMux(http.NotFoundHandler())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: mux}
	go hs.Serve(tls.NewListener(ln, transfer.ServerTLS(w.lookup.Creds)))
	t.Cleanup(func() { hs.Close() })
	deadLn, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := deadLn.Addr().String()
	deadLn.Close()
	w.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Node = apiv1.NodeIdentity{ID: lid, Membership: apiv1.MembershipApproved}
	})
	w.setRoute(func(r *apiv1.NodeRoute) { r.Edges[0].Address, r.Edges[0].Internal = deadAddr, true },
		apiv1.PeerLink{PeerID: e1.id, Pull: apiv1.LinkReverse, Reason: "the edge dials"})
	runRev(t, rev)
	// The edge: serves its peer endpoints over the connections it opens.
	es := &EdgeServer{Creds: e1.creds, Snapshots: e1.snap, Inventory: staticIndex{e1.ix}, Load: e1.load, Capacity: 100 << 20}
	emux := http.NewServeMux()
	es.Routes(emux)
	e1.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Node = apiv1.NodeIdentity{ID: e1.id, Membership: apiv1.MembershipApproved}
		s.PeerLinks = []apiv1.PeerLink{{PeerID: lid, Serve: apiv1.LinkReverse, Address: ln.Addr().String()}}
	})
	erev := &transfer.Reverse{Creds: e1.creds, Snapshots: changedSnap{e1.snap}, Handler: emux}
	runRev(t, erev)
	deadline := time.Now().Add(15 * time.Second)
	for {
		rec := w.getFrom(privateClient, imageURL)
		if rec.Code == http.StatusTemporaryRedirect {
			if loc := location(t, rec); !strings.Contains(loc, e1.host) {
				t.Fatalf("location %s", loc)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reversed edge never became routable: %d %s", rec.Code, rec.Body.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if rec := w.getFrom(publicClient, imageURL); rec.Code != http.StatusNotFound {
		t.Errorf("public client for an internal-only reversed edge: %d %s", rec.Code, rec.Body.String())
	}
}

func runRev(t *testing.T, r *transfer.Reverse) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	<-r.Ready()
}
