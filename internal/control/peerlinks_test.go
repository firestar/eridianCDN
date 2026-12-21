package control

import (
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// peerWorld is a cluster of LAN (node_dials) and cloud (controller_dials,
// public peer address) nodes sharing one share.
type peerWorld struct {
	s     *Service
	cs    clusterState
	share string
}

func newPeerWorld(lan, cloud int) (*peerWorld, []string, []string) {
	w := &peerWorld{s: &Service{}, share: apiv1.NewID(apiv1.PrefixShare)}
	w.cs = clusterState{nodeByID: map[string]apiv1.NodeIdentity{}, byShare: map[string][]apiv1.ShareMember{},
		reach: map[string]apiv1.NodeReach{}, sites: map[string]apiv1.Site{}}
	var lans, clouds []string
	add := func(i int, isCloud bool) string {
		id := apiv1.NewID(apiv1.PrefixNode)
		n := apiv1.NodeIdentity{ID: id, Membership: apiv1.MembershipApproved, PeerAddress: "10.0.0." + string(rune('1'+i)) + ":7401"}
		if isCloud {
			pub := "203.0.113." + string(rune('1'+i)) + ":7401"
			n.PeerAddress = pub
			w.cs.reach[id] = apiv1.NodeReach{Scope: apiv1.ReachScopeNode, ID: id, Mode: apiv1.ReachControllerDials,
				Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleControl, Public: "203.0.113." + string(rune('1'+i)) + ":7405"},
					{Role: apiv1.ReachRolePeer, Public: pub}}}
		}
		w.cs.nodes = append(w.cs.nodes, n)
		w.cs.nodeByID[id] = n
		w.cs.byShare[w.share] = append(w.cs.byShare[w.share], apiv1.ShareMember{NodeID: id, ShareID: w.share, Role: apiv1.ShareReadWrite})
		return id
	}
	for i := 0; i < lan; i++ {
		lans = append(lans, add(i, false))
	}
	for i := 0; i < cloud; i++ {
		clouds = append(clouds, add(i, true))
	}
	return w, lans, clouds
}

func (w *peerWorld) links(id string, svcs []apiv1.NodeService, routes []apiv1.NodeRoute) map[string]apiv1.PeerLink {
	w.s.preparePeerLinks(&w.cs)
	out := map[string]apiv1.PeerLink{}
	for _, l := range peerLinks(w.cs, w.cs.nodeByID[id], []apiv1.NodeShare{{ShareID: w.share}}, svcs, routes) {
		out[l.PeerID] = l
	}
	return out
}

// TestPeerLinksLANToCloud: a LAN member serves cloud members reversed;
// cloud members pull LAN members over those connections; LAN↔LAN and
// cloud↔cloud stay direct (no entries).
func TestPeerLinksLANToCloud(t *testing.T) {
	w, lans, clouds := newPeerWorld(2, 2)
	l1, l2, c1, c2 := lans[0], lans[1], clouds[0], clouds[1]
	ll := w.links(l1, nil, nil)
	if _, ok := ll[l2]; ok {
		t.Errorf("LAN-LAN link listed: %+v", ll[l2])
	}
	for _, c := range clouds {
		e := ll[c]
		if e.Serve != apiv1.LinkReverse || e.Address != w.cs.nodeByID[c].PeerAddress || e.Pull != "" || e.Reason == "" {
			t.Errorf("LAN view of cloud %s: %+v", c, e)
		}
	}
	cl := w.links(c1, nil, nil)
	if _, ok := cl[c2]; ok {
		t.Errorf("cloud-cloud link listed: %+v", cl[c2])
	}
	for _, l := range lans {
		if e := cl[l]; e.Pull != apiv1.LinkReverse || e.Serve != "" || e.Address != "" {
			t.Errorf("cloud view of LAN %s: %+v", l, e)
		}
	}
	// Without reach records nothing is listed: snapshots keep their hashes.
	w2, ids, _ := newPeerWorld(3, 0)
	if got := w2.links(ids[0], nil, nil); len(got) != 0 {
		t.Errorf("default cluster got links %+v", got)
	}
}

// TestPeerLinksNoPath: a cloud member without a peer listener cannot be
// served reversed and cannot reach the LAN: none both ways, with a reason.
func TestPeerLinksNoPath(t *testing.T) {
	w, lans, clouds := newPeerWorld(1, 1)
	l, c := lans[0], clouds[0]
	n := w.cs.nodeByID[c]
	n.PeerAddress = ""
	w.cs.nodeByID[c] = n
	for i := range w.cs.nodes {
		if w.cs.nodes[i].ID == c {
			w.cs.nodes[i] = n
		}
	}
	rec := w.cs.reach[c]
	rec.Addresses = rec.Addresses[:1] // control only
	w.cs.reach[c] = rec
	if e := w.links(c, nil, nil)[l]; e.Pull != apiv1.LinkNone || e.Reason == "" {
		t.Errorf("cloud view: %+v", e)
	}
	if e := w.links(l, nil, nil)[c]; e.Serve != apiv1.LinkNone {
		t.Errorf("LAN view: %+v", e)
	}
}

