package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

// Share peer sets (card 40 follow-up). Agents advertising
// apiv1.CapabilityPeerSets get memberships without inline peers; each
// share's members are one document per share, kept here with its own
// revision and a log of which members changed in which revision, so an
// agent acknowledging an older revision gets only the changed entries.
// A liveness flip therefore moves one revision per share and sends each
// member a one-entry delta instead of rebuilding and re-sending every
// share-mate's snapshot.
//
// Each set's epoch, revision, entry fingerprints and recent change log
// are persisted in control_peer_sets (follow-up 2) in the rebuild's
// transaction, before any agent is sent the revision. A restarted
// controller, even after SIGKILL, keeps serving the same epoch: agents
// that acknowledged an older revision get a delta, and changes made
// while it was down (e.g. liveness) are diffed against the persisted
// fingerprints and logged as one more revision.

// peerLogMax bounds each peer set's change log; agents further behind
// get the full set.
const peerLogMax = 4096

// peerLogPersist bounds the persisted part of the change log: after a
// restart, agents further behind than this get the full set.
const peerLogPersist = 512

type peerChange struct {
	rev  uint64
	node string
}

// peerSet is one share's current peer document. Reconcile replaces
// s.peerSets entries (never mutates a published value) under s.mu;
// Exchange reads them under s.mu.
type peerSet struct {
	// epoch is the lineage revisions count in: the controller boot that
	// first built the set; persisted, so restarts keep it.
	epoch string
	rev   uint64
	hash  string
	doc   []apiv1.SharePeer // node ID order
	peers map[string]apiv1.SharePeer
	log   []peerChange // ascending rev
	// floor: acknowledged revisions >= floor are served from log.
	floor uint64
	// loaded: read from control_peer_sets and not rebuilt yet; doc and
	// peers are empty and fps holds the persisted entry fingerprints.
	loaded bool
	fps    map[string]string
}

