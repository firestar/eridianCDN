package transfer

import (
	"context"
	"errors"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
	"eridian/internal/placement"
)

// Placement defaults (card 12).
const (
	DefaultEvictAfter    = 10 * time.Minute
	DefaultEvictInterval = 30 * time.Second
	DefaultReplanGap     = time.Minute
	// evictScanBatch bounds the local files classified per pass,
	// evictBatch the copies dropped per pass.
	evictScanBatch = 2000
	evictBatch     = 64
	// evictFresh: a holder's inventory must have been confirmed current
	// this recently to count as verified.
	evictFresh    = 5 * time.Minute
	statsInterval = 10 * time.Second
)

// sharePlan builds sh's placement as this node sees it: its peers as the
// snapshot lists them plus itself (never lost to itself).
func sharePlan(self apiv1.NodeIdentity, sh apiv1.NodeShare) *placement.Plan {
	ms := make([]placement.Member, 0, len(sh.Peers)+1)
	ms = append(ms, placement.Member{NodeID: self.ID, SiteID: self.SiteID, GroupIDs: self.GroupIDs, Role: sh.Role})
	for _, p := range sh.Peers {
		ms = append(ms, placement.Member{NodeID: p.NodeID, SiteID: p.SiteID, GroupIDs: p.GroupIDs, Role: p.Role, Lost: p.Lost})
	}
	return placement.New(sh.Policy.Placement, ms)
}

// polledPeers lists the peers whose inventories this node follows: every
// sending peer (sources) and, under hashed placement when this node may
// hold copies, the receiving peers of its own zone (to verify the copies
// they hold before dropping surplus ones here). far adds, for the paths
// whose repair here found no available sender or own-zone holder, a
// bounded set of other zones' receivers placement keeps them on
// (farHolders, cards 12c/12d).
func polledPeers(self apiv1.NodeIdentity, sh apiv1.NodeShare, pl *placement.Plan, far []string) map[string]apiv1.SharePeer {
	out := sendingPeers(sh)
	if pl == nil || !pl.Hashed() || !pl.Eligible(self.ID) {
		return out
	}
	for _, p := range sh.Peers {
		if p.Role.Receives() && p.SiteID == self.SiteID {
			out[p.NodeID] = p
		}
	}
	for _, p := range farHolders(self, sh, pl, far) {
		out[p.NodeID] = p
	}
	return out
}

// Cross-zone repair sources (cards 12c/12d): the holders of at most
// farPaths recent paths that needed them, in at most farZones other
// zones, at most farPeers in all, so a node polls a handful of extra
// inventories however large the fleet. farHold is how long the extra
// polls continue after the last repair that needed them.
const (
	farZones = 3
	farPaths = 32
	farPeers = 12
	farHold  = 10 * time.Minute
)

// farHolders picks the available, addressable receivers of other zones
// that placement pl keeps paths on (pl.Targets), for at most farZones
// zones chosen by rendezvous on this node's ID, at most farPeers in all.
// Paths are most recent last; recent paths are served first. The first
// pass takes one holder per path (as many paths covered as the cap
// allows), the second the rest of each path's targets in those zones, the
// third each zone's next-ranked member (a previous target while a newly
// joined member has not copied the file yet).
func farHolders(self apiv1.NodeIdentity, sh apiv1.NodeShare, pl *placement.Plan, paths []string) []apiv1.SharePeer {
	if len(paths) == 0 || pl == nil || !pl.Hashed() {
		return nil
	}
	byID := map[string]apiv1.SharePeer{}
	siteSet := map[string]bool{}
	for _, p := range sh.Peers {
		if p.Lost || !p.Role.Receives() || p.SiteID == self.SiteID || p.NodeID == self.ID || p.Address == "" {
			continue
		}
		byID[p.NodeID] = p
		siteSet[p.SiteID] = true
	}
	sites := make([]string, 0, len(siteSet))
	for s := range siteSet {
		sites = append(sites, s)
	}
	zones := placement.Top("zones|"+self.ID, sites, farZones)
	var out []apiv1.SharePeer
	seen := map[string]bool{}
	add := func(id string) bool {
		if len(out) >= farPeers {
			return false
		}
		p, ok := byID[id]
		if !ok || seen[id] {
			return false
		}
		seen[id] = true
		out = append(out, p)
		return true
	}
	copies := pl.Policy().Copies
	ranked := func(site, path string, k int) []string {
		z := pl.Zone(site)
		if z == nil {
			return nil
		}
		return placement.Top(path, z.Available, k)
	}
	// Pass 1: one holder per path, recent paths first.
	for i := len(paths) - 1; i >= 0 && len(out) < farPeers; i-- {
		covered := false
		for _, s := range zones {
			for _, id := range pl.Targets(s, paths[i]) {
				if seen[id] {
					covered = true
					break
				}
				if add(id) {
					covered = true
					break
				}
			}
			if covered {
				break
			}
		}
	}
	// Pass 2: every target of each path in the chosen zones.
	for i := len(paths) - 1; i >= 0 && len(out) < farPeers; i-- {
		for _, s := range zones {
			for _, id := range pl.Targets(s, paths[i]) {
				add(id)
			}
		}
	}
	// Pass 3: the next-ranked member, a likely previous target.
	for i := len(paths) - 1; i >= 0 && len(out) < farPeers; i-- {
		for _, s := range zones {
			if r := ranked(s, paths[i], copies+1); len(r) > copies {
				add(r[copies])
			}
		}
	}
	return out
}