// TestPeerLinksLookupEdges: a cloud lookup reads LAN edges over reversed
// links; the LAN edge dials the lookup.
func TestPeerLinksLookupEdges(t *testing.T) {
	w, lans, clouds := newPeerWorld(1, 1)
	edge, lk := lans[0], clouds[0]
	w.cs.byShare = map[string][]apiv1.ShareMember{} // no shared share: routing only
	routes := []apiv1.NodeRoute{{Edges: []apiv1.RouteEdge{{NodeID: edge}}}}
	if e := w.links(lk, nil, routes)[edge]; e.Pull != apiv1.LinkReverse {
		t.Errorf("lookup view: %+v", e)
	}
	svcs := []apiv1.NodeService{{LookupNodeIDs: []string{lk}}}
	if e := w.links(edge, svcs, nil)[lk]; e.Serve != apiv1.LinkReverse || e.Address == "" {
		t.Errorf("edge view: %+v", e)
	}
}

// TestPeerLinksLookupOnlyNodeDialsEdge (card PD3 gap): a lookup-only
// cloud node (no agent role, peer listener from agent.listen) and a LAN
// edge that dials out only (node_dials) with nothing but a LAN address:
// the lookup pulls the edge reversed and the edge dials the lookup's
// advertised peer address, instead of no_path.
func TestPeerLinksLookupOnlyNodeDialsEdge(t *testing.T) {
	w, lans, clouds := newPeerWorld(1, 1)
	edge, lk := lans[0], clouds[0]
	w.cs.byShare = map[string][]apiv1.ShareMember{} // a lookup holds no shares
	w.cs.reach[edge] = apiv1.NodeReach{Scope: apiv1.ReachScopeNode, ID: edge, Mode: apiv1.ReachNodeDials,
		Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRolePeer, LAN: "10.0.0.1:7401"}}}
	routes := []apiv1.NodeRoute{{Edges: []apiv1.RouteEdge{{NodeID: edge}}}}
	if e := w.links(lk, nil, routes)[edge]; e.Pull != apiv1.LinkReverse {
		t.Errorf("lookup view: %+v", e)
	}
	svcs := []apiv1.NodeService{{LookupNodeIDs: []string{lk}}}
	if e := w.links(edge, svcs, nil)[lk]; e.Serve != apiv1.LinkReverse || e.Address != w.cs.nodeByID[lk].PeerAddress {
		t.Errorf("edge view: %+v", e)
	}
	// Without the lookup's peer listener there is no path either way.
	n := w.cs.nodeByID[lk]
	n.PeerAddress = ""
	w.cs.nodeByID[lk] = n
	for i := range w.cs.nodes {
		if w.cs.nodes[i].ID == lk {
			w.cs.nodes[i] = n
		}
	}
	rec := w.cs.reach[lk]
	rec.Addresses = rec.Addresses[:1]
	w.cs.reach[lk] = rec
	if e := w.links(lk, nil, routes)[edge]; e.Pull != apiv1.LinkNone {
		t.Errorf("lookup without peer listener: %+v", e)
	}
}

// TestPeerLinksProvisionedLookup (card PD3 gap 2): a lookup-only cloud
// server as provisioning records it (control and peer :7401 at its public
// address, no heartbeat peer address yet) and a node_dials LAN edge: the
// edge dials the lookup's recorded peer address, the lookup pulls
// reversed.
func TestPeerLinksProvisionedLookup(t *testing.T) {
	w, lans, clouds := newPeerWorld(1, 1)
	edge, lk := lans[0], clouds[0]
	w.cs.byShare = map[string][]apiv1.ShareMember{}
	w.cs.reach[edge] = apiv1.NodeReach{Scope: apiv1.ReachScopeNode, ID: edge, Mode: apiv1.ReachNodeDials,
		Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRolePeer, LAN: "10.0.0.1:7401"}}}
	n := w.cs.nodeByID[lk]
	n.PeerAddress = ""
	w.cs.nodeByID[lk] = n
	for i := range w.cs.nodes {
		if w.cs.nodes[i].ID == lk {
			w.cs.nodes[i] = n
		}
	}
	w.cs.reach[lk] = apiv1.NodeReach{Scope: apiv1.ReachScopeNode, ID: lk, Mode: apiv1.ReachControllerDials,
		Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleControl, Public: "203.0.113.9:7405"},
			{Role: apiv1.ReachRolePeer, Public: "203.0.113.9:7401"}, {Role: apiv1.ReachRoleLookupHTTP, Public: "203.0.113.9:7402"}}}
	routes := []apiv1.NodeRoute{{Edges: []apiv1.RouteEdge{{NodeID: edge}}}}
	if e := w.links(lk, nil, routes)[edge]; e.Pull != apiv1.LinkReverse {
		t.Errorf("lookup view: %+v", e)
	}
	svcs := []apiv1.NodeService{{LookupNodeIDs: []string{lk}}}
	if e := w.links(edge, svcs, nil)[lk]; e.Serve != apiv1.LinkReverse || e.Address != "203.0.113.9:7401" {
		t.Errorf("edge view: %+v", e)
	}
}

