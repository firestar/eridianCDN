package transfer

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// Card PD3: replication across private networks with reversed links.

// peerMux is n's peer listener mux: the transfer endpoints plus, with
// rev, the reversed-connection endpoint.
func peerMux(n *node, rev *Reverse) *http.ServeMux {
	n.srv = &Server{Creds: n.creds, Shares: n.shares, Inventory: staticIndex{n.ix}}
	mux := http.NewServeMux()
	n.srv.Routes(mux)
	if rev != nil {
		rev.Routes(mux)
	}
	return mux
}

// listen serves h on a loopback TLS peer listener and records n.addr.
func listen(t *testing.T, n *node, h http.Handler) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: h}
	go hs.Serve(tls.NewListener(ln, ServerTLS(n.creds)))
	t.Cleanup(func() { hs.Close() })
	n.addr = ln.Addr().String()
}

func snapFor(n *node, links []apiv1.PeerLink, shares ...apiv1.NodeShare) *fakeSnap {
	return &fakeSnap{s: apiv1.ClusterSnapshot{Schema: apiv1.SchemaClusterSnapshot, NodeID: n.id, Revision: 1,
		Node: apiv1.NodeIdentity{ID: n.id, Membership: apiv1.MembershipApproved}, Shares: shares, PeerLinks: links}}
}

func runService(t *testing.T, run func(context.Context) error, ready <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("service: %v", err)
		}
	})
	<-ready
}

func runReplicatorWith(t *testing.T, b *node, snap *fakeSnap, rev *Reverse) *Replicator {
	t.Helper()
	r := &Replicator{Creds: b.creds, Snapshots: snap, Shares: b.shares, Inventory: staticIndex{b.ix}, Reverse: rev,
		StatePath: filepath.Join(t.TempDir(), StateFile), PollInterval: 50 * time.Millisecond, MinFree: 1}
	runService(t, r.Run, r.Ready())
	return r
}