// noteFar records that path's repair needs other zones' holders: it
// joins share's far paths (most recent last, at most farPaths) and the
// far polls continue until farHold after now. Owned by the Run goroutine.
func (r *Replicator) noteFar(share, path string, now time.Time) {
	ps := slices.DeleteFunc(r.farPaths[share], func(p string) bool { return p == path })
	ps = append(ps, path)
	if len(ps) > farPaths {
		ps = slices.Delete(ps, 0, len(ps)-farPaths)
	}
	r.farPaths[share] = ps
	r.farUntil[share] = now.Add(farHold)
}

// farWanted returns the paths whose other-zone holders share polls at
// now (nil once farHold passed, which also clears them). Owned by the Run
// goroutine.
func (r *Replicator) farWanted(share string, now time.Time) []string {
	if !r.farActive(share, now) {
		delete(r.farUntil, share)
		delete(r.farPaths, share)
		return nil
	}
	return r.farPaths[share]
}

// needFar reports whether a fetch of a hashed-placement file has no
// available sender or own-zone holder among sources, so other zones'
// holders must be consulted (card 12c).
func needFar(sources []apiv1.SharePeer, self string, pl *placement.Plan) bool {
	me, _ := pl.Member(self)
	for _, p := range sources {
		if !p.Lost && (p.Role.Sends() || p.SiteID == me.SiteID) {
			return false
		}
	}
	return true
}

// farActive reports whether share's cross-zone polls are wanted at now.
// Owned by the Run goroutine.
func (r *Replicator) farActive(share string, now time.Time) bool {
	return now.Before(r.farUntil[share])
}

// orderSources prefers available peers, then sending peers over
// receiving holders (card 12b fallback), then peers in this node's zone
// (repairs stay local where a copy exists), random within each tier.
func orderSources(src []apiv1.SharePeer, self string, pl *placement.Plan) {
	rand.Shuffle(len(src), func(a, b int) { src[a], src[b] = src[b], src[a] })
	me, _ := pl.Member(self)
	tier := func(p apiv1.SharePeer) int {
		t := 0
		if p.Lost {
			t += 4
		}
		if !p.Role.Sends() {
			t += 2
		}
		if p.SiteID != me.SiteID {
			t++
		}
		return t
	}
	sort.SliceStable(src, func(a, b int) bool { return tier(src[a]) < tier(src[b]) })
}