// TestPeerLinksHealthFlip: a direct cloud-cloud link reported failing is
// reversed when the server can dial the puller, and stays reversed for
// the hold.
func TestPeerLinksHealthFlip(t *testing.T) {
	w, _, clouds := newPeerWorld(0, 2)
	c1, c2 := clouds[0], clouds[1]
	now := time.Now()
	health := []apiv1.LinkHealth{{FromNodeID: c2, ToNodeID: c1, State: apiv1.LinkFailing}}
	w.s.now = func() time.Time { return now }
	w.s.opts.LinkHealth = func() ([]apiv1.LinkHealth, error) { return health, nil }
	w.s.checkLinkHealth()
	if !w.s.modeDirty.Load() {
		t.Error("a new failing link must mark snapshots for rebuild")
	}
	if e := w.links(c1, nil, nil)[c2]; e.Pull != apiv1.LinkReverse {
		t.Errorf("puller view after failure: %+v", e)
	}
	if e := w.links(c2, nil, nil)[c1]; e.Serve != apiv1.LinkReverse || e.Address != w.cs.nodeByID[c1].PeerAddress {
		t.Errorf("server view after failure: %+v", e)
	}
	// Healthy again: still reversed within the hold, direct after it.
	health = nil
	w.s.modeDirty.Store(false)
	now = now.Add(linkCheckGap + time.Second)
	w.s.checkLinkHealth()
	if e := w.links(c1, nil, nil)[c2]; e.Pull != apiv1.LinkReverse {
		t.Errorf("flip dropped within hold: %+v", e)
	}
	now = now.Add(linkFlipHold)
	w.s.checkLinkHealth()
	if !w.s.modeDirty.Load() {
		t.Error("an expired flip must mark snapshots for rebuild")
	}
	if _, ok := w.links(c1, nil, nil)[c2]; ok {
		t.Error("flip kept after hold")
	}
}

// TestInternalExposure: site exposure, overridden by group and node reach
// records, marks route edges internal.
func TestInternalExposure(t *testing.T) {
	w, lans, _ := newPeerWorld(2, 0)
	site := apiv1.NewID(apiv1.PrefixSite)
	w.cs.sites[site] = apiv1.Site{ID: site, Exposure: apiv1.ExposureInternal}
	for i, id := range lans {
		n := w.cs.nodeByID[id]
		n.SiteID = site
		w.cs.nodeByID[id], w.cs.nodes[i] = n, n
	}
	if !w.cs.internal(lans[0]) {
		t.Error("site exposure internal not applied")
	}
	w.cs.reach[lans[1]] = apiv1.NodeReach{Scope: apiv1.ReachScopeNode, ID: lans[1], Exposure: apiv1.ExposurePublic}
	if w.cs.internal(lans[1]) {
		t.Error("node exposure must override the site's")
	}
}

// TestPeerLinksCacheSync (v42): cache sync peers of a proxy service get
// links both ways like share co-members: the cloud edge pulls the LAN
// edge's bodies reversed and the LAN edge dials the cloud edge.
func TestPeerLinksCacheSync(t *testing.T) {
	w, lans, clouds := newPeerWorld(1, 1)
	lan, cloud := lans[0], clouds[0]
	w.cs.byShare = map[string][]apiv1.ShareMember{} // proxy: no shares
	svc := func(peer string) []apiv1.NodeService {
		return []apiv1.NodeService{{CacheSyncPeers: []apiv1.CacheSyncPeer{{NodeID: peer}}}}
	}
	if e := w.links(cloud, svc(lan), nil)[lan]; e.Pull != apiv1.LinkReverse {
		t.Errorf("cloud view: %+v", e)
	}
	if e := w.links(lan, svc(cloud), nil)[cloud]; e.Serve != apiv1.LinkReverse || e.Address == "" {
		t.Errorf("LAN view: %+v", e)
	}
}
