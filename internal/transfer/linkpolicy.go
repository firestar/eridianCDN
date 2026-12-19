package transfer

import (
	"slices"
	"strings"
	"time"

	apiv1 "meridian/api/v1"
)

// Link policies (card 42c): the operator's settings for the link to one
// peer, delivered in the snapshot (ClusterSnapshot.link_policies) and
// enforced on the receiving side. A disabled link is neither polled nor
// used as a transfer source; receive_bytes_per_second caps the bytes taken
// from the peer (on top of share bandwidth policies and automation
// throttles); max_attempts bounds the attempts per chunk against the peer
// before the transfer moves on to another source.

// applyLinks makes the snapshot's link policies effective. Called from the
// Run goroutine (step). When the set of disabled peers changes, every
// received share is re-planned so paths skipped while a link was disabled
// are fetched once it is enabled again.
func (r *Replicator) applyLinks(ps []apiv1.NodeLinkPolicy) {
	r.mu.Lock()
	next := make(map[string]apiv1.NodeLinkPolicy, len(ps))
	var off []string
	for _, p := range ps {
		next[p.PeerID] = p
		if !p.Enabled {
			off = append(off, p.PeerID)
		}
		if p.ReceiveBytesPerSecond > 0 {
			if l := r.linkLim[p.PeerID]; l != nil {
				l.SetRate(p.ReceiveBytesPerSecond)
			} else {
				r.linkLim[p.PeerID] = NewLimiter(p.ReceiveBytesPerSecond)
			}
		} else {
			delete(r.linkLim, p.PeerID)
		}
	}
	for peer := range r.linkLim {
		if _, ok := next[peer]; !ok {
			delete(r.linkLim, peer)
		}
	}
	slices.Sort(off)
	sig := strings.Join(off, ",")
	changed := sig != r.linkOff
	r.linkPol, r.linkOff = next, sig
	r.mu.Unlock()
	if changed {
		for id := range r.lastReplan {
			r.lastReplan[id] = time.Time{} // due now
		}
		if sig != "" {
			r.Log.Info("link policies disable replication from peers", "peers", sig)
		}
	}
}

// linkDisabled reports whether the link to peer is disabled by policy.
func (r *Replicator) linkDisabled(peer string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.linkPol[peer]
	return ok && !p.Enabled
}

// dropDisabled removes sources whose link is disabled, keeping order.
func (r *Replicator) dropDisabled(src []apiv1.SharePeer) []apiv1.SharePeer {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.DeleteFunc(src, func(p apiv1.SharePeer) bool {
		pol, ok := r.linkPol[p.NodeID]
		return ok && !pol.Enabled
	})
}

// linkAttempts is the per-chunk attempt bound against peer.
func (r *Replicator) linkAttempts(peer string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.linkPol[peer]; ok {
		return p.Attempts()
	}
	return apiv1.DefaultLinkAttempts
}

// LinkPolicyInUse reports the policy applied to peer (ok false: none);
// diagnostics and tests.
func (r *Replicator) LinkPolicyInUse(peer string) (apiv1.NodeLinkPolicy, bool) {
	r.init()
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.linkPol[peer]
	return p, ok
}