// placementPass classifies a batch of local files as kept or surplus and
// drops surplus copies whose designated holders are verified. Only under
// hashed placement and only on eligible members: a member the policy
// filters out keeps what it has (removing its membership frees it).
func (r *Replicator) placementPass(ctx context.Context, ix *inventory.Index, sh apiv1.NodeShare, pl *placement.Plan, self, root string, now time.Time) {
	id := sh.ShareID
	if now.Sub(r.lastEvict[id]) < r.EvictInterval {
		return
	}
	r.lastEvict[id] = now
	if !pl.Hashed() || !pl.Eligible(self) {
		r.cursor[id] = ""
		if err := r.st.clearSurplus(ctx, id); err != nil {
			r.Log.Warn("cannot update surplus copies", "share", id, "err", err)
		}
		return
	}
	rows, err := ix.Files(ctx, id, r.cursor[id], evictScanBatch)
	if err != nil {
		r.Log.Warn("cannot scan local files for placement", "share", id, "err", err)
		return
	}
	for _, row := range rows {
		if pl.IsTarget(self, row.Path) {
			err = r.st.unmarkSurplus(ctx, id, row.Path)
		} else {
			err = r.st.markSurplus(ctx, id, row.Path, row.Hash, now)
		}
		if err != nil {
			r.Log.Warn("cannot update surplus copies", "share", id, "err", err)
			return
		}
	}
	if len(rows) < evictScanBatch {
		r.cursor[id] = ""
	} else {
		r.cursor[id] = rows[len(rows)-1].Path
	}
	due, err := r.st.surplusDue(ctx, id, now.Add(-r.EvictAfter), evictBatch)
	if err != nil {
		r.Log.Warn("cannot read surplus copies", "share", id, "err", err)
		return
	}
	for _, s := range due {
		evicted, err := r.tryEvict(ctx, ix, sh, pl, self, root, s, now)
		switch {
		case err != nil:
			r.Log.Warn("cannot drop surplus copy; keeping it", "share", id, "path", s.path, "err", err)
		case evicted:
			r.stats.evicted.Add(1)
			r.Log.Debug("dropped surplus copy", "share", id, "path", s.path, "hash", s.hash)
		}
	}
}

// senderKeeps reports whether sending peer p can be relied on to keep its
// copy of path while self drops its own: p is a placement target, never
// evicts (the filters exclude it or its role does not receive), or ranks
// above self for path. Without the rank order two surplus senders could
// each rely on the other and both drop the version in one freshness
// window; the highest-ranked surplus sender always keeps it.
func senderKeeps(pl *placement.Plan, self, p, path string) bool {
	if pl.IsTarget(p, path) || !pl.Eligible(p) {
		return true
	}
	mine, theirs := placement.Score(self, path), placement.Score(p, path)
	return theirs > mine || (theirs == mine && p < self)
}

// tryEvict drops the local copy s when placement keeps path elsewhere and
// every designated holder in this node's zone is verified: its inventory,
// confirmed within evictFresh, lists this version or a newer one. A
// sending member also needs another available sending member holding
// this version, so sources never disappear. The file must still be the
// indexed version.
func (r *Replicator) tryEvict(ctx context.Context, ix *inventory.Index, sh apiv1.NodeShare, pl *placement.Plan, self, root string, s surplusRow, now time.Time) (bool, error) {
	id := sh.ShareID
	key := id + "|" + s.path
	r.mu.Lock()
	busy := r.busy[key]
	if !busy {
		r.busy[key] = true
	}
	r.mu.Unlock()
	if busy {
		return false, nil
	}
	defer func() {
		r.mu.Lock()
		delete(r.busy, key)
		r.mu.Unlock()
	}()
	local, has, err := ix.Get(ctx, id, s.path)
	if err != nil {
		return false, err
	}
	if !has || local.Deleted || local.Kind != apiv1.KindFile || local.Hash != s.hash || pl.IsTarget(self, s.path) {
		return false, r.st.unmarkSurplus(ctx, id, s.path) // the next scan re-marks a changed file
	}
	me, _ := pl.Member(self)
	targets := pl.Targets(me.SiteID, s.path)
	if len(targets) == 0 {
		return false, nil // nobody else in the zone can hold it: keep
	}
	fresh := now.Add(-evictFresh)
	for _, t := range targets {
		m, h, ok, err := r.st.peerFile(ctx, id, s.path, t, fresh)
		if err != nil || !ok || (h != local.Hash && !newer(m, h, local.MtimeNs, local.Hash)) {
			return false, err
		}
	}
	if sh.Role.Sends() {
		found := false
		for _, p := range sh.Peers {
			if !p.Role.Sends() || p.Lost || !senderKeeps(pl, self, p.NodeID, s.path) {
				continue
			}
			if _, h, ok, err := r.st.peerFile(ctx, id, s.path, p.NodeID, fresh); err != nil {
				return false, err
			} else if ok && h == local.Hash {
				found = true
				break
			}
		}
		if !found {
			return false, nil
		}
	}
	rt, err := os.OpenRoot(root)
	if err != nil {
		return false, apiv1.Wrap(apiv1.CodeUnavailable, err, "share folder unavailable")
	}
	defer rt.Close()
	name := filepath.FromSlash(s.path)
	fi, err := rt.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, r.st.unmarkSurplus(ctx, id, s.path)
	}
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() || fi.Size() != local.Size || fi.ModTime().UnixNano() != local.MtimeNs {
		return false, nil // changed since indexed; the next scan decides
	}
	// Record first: a crash after the removal must not turn the
	// tombstone into a deletion this node refuses to undo.
	if err := r.st.evict(ctx, id, s.path, s.hash, now); err != nil {
		return false, err
	}
	// Card 24: the tombstone keeps the version's vector, so peers do not
	// take an eviction for a deletion (content beats a deletion of equal
	// history).
	if err := ix.Expect(ctx, id, s.path, inventory.Content{Deleted: true}, inventory.ToWire(local.Version, self), self); err != nil {
		return false, err
	}
	if err := rt.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return true, nil
}