// peerFingerprint identifies a peer entry's content in
// control_peer_sets (sha256 of its JSON, 64 bits; a collision only means
// a stale entry, which the agent's hash check catches).
func peerFingerprint(p apiv1.SharePeer) string {
	b, _ := json.Marshal(p)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// peerEntry is member m of share as its share-mates see it.
func peerEntry(cs clusterState, m apiv1.ShareMember, pn apiv1.NodeIdentity, share string) apiv1.SharePeer {
	return apiv1.SharePeer{NodeID: m.NodeID, Role: m.Role, Address: pn.PeerAddress,
		SiteID: pn.SiteID, GroupIDs: pn.GroupIDs, Lost: cs.lost[apiv1.ShareMemberID(m.NodeID, share)]}
}

// sharePeerDoc lists share's members on approved nodes in node ID order,
// bounded by apiv1.MaxPeerSetMembers.
func sharePeerDoc(cs clusterState, share string) []apiv1.SharePeer {
	var out []apiv1.SharePeer
	for _, m := range cs.byShare[share] {
		pn, ok := cs.nodeByID[m.NodeID]
		if !ok || pn.Membership != apiv1.MembershipApproved {
			continue
		}
		if len(out) >= apiv1.MaxPeerSetMembers {
			break
		}
		out = append(out, peerEntry(cs, m, pn, share))
	}
	slices.SortFunc(out, func(a, b apiv1.SharePeer) int { return strings.Compare(a.NodeID, b.NodeID) })
	return out
}

func peerEqual(a, b apiv1.SharePeer) bool {
	return a.NodeID == b.NodeID && a.Role == b.Role && a.Address == b.Address && a.SiteID == b.SiteID &&
		a.Lost == b.Lost && slices.Equal(a.GroupIDs, b.GroupIDs)
}

// nextPeerSet is a share's recomputed peer document and the members that
// changed against the current one (nil: unchanged).
type nextPeerSet struct {
	share string
	doc   []apiv1.SharePeer
	peers map[string]apiv1.SharePeer
	diff  []string
}

// diffPeerSets recomputes every share's peer document from cs against
// cur. It only reads cur, which only reconcile (under recMu) replaces,
// so callers holding recMu may call it without s.mu. A loaded set is
// always returned (diff may be empty) so its document gets filled in.
func diffPeerSets(cs clusterState, cur map[string]*peerSet) (next []nextPeerSet, gone []string) {
	for share := range cur {
		if _, ok := cs.shares[share]; !ok {
			gone = append(gone, share)
		}
	}
	for share := range cs.shares {
		doc := sharePeerDoc(cs, share)
		peers := make(map[string]apiv1.SharePeer, len(doc))
		for _, p := range doc {
			peers[p.NodeID] = p
		}
		ps := cur[share]
		var diff []string
		switch {
		case ps == nil:
			diff = make([]string, 0, len(doc))
			for _, p := range doc {
				diff = append(diff, p.NodeID)
			}
		case ps.loaded:
			for _, p := range doc {
				if fp, ok := ps.fps[p.NodeID]; !ok || fp != peerFingerprint(p) {
					diff = append(diff, p.NodeID)
				}
			}
			for id := range ps.fps {
				if _, ok := peers[id]; !ok {
					diff = append(diff, id)
				}
			}
		default:
			for _, p := range doc {
				if old, ok := ps.peers[p.NodeID]; !ok || !peerEqual(old, p) {
					diff = append(diff, p.NodeID)
				}
			}
			for id := range ps.peers {
				if _, ok := peers[id]; !ok {
					diff = append(diff, id)
				}
			}
			if len(diff) == 0 {
				continue
			}
		}
		slices.Sort(diff)
		next = append(next, nextPeerSet{share: share, doc: doc, peers: peers, diff: diff})
	}
	return next, gone
}

// advancePeerSet returns cur (nil: none yet) moved to n as a new value;
// a new set starts epoch boot. An empty diff only fills in a loaded set.
func advancePeerSet(cur *peerSet, n nextPeerSet, boot string) *peerSet {
	ps := &peerSet{epoch: boot, doc: n.doc, peers: n.peers, hash: apiv1.PeerSetHash(n.doc)}
	if cur != nil {
		ps.epoch, ps.rev, ps.floor, ps.log = cur.epoch, cur.rev, cur.floor, cur.log
	}
	if len(n.diff) == 0 {
		return ps
	}
	ps.rev++
	// Appending past cur.log's length never touches what readers of cur
	// see (they read cur.log[:len]).
	for _, id := range n.diff {
		ps.log = append(ps.log, peerChange{rev: ps.rev, node: id})
	}
	if cut := len(ps.log) - peerLogMax; cut > 0 {
		ps.floor = ps.log[cut-1].rev
		ps.log = slices.Clone(ps.log[cut:])
	}
	return ps
}

// peerSetPlan is a rebuild's peer set changes: the new values to install
// and what to persist first.
type peerSetPlan struct {
	sets  map[string]*peerSet
	dirty []string // shares whose revision moved (rows to write)
	gone  []string
}

// planPeerSets advances the current sets by next. Callers hold recMu.
func (s *Service) planPeerSets(next []nextPeerSet, gone []string) peerSetPlan {
	p := peerSetPlan{sets: make(map[string]*peerSet, len(next)), gone: gone}
	for _, n := range next {
		p.sets[n.share] = advancePeerSet(s.peerSets[n.share], n, s.boot)
		if len(n.diff) > 0 {
			p.dirty = append(p.dirty, n.share)
		}
	}
	return p
}

const upsertPeerSet = `INSERT INTO control_peer_sets (share_id, epoch, revision, hash, floor, fingerprints, change_log, updated_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (share_id) DO UPDATE SET epoch = excluded.epoch, revision = excluded.revision, hash = excluded.hash,
	floor = excluded.floor, fingerprints = excluded.fingerprints, change_log = excluded.change_log, updated_at = excluded.updated_at`

// persist writes p's moved sets and deletes gone ones in tx.
func (p peerSetPlan) persist(now time.Time) func(tx *store.Tx) error {
	return func(tx *store.Tx) error {
		for _, share := range p.gone {
			if _, err := tx.Exec(`DELETE FROM control_peer_sets WHERE share_id = ?`, share); err != nil {
				return err
			}
		}
		for _, share := range p.dirty {
			ps := p.sets[share]
			fps := make(map[string]string, len(ps.doc))
			for _, e := range ps.doc {
				fps[e.NodeID] = peerFingerprint(e)
			}
			log, floor := ps.log, ps.floor
			if cut := len(log) - peerLogPersist; cut > 0 {
				floor = max(floor, log[cut-1].rev)
				log = log[cut:]
			}
			// A cut inside a revision leaves entries at floor; acks at
			// floor only need later ones.
			for len(log) > 0 && log[0].rev <= floor {
				log = log[1:]
			}
			entries := make([][2]any, len(log))
			for i, c := range log {
				entries[i] = [2]any{c.rev, c.node}
			}
			fb, _ := json.Marshal(fps)
			lb, _ := json.Marshal(entries)
			if _, err := tx.Exec(upsertPeerSet, share, ps.epoch, int64(ps.rev), ps.hash, int64(floor),
				string(fb), string(lb), store.Nanos(now)); err != nil {
				return err
			}
		}
		return nil
	}
}

// empty: nothing to persist.
func (p peerSetPlan) empty() bool { return len(p.dirty) == 0 && len(p.gone) == 0 }

// applyPeerSetsLocked installs p. Callers hold recMu and s.mu, and have
// persisted p.
func (s *Service) applyPeerSetsLocked(p peerSetPlan) {
	for _, share := range p.gone {
		delete(s.peerSets, share)
	}
	for share, ps := range p.sets {
		s.peerSets[share] = ps
	}
}

// loadPeerSets reads control_peer_sets into s.peerSets (Start, before
// the first rebuild). Unreadable rows are skipped: their shares start a
// new epoch.
func (s *Service) loadPeerSets(ctx context.Context, r *store.ReadTx) error {
	rows, err := r.Query(`SELECT share_id, epoch, revision, hash, floor, fingerprints, change_log FROM control_peer_sets`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			ps         = &peerSet{loaded: true}
			share      string
			rev, floor int64
			fb, lb     string
			entries    [][2]json.RawMessage
		)
		if err := rows.Scan(&share, &ps.epoch, &rev, &ps.hash, &floor, &fb, &lb); err != nil {
			return store.DBError(ctx, err, "read peer sets")
		}
		ps.rev, ps.floor = uint64(rev), uint64(floor)
		if err := json.Unmarshal([]byte(fb), &ps.fps); err != nil || ps.fps == nil || json.Unmarshal([]byte(lb), &entries) != nil {
			s.log.Warn("discarding unreadable persisted peer set", "share", share)
			continue
		}
		ok := ps.rev > 0 && ps.floor <= ps.rev
		for _, e := range entries {
			var c peerChange
			if json.Unmarshal(e[0], &c.rev) != nil || json.Unmarshal(e[1], &c.node) != nil || c.rev > ps.rev ||
				(len(ps.log) > 0 && c.rev < ps.log[len(ps.log)-1].rev) {
				ok = false
				break
			}
			if c.rev <= ps.floor {
				continue // not needed: acks >= floor want later revisions
			}
			ps.log = append(ps.log, c)
		}
		if !ok {
			s.log.Warn("discarding inconsistent persisted peer set", "share", share)
			continue
		}
		s.peerSets[share] = ps
	}
	return store.DBError(ctx, rows.Err(), "read peer sets")
}