// dead is an address nothing listens on: a direct dial to it fails.
func dead(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// TestReverseLANOriginToCloud: a LAN sender with no inbound path at all
// (it never listens) replicates to a cloud receiver: the sender dials the
// receiver and answers its pulls over that connection.
func TestReverseLANOriginToCloud(t *testing.T) {
	ca := newCA(t)
	share := apiv1.NewID(apiv1.PrefixShare)
	lan, cloud := newNode(t, ca, share), newNode(t, ca, share)
	// The cloud receiver's peer listener with the accepting endpoint.
	revC := &Reverse{Creds: cloud.creds}
	listen(t, cloud, peerMux(cloud, revC))
	// The receiver's view: the LAN sender's address is unreachable.
	lanPeer := apiv1.SharePeer{NodeID: lan.id, Role: apiv1.ShareReadWrite, Address: dead(t)}
	cloudShare := nodeShare(share, apiv1.ShareReceiveOnly, cloud.root, lanPeer)
	cloud.shares.set(cloudShare)
	lan.shares.set(nodeShare(share, apiv1.ShareReadWrite, lan.root, cloud.peer(apiv1.ShareReceiveOnly)))
	cloudSnap := snapFor(cloud, []apiv1.PeerLink{{PeerID: lan.id, Pull: apiv1.LinkReverse, Reason: "test"}}, cloudShare)
	revC.Snapshots = cloudSnap
	runService(t, revC.Run, revC.Ready())
	// The LAN sender: no listener, only reversed connections it opens.
	revL := &Reverse{Creds: lan.creds, Snapshots: snapFor(lan, []apiv1.PeerLink{{PeerID: cloud.id, Serve: apiv1.LinkReverse, Address: cloud.addr}})}
	revL.Handler = peerMux(lan, nil)
	runService(t, revL.Run, revL.Ready())

	data := bigData()
	lan.write("a.txt", []byte("hello"))
	lan.write("dir/big.bin", data)
	lan.scan()
	cloud.scan()
	r := runReplicatorWith(t, cloud, cloudSnap, revC)
	waitContent(t, cloud, "a.txt", []byte("hello"))
	waitContent(t, cloud, "dir/big.bin", data)
	if lan.addr != "" {
		t.Fatal("the LAN sender must not listen")
	}
	if st := r.Stats(); st.CorruptChunks != 0 || st.Files != 2 {
		t.Errorf("stats %+v", st)
	}
	waitFor(t, 5*time.Second, "spare reversed connections", func() bool { return revC.Pooled(lan.id) >= 1 })
	if st := revL.Status(); len(st) != 1 || st[0].Peer != cloud.id || st[0].LastOK.IsZero() {
		t.Errorf("serving status %+v", st)
	}
	// Changes keep flowing (catch-up over the same reversed link).
	lan.write("later.txt", []byte("v2"))
	lan.scan()
	waitContent(t, cloud, "later.txt", []byte("v2"))
}

// TestReverseCloudToLANDirect: a LAN receiver pulls a cloud sender
// directly at the address its link names (not the delivered one).
func TestReverseCloudToLANDirect(t *testing.T) {
	share, cloud, lan := pair(t) // cloud serves on its listener
	sh, _, _ := lan.shares.Share(share)
	sh.Peers[0].Address = dead(t) // delivered address unusable from the LAN
	lan.shares.set(sh)
	snap := snapFor(lan, []apiv1.PeerLink{{PeerID: cloud.id, Address: cloud.addr}}, sh)
	rev := &Reverse{Creds: lan.creds, Snapshots: snap}
	runService(t, rev.Run, rev.Ready())
	cloud.write("c.txt", []byte("from cloud"))
	cloud.scan()
	lan.scan()
	runReplicatorWith(t, lan, snap, rev)
	waitContent(t, lan, "c.txt", []byte("from cloud"))
}

// TestReverseMixed: one LAN sender serves a LAN receiver directly and a
// cloud receiver over a reversed link at the same time.
func TestReverseMixed(t *testing.T) {
	ca := newCA(t)
	share := apiv1.NewID(apiv1.PrefixShare)
	src, lanRecv, cloudRecv := newNode(t, ca, share), newNode(t, ca, share), newNode(t, ca, share)
	listen(t, src, peerMux(src, nil)) // reachable from the LAN only (by assumption)
	revC := &Reverse{Creds: cloudRecv.creds}
	listen(t, cloudRecv, peerMux(cloudRecv, revC))
	src.shares.set(nodeShare(share, apiv1.ShareSendOnly, src.root, lanRecv.peer(apiv1.ShareReceiveOnly), cloudRecv.peer(apiv1.ShareReceiveOnly)))
	lanShare := nodeShare(share, apiv1.ShareReceiveOnly, lanRecv.root, src.peer(apiv1.ShareSendOnly))
	lanRecv.shares.set(lanShare)
	srcFromCloud := apiv1.SharePeer{NodeID: src.id, Role: apiv1.ShareSendOnly, Address: dead(t)}
	cloudShare := nodeShare(share, apiv1.ShareReceiveOnly, cloudRecv.root, srcFromCloud)
	cloudRecv.shares.set(cloudShare)
	cloudSnap := snapFor(cloudRecv, []apiv1.PeerLink{{PeerID: src.id, Pull: apiv1.LinkReverse}}, cloudShare)
	revC.Snapshots = cloudSnap
	runService(t, revC.Run, revC.Ready())
	revS := &Reverse{Creds: src.creds, Snapshots: snapFor(src, []apiv1.PeerLink{{PeerID: cloudRecv.id, Serve: apiv1.LinkReverse, Address: cloudRecv.addr}}),
		Handler: src.srvMux()}
	runService(t, revS.Run, revS.Ready())

	src.write("m.txt", []byte("mixed"))
	src.scan()
	lanRecv.scan()
	cloudRecv.scan()
	runReplicatorWith(t, lanRecv, snapFor(lanRecv, nil, lanShare), nil)
	runReplicatorWith(t, cloudRecv, cloudSnap, revC)
	waitContent(t, lanRecv, "m.txt", []byte("mixed"))
	waitContent(t, cloudRecv, "m.txt", []byte("mixed"))
}

// srvMux is n's transfer endpoints (n.srv set by peerMux).
func (n *node) srvMux() http.Handler {
	mux := http.NewServeMux()
	n.srv.Routes(mux)
	return mux
}

// TestReverseRefusals: a peer the snapshot does not name as reversed is
// refused; a link with no path is never dialed.
func TestReverseRefusals(t *testing.T) {
	ca := newCA(t)
	share := apiv1.NewID(apiv1.PrefixShare)
	a, b := newNode(t, ca, share), newNode(t, ca, share)
	revB := &Reverse{Creds: b.creds, Snapshots: snapFor(b, nil)}
	listen(t, b, peerMux(b, revB))
	runService(t, revB.Run, revB.Ready())
	revA := &Reverse{Creds: a.creds, Snapshots: snapFor(a, nil)}
	revA.init()
	_, err := revA.dial(context.Background(), &revTarget{peer: b.id, addr: b.addr})
	if err == nil || !contains(err.Error(), "HTTP 403") {
		t.Fatalf("unexpected reversed connection accepted: %v", err)
	}
	// A wrong peer at the address: the TLS check names it.
	_, err = revA.dial(context.Background(), &revTarget{peer: apiv1.NewID(apiv1.PrefixNode), addr: b.addr})
	if err == nil || !contains(err.Error(), "TLS handshake") {
		t.Fatalf("impostor accepted: %v", err)
	}
	// No path: the client refuses without dialing; reachable is false.
	pc := newPeerClient(a.creds, time.Now)
	pc.rev = &Reverse{Creds: a.creds, Snapshots: snapFor(a, []apiv1.PeerLink{{PeerID: b.id, Pull: apiv1.LinkNone, Reason: "neither side can dial"}})}
	pc.rev.init()
	pc.rev.sync()
	p := b.peer(apiv1.ShareReadWrite)
	if pc.reachable(p) {
		t.Fatal("no-path peer reported reachable")
	}
	if _, err := pc.get(context.Background(), p, share, "inventory", nil); err == nil || !contains(err.Error(), "no network path") {
		t.Fatalf("no-path get: %v", err)
	}
	// Reversed but nobody dialed: the request waits, then fails clearly.
	pc.rev.links[b.id] = apiv1.PeerLink{PeerID: b.id, Pull: apiv1.LinkReverse}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := pc.get(ctx, p, share, "inventory", nil); err == nil {
		t.Fatal("reversed get without connections succeeded")
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