// shareStats are a membership's placement figures for heartbeats, and
// its current versions of the paths that matter most (PG3), its index
// sequence and catch-up figures (PG7).
type shareStats struct {
	files, bytes     int64
	free             uint64
	pending, surplus int64
	fileVersions     []apiv1.FileVersion
	indexSeq         uint64
	catchup          *apiv1.ShareCatchup
}

// refreshStats updates the figures of every locally indexed share in
// shares (all roles, so senders report their content size too). plans
// are the receiving shares' placement plans.
func (r *Replicator) refreshStats(ctx context.Context, ix *inventory.Index, shares []apiv1.NodeShare, plans map[string]*placement.Plan, self string, now time.Time) {
	for _, sh := range shares {
		id := sh.ShareID
		if now.Sub(r.lastStats[id]) < statsInterval {
			continue
		}
		ss, err := ix.Share(ctx, id)
		if err != nil || ss.Root == "" {
			continue
		}
		r.lastStats[id] = now
		var st shareStats
		if st.files, st.bytes, err = ix.Totals(ctx, id); err != nil {
			continue
		}
		if r.recv != nil && r.recv.freeSpace != nil {
			st.free, _ = r.recv.freeSpace(ss.Root)
		}
		st.indexSeq = ss.Seq
		if sh.Role.Receives() {
			n, _ := r.st.pendingCount(ctx, id)
			st.pending = int64(n)
			st.surplus, _ = r.st.surplusCount(ctx, id)
			if pl, ok := plans[id]; ok && self != "" {
				if c, err := r.catchup(ctx, ix, sh, pl, self, ss.Root); err == nil {
					st.catchup = c
				} else {
					r.Log.Debug("catch-up figures unavailable", "share", id, "err", err)
				}
			}
		}
		if fvs, err := r.fileVersions(ctx, ix, id, r.selfID()); err == nil {
			st.fileVersions = fvs
		} else {
			r.Log.Debug("file versions unavailable", "share", id, "err", err)
		}
		r.mu.Lock()
		r.shareStats[id] = st
		r.mu.Unlock()
	}
}

// Reports wraps the membership reports of base (shares.Node.Reports)
// with this node's placement figures: local files and bytes, free space,
// pending work and surplus copies (control.Agent.ShareReports).
func (r *Replicator) Reports(base func() []apiv1.ShareReport) func() []apiv1.ShareReport {
	r.init()
	return func() []apiv1.ShareReport {
		out := base()
		r.mu.Lock()
		defer r.mu.Unlock()
		for i := range out {
			if s, ok := r.shareStats[out[i].ShareID]; ok {
				out[i].Files, out[i].Bytes, out[i].FreeBytes, out[i].Pending, out[i].Surplus = s.files, s.bytes, s.free, s.pending, s.surplus
				out[i].FileVersions = s.fileVersions // versions across members (PG3)
				out[i].IndexSeq = s.indexSeq         // catch-up (PG7)
				out[i].Catchup = r.liveCatchup(out[i].ShareID, s.catchup)
			}
			r.addVersionReport(&out[i])                // conflicts and retention (card 24)
			v := r.stats.shareReceived(out[i].ShareID) // transfer rate (v25 console)
			out[i].ReceivedBytes = &v
		}
		return out
	}
}