// peerUpdatesLocked returns the peer set updates node snapshot snap's
// agent needs given what it acknowledged. Callers hold s.mu.
func (s *Service) peerUpdatesLocked(snap *apiv1.ClusterSnapshot, acks []apiv1.PeerSetAck) []apiv1.PeerSetUpdate {
	if snap == nil {
		return nil
	}
	var out []apiv1.PeerSetUpdate
	for _, sh := range snap.Shares {
		if !sh.PeerSet {
			continue
		}
		ps := s.peerSets[sh.ShareID]
		if ps == nil || ps.rev == 0 || ps.loaded {
			continue
		}
		var (
			a   apiv1.PeerSetAck
			had bool
		)
		for _, x := range acks {
			if x.ShareID == sh.ShareID {
				a, had = x, true
				break
			}
		}
		// The hash check keeps a lineage rolled back by a restore from
		// confirming a revision number reused for other content.
		if had && a.Epoch == ps.epoch && a.Revision == ps.rev && (a.Hash == "" || a.Hash == ps.hash) {
			continue
		}
		u := apiv1.PeerSetUpdate{ShareID: sh.ShareID, Epoch: ps.epoch, Revision: ps.rev, Hash: ps.hash}
		switch {
		case had && a.Hash == ps.hash:
			// Same content (set from another epoch, or the set changed
			// and changed back): only the revision moves.
		case had && a.Epoch == ps.epoch && a.Revision > 0 && a.Revision >= ps.floor && a.Revision < ps.rev:
			seen := map[string]bool{}
			for i := len(ps.log) - 1; i >= 0 && ps.log[i].rev > a.Revision; i-- {
				seen[ps.log[i].node] = true
			}
			if 2*len(seen) > len(ps.doc) {
				u.Full, u.Peers = true, ps.doc
				break
			}
			ids := make([]string, 0, len(seen))
			for id := range seen {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			for _, id := range ids {
				if p, ok := ps.peers[id]; ok {
					u.Peers = append(u.Peers, p)
				} else {
					u.Removed = append(u.Removed, id)
				}
			}
		default:
			u.Full, u.Peers = true, ps.doc
		}
		out = append(out, u)
	}
	return out
}

// PeerSetRevision returns share's current peer set revision and size
// (0, 0: none); for tests and the fleet bench.
func (s *Service) PeerSetRevision(share string) (uint64, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ps := s.peerSets[share]; ps != nil {
		return ps.rev, len(ps.doc)
	}
	return 0, 0
}

// PeerSetRevisions sums the peer set revisions of every share; the fleet
// bench compares it before and after a partition.
func (s *Service) PeerSetRevisions() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n uint64
	for _, ps := range s.peerSets {
		n += ps.rev
	}
	return n
}
