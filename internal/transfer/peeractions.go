package transfer

import (
	"fmt"
	"slices"
	"strings"
	"time"

	apiv1 "meridian/api/v1"
)

// Agent-side automation actions (card 37b) on one sending peer's link:
// redial, alternate path and throttle. Their effects live in memory; the
// node's action runner (internal/nodeactions) re-applies timed ones that
// are still running after an agent restart.

// peerCap is a throttled link's cap until a time.
type peerCap struct {
	lim   *Limiter
	until time.Time
}

// capLocked returns peer's current cap (nil: none), dropping an expired
// one. Callers hold r.mu.
func (r *Replicator) capLocked(peer string) *peerCap {
	pc := r.caps[peer]
	if pc == nil {
		return nil
	}
	if !r.now().Before(pc.until) {
		delete(r.caps, peer)
		return nil
	}
	return pc
}

// started reports whether Run opened the replicator (client present).
func (r *Replicator) started() (*peerClient, error) {
	r.init()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "replication is not running")
	}
	return r.client, nil
}

// peerShares lists the received shares in the applied snapshot where peer
// sends, and how many of them have another sending peer.
func (r *Replicator) peerShares(peer string) (shares []string, alternatives int) {
	snap, ok := r.Snapshots.Snapshot()
	if !ok {
		return nil, 0
	}
	for _, sh := range snap.Shares {
		if !sh.Role.Receives() {
			continue
		}
		senders := sendingPeers(sh)
		if _, ok := senders[peer]; !ok {
			continue
		}
		shares = append(shares, sh.ShareID)
		if len(senders) > 1 {
			alternatives++
		}
	}
	sort := slices.Clone(shares)
	slices.Sort(sort)
	return sort, alternatives
}

// Redial drops this node's connections to peer and retries its inventory
// polls at once (backoff cleared), so the next request dials afresh.
func (r *Replicator) Redial(peer string) (string, error) {
	c, err := r.started()
	if err != nil {
		return "", err
	}
	c.reset(peer)
	r.mu.Lock()
	n := 0
	for key := range r.nextPoll {
		if strings.HasSuffix(key, "|"+peer) {
			delete(r.nextPoll, key)
			delete(r.pollFails, key)
			n++
		}
	}
	r.mu.Unlock()
	r.Kick()
	shares, _ := r.peerShares(peer)
	r.Log.Info("redialing peer (automation)", "peer", peer, "shares", len(shares))
	if len(shares) == 0 {
		return fmt.Sprintf("connections to %s reset; it sends in no share received here", peer), nil
	}
	return fmt.Sprintf("connections to %s reset; inventory polls of %d share(s) retried now", peer, len(shares)), nil
}

// AvoidPeer prefers every other source over peer until until: transfers
// route around the link while another member holds the version, and use
// peer only as the last resort.
func (r *Replicator) AvoidPeer(peer string, until time.Time) (string, error) {
	if _, err := r.started(); err != nil {
		return "", err
	}
	r.mu.Lock()
	r.avoid[peer] = until
	r.mu.Unlock()
	r.Kick()
	shares, alt := r.peerShares(peer)
	r.Log.Info("avoiding peer as a source (automation)", "peer", peer, "until", until, "shares", len(shares), "with_alternatives", alt)
	return fmt.Sprintf("%s is the last-resort source until %s; %d of %d share(s) it sends have another source",
		peer, until.UTC().Format(time.RFC3339), alt, len(shares)), nil
}

// ThrottlePeer caps the bytes received from peer at rate bytes/s until
// until, on top of the shares' bandwidth policies.
func (r *Replicator) ThrottlePeer(peer string, rate uint64, until time.Time) (string, error) {
	if rate == 0 {
		return "", apiv1.NewError(apiv1.CodeInvalidArgument, "throttle rate must be positive")
	}
	if _, err := r.started(); err != nil {
		return "", err
	}
	r.mu.Lock()
	if pc := r.caps[peer]; pc != nil {
		pc.lim.SetRate(rate)
		pc.until = until
	} else {
		r.caps[peer] = &peerCap{lim: NewLimiter(rate), until: until}
	}
	r.mu.Unlock()
	r.Log.Info("throttling peer link (automation)", "peer", peer, "bytes_per_second", rate, "until", until)
	return fmt.Sprintf("bytes from %s capped at %d B/s until %s", peer, rate, until.UTC().Format(time.RFC3339)), nil
}

// PeerLimit reports peer's current link cap (0: none) and avoidance end
// (zero: not avoided); diagnostics and tests.
func (r *Replicator) PeerLimit(peer string) (rate uint64, avoidUntil time.Time) {
	r.init()
	r.mu.Lock()
	defer r.mu.Unlock()
	if pc := r.capLocked(peer); pc != nil {
		rate = pc.lim.Rate()
	}
	if t, ok := r.avoid[peer]; ok && r.now().Before(t) {
		avoidUntil = t
	}
	return rate, avoidUntil
}

// demoteAvoided moves peers avoided now to the end of src, keeping order
// otherwise; expired avoidances are dropped.
func (r *Replicator) demoteAvoided(src []apiv1.SharePeer) {
	r.mu.Lock()
	now := r.now()
	avoided := func(id string) bool {
		t, ok := r.avoid[id]
		if ok && !now.Before(t) {
			delete(r.avoid, id)
			return false
		}
		return ok
	}
	var keep, last []apiv1.SharePeer
	for _, p := range src {
		if avoided(p.NodeID) {
			last = append(last, p)
		} else {
			keep = append(keep, p)
		}
	}
	r.mu.Unlock()
	if len(last) == 0 {
		return
	}
	copy(src, append(keep, last...))
}
