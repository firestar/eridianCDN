package control

import (
	"slices"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// Peer link directions (card PD3). Private networks dial out only: a
// cloud member cannot open a connection to a LAN member, but the LAN
// member can open one to it. For every share co-member and every
// lookup/edge pair the controller decides, per direction, whether the
// puller dials the server (direct), the server dials the puller and the
// puller sends its requests over that connection (reverse) or neither is
// possible (none), from the nodes' reachability (apiv1.ChooseLink) and
// live link health, and delivers the result to both ends in
// ClusterSnapshot.peer_links. Default links are not listed, so a cluster
// without reach records gets no entries and no new revisions.

// Link health flips. A direct link the puller reports failing (telemetry,
// observed by the receiving side) is reversed for linkFlipHold when the
// server can dial the puller; the hold keeps the link from flapping back
// as soon as the reversed transfers make it healthy again.
const (
	linkFlipHold  = 30 * time.Minute
	linkCheckGap  = 30 * time.Second
	linkFlipLimit = 10000
)

type linkFlips struct {
	mu    sync.Mutex
	until map[[2]string]time.Time // (server, puller) -> hold end
	last  time.Time               // last check
}

// checkLinkHealth refreshes the flipped links from Options.LinkHealth at
// most every linkCheckGap; a change marks snapshots for a rebuild.
func (s *Service) checkLinkHealth() {
	if s.opts.LinkHealth == nil {
		return
	}
	now := s.now()
	f := &s.links
	f.mu.Lock()
	if !f.last.IsZero() && now.Sub(f.last) < linkCheckGap {
		f.mu.Unlock()
		return
	}
	f.last = now
	f.mu.Unlock()
	links, err := s.opts.LinkHealth()
	if err != nil {
		s.log.Debug("link health unavailable for peer link directions", "err", err)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.until == nil {
		f.until = map[[2]string]time.Time{}
	}
	changed := false
	for k, t := range f.until {
		if !now.Before(t) {
			delete(f.until, k)
			changed = true
		}
	}
	for _, l := range links {
		if l.State != apiv1.LinkFailing || l.FromNodeID == "" || l.ToNodeID == "" {
			continue
		}
		k := [2]string{l.FromNodeID, l.ToNodeID}
		if _, ok := f.until[k]; !ok {
			if len(f.until) >= linkFlipLimit {
				continue
			}
			changed = true
		}
		f.until[k] = now.Add(linkFlipHold)
	}
	if changed {
		s.modeDirty.Store(true)
	}
}

// failingLinks returns the held (server, puller) links.
func (s *Service) failingLinks() map[[2]string]bool {
	f := &s.links
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[[2]string]bool, len(f.until))
	for k := range f.until {
		out[k] = true
	}
	return out
}

// preparePeerLinks fills cs's endpoints and failing links for peerLinks.
func (s *Service) preparePeerLinks(cs *clusterState) {
	cs.endpoints = make(map[string]apiv1.LinkEndpoint, len(cs.nodes))
	for _, n := range cs.nodes {
		if n.Membership != apiv1.MembershipApproved {
			continue
		}
		res := apiv1.ResolveReach(cs.reach, n.ID, n.GroupIDs)
		cs.endpoints[n.ID] = apiv1.LinkEndpointOf(n.ID, res, n.PeerAddress)
	}
	cs.failing = s.failingLinks()
	rs := s.reachLocked()
	rs.mu.Lock()
	rs.ends = cs.endpoints
	rs.mu.Unlock()
}

// internal reports whether node id's edges are internal-only (card PD3).
func (cs *clusterState) internal(id string) bool {
	n, ok := cs.nodeByID[id]
	if !ok {
		return false
	}
	var site *apiv1.Site
	if st, ok := cs.sites[n.SiteID]; ok {
		site = &st
	}
	e, _ := apiv1.ResolveExposure(apiv1.ResolveReach(cs.reach, n.ID, n.GroupIDs), site)
	return e == apiv1.ExposureInternal
}

// peerLinks are n's non-default links: with its share co-members (both
// directions), with the edges of its routes (it pulls), with the lookups
// routing to its services (they pull) and with its services' cache sync
// peers (both directions, v42).
func peerLinks(cs clusterState, n apiv1.NodeIdentity, shares []apiv1.NodeShare, svcs []apiv1.NodeService, routes []apiv1.NodeRoute) []apiv1.PeerLink {
	me, ok := cs.endpoints[n.ID]
	if !ok {
		return nil
	}
	const pull, serve = 1, 2
	dirs := map[string]int{}
	for _, sh := range shares {
		for _, m := range cs.byShare[sh.ShareID] {
			if m.NodeID != n.ID {
				dirs[m.NodeID] |= pull | serve
			}
		}
	}
	for _, r := range routes {
		for _, e := range r.Edges {
			if e.NodeID != n.ID {
				dirs[e.NodeID] |= pull
			}
		}
	}
	for _, sv := range svcs {
		for _, l := range sv.LookupNodeIDs {
			if l != n.ID {
				dirs[l] |= serve
			}
		}
		// Cache sync (v42): each side announces to the other and pulls
		// the other's bodies.
		for _, p := range sv.CacheSyncPeers {
			dirs[p.NodeID] |= pull | serve
		}
	}
	var out []apiv1.PeerLink
	for id, d := range dirs {
		pe, ok := cs.endpoints[id]
		if !ok {
			continue // not approved: no link at all
		}
		l := linkEntry(me, pe, cs.nodeByID[id].PeerAddress, d&pull != 0, d&serve != 0, cs.failing)
		if l.Pull != "" || l.Serve != "" || l.Address != "" {
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(a, b apiv1.PeerLink) int { return strings.Compare(a.PeerID, b.PeerID) })
	if len(out) > apiv1.MaxPeerLinks {
		out = out[:apiv1.MaxPeerLinks]
	}
	return out
}

// linkEntry is me's link with peer pe (delivered at address def).
func linkEntry(me, pe apiv1.LinkEndpoint, def string, pull, serve bool, failing map[[2]string]bool) apiv1.PeerLink {
	l := apiv1.PeerLink{PeerID: pe.NodeID}
	var reasons []string
	if pull {
		c := apiv1.ChooseLink(me, pe, failing[[2]string{pe.NodeID, me.NodeID}])
		switch {
		case c.Mode != apiv1.LinkDirect:
			l.Pull = c.Mode
			reasons = append(reasons, "pull: "+c.Reason)
		case c.PullAddr != def:
			l.Address = c.PullAddr
		}
	}
	if serve {
		c := apiv1.ChooseLink(pe, me, failing[[2]string{me.NodeID, pe.NodeID}])
		switch c.Mode {
		case apiv1.LinkReverse:
			l.Serve, l.Address = c.Mode, c.ServeAddr
			reasons = append(reasons, "serve: "+c.Reason)
		case apiv1.LinkNone:
			l.Serve = c.Mode
			reasons = append(reasons, "serve: "+c.Reason)
		}
	}
	if len(reasons) > 0 {
		r := strings.Join(reasons, "; ")
		if len(r) > 256 {
			r = r[:256]
		}
		l.Reason = r
	}
	return l
}

// PeerLinksOf returns node id's delivered peer links (card PD3; nil:
// none or no snapshot).
func (s *Service) PeerLinksOf(id string) []apiv1.PeerLink {
	snap, ok := s.Snapshot(id)
	if !ok {
		return nil
	}
	return snap.PeerLinks
}

// LinkEndpoint returns node id's reachability endpoint as of the last
// rebuild (card PD3: controller probes, placement warnings).
func (s *Service) LinkEndpoint(id string) (apiv1.LinkEndpoint, bool) {
	rs := s.reachLocked()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	e, ok := rs.ends[id]
	return e, ok
}
