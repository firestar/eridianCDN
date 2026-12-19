package control

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	apiv1 "meridian/api/v1"
)

// Agent side of share peer sets (card 40 follow-up): the agent keeps each
// share's peer set with the epoch/revision/hash it acknowledges, persists
// them next to the snapshot and fills NodeShare.Peers of peer-set
// memberships for its consumers (Agent.Snapshot), so replication and the
// peer server see the same peer lists as with inline delivery.

// heldPeerSet is one share's peer set as the agent holds it.
type heldPeerSet struct {
	Epoch    string            `json:"epoch"`
	Revision uint64            `json:"revision"`
	Hash     string            `json:"hash"`
	Peers    []apiv1.SharePeer `json:"peers"` // node ID order
}

// peerSetsDoc is the persisted peer_sets.json.
type peerSetsDoc struct {
	Sets map[string]*heldPeerSet `json:"sets"`
}

// loadPeerSetsLocked reads persisted peer sets, dropping any whose
// content no longer matches its hash. Callers hold a.mu.
func (a *Agent) loadPeerSetsLocked() {
	a.sets = map[string]*heldPeerSet{}
	b, err := os.ReadFile(filepath.Join(a.Dir, peerSetsFile))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			a.Logger.Warn("cannot read persisted peer sets; fetching them again", "err", err)
		}
		return
	}
	var doc peerSetsDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		a.Logger.Warn("discarding unreadable persisted peer sets", "err", err)
		return
	}
	for id, hs := range doc.Sets {
		if hs == nil || apiv1.ValidateID(id, apiv1.PrefixShare) != nil || len(hs.Peers) > apiv1.MaxPeerSetMembers ||
			apiv1.PeerSetHash(hs.Peers) != hs.Hash {
			continue
		}
		a.sets[id] = hs
	}
}

// peerAcksLocked lists the held peer sets for the heartbeat. Callers
// hold a.mu.
func (a *Agent) peerAcksLocked() []apiv1.PeerSetAck {
	if len(a.sets) == 0 {
		return nil
	}
	out := make([]apiv1.PeerSetAck, 0, len(a.sets))
	for id, hs := range a.sets {
		out = append(out, apiv1.PeerSetAck{ShareID: id, Epoch: hs.Epoch, Revision: hs.Revision, Hash: hs.Hash})
	}
	slices.SortFunc(out, func(x, y apiv1.PeerSetAck) int { return strings.Compare(x.ShareID, y.ShareID) })
	if len(out) > apiv1.MaxNodeShares {
		out = out[:apiv1.MaxNodeShares]
	}
	return out
}

// applyPeerSets applies the response's peer set updates, drops sets of
// shares no longer in the snapshot and persists the result. acks: what
// the agent acknowledges changed (it should heartbeat again at once);
// view: some peer list consumers see changed.
func (a *Agent) applyPeerSets(us []apiv1.PeerSetUpdate) (acks, view bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sets == nil {
		a.sets = map[string]*heldPeerSet{}
	}
	dirty := false
	updated := map[string]bool{}
	for _, u := range us {
		updated[u.ShareID] = true
		hs := a.sets[u.ShareID]
		next := map[string]apiv1.SharePeer{}
		switch {
		case u.Full:
		case hs == nil:
			// A delta for a set this agent does not hold: acknowledge
			// nothing so the next response carries the full set.
			acks = true
			continue
		default:
			for _, p := range hs.Peers {
				next[p.NodeID] = p
			}
		}
		for _, p := range u.Peers {
			next[p.NodeID] = p
		}
		for _, id := range u.Removed {
			delete(next, id)
		}
		peers := make([]apiv1.SharePeer, 0, len(next))
		for _, p := range next {
			peers = append(peers, p)
		}
		slices.SortFunc(peers, func(x, y apiv1.SharePeer) int { return strings.Compare(x.NodeID, y.NodeID) })
		acks, dirty = true, true
		if u.Full {
			a.peerFull.Add(1)
		} else {
			a.peerDelta.Add(1)
		}
		if h := apiv1.PeerSetHash(peers); h != u.Hash || len(peers) > apiv1.MaxPeerSetMembers {
			a.Logger.Warn("share peer set does not match the controller's; fetching it again", "share", u.ShareID, "revision", u.Revision)
			a.peerMismatch.Add(1)
			delete(a.sets, u.ShareID)
			view = view || hs != nil
			continue
		}
		if hs == nil || hs.Hash != u.Hash {
			view = true
		}
		a.sets[u.ShareID] = &heldPeerSet{Epoch: u.Epoch, Revision: u.Revision, Hash: u.Hash, Peers: peers}
	}
	keep := map[string]bool{}
	if a.snap != nil {
		for _, sh := range a.snap.Shares {
			keep[sh.ShareID] = true
		}
	}
	for id := range a.sets {
		if !keep[id] && !updated[id] {
			delete(a.sets, id)
			dirty = true
		}
	}
	if dirty {
		b, err := json.Marshal(peerSetsDoc{Sets: a.sets})
		if err == nil {
			err = writeFileAtomic(filepath.Join(a.Dir, peerSetsFile), append(b, '\n'))
		}
		if err != nil {
			// The sets stay in memory; after a restart they are fetched again.
			a.Logger.Warn("cannot persist share peer sets", "err", err)
		}
	}
	return acks, view
}

// refreshViewLocked rebuilds the consumers' snapshot from the delivered
// one and the held peer sets. Callers hold a.mu.
func (a *Agent) refreshViewLocked() {
	if a.snap == nil {
		a.view = nil
		return
	}
	v := *a.snap
	if !slices.ContainsFunc(v.Shares, func(sh apiv1.NodeShare) bool { return sh.PeerSet }) {
		a.view = &v
		return
	}
	v.Shares = slices.Clone(v.Shares)
	for i := range v.Shares {
		sh := &v.Shares[i]
		if !sh.PeerSet {
			continue
		}
		sh.Peers = nil
		hs := a.sets[sh.ShareID]
		if hs == nil {
			continue // not fetched yet: no peers until it arrives
		}
		peers := make([]apiv1.SharePeer, 0, len(hs.Peers))
		for _, p := range hs.Peers {
			if p.NodeID == v.NodeID {
				continue
			}
			if len(peers) >= apiv1.MaxSharePeers {
				break
			}
			peers = append(peers, p)
		}
		sh.Peers = peers
	}
	a.view = &v
}

// PeerSetStats counts the peer set updates applied: full sets, deltas
// (including revision-only confirmations) and results that did not match
// the controller's hash (for the fleet bench).
func (a *Agent) PeerSetStats() (full, delta, mismatch int64) {
	return a.peerFull.Load(), a.peerDelta.Load(), a.peerMismatch.Load()
}
